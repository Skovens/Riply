package ripcycle

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"riply/internal/drive"
	"riply/internal/library"
	"riply/internal/metrics"
	"riply/internal/rip"
	"riply/internal/ripressession"
	"riply/internal/sse"
)

// instantRipper produces one MKV into the session's outDir, optionally waits
// on a block channel, then completes — the fastest realistic path into the
// accept/undo race window.
type instantRipper struct {
	outName string
	block   chan struct{}
}

func (r *instantRipper) GetDiscName(_ context.Context, _ string) (string, error) {
	return "Inception", nil
}

func (r *instantRipper) GetDiscHash(_ context.Context, _ string) (string, error) {
	return "", nil
}

func (r *instantRipper) Rip(ctx context.Context, _ string, outDir string, _ int64) <-chan rip.Event {
	ch := make(chan rip.Event, 4)
	go func() {
		defer close(ch)
		_ = os.MkdirAll(outDir, 0o755)
		_ = os.WriteFile(filepath.Join(outDir, r.outName), []byte("mkv"), 0o644)
		if r.block != nil {
			select {
			case <-ctx.Done():
				return
			case <-r.block:
			}
		}
	}()
	return ch
}

func (r *instantRipper) Eject(_ context.Context, _ string) error { return nil }
func (r *instantRipper) Version() string                         { return "test" }
func (r *instantRipper) IsAvailable() bool                       { return true }

// blockingRipper produces one MKV then blocks until release closes.
type blockingRipper struct {
	outName string
	release chan struct{}
}

func (r *blockingRipper) GetDiscName(_ context.Context, _ string) (string, error) {
	return "Inception", nil
}

func (r *blockingRipper) GetDiscHash(_ context.Context, _ string) (string, error) {
	return "", nil
}

func (r *blockingRipper) Rip(ctx context.Context, _ string, outDir string, _ int64) <-chan rip.Event {
	ch := make(chan rip.Event, 4)
	go func() {
		defer close(ch)
		_ = os.MkdirAll(outDir, 0o755)
		_ = os.WriteFile(filepath.Join(outDir, r.outName), []byte("mkv"), 0o644)
		ch <- rip.Progress{Percent: 10}
		select {
		case <-ctx.Done():
		case <-r.release:
		}
	}()
	return ch
}

func (r *blockingRipper) Eject(_ context.Context, _ string) error { return nil }
func (r *blockingRipper) Version() string                         { return "test" }
func (r *blockingRipper) IsAvailable() bool                       { return true }

// failingRipper reports an error status then closes, mimicking a makemkvcon
// that exits non-zero after the drive read fails.
type failingRipper struct{}

func (failingRipper) GetDiscName(_ context.Context, _ string) (string, error) {
	return "Broken", nil
}

func (failingRipper) GetDiscHash(_ context.Context, _ string) (string, error) {
	return "", nil
}

func (failingRipper) Rip(_ context.Context, _ string, _ string, _ int64) <-chan rip.Event {
	ch := make(chan rip.Event, 2)
	go func() {
		defer close(ch)
		ch <- rip.Progress{Percent: 10}
		ch <- rip.Failed{Message: "disc read error"}
	}()
	return ch
}

func (failingRipper) Eject(_ context.Context, _ string) error { return nil }
func (failingRipper) IsAvailable() bool                       { return true }
func (failingRipper) Version() string                         { return "test" }

// testCycle bundles a Cycle with the scanner and fixed config dirs a test
// drives it with. cfgSnap is the snapshot the injected accessor returns;
// tests mutate it before starting rips.
type testCycle struct {
	cycle     *Cycle
	scanner   *drive.Scanner
	cfgSnap   Snapshot
	tempDir   string
	moviesDir string
}

func newTestCycle(t *testing.T, ripper rip.Ripper) *testCycle {
	t.Helper()
	return newTestCycleFull(t, ripper, nil, t.TempDir(), t.TempDir())
}

