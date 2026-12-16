package ripcycle

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"riply/internal/library"
	"riply/internal/naming"
)

// TestSuggestionDisposition pins the drive card's one suggestion line
// (GLOSSARY.md: Suggestion disposition): an explicit episode marker on the
// disc wins (suggested), library continuation is the fallback (up_next),
// the whole block vanishes with Auto-Sequence off, and the last-rip seed
// (search modal, no line) only follows a TV entry.
func TestSuggestionDisposition(t *testing.T) {
	openLib := func(t *testing.T) *library.Store {
		t.Helper()
		st, err := library.Open(filepath.Join(t.TempDir(), "library.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		return st
	}
	addEntry := func(t *testing.T, st *library.Store, movedAt, mediaType, title string, season, episode int) {
		t.Helper()
		err := st.Add(context.Background(), library.Entry{
			Title: title, MediaType: mediaType, Season: season, Episode: episode,
			MovedAt:    movedAt,
			DiscName:   title + " S01",
			OutputPath: "/x/" + title + "/main.mkv", Source: "rip",
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	suggestionOf := func(t *testing.T, tc *testCycle) map[string]any {
		t.Helper()
		out, err := json.Marshal(tc.cycle.View(context.Background()).Drives)
		if err != nil {
			t.Fatal(err)
		}
		var drives []map[string]any
		if err := json.Unmarshal(out, &drives); err != nil {
			t.Fatal(err)
		}
		if len(drives) == 0 {
			t.Fatal("drives = 0, want 1")
		}
		sug, _ := drives[0]["suggestion"].(map[string]any)
		return sug
	}

	tvMatch := naming.Result{ID: 2, Title: "KLOVN", Year: 2010, IsTV: true}

	t.Run("library continuation is up_next", func(t *testing.T) {
		st := openLib(t)
		addEntry(t, st, "2026-12-16T10:00:00Z", "tv", "KLOVN", 1, 1)
		tc := newTestCycleWithLib(t, nil, st)
		tc.scanner.CommitReady("/dev/sr0", "KLOVN", tc.scanner.InsertGeneration("/dev/sr0"))
		tc.cycle.positions.SetMatch("/dev/sr0", tvMatch)

		sug := suggestionOf(t, tc)
		if sug == nil || sug["kind"] != "up_next" || sug["season"] != float64(1) || sug["episode"] != float64(2) {
			t.Errorf("suggestion = %v, want up_next S1E2", sug)
		}
	})

	t.Run("explicit episode marker is suggested", func(t *testing.T) {
		st := openLib(t)
		addEntry(t, st, "2026-12-16T10:00:00Z", "tv", "KLOVN", 1, 1)
		tc := newTestCycleWithLib(t, nil, st)
		tc.scanner.CommitReady("/dev/sr0", "KLOVN S04E07", tc.scanner.InsertGeneration("/dev/sr0"))
		tc.cycle.positions.SetMatch("/dev/sr0", tvMatch)

		sug := suggestionOf(t, tc)
		if sug == nil || sug["kind"] != "suggested" || sug["season"] != float64(4) || sug["episode"] != float64(7) {
			t.Errorf("suggestion = %v, want suggested S4E7", sug)
		}
	})

	t.Run("no suggestion with AutoSequence off", func(t *testing.T) {
		st := openLib(t)
		addEntry(t, st, "2026-12-16T10:00:00Z", "tv", "KLOVN", 1, 1)
		tc := newTestCycleWithLib(t, nil, st)
		tc.scanner.CommitReady("/dev/sr0", "KLOVN", tc.scanner.InsertGeneration("/dev/sr0"))
		tc.cycle.positions.SetMatch("/dev/sr0", tvMatch)
		tc.cfgSnap.AutoSequence = false

		if sug := suggestionOf(t, tc); sug != nil {
			t.Errorf("suggestion = %v, want none with AutoSequence off", sug)
		}
	})

	t.Run("last-rip seed follows TV entries only, and prints no line", func(t *testing.T) {
		st := openLib(t)
		addEntry(t, st, "2026-12-16T10:00:00Z", "movie", "Rango", 0, 0)
		tc := newTestCycleWithLib(t, nil, st)
		// An unnamed disc: no naming match, no usable label — the seed's
		// fallback would be the last rip, but Rango is a movie.
		tc.scanner.CommitReady("/dev/sr0", "", tc.scanner.InsertGeneration("/dev/sr0"))

		drives := tc.cycle.View(context.Background()).Drives
		if len(drives) != 1 {
			t.Fatalf("drives = %d, want 1", len(drives))
		}
		if drives[0].Suggestion != nil {
			t.Errorf("suggestion = %+v, want none for an unnamed disc", drives[0].Suggestion)
		}
		if got := drives[0].SearchSeed.Title; got != "Movie" {
			t.Errorf("search seed = %q, want the Movie placeholder after a movie last rip", got)
		}

		addEntry(t, st, "2026-12-16T11:00:00Z", "tv", "KLOVN", 1, 9)
		drives = tc.cycle.View(context.Background()).Drives
		if got := drives[0].SearchSeed.Title; got != "KLOVN" {
			t.Errorf("search seed = %q, want KLOVN after a TV last rip", got)
		}
	})
}
