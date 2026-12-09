package accept

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"riply/internal/library"
	"riply/internal/naming"
	"riply/internal/placement"
	"riply/internal/ripressession"
	"riply/internal/sse"
)

// newCoordinator builds a coordinator over a real library store and a
// permissive fill-limit hook. Tests cross the module interface the same way
// the HTTP shells and the rip goroutine do.
func newCoordinator(t *testing.T) (*Coordinator, *library.Store) {
	t.Helper()
	st, err := library.Open(filepath.Join(t.TempDir(), "library.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	c := NewCoordinator(context.Background(), st, sse.New(),
		func(string, string, string) error { return nil },
		func(string, string) {})
	return c, st
}

// TestAcceptTVOverrideMatrix pins the unified N1 rule at the Execute seam: a
// rip is accepted as TV when the naming match is TV, the accept request says
// TV, or the request carries an explicit season; an explicit request
// position beats the session's autofilled one; and TV positions are floored
// at 1. Before the accept module existed, this matrix was encoded three
// times (the accept shell, the queued auto-execute, and historically
// accept-title) with hand-maintained deltas between the copies.
func TestAcceptTVOverrideMatrix(t *testing.T) {
	t.Parallel()

	movieMatch := &naming.Result{Provider: "tmdb", Title: "Solo Movie", Year: 2021}
	tvMatch := &naming.Result{Provider: "tmdb", Title: "Solo Series", Year: 2020, IsTV: true}

	cases := []struct {
		name          string
		match         *naming.Result
		requestIsTV   bool
		override      [2]int // season, episode from the accept request; 0 = unspecified
		sessionSeason int
		sessionEpi    int
		wantSeason    int
		wantEpisode   int
		wantMediaType string // library entry media_type
		wantTVDir     bool   // file lands under the TV shows dir, not movies dir
	}{
		{"movie match, no override", movieMatch, false, [2]int{0, 0}, 0, 0, 0, 0, "movie", false},
		{"tv match, no position", tvMatch, false, [2]int{0, 0}, 0, 0, 1, 1, "tv", true},
		{"tv match, explicit position", tvMatch, false, [2]int{2, 5}, 0, 0, 2, 5, "tv", true},
		{"request is tv, movie match", movieMatch, true, [2]int{0, 0}, 0, 0, 1, 1, "tv", true},
		{"request position, movie match", movieMatch, false, [2]int{3, 2}, 0, 0, 3, 2, "tv", true},
		{"tv match, episode only, season floored", tvMatch, false, [2]int{0, 7}, 0, 0, 1, 7, "tv", true},
		{"tv match, session season kept, episode overridden", tvMatch, false, [2]int{0, 4}, 2, 0, 2, 4, "tv", true},
		{"movie match ignores session season", movieMatch, false, [2]int{0, 0}, 2, 9, 0, 0, "movie", false},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			c, st := newCoordinator(t)
			moviesDir := t.TempDir()
			tvDir := t.TempDir()

			ripDir := filepath.Join(t.TempDir(), "ripout")
			if err := os.MkdirAll(ripDir, 0o755); err != nil {
				t.Fatal(err)
			}
			main := filepath.Join(ripDir, "main.mkv")
			if err := os.WriteFile(main, []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}

			sess := ripressession.New(1, "", "TEST DISC", "", ripDir, 0, nil, nil)
			sess.SetPlan("movie", tc.sessionSeason, tc.sessionEpi, nil)

			result, err := c.Execute(sess, Input{
				DrivePath:       "",
				DiscName:        "TEST DISC",
				DiscHash:        "hash-1",
				RipDir:          ripDir,
				Match:           tc.match,
				Guess:           placement.GuessMovie,
				RequestIsTV:     tc.requestIsTV,
				OverrideSeason:  tc.override[0],
				OverrideEpisode: tc.override[1],
				MoviesDir:       moviesDir,
				TVDir:           tvDir,
			})
			if err != nil {
				t.Fatalf("Execute: %v", err)
			}

			snap := sess.Snapshot()
			if snap.State != ripressession.StateAccepted {
				t.Errorf("state = %q, want accepted", snap.State)
			}
			// Non-TV accepts leave the session's autofilled position alone.
			wantSessSeason, wantSessEpisode := tc.wantSeason, tc.wantEpisode
			if !tc.wantTVDir {
				wantSessSeason, wantSessEpisode = tc.sessionSeason, tc.sessionEpi
			}
			if snap.SeasonNumber != wantSessSeason || snap.EpisodeNumber != wantSessEpisode {
				t.Errorf("session position = (%d,%d), want (%d,%d)",
					snap.SeasonNumber, snap.EpisodeNumber, wantSessSeason, wantSessEpisode)
			}
			if result == nil || result.Destination == "" {
				t.Fatalf("destination = %+v, want a moved destination", result)
			}
			// Destination is the folder the move landed in: movies land at
			// {moviesDir}/{Title} ({Year})/, TV at {tvDir}/{Title} ({Year})/Season N/.
			wantDest := filepath.Join(moviesDir, tc.match.Title+" ("+strconv.Itoa(tc.match.Year)+")")
			if tc.wantTVDir {
				wantDest = filepath.Join(tvDir, tc.match.Title+" ("+strconv.Itoa(tc.match.Year)+")", "Season "+strconv.Itoa(tc.wantSeason))
			}
			if result.Destination != wantDest {
				t.Errorf("destination = %q, want %q", result.Destination, wantDest)
			}

			snapLib, err := st.Snapshot(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if len(snapLib.Entries) != 1 {
				t.Fatalf("recorded %d entries, want 1", len(snapLib.Entries))
			}
			e := snapLib.Entries[0]
			if e.MediaType != tc.wantMediaType {
				t.Errorf("entry media_type = %q, want %q", e.MediaType, tc.wantMediaType)
			}
			if e.Season != tc.wantSeason || e.Episode != tc.wantEpisode {
				t.Errorf("entry position = (%d,%d), want (%d,%d)", e.Season, e.Episode, tc.wantSeason, tc.wantEpisode)
			}
			if e.Source != "rip" {
				t.Errorf("entry source = %q, want rip", e.Source)
			}
			if e.DiscHash != "hash-1" {
				t.Errorf("entry disc_hash = %q, want hash-1", e.DiscHash)
			}
		})
	}
}