func newTestCycleWithLib(t *testing.T, ripper rip.Ripper, lib *library.Store) *testCycle {
	t.Helper()
	return newTestCycleFull(t, ripper, lib, t.TempDir(), t.TempDir())
}

func newTestCycleWithDirs(t *testing.T, ripper rip.Ripper, moviesDir string) *testCycle {
	t.Helper()
	return newTestCycleFull(t, ripper, nil, t.TempDir(), moviesDir)
}

func newTestCycleFull(t *testing.T, ripper rip.Ripper, lib *library.Store, tempDir, moviesDir string) *testCycle {
	t.Helper()
	scanner := drive.New()
	scanner.ApplyEvent(drive.DiscEvent{EventType: drive.DriveDiscovered, Path: "/dev/sr0"})
	scanner.ApplyEvent(drive.DiscEvent{EventType: drive.DiscInserted, Path: "/dev/sr0"})

	tc := &testCycle{
		scanner:   scanner,
		cfgSnap:   Snapshot{TempDir: tempDir, MoviesDir: moviesDir, TVDir: moviesDir, AutoSequence: true, AutoRip: true},
		tempDir:   tempDir,
		moviesDir: moviesDir,
	}
	tc.cycle = New(Deps{
		Cfg:     func() Snapshot { return tc.cfgSnap },
		Scanner: scanner,
		Ripper:  ripper,
		Lib:     lib,
		SSE:     sse.New(),
		Metrics: &metrics.Metrics{},
	})
	return tc
}

func itoa(i int) string { return strconv.Itoa(i) }

type errRipMissing struct{}

func (errRipMissing) Error() string { return "rip missing" }

// startRip starts a rip on the seeded drive and returns the session id.
func startRip(t *testing.T, tc *testCycle) int {
	t.Helper()
	rep, err := tc.cycle.Apply(context.Background(), StartRip{DrivePath: "/dev/sr0"})
	if err != nil {
		t.Fatalf("start rip: %v", err)
	}
	return rep.(Started).Rip
}

func waitState(c *Cycle, id int, pred func(string) bool, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		sess, ok := c.session(id)
		if !ok {
			return errRipMissing{}
		}
		if pred(string(sess.Snapshot().State)) {
			return nil
		}
		time.Sleep(5 * time.Millisecond)
	}
	return fmt.Errorf("timeout waiting for state")
}

// waitDone blocks until the session's Done channel closes or timeout.
func waitDone(c *Cycle, id int, timeout time.Duration) {
	sess, _ := c.session(id)
	if sess == nil {
		return
	}
	select {
	case <-sess.Done:
	case <-time.After(timeout):
	}
}

// waitForRipCount fails the test if c.ripCount does not reach want within timeout.
func waitForRipCount(c *Cycle, want int, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		c.mu.Lock()
		count := c.ripCount
		c.mu.Unlock()
		if count >= want {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("ripCount = %d, want >= %d", count, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// waitRipsIdle blocks until every rip goroutine tracked by c.wg has exited,
// so tests can end without racing TempDir cleanup.
func waitRipsIdle(c *Cycle, timeout time.Duration) error {
	done := make(chan struct{})
	go func() {
		c.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-time.After(timeout):
		return fmt.Errorf("rip goroutines still running after %s", timeout)
	}
}

// seedSession stages one session in the cycle's registry — the one place a
// ripcycle test reaches the registry. prep runs before registration (state
// mutations, match seeding); the id becomes the registry's ripCount when
// higher, mirroring what the Cycle itself assigns.
func (tc *testCycle) seedSession(t *testing.T, id int, drivePath, discName, outDir string, prep func(*ripressession.Session)) int {
	t.Helper()
	sess := ripressession.New(id, drivePath, discName, "", outDir, 0, nil, make(chan struct{}))
	if prep != nil {
		prep(sess)
	}
	tc.cycle.mu.Lock()
	defer tc.cycle.mu.Unlock()
	if id > tc.cycle.ripCount {
		tc.cycle.ripCount = id
	}
	tc.cycle.rips[id] = sess
	return id
}
