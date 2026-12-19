package ripcycle

import (
	"context"
	"testing"
	"time"

	"riply/internal/accept"
	"riply/internal/naming"
	"riply/internal/ripressession"
)

func acceptRequestOf(m naming.Result) accept.Request {
	return accept.Request{Provider: m.Provider, ExtID: m.ExtID, Title: m.Title, Year: m.Year, Poster: m.Poster, IsTV: m.IsTV}
}

// The Spider-Man Far From Home report: the auto match lands on the drive's
// canonical position (autoNamingSearch) and adopts into the active rip
// session. The user picks a different result from the rip row's search
// (POST /api/rips/{id}/accept with a full match). Both display surfaces —
// the drive card and the rip row — must show the picked match, and the
// completion stage must not resurrect the canonical match over it.
func TestRipPickOverridesCanonicalMatch(t *testing.T) {
	release := make(chan struct{})
	tc := newTestCycle(t, &blockingRipper{outName: "movie.mkv", release: release})
	tc.scanner.CommitReady("/dev/sr0", "SPIDERMAN_FAR_FROM_HOME", tc.scanner.InsertGeneration("/dev/sr0"))

	// autoNamingSearch's adoption: the drive position plus the unnamed
	// session (pipeline.SetMatch seeded it at rip start).
	auto := naming.Result{Provider: "tmdb", ExtID: "363076", Title: "Spider-Man: Far From Home", Year: 2019, Poster: "https://img/old.jpg"}
	tc.cycle.positions.SetMatch("/dev/sr0", auto)
	sess, _ := tc.cycle.session(startRip(t, tc))
	sess.AdoptMatchIfUnnamed(auto)

	// The user picks a different entry from the search modal (rip mode).
	pick := naming.Result{Provider: "tmdb", ExtID: "999", Title: "Spider-Man", Year: 2002, Poster: "https://img/new.jpg"}
	if _, err := tc.cycle.Apply(context.Background(), Accept{Rip: sess.ID, Req: acceptRequestOf(pick)}); err != nil {
		t.Fatalf("rip pick: %v", err)
	}

	// Mid-rip: both surfaces must carry the pick.
	v := tc.cycle.View(context.Background())
	if a := v.Drives[0].ActiveRip; a == nil || a.Title != pick.Title || a.Poster != pick.Poster {
		t.Errorf("active rip = %+v, want picked match", a)
	}
	if row := v.Rips[0]; row.Match == nil || row.Match.Title != pick.Title || row.Match.Poster != pick.Poster {
		t.Errorf("rip row match = %+v, want picked match", row.Match)
	}

	if canon, ok := tc.cycle.positions.Match("/dev/sr0"); !ok || canon.Title != pick.Title || canon.Poster != pick.Poster {
		t.Errorf("canonical position = %+v, want picked match", canon)
	}

	// Completion: the canonical re-adoption must not resurrect the old match.
	close(release)
	if err := waitState(tc.cycle, sess.ID, func(st string) bool {
		return st == string(ripressession.StateComplete) || st == string(ripressession.StateAccepted)
	}, 5*time.Second); err != nil {
		t.Fatalf("completion: %v", err)
	}
	if err := waitRipsIdle(tc.cycle, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if snap := sess.Snapshot(); snap.Match == nil || snap.Match.Title != pick.Title {
		t.Errorf("session match after completion = %+v, want the picked match", snap.Match)
	}
}

// The mirror direction: a drive-card rename (PUT name) while a rip is
// active must reach the session too, so the row — and a queued accept's
// execution — move with the renamed match, not the one captured earlier.
func TestDriveRenameReachesActiveSession(t *testing.T) {
	release := make(chan struct{})
	tc := newTestCycle(t, &blockingRipper{outName: "movie.mkv", release: release})
	tc.scanner.CommitReady("/dev/sr0", "SPIDERMAN_FAR_FROM_HOME", tc.scanner.InsertGeneration("/dev/sr0"))

	id := startRip(t, tc)

	renamed := naming.Result{Provider: "tmdb", ExtID: "363076", Title: "Spider-Man: Far From Home", Year: 2019, Poster: "https://img/new.jpg"}
	if _, err := tc.cycle.Apply(context.Background(), SetName{
		DrivePath: "/dev/sr0", Provider: renamed.Provider, ExtID: renamed.ExtID,
		Title: renamed.Title, Year: renamed.Year, Poster: renamed.Poster,
	}); err != nil {
		t.Fatalf("rename: %v", err)
	}

	sess, _ := tc.cycle.session(id)
	if m := sess.CurrentMatch(); m == nil || m.Title != renamed.Title || m.Poster != renamed.Poster {
		t.Errorf("session match after rename = %+v, want renamed match", m)
	}

	close(release)
	if err := waitRipsIdle(tc.cycle, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if m := sess.CurrentMatch(); m == nil || m.Title != renamed.Title {
		t.Errorf("session match after completion = %+v, want renamed match", m)
	}
}
