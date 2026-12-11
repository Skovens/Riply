package scan

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"riply/internal/library"
	"riply/internal/sse"
)

func newTestEngine(t *testing.T) (*Engine, *library.Store, *sse.Manager) {
	t.Helper()
	st, err := library.Open(filepath.Join(t.TempDir(), "library.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	sseMgr := sse.New()
	return New(context.Background(), st, sseMgr, nil), st, sseMgr
}

// subscribe returns a subscriber installed before the action, so no event
// can be published before the test starts listening.
func subscribe(t *testing.T, sseMgr *sse.Manager) *sse.Subscriber {
	t.Helper()
	sub := sseMgr.Subscribe()
	t.Cleanup(func() { sseMgr.Unsubscribe(sub) })
	return sub
}

// waitEvent reads one event of the wanted type within a deadline.
func waitEvent(t *testing.T, sub *sse.Subscriber, typ string) sse.Event {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case ev := <-sub.Chan():
			if ev.Type == typ {
				return ev
			}
		case <-deadline:
			t.Fatalf("no %q event within 2s", typ)
		}
	}
}

// waitIdle polls until the engine is no longer running.
func waitIdle(t *testing.T, e *Engine) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		e.mu.Lock()
		idle := !e.running
		e.mu.Unlock()
		if idle {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("engine never went idle")
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// The scan-spec rule: a blank movies_dir is unconfigured, a nonexistent one
// is not a directory; both refuse before anything is scheduled.
func TestStartValidatesTheScanSpec(t *testing.T) {
	e, _, _ := newTestEngine(t)

	if err := e.Start("  ", ""); !errors.Is(err, ErrNoMoviesDir) {
		t.Errorf("blank movies_dir = %v, want ErrNoMoviesDir", err)
	}
	if err := e.Start(filepath.Join(t.TempDir(), "missing"), ""); !errors.Is(err, ErrNotDirectory) {
		t.Errorf("missing movies_dir = %v, want ErrNotDirectory", err)
	}
}

// A scan refuses to overlap a scan or a reset; a reset refuses to overlap a
// running scan. After the scan ends, everything is available again.
func TestBusyRefusesOverlap(t *testing.T) {
	release := make(chan struct{})
	e, st, sseMgr := newTestEngine(t)
	e.run = func(moviesDir, tvDir string) (library.ScanResult, error) {
		<-release
		return library.ScanResult{}, nil
	}
	moviesDir := t.TempDir()
	if err := e.Start(moviesDir, ""); err != nil {
		t.Fatalf("first Start: %v", err)
	}

	if err := e.Start(moviesDir, ""); !errors.Is(err, ErrBusy) {
		t.Errorf("second Start = %v, want ErrBusy", err)
	}
	if err := e.Reset(context.Background()); !errors.Is(err, ErrBusy) {
		t.Errorf("Reset during scan = %v, want ErrBusy", err)
	}

	close(release)
	waitIdle(t, e)

	if err := e.Start(moviesDir, ""); err != nil {
		t.Errorf("Start after the scan ended = %v, want nil", err)
	}
	waitIdle(t, e)
	if err := st.Reset(context.Background()); err != nil {
		t.Fatal(err)
	}
	_ = sseMgr
}

// A completed scan publishes library_scanned with the result counts.
func TestScanPublishesScanned(t *testing.T) {
	e, _, sseMgr := newTestEngine(t)
	moviesDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(moviesDir, "Heat (1995)"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(moviesDir, "Heat (1995)", "Heat (1995).mkv"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	sub := subscribe(t, sseMgr)

	if err := e.Start(moviesDir, ""); err != nil {
		t.Fatalf("Start: %v", err)
	}
	ev := waitEvent(t, sub, "library_scanned")
	want := "Scanned 1 files: 1 added, 0 updated, 0 missing"
	if ev.Message != want {
		t.Errorf("message = %q, want %q", ev.Message, want)
	}
}

// A failed scan publishes library_scan_failed with the engine's message.
func TestScanPublishesFailed(t *testing.T) {
	e, _, sseMgr := newTestEngine(t)
	e.run = func(moviesDir, tvDir string) (library.ScanResult, error) {
		return library.ScanResult{}, errors.New("walk exploded")
	}
	moviesDir := t.TempDir()
	sub := subscribe(t, sseMgr)

	if err := e.Start(moviesDir, ""); err != nil {
		t.Fatalf("Start: %v", err)
	}
	ev := waitEvent(t, sub, "library_scan_failed")
	if ev.Message != "Library scan failed: walk exploded" {
		t.Errorf("message = %q", ev.Message)
	}
}

// A reset clears the index and publishes library_reset.
func TestResetPublishesAndClears(t *testing.T) {
	e, st, sseMgr := newTestEngine(t)
	if err := st.Add(context.Background(), library.Entry{
		Title: "Heat", MediaType: "movie", OutputPath: "/lib/Heat.mkv",
	}); err != nil {
		t.Fatal(err)
	}
	sub := subscribe(t, sseMgr)

	if err := e.Reset(context.Background()); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	waitEvent(t, sub, "library_reset")

	snap, err := st.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Entries) != 0 {
		t.Errorf("entries after reset = %d, want 0", len(snap.Entries))
	}
}
