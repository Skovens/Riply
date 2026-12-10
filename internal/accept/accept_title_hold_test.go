package accept

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"riply/internal/move"
	"riply/internal/naming"
	"riply/internal/placement"
	"riply/internal/ripressession"
)

// seedTitleSession registers a completed multi-title session whose titles
// share one accepted name, so each accept lands in the same movie folder:
// the first move succeeds, every later one collides until the Override
// question is answered.
func seedTitleSession(t *testing.T, ripDir string, sources ...string) *ripressession.Session {
	t.Helper()
	sess := ripressession.New(1, "/dev/sr0", "TEST DISC", "", ripDir, 0, nil, nil)
	var rows []*ripressession.Title
	for _, src := range sources {
		if err := os.WriteFile(filepath.Join(ripDir, src), []byte("data"), 0o644); err != nil {
			t.Fatal(err)
		}
		rows = append(rows, &ripressession.Title{
			SourceFile:   src,
			IsMainFile:   true,
			AcceptedName: "Solo Movie",
			Year:         2021,
			State:        "pending",
		})
	}
	sess.SetClassification("movie", "Solo Movie")
	sess.SetDecision(placement.Decision{Kind: placement.Movie}, rows)
	sess.MarkComplete()
	return sess
}

func acceptTitleIdx(c *Coordinator, sess *ripressession.Session, dirs Dirs, idx int) (Outcome, error) {
	outcome, _, err := c.ExecuteTitle(sess, TitleRequest{
		Index:     new(idx),
		TitleName: sess.Snapshot().Titles[idx].SourceFile,
		IsMain:    true,
	}, dirs)
	return outcome, err
}

// TestTitleCollisionParksHoldOnSession pins the title path joining the
// hold spine: a refused title move parks the Collision hold on the session
// (the question renders on the title's row via the snapshot's collision
// flag), the row returns to pending, and nothing is recorded.
func TestTitleCollisionParksHoldOnSession(t *testing.T) {
	t.Parallel()

	c, st := newCoordinator(t)
	ripDir := t.TempDir()
	moviesDir := t.TempDir()
	sess := seedTitleSession(t, ripDir, "t00.mkv", "t01.mkv")

	if _, err := acceptTitleIdx(c, sess, Dirs{MoviesDir: moviesDir, TVDir: t.TempDir()}, 0); err != nil {
		t.Fatalf("first title: %v", err)
	}

	outcome, err := acceptTitleIdx(c, sess, Dirs{MoviesDir: moviesDir, TVDir: t.TempDir()}, 1)
	var ce move.CollisionError
	if !errors.As(err, &ce) {
		t.Fatalf("second title: want CollisionError, got %v", err)
	}
	if outcome != OutcomeCollision {
		t.Fatalf("outcome %v, want OutcomeCollision", outcome)
	}

	snap := sess.Snapshot()
	if snap.Collision == nil {
		t.Fatal("no Collision hold parked on the session")
	}
	if snap.PendingAccept == nil || snap.PendingAccept.TitleName != "t01.mkv" || snap.PendingAccept.TitleIndex != 1 {
		t.Fatalf("held request %+v, want the t01 title reference", snap.PendingAccept)
	}
	if !snap.Titles[1].Collision {
		t.Error("held title's row does not carry the collision flag")
	}
	if snap.Titles[1].State != "pending" {
		t.Errorf("held title state %q, want pending (retriable)", snap.Titles[1].State)
	}
	entries, err := st.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(entries.Entries) != 1 {
		t.Errorf("recorded %d entries, want 1 (only the first title)", len(entries.Entries))
	}
}