// TestEntryPathsAreAbsolute pins the library-write contract: entries store
// an absolute OutputPath even when the destination directory is relative, so
// a scan can flag vanished files by prefix. The test chdirs into a temp dir
// because the move really creates the relative destination.
func TestEntryPathsAreAbsolute(t *testing.T) {
	t.Chdir(t.TempDir())

	c, st := newCoordinator(t)

	ripDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(ripDir, "main.mkv"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	sess := ripressession.New(1, "", "RELATIVE RIP", "", ripDir, 0, nil, nil)
	if _, err := c.Execute(sess, Input{
		DiscName:  "RELATIVE RIP",
		RipDir:    ripDir,
		Match:     &naming.Result{Provider: "tmdb", Title: "Relative Rip", Year: 2001},
		Guess:     placement.GuessMovie,
		MoviesDir: filepath.Join("movies", "Relative Rip (2001)"),
		TVDir:     t.TempDir(),
	}); err != nil {
		t.Fatalf("Execute: %v", err)
	}

	snap, err := st.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Entries) != 1 {
		t.Fatalf("entries = %d, want 1", len(snap.Entries))
	}
	got := snap.Entries[0].OutputPath
	if !filepath.IsAbs(got) {
		t.Errorf("recorded path = %q, want an absolute path so a scan can flag it missing", got)
	}
	if snap.Entries[0].Source != "rip" {
		t.Errorf("source = %q, want rip", snap.Entries[0].Source)
	}
}

// TestAcceptMoveFailureRecordsNothing pins the executor's failure contract:
// a failed move leaves no library entry behind and the session is not marked
// accepted.
func TestAcceptMoveFailureRecordsNothing(t *testing.T) {
	t.Parallel()

	c, st := newCoordinator(t)
	ripDir := filepath.Join(t.TempDir(), "ripout")
	// No files in ripDir: move.Move has nothing to move and must fail.

	sess := ripressession.New(1, "", "TEST DISC", "", ripDir, 0, nil, nil)
	sess.SetPlan("movie", 0, 0, nil)
	_, err := c.Execute(sess, Input{
		DiscName:  "TEST DISC",
		RipDir:    ripDir,
		Match:     &naming.Result{Provider: "tmdb", Title: "Solo Movie", Year: 2021},
		Guess:     placement.GuessMovie,
		MoviesDir: t.TempDir(),
		TVDir:     t.TempDir(),
	})
	if err == nil {
		t.Fatal("Execute with empty rip dir, want an error")
	}

	snap := sess.Snapshot()
	if snap.State == ripressession.StateAccepted {
		t.Error("session accepted despite failed move")
	}

	snapLib, err := st.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(snapLib.Entries) != 0 {
		t.Errorf("recorded %d entries on failed move, want 0", len(snapLib.Entries))
	}
}
