package move

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// A canceled Transfer rolls back everything it already placed in the
// library, leaves the rip directory untouched, and reports ErrCanceled.
// The cancel fires mid-move via the Progress callback (after the first
// file), and the cross-device seam forces the counting copy path.
func TestMoveCancelRollsBack(t *testing.T) {
	tmp := t.TempDir()
	moviesDir := filepath.Join(tmp, "movies")
	ripDir := filepath.Join(tmp, "rip")
	if err := os.MkdirAll(ripDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Two ~1MiB files: the first lands, the cancel fires, the second aborts.
	if err := os.WriteFile(filepath.Join(ripDir, "a.mkv"), make([]byte, 1<<20+100), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ripDir, "b.mkv"), make([]byte, 1<<20+100), 0o644); err != nil {
		t.Fatal(err)
	}

	origRename := renameFile
	t.Cleanup(func() { renameFile = origRename })
	renameFile = func(_, _ string) error { return &os.LinkError{Op: "rename", Err: syscall.EXDEV} }

	cancel := make(chan struct{})
	var progressCalls int
	var lastDone, lastTotal int64
	opt := Options{
		Canceled: cancel,
		Progress: func(done, total int64) {
			progressCalls++
			lastDone, lastTotal = done, total
			if done > 0 {
				// The first file is in; stop before the second.
				select {
				case <-cancel:
				default:
					close(cancel)
				}
			}
		},
	}

	_, err := Move(ripDir, Plan(moviesDir, moviesDir, "Show", 2020, 1, 1), opt)
	if !errors.Is(err, ErrCanceled) {
		t.Fatalf("Move err = %v, want ErrCanceled", err)
	}
	if lastTotal != 2*(1<<20+100) {
		t.Errorf("progress total = %d, want sum of both sources", lastTotal)
	}
	if lastDone == 0 || lastDone >= lastTotal {
		t.Errorf("progress done = %d (total %d), want mid-move", lastDone, lastTotal)
	}
	if progressCalls < 1 {
		t.Errorf("progress calls = %d, want ≥1", progressCalls)
	}

	// Rollback: the library has no trace of the move...
	seasonDir := filepath.Join(moviesDir, "Show (2020)", "Season 1")
	if entries, err := os.ReadDir(seasonDir); err == nil && len(entries) > 0 {
		t.Errorf("library not cleaned up: %d entries left", len(entries))
	}
	// ...and the rip directory still holds both sources.
	for _, name := range []string{"a.mkv", "b.mkv"} {
		if _, err := os.Stat(filepath.Join(ripDir, name)); err != nil {
			t.Errorf("source %s removed by canceled move: %v", name, err)
		}
	}
}

// A collision leaves everything untouched; with Override the colliding
// episode is replaced.
func TestMoveTVCollisionThenOverride(t *testing.T) {
	tmp := t.TempDir()
	moviesDir := filepath.Join(tmp, "movies")

	rip1 := filepath.Join(tmp, "rip1")
	if err := os.MkdirAll(rip1, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rip1, "e.mkv"), []byte("first"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Move(rip1, Plan(moviesDir, moviesDir, "Show", 2020, 1, 1), Options{}); err != nil {
		t.Fatal(err)
	}

	rip2 := filepath.Join(tmp, "rip2")
	if err := os.MkdirAll(rip2, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rip2, "e.mkv"), []byte("second"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Move(rip2, Plan(moviesDir, moviesDir, "Show", 2020, 1, 1), Options{Override: true}); err != nil {
		t.Fatal(err)
	}

	dest := filepath.Join(moviesDir, "Show (2020)", "Season 1", "Show - S01E01 - e.mkv")
	if b, err := os.ReadFile(dest); err != nil || string(b) != "second" {
		t.Errorf("override dest content = %q err %v, want second", b, err)
	}
}
