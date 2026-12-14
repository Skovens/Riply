package rip

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// countingRunner scripts info output for two drives and records the peak
// number of concurrently running invocations — the assertion target for
// ADR-0018: two concurrent GetDiscInfo calls must never overlap their
// makemkvcon info runs.
type countingRunner struct {
	mu        sync.Mutex
	running   int
	peak      int
	started   atomic.Int64
	callDelay time.Duration
}

func (c *countingRunner) run(ctx context.Context, args []string) (<-chan string, func() error, error) {
	c.mu.Lock()
	c.running++
	if c.running > c.peak {
		c.peak = c.running
	}
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.running--
		c.mu.Unlock()
	}()

	// Hold the invocation long enough that a second concurrent run would
	// overlap it if serialization were missing.
	if c.callDelay > 0 {
		select {
		case <-time.After(c.callDelay):
		case <-ctx.Done():
		}
	}
	c.started.Add(1)

	// A full enumeration: both drives present with media, plus one TINFO
	// line so parseDiscInfo yields a non-empty hash and GetDiscInfo
	// resolves on the first attempt.
	ch := make(chan string, 4)
	ch <- `MSG:1005,0,1,"1.17.0"`
	ch <- `DRV:0,2,999,4,"BD-RE","SPEED","/dev/sr0"`
	ch <- `DRV:1,2,999,4,"BD-RE","OTHER_MOVIE","/dev/sr1"`
	ch <- `TINFO:0,2,0,"en"`
	close(ch)
	return ch, func() error { return nil }, nil
}

// Two drives resolving at once must serialise their info runs — the
// cross-drive-disc bug (one drive's card showing the other drive's title).
func TestGetDiscInfoConcurrentRunsAreSerialised(t *testing.T) {
	cr := &countingRunner{callDelay: 50 * time.Millisecond}
	m := newMakeMKVWithRunner("", cr)

	var wg sync.WaitGroup
	res := make([]DiscInfo, 2)
	for i, dev := range []string{"/dev/sr0", "/dev/sr1"} {
		wg.Add(1)
		go func(slot int, path string) {
			defer wg.Done()
			info, err := m.GetDiscInfo(context.Background(), path)
			if err != nil {
				t.Errorf("GetDiscInfo(%s): %v", path, err)
				return
			}
			res[slot] = info
		}(i, dev)
	}
	wg.Wait()

	if cr.peak != 1 {
		t.Errorf("peak concurrent makemkvcon info runs = %d, want 1 (ADR-0018)", cr.peak)
	}
	if got := res[0].Title; got != "SPEED" {
		t.Errorf("drive 0 disc name = %q, want SPEED", got)
	}
	if got := res[1].Title; got != "OTHER_MOVIE" {
		t.Errorf("drive 1 disc name = %q, want OTHER_MOVIE", got)
	}
	if cr.started.Load() < 2 {
		t.Errorf("expected at least 2 info invocations, got %d", cr.started.Load())
	}
}

// Rip's mkv invocations must NOT be serialised: two simultaneous rips run
// concurrently by design (the mutex is info-class only, ADR-0018).
func TestRipInvocationsAreNotSerialised(t *testing.T) {
	cr := &countingRunner{callDelay: 80 * time.Millisecond}
	m := newMakeMKVWithRunner("", cr)

	var wg sync.WaitGroup
	for _, dev := range []string{"/dev/sr0", "/dev/sr1"} {
		wg.Add(1)
		go func(path string) {
			defer wg.Done()
			for range m.Rip(context.Background(), path, t.TempDir(), 0) {
			}
		}(dev)
	}
	wg.Wait()

	if cr.peak < 2 {
		t.Errorf("peak concurrent rip runs = %d, want >= 2 (rips stay concurrent)", cr.peak)
	}
}
