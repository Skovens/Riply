package rip

import (
	"context"
	"os"
	"sync"

	"riply/internal/logger"
)

// rawCapture is the debug plumbing behind RIPLY_MAKEMKV_LOG: every raw
// robot-mode line any makemkvcon invocation prints is appended to the file,
// so a misbehaving run can be replayed from the exact bytes. It is
// orthogonal to everything else in the package — probing, serialisation
// (ADR-0018), parsing, ripping lose nothing without it — which is why it
// lives at the process seam as a runner decorator instead of threading a
// hook through collect, collectInfo and the rip consumer.
//
// The file is opened lazily on the first captured line and reused for the
// process lifetime; an open failure disables capture (logged, never fatal).
type rawCapture struct {
	mu   sync.Mutex
	file *os.File
	path string
}

func newRawCapture() *rawCapture {
	return &rawCapture{}
}

// enabled reports whether RIPLY_MAKEMKV_LOG is set.
func (c *rawCapture) enabled() bool {
	return os.Getenv(rawCaptureEnv) != ""
}

// line appends one raw line to the capture file, opening it on first use.
func (c *rawCapture) line(s string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if !c.enabled() {
		return
	}
	if c.file == nil || c.path != os.Getenv(rawCaptureEnv) {
		if c.file != nil {
			c.file.Close()
			c.file = nil
		}
		path := os.Getenv(rawCaptureEnv)
		f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
		if err != nil {
			logger.Warn("Failed to open MakeMKV raw capture log", "path", path, "error", err)
			return
		}
		c.file = f
		c.path = path
		logger.Info("MakeMKV raw capture", "path", path)
	}
	if _, err := c.file.WriteString(s + "\n"); err != nil {
		logger.Warn("Failed to write MakeMKV raw capture", "error", err)
	}
}

// captureRunner decorates a runner with the raw capture: every merged
// output line of every run is appended before the consumer sees it.
type captureRunner struct {
	inner   runner
	capture *rawCapture
}

func (c captureRunner) run(ctx context.Context, args []string) (<-chan procEvent, error) {
	events, err := c.inner.run(ctx, args)
	if err != nil {
		return nil, err
	}
	out := make(chan procEvent, cap(events)+1)
	go func() {
		for ev := range events {
			if line, ok := ev.(procLine); ok {
				c.capture.line(line.text)
			}
			out <- ev
		}
		close(out)
	}()
	return out, nil
}
