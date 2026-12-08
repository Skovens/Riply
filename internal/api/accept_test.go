package api

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"riply/internal/naming"
)

// TestAcceptRipTVOverrideMatrix pins the unified N1 rule at the acceptRip
// seam: a rip is accepted as TV when the naming match is TV, the accept
// request says TV, or the request carries an explicit season; an explicit
// request position beats the session's autofilled one; and TV positions are
// floored at 1. Before acceptRip existed, this matrix was encoded three
// times (handleAccept, the queued auto-execute, and historically
// handleAcceptTitle) with hand-maintained deltas between the copies.
func TestAcceptRipTVOverrideMatrix(t *testing.T) {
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

			s, st := newLibServer(t)
			tvDir := t.TempDir()
			s.cfg.TVShowsDir = tvDir

			ripDir := filepath.Join(t.TempDir(), "ripout")
			if err := os.MkdirAll(ripDir, 0o755); err != nil {
				t.Fatal(err)
			}
			main := filepath.Join(ripDir, "main.mkv")
			if err := os.WriteFile(main, []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}

			sess := &RipSession{
				ID:            1,
				DiscName:      "TEST DISC",
				OutputDir:     ripDir,
				MediaType:     "movie",
				SeasonNumber:  tc.sessionSeason,
				EpisodeNumber: tc.sessionEpi,
			}

			result, err := s.acceptRip(sess, acceptInput{
				drivePath:       "",
				discName:        sess.DiscName,
				discHash:        "hash-1",
				ripDir:          ripDir,
				match:           tc.match,
				classifiedType:  "movie",
				requestIsTV:     tc.requestIsTV,
				overrideSeason:  tc.override[0],
				overrideEpisode: tc.override[1],
				moviesDir:       s.cfg.MoviesDir,
				tvDir:           tvDir,
			})
			if err != nil {
				t.Fatalf("acceptRip: %v", err)
			}

			if sess.State != string(StateAccepted) {
				t.Errorf("state = %q, want accepted", sess.State)
			}
			// Non-TV accepts leave the session's autofilled position alone.
			wantSessSeason, wantSessEpisode := tc.wantSeason, tc.wantEpisode
			if !tc.wantTVDir {
				wantSessSeason, wantSessEpisode = tc.sessionSeason, tc.sessionEpi
			}
			if sess.SeasonNumber != wantSessSeason || sess.EpisodeNumber != wantSessEpisode {
				t.Errorf("session position = (%d,%d), want (%d,%d)",
					sess.SeasonNumber, sess.EpisodeNumber, wantSessSeason, wantSessEpisode)
			}
			if result == nil || result.Destination == "" {
				t.Fatalf("destination = %+v, want a moved destination", result)
			}
			// Destination is the folder the move landed in: movies land at
			// {moviesDir}/{Title} ({Year})/, TV at {tvDir}/{Title} ({Year})/Season N/.
			wantDest := filepath.Join(s.cfg.MoviesDir, tc.match.Title+" ("+strconv.Itoa(tc.match.Year)+")")
			if tc.wantTVDir {
				wantDest = filepath.Join(tvDir, tc.match.Title+" ("+strconv.Itoa(tc.match.Year)+")", "Season "+strconv.Itoa(tc.wantSeason))
			}
			if result.Destination != wantDest {
				t.Errorf("destination = %q, want %q", result.Destination, wantDest)
			}

			snap, err := st.Snapshot(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if len(snap.Entries) != 1 {
				t.Fatalf("recorded %d entries, want 1", len(snap.Entries))
			}
			e := snap.Entries[0]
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

// TestAcceptRipMoveFailureRecordsNothing pins the executor's failure
// contract: a failed move leaves no library entry behind and the session is
// not marked accepted.
func TestAcceptRipMoveFailureRecordsNothing(t *testing.T) {
	t.Parallel()

	s, st := newLibServer(t)
	s.ripper = &unavailableRipper{}
	ripDir := filepath.Join(t.TempDir(), "ripout")
	// No files in ripDir: move.Move has nothing to move and must fail.

	sess := &RipSession{ID: 1, DiscName: "TEST DISC", OutputDir: ripDir, MediaType: "movie"}
	_, err := s.acceptRip(sess, acceptInput{
		discName:      sess.DiscName,
		ripDir:        ripDir,
		match:         &naming.Result{Provider: "tmdb", Title: "Solo Movie", Year: 2021},
		classifiedType: "movie",
		moviesDir:     s.cfg.MoviesDir,
	})
	if err == nil {
		t.Fatal("acceptRip with empty rip dir, want an error")
	}
	if sess.State == string(StateAccepted) {
		t.Error("session accepted despite failed move")
	}

	snap, err := st.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Entries) != 0 {
		t.Errorf("recorded %d entries on failed move, want 0", len(snap.Entries))
	}
}
