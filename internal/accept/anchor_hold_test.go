package accept

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"riply/internal/naming"
	"riply/internal/ripressession"
)

// seedTVSession builds a complete session with an even TV cluster in the
// rip dir (all three files ≥75% of the largest, so all are episodes), ready
// for a whole-rip accept.
func seedTVSession(t *testing.T, ripDir string) *ripressession.Session {
	t.Helper()
	if err := os.MkdirAll(ripDir, 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]int{"title_t00.mkv": 1000, "title_t01.mkv": 900, "title_t02.mkv": 850}
	for name, size := range files {
		if err := os.WriteFile(filepath.Join(ripDir, name), make([]byte, size), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	sess := ripressession.New(1, "", "SERIES DISC", ripDir, 0, nil, nil)
	sess.MarkComplete()
	sess.SetMatch(&naming.Result{Provider: "tmdb", Title: "Solo Series", Year: 2020, IsTV: true})
	return sess
}

// seasonFile builds the season-dir destination an episode lands at, with
// the seed's show name and season. Anchor order: t00→E01, t01→E02, t02→E03.
func seasonFile(tvDir string, episode int, base string) string {
	return filepath.Join(tvDir, "Solo Series (2020)", "Season 1",
		fmt.Sprintf("Solo Series - S01E%02d - %s", episode, base))
}

// preSeedCollision occupies one episode destination in the library.
func preSeedCollision(t *testing.T, tvDir string, episode int, base string) {
	t.Helper()
	dest := seasonFile(tvDir, episode, base)
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dest, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestHeldPartialParksPlannedHold pins the per-episode collision contract
// at the accept seam: when one episode destination already exists, the
// move holds only that pair back — the other episodes DID move in the held
// pass, but nothing is recorded yet and the session stays unaccepted — and
// the hold carries the planned pair for the targeted continuation.
func TestHeldPartialParksPlannedHold(t *testing.T) {
	t.Parallel()

	c, st := newCoordinator(t)
	tvDir := t.TempDir()
	ripDir := filepath.Join(t.TempDir(), "ripout")
	preSeedCollision(t, tvDir, 2, "title_t01.mkv")
	sess := seedTVSession(t, ripDir)

	if _, err := c.Execute(sess, Signals{IsTV: true, Season: 1, Episode: 1},
		Dirs{MoviesDir: t.TempDir(), TVDir: tvDir}); err == nil {
		t.Fatal("Execute with a colliding episode, want an error")
	}

	// The held pass moved the non-colliding episodes into the library.
	for _, ep := range []struct {
		episode int
		base    string
	}{{1, "title_t00.mkv"}, {3, "title_t02.mkv"}} {
		if _, err := os.Stat(seasonFile(tvDir, ep.episode, ep.base)); err != nil {
			t.Errorf("non-colliding episode E%02d not moved in the held pass: %v", ep.episode, err)
		}
	}
	// The colliding source stayed in the rip dir.
	if _, err := os.Stat(filepath.Join(ripDir, "title_t01.mkv")); err != nil {
		t.Errorf("colliding source not held back: %v", err)
	}
	// The session stays unaccepted with the question held.
	if sess.Status() != ripressession.StateComplete {
		t.Errorf("session state = %q, want complete (unaccepted)", sess.Status())
	}
	snap := sess.Snapshot()
	if len(snap.Collision) != 1 || !strings.HasSuffix(snap.Collision[0], "S01E02 - title_t01.mkv") {
		t.Errorf("collision = %v, want the E02 destination", snap.Collision)
	}
	entries, err := st.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(entries.Entries) != 0 {
		t.Errorf("recorded %d entries on the held pass, want 0 (nothing recorded yet)", len(entries.Entries))
	}
}

// TestResolvePlannedOverrideContinuation pins the targeted continuation: a
// whole-rip hold with planned pairs does NOT re-run the whole accept (a
// re-run would renumber) — it moves exactly the planned pairs with their
// original episode numbers, replaces the colliding destination, marks the
// session accepted and records the landed pairs as entries.
func TestResolvePlannedOverrideContinuation(t *testing.T) {
	t.Parallel()

	c, st := newCoordinator(t)
	tvDir := t.TempDir()
	ripDir := filepath.Join(t.TempDir(), "ripout")
	preSeedCollision(t, tvDir, 2, "title_t01.mkv")
	sess := seedTVSession(t, ripDir)
	dirs := Dirs{MoviesDir: t.TempDir(), TVDir: tvDir}

	if _, err := c.Execute(sess, Signals{IsTV: true, Season: 1, Episode: 1}, dirs); err == nil {
		t.Fatal("Execute with a colliding episode, want a hold")
	}

	result, err := c.ResolveCollision(sess, true, dirs)
	if err != nil {
		t.Fatalf("ResolveCollision(override) err = %v", err)
	}
	if result == nil || result.Destination == "" {
		t.Fatalf("result = %+v, want a completed continuation", result)
	}
	// Only the planned pair moved; the override replaced the colliding
	// destination with the rip file's content (900 zero bytes).
	if b, rerr := os.ReadFile(seasonFile(tvDir, 2, "title_t01.mkv")); rerr != nil || len(b) != 900 {
		t.Errorf("E02 content = %d bytes err %v, want the rip file's 900", len(b), rerr)
	}
	for _, ep := range []struct {
		episode int
		base    string
	}{{1, "title_t00.mkv"}, {3, "title_t02.mkv"}} {
		if _, err := os.Stat(seasonFile(tvDir, ep.episode, ep.base)); err != nil {
			t.Errorf("E%02d vanished on the continuation: %v", ep.episode, err)
		}
	}

	snap := sess.Snapshot()
	if snap.State != ripressession.StateAccepted {
		t.Errorf("state = %q, want accepted", snap.State)
	}
	if snap.Collision != nil {
		t.Errorf("collision %v, want the question cleared", snap.Collision)
	}
	entries, err := st.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(entries.Entries) != 1 {
		t.Fatalf("recorded %d entries, want 1 (the continuation's pair)", len(entries.Entries))
	}
	e := entries.Entries[0]
	if e.MediaType != "tv" || e.Season != 1 || e.Episode != 2 {
		t.Errorf("entry position = (%q,%d,%d), want (tv,1,2)", e.MediaType, e.Season, e.Episode)
	}
	if !strings.HasSuffix(e.OutputPath, "S01E02 - title_t01.mkv") {
		t.Errorf("entry path = %q, want the replaced E02 destination", e.OutputPath)
	}
}

// TestResolvePlannedDeclineKeepsMovedFiles pins the decline semantics after
// a HeldPartial: the request and the question drop, the files the held
// pass moved stay in the library, and the colliding pair stays in the rip
// dir; the session stays unaccepted with nothing recorded.
func TestResolvePlannedDeclineKeepsMovedFiles(t *testing.T) {
	t.Parallel()

	c, st := newCoordinator(t)
	tvDir := t.TempDir()
	ripDir := filepath.Join(t.TempDir(), "ripout")
	preSeedCollision(t, tvDir, 2, "title_t01.mkv")
	sess := seedTVSession(t, ripDir)
	dirs := Dirs{MoviesDir: t.TempDir(), TVDir: tvDir}

	if _, err := c.Execute(sess, Signals{IsTV: true, Season: 1, Episode: 1}, dirs); err == nil {
		t.Fatal("Execute with a colliding episode, want a hold")
	}
	if _, err := c.ResolveCollision(sess, false, dirs); err != nil {
		t.Fatalf("ResolveCollision(decline) err = %v", err)
	}

	for _, ep := range []struct {
		episode int
		base    string
	}{{1, "title_t00.mkv"}, {3, "title_t02.mkv"}} {
		if _, err := os.Stat(seasonFile(tvDir, ep.episode, ep.base)); err != nil {
			t.Errorf("E%02d vanished on decline: %v", ep.episode, err)
		}
	}
	if _, err := os.Stat(filepath.Join(ripDir, "title_t01.mkv")); err != nil {
		t.Errorf("colliding source not kept on decline: %v", err)
	}
	snap := sess.Snapshot()
	if snap.State != ripressession.StateComplete {
		t.Errorf("state = %q, want complete (unaccepted)", snap.State)
	}
	if snap.Collision != nil {
		t.Errorf("collision %v, want the question cleared", snap.Collision)
	}
	entries, err := st.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(entries.Entries) != 0 {
		t.Errorf("recorded %d entries on decline, want 0", len(entries.Entries))
	}
}

// TestQueuedAcceptCarriesCount pins the Count wire: a queued accept's
// tv_count reaches the move as the Target's episode cap — with count 1 the
// second cluster member lands under Extras/ instead of E02.
func TestQueuedAcceptCarriesCount(t *testing.T) {
	t.Parallel()

	c, st := newCoordinator(t)
	tvDir := t.TempDir()
	ripDir := filepath.Join(t.TempDir(), "ripout")
	sess := seedTVSession(t, ripDir)
	sess.QueueRequest(&ripressession.QueuedRequest{
		Match:   sess.CurrentMatch(),
		Season:  1,
		Episode: 1,
		Count:   1,
	})

	res := c.ExecuteQueued(sess, Dirs{MoviesDir: t.TempDir(), TVDir: tvDir})
	if _, ok := res.(Moved); !ok {
		t.Fatalf("ExecuteQueued = %T, want Moved", res)
	}
	// Count=1: t00 is E01, t01 and t02 are extras beyond the cap.
	if _, err := os.Stat(seasonFile(tvDir, 1, "title_t00.mkv")); err != nil {
		t.Errorf("E01 missing: %v", err)
	}
	if _, err := os.Stat(seasonFile(tvDir, 2, "title_t01.mkv")); err == nil {
		t.Error("t01 numbered as E02 despite Count=1")
	}
	if _, err := os.Stat(filepath.Join(tvDir, "Solo Series (2020)", "Extras", "title_t01.mkv")); err != nil {
		t.Errorf("t01 not under Extras/: %v", err)
	}
	if _, err := os.Stat(filepath.Join(tvDir, "Solo Series (2020)", "Extras", "title_t02.mkv")); err != nil {
		t.Errorf("t02 not under Extras/: %v", err)
	}
	entries, err := st.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(entries.Entries) != 1 {
		t.Errorf("recorded %d entries, want 1 (the capped episode)", len(entries.Entries))
	}
}
