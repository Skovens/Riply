package rip

import (
	"bufio"
	"context"
	"io"
	"os/exec"
	"sync"

	"riply/internal/logger"
)

// runner is the process seam inside internal/rip: the one place that knows
// how makemkvcon is invoked and how its output is read. Its interface is
// one method — every MakeMKV interaction is "run the binary, consume its
// merged output as complete lines, then check the exit status".
//
// stdout and stderr are merged on purpose: the robot-mode protocol runs on
// both and every consumer parses the combined stream. The implementation
// splits bytes into lines (bounded by robotMaxLine) so callers never see a
// partial line. Two adapters satisfy it: the real exec runner in
// production and a fake runner in tests that scripts lines and exit codes —
// failure modes (start errors, non-zero exits, garbage output) become test
// data instead of shell scripts.
type runner interface {
	// run starts the binary with args and returns the merged output as a
	// channel of complete lines plus a wait that yields the exit status
	// once the stream is drained. A start error (binary missing, exec
	// failure) is returned immediately; the exit status arrives only
	// through wait, after the channel is closed.
	run(ctx context.Context, args []string) (<-chan string, func() error, error)
}

// execRunner is the production adapter: one os/exec invocation per run.
type execRunner struct {
	// path is the makemkvcon binary; empty means "makemkvcon" on PATH.
	path string
}

func (r *execRunner) run(ctx context.Context, args []string) (<-chan string, func() error, error) {
	path := r.path
	if path == "" {
		path = "makemkvcon"
	}
	cmd := exec.CommandContext(ctx, path, args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, nil, err
	}

	lines := make(chan string, 64*1024)
	var wg sync.WaitGroup
	wg.Add(2)
	scan := func(src io.Reader) {
		defer wg.Done()
		if err := scanRobotLines(src, lines); err != nil {
			logger.Error("makemkvcon output scanner ended with error", "error", err)
		}
	}
	go scan(stdout)
	go scan(stderr)
	go func() {
		wg.Wait()
		close(lines)
	}()
	return lines, cmd.Wait, nil
}

// robotMaxLine bounds a single makemkvcon robot-mode line.
const robotMaxLine = 1024 * 1024

// scanRobotLines reads makemkvcon robot-mode output line by line into out.
// A line longer than robotMaxLine is logged once (with its head) and
// discarded, then the stream continues: the old bufio.Scanner loop stopped
// consuming on token overflow (sc.Err() unchecked), which stranded the
// parser on a half-drained pipe while makemkvcon kept running — progress
// and completion then never arrived (M9). A read error other than EOF is
// returned so callers can log it.
func scanRobotLines(r io.Reader, out chan<- string) error {
	br := bufio.NewReaderSize(r, 64*1024)
	var pending []byte
	var discarding bool
	for {
		frag, isPrefix, err := br.ReadLine()
		if len(frag) > 0 {
			switch {
			case discarding:
				// Rest of an oversized line: drain without forwarding.
			case len(pending) >= robotMaxLine:
				discarding = true
				logger.Error("makemkvcon robot line exceeded limit; discarding",
					"limit_bytes", robotMaxLine, "head", truncate(string(pending), 64))
				pending = pending[:0]
			default:
				pending = append(pending, frag...)
			}
		}
		if !isPrefix {
			// End of line — also reached via an empty final fragment when
			// the line ends exactly at a buffer boundary; discarding MUST
			// reset here or the following line gets swallowed too.
			if !discarding && len(pending) > 0 {
				out <- string(pending)
			}
			pending = pending[:0]
			discarding = false
		}
		if err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
