package accept

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"riply/internal/move"
	"riply/internal/naming"
	"riply/internal/ripressession"
)

// newTransferSession builds a complete session with one rip file and a
// naming match, ready for Execute.
func newTransferSession(t *testing.T, moviesDir, ripDir string) (*ripressession.Session, *naming.Result) {
	t.Helper()
	sess := ripressession.New(1, "", "TEST DISC", "", ripDir, 0, nil, nil)
	sess.MarkComplete()
	match := &naming.Result{Provider: "tmdb", Title: "Solo Movie", Year: 2021}
	sess.SetMatch(match)
	return sess, match
}

// A collision holds the request: the library file is untouched, the session
// stays unaccepted, and the Override question waits on the row.
func TestExecuteCollisionHolds(t *testing.T) {
	c, _ := newCoordinator(t)
	moviesDir := t.TempDir()
	ripDir := filepath.Join(t.TempDir(), "ripout")
	if err := os.MkdirAll(ripDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ripDir, "main.mkv"), []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	// The library already has the destination movie.
	destDir := filepath.Join(moviesDir, "Solo Movie (2021)")
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(destDir, "Solo Movie (2021).mkv"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}

	sess, _ := newTransferSession(t, moviesDir, ripDir)
	_, _, err := c.Handle(sess, Request{}, Dirs{MoviesDir: moviesDir, TVDir: t.TempDir()})
	var ce move.CollisionError
	if !errors.As(err, &ce) {
		t.Fatalf("Execute err = %v, want CollisionError", err)
	}

	// The library file is untouched, the rip file still in place.
	if b, rerr := os.ReadFile(filepath.Join(destDir, "Solo Movie (2021).mkv")); rerr != nil || string(b) != "old" {
		t.Errorf("library file changed on collision: %q err %v", b, rerr)
	}
	if _, err := os.Stat(filepath.Join(ripDir, "main.mkv")); err != nil {
		t.Errorf("rip file removed on collision: %v", err)
	}
	// The session stays unaccepted with the question held on the record.
	if sess.Status() != ripressession.StateComplete {
		t.Errorf("session state = %q, want complete", sess.Status())
	}
	if snap := sess.Snapshot(); snap.Collision == nil || snap.PendingAccept == nil {
		t.Errorf("collision %v / pending %v, want both held", snap.Collision, snap.PendingAccept)
	}
}

// Resolving with Override executes the held request: the colliding file is
// replaced and the accept completes.
func TestResolveCollisionOverride(t *testing.T) {
	c, _ := newCoordinator(t)
	moviesDir := t.TempDir()
	ripDir := filepath.Join(t.TempDir(), "ripout")
	if err := os.MkdirAll(ripDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ripDir, "main.mkv"), []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	destDir := filepath.Join(moviesDir, "Solo Movie (2021)")
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		t.Fatal(err)
	}
	destFile := filepath.Join(destDir, "Solo Movie (2021).mkv")
	if err := os.WriteFile(destFile, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}

	sess, _ := newTransferSession(t, moviesDir, ripDir)
	if _, _, err := c.Handle(sess, Request{}, Dirs{MoviesDir: moviesDir, TVDir: t.TempDir()}); err == nil {
		t.Fatal("Handle with existing destination, want collision")
	}

	dirs := Dirs{MoviesDir: moviesDir, TVDir: t.TempDir()}
	result, err := c.ResolveCollision(sess, true, dirs)
	if err != nil {
		t.Fatalf("ResolveCollision(override) err = %v", err)
	}
	if result == nil || result.Destination == "" {
		t.Fatalf("result = %+v, want a completed move", result)
	}
	if b, rerr := os.ReadFile(destFile); rerr != nil || string(b) != "new" {
		t.Errorf("override content = %q err %v, want new", b, rerr)
	}
	snap := sess.Snapshot()
	if snap.State != ripressession.StateAccepted {
		t.Errorf("state = %q, want accepted", snap.State)
	}
	if snap.Collision != nil || snap.PendingAccept != nil {
		t.Errorf("collision %v / pending %v, want both cleared", snap.Collision, snap.PendingAccept)
	}
}

// Declining drops the request and the question; nothing ever moved.
func TestResolveCollisionDecline(t *testing.T) {
	c, _ := newCoordinator(t)
	moviesDir := t.TempDir()
	ripDir := filepath.Join(t.TempDir(), "ripout")
	if err := os.MkdirAll(ripDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ripDir, "main.mkv"), []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	destDir := filepath.Join(moviesDir, "Solo Movie (2021)")
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		t.Fatal(err)
	}
	destFile := filepath.Join(destDir, "Solo Movie (2021).mkv")
	if err := os.WriteFile(destFile, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}

	sess, _ := newTransferSession(t, moviesDir, ripDir)
	if _, _, err := c.Handle(sess, Request{}, Dirs{MoviesDir: moviesDir, TVDir: t.TempDir()}); err == nil {
		t.Fatal("Handle with existing destination, want collision")
	}

	if _, err := c.ResolveCollision(sess, false, Dirs{MoviesDir: moviesDir, TVDir: t.TempDir()}); err != nil {
		t.Fatalf("ResolveCollision(decline) err = %v", err)
	}
	snap := sess.Snapshot()
	if snap.State != ripressession.StateComplete {
		t.Errorf("state = %q, want complete (unaccepted)", snap.State)
	}
	if snap.Collision != nil || snap.PendingAccept != nil {
		t.Errorf("collision %v / pending %v, want both cleared", snap.Collision, snap.PendingAccept)
	}
	if b, rerr := os.ReadFile(destFile); rerr != nil || string(b) != "old" {
		t.Errorf("library file changed on decline: %q err %v", b, rerr)
	}
}

// CancelTransfer with no in-flight Transfer is a safe no-op; the mover's
// cancel-and-rollback contract is pinned in internal/move.
func TestCancelTransferNoInFlight(t *testing.T) {
	c, _ := newCoordinator(t)
	sess := ripressession.New(1, "", "TEST DISC", "", t.TempDir(), 0, nil, nil)
	c.CancelTransfer(sess) // must not panic
}
