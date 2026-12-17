package rip

import (
	"bufio"
	"context"
	"io"
	"os/exec"
	"sync"

	"riply/internal/logger"
)

// procEvent is one event on a makemkvcon invocation's output channel: a
// complete merged-output line, or the terminal exit status.
type procEvent interface{ isProcEvent() }

// procLine is one complete line of makemkvcon's merged output.
type procLine struct{ text string }

func (procLine) isProcEvent() {}

// procDone carries the exit status. Exactly one is sent per invocation and
// the channel closes right after it: close alone means "the process ended",
// and the status rides the last event instead of a separate wait function
// (ADR-0020) — a consumer can no longer forget to drain before waiting.
type procDone struct{ err error }

func (procDone) isProcEvent() {}

// runner is the process seam inside internal/rip: the one place that knows
// how makemkvcon is invoked and how its output is read. Its interface is
// one method — every MakeMKV interaction is "run the binary, consume its
// merged output as procEvents, then read the exit status off procDone".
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
	// channel of procEvents. A start error (binary missing, exec failure)
	// is returned immediately; otherwise exactly one procDone closes the
	// stream, carrying the exit status.
	run(ctx context.Context, args []string) (<-chan procEvent, error)
}

// execRunner is the production adapter: one os/exec invocation per run.
// It executes the argv it is given — argv[0] is the backend command's
// executable (makemkvcon, or a wrapper like flatpak), the rest are the
// invocation's arguments. The runner knows nothing about the backend:
// classification and wrapper grants live in backend.go.
type execRunner struct{}

func (r *execRunner) run(ctx context.Context, args []string) (<-chan procEvent, error) {
	if len(args) == 0 {
		args = []string{"makemkvcon"}
	}
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}

	events := make(chan procEvent, 64*1024)
	var wg sync.WaitGroup
	wg.Add(2)
	scan := func(src io.Reader) {
		defer wg.Done()
		if err := scanRobotLines(src, events); err != nil {
			logger.Error("makemkvcon output scanner ended with error", "error", err)
		}
	}
	go scan(stdout)
	go scan(stderr)
	go func() {
		// The streams are drained (both scanners hit EOF) before Wait, as
		// StdoutPipe/StderrPipe require; the exit status then closes the
		// stream as the one procDone event.
		wg.Wait()
		events <- procDone{err: cmd.Wait()}
		close(events)
	}()
	return events, nil
}

// robotMaxLine bounds a single makemkvcon robot-mode line.
const robotMaxLine = 1024 * 1024

// scanRobotLines reads makemkvcon robot-mode output line by line into out
// as procLine events.
// A line longer than robotMaxLine is logged once (with its head) and
// discarded, then the stream continues: the old bufio.Scanner loop stopped
// consuming on token overflow (sc.Err() unchecked), which stranded the
// parser on a half-drained pipe while makemkvcon kept running — progress
// and completion then never arrived (M9). A read error other than EOF is
// returned so callers can log it.
func scanRobotLines(r io.Reader, out chan<- procEvent) error {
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
				out <- procLine{text: string(pending)}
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