// TestSecondCollidingTitleRefused pins the one-question invariant (Q2): a
// second colliding title accept while a hold is parked is refused with
// ErrQuestionPending; the parked question is never silently replaced.
func TestSecondCollidingTitleRefused(t *testing.T) {
	t.Parallel()

	c, _ := newCoordinator(t)
	ripDir := t.TempDir()
	moviesDir := t.TempDir()
	sess := seedTitleSession(t, ripDir, "t00.mkv", "t01.mkv", "t02.mkv")
	dirs := Dirs{MoviesDir: moviesDir, TVDir: t.TempDir()}

	if _, err := acceptTitleIdx(c, sess, dirs, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := acceptTitleIdx(c, sess, dirs, 1); err == nil {
		t.Fatal("second title accepted without override, want a collision")
	}

	_, err := acceptTitleIdx(c, sess, dirs, 2)
	if !errors.Is(err, ErrQuestionPending) {
		t.Fatalf("third title: want ErrQuestionPending, got %v", err)
	}

	snap := sess.Snapshot()
	if snap.PendingAccept == nil || snap.PendingAccept.TitleIndex != 1 {
		t.Fatalf("parked request %+v, want the original t01 hold kept", snap.PendingAccept)
	}
	if snap.Titles[2].Collision {
		t.Error("third title's row wrongly carries the collision flag")
	}
}

// TestResolveTitleCollisionOverrideAndDecline pins ResolveCollision's title
// dispatch: override re-runs the title verb with replace and records the
// entry; decline clears the hold and leaves the row pending with nothing
// recorded.
func TestResolveTitleCollisionOverrideAndDecline(t *testing.T) {
	t.Parallel()

	c, st := newCoordinator(t)
	ripDir := t.TempDir()
	moviesDir := t.TempDir()
	sess := seedTitleSession(t, ripDir, "t00.mkv", "t01.mkv")
	dirs := Dirs{MoviesDir: moviesDir, TVDir: t.TempDir()}

	if _, err := acceptTitleIdx(c, sess, dirs, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := acceptTitleIdx(c, sess, dirs, 1); err == nil {
		t.Fatal("want a collision")
	}

	// Decline: the question drops, the row stays pending, nothing recorded.
	res, err := c.ResolveCollision(sess, false, dirs)
	if err != nil || res != nil {
		t.Fatalf("decline: result %v err %v", res, err)
	}
	snap := sess.Snapshot()
	if snap.Collision != nil {
		t.Fatal("hold survived the decline")
	}
	if snap.Titles[1].State != "pending" {
		t.Errorf("declined title state %q, want pending", snap.Titles[1].State)
	}

	// Re-accept, answer Override: the colliding file is replaced and the
	// entry recorded.
	if _, err := acceptTitleIdx(c, sess, dirs, 1); err == nil {
		t.Fatal("want a collision again")
	}
	res, err = c.ResolveCollision(sess, true, dirs)
	if err != nil {
		t.Fatalf("override: %v", err)
	}
	if res == nil || res.Destination == "" {
		t.Fatalf("override result %+v, want a destination", res)
	}
	if _, err := os.Stat(res.Destination); err != nil {
		t.Errorf("replaced destination missing: %v", err)
	}
	snap = sess.Snapshot()
	if snap.Collision != nil {
		t.Fatal("hold survived the override")
	}
	if snap.Titles[1].State != "accepted" {
		t.Errorf("overridden title state %q, want accepted", snap.Titles[1].State)
	}
	entries, err := st.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// The override re-record upserts on output_path: the replaced file is
	// the same destination the first accept recorded, so the library keeps
	// exactly one entry for it.
	if len(entries.Entries) != 1 {
		t.Errorf("recorded %d entries, want 1 (upsert on the shared destination)", len(entries.Entries))
	}
}

// TestFullRipAcceptRefusedWhileHoldParked pins the per-session invariant
// (Q8): a fresh whole-rip accept is refused while an Override question is
// parked, instead of silently superseding it.
func TestFullRipAcceptRefusedWhileHoldParked(t *testing.T) {
	t.Parallel()

	c, _ := newCoordinator(t)
	ripDir := t.TempDir()
	moviesDir := t.TempDir()
	sess := seedTitleSession(t, ripDir, "t00.mkv", "t01.mkv")
	dirs := Dirs{MoviesDir: moviesDir, TVDir: t.TempDir()}
	sess.SetMatch(&naming.Result{Provider: "tmdb", Title: "Solo Movie", Year: 2021})

	if _, err := acceptTitleIdx(c, sess, dirs, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := acceptTitleIdx(c, sess, dirs, 1); err == nil {
		t.Fatal("want a collision")
	}

	_, _, err := c.Handle(sess, Request{}, dirs)
	if !errors.Is(err, ErrQuestionPending) {
		t.Fatalf("full-rip accept: want ErrQuestionPending, got %v", err)
	}
	snap := sess.Snapshot()
	if snap.PendingAccept == nil || snap.PendingAccept.TitleIndex != 1 {
		t.Fatal("parked title hold was replaced by the refused accept")
	}
}
