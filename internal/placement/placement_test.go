package placement

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"riply/internal/naming"
)

// fakeFiller mimics library.Store.NextUp's contract: a seasonHint of 0
// means "highest season with history".
type fakeFiller struct {
	// next maps series → next unseen (season, episode), and for hint>0 the
	// next episode after the highest stored one in that season.
	history map[string]seriesHistory
}

type seriesHistory struct {
	seasons map[int][]int // season → stored episodes
}

func (f *fakeFiller) NextUp(_ context.Context, series, _, _ string, seasonHint int) (int, int, bool) {
	h, ok := f.history[series]
	if !ok {
		return 0, 0, false
	}
	if seasonHint > 0 {
		eps, ok := h.seasons[seasonHint]
		if !ok {
			return seasonHint, 1, true
		}
		highest := eps[len(eps)-1]
		return seasonHint, highest + 1, true
	}
	// Hint 0: highest season with history, next after its highest episode.
	highestSeason := 0
	for s := range h.seasons {
		if s > highestSeason {
			highestSeason = s
		}
	}
	if highestSeason == 0 {
		return 0, 0, false
	}
	eps := h.seasons[highestSeason]
	return highestSeason, eps[len(eps)-1] + 1, true
}

func newFakeFiller() *fakeFiller {
	return &fakeFiller{history: map[string]seriesHistory{
		"KLOVN": {seasons: map[int][]int{2: {1, 2, 3, 4}}},
	}}
}

func TestResolve(t *testing.T) {
	movieMatch := &naming.Result{Title: "Solo Movie", IsTV: false}
	tvMatch := &naming.Result{Title: "Solo Series", IsTV: true}

	tests := []struct {
		name           string
		guess          Guess
		match          *naming.Result
		requestIsTV    bool
		overrideSeason int
		want           Kind
	}{
		{"tv guess, movie match", GuessTV, movieMatch, false, 0, Movie},
		{"movie guess, tv match", GuessMovie, tvMatch, false, 0, TV},
		{"no match keeps tv guess", GuessTV, nil, false, 0, TV},
		{"no match keeps movie guess", GuessMovie, nil, false, 0, Movie},
		{"unknown without match floors to movie", GuessUnknown, nil, false, 0, Movie},
		{"request forces tv over movie match", GuessMovie, movieMatch, true, 0, TV},
		{"explicit season forces tv", GuessMovie, movieMatch, false, 5, TV},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Resolve(tt.guess, tt.match, tt.requestIsTV, tt.overrideSeason); got != tt.want {
				t.Errorf("Resolve(%q, %+v, %v, %d) = %q, want %q", tt.guess, tt.match, tt.requestIsTV, tt.overrideSeason, got, tt.want)
			}
		})
	}
}

func TestTitleKind(t *testing.T) {
	if got := TitleKind(3); got != TV {
		t.Errorf("TitleKind(3) = %q, want tv", got)
	}
	if got := TitleKind(0); got != Movie {
		t.Errorf("TitleKind(0) = %q, want movie", got)
	}
}

func TestClassify(t *testing.T) {
	// Movie: one big file
	dir1 := t.TempDir()
	os.WriteFile(filepath.Join(dir1, "main.mkv"), make([]byte, 10*1024*1024), 0644)
	guess, _ := Classify(dir1)
	if guess != GuessMovie {
		t.Errorf("Classify(one file) = %q, want movie", guess)
	}

	// Movie: two similar files
	dir2 := t.TempDir()
	os.WriteFile(filepath.Join(dir2, "main.mkv"), make([]byte, 10*1024*1024), 0644)
	os.WriteFile(filepath.Join(dir2, "extra.mkv"), make([]byte, 10*1024*1024), 0644)
	guess2, _ := Classify(dir2)
	if guess2 != GuessMovie {
		t.Errorf("Classify(two similar files) = %q, want movie", guess2)
	}

	// TV: three files, one big + two small
	dir3 := t.TempDir()
	os.WriteFile(filepath.Join(dir3, "main.mkv"), make([]byte, 10*1024*1024), 0644)
	os.WriteFile(filepath.Join(dir3, "ep1.mkv"), make([]byte, 2*1024*1024), 0644)
	os.WriteFile(filepath.Join(dir3, "ep2.mkv"), make([]byte, 2*1024*1024), 0644)
	guess3, _ := Classify(dir3)
	if guess3 != GuessTV {
		t.Errorf("Classify(three files) = %q, want tv", guess3)
	}

	// Empty / unreadable directory
	guess4, _ := Classify(filepath.Join(t.TempDir(), "missing"))
	if guess4 != GuessUnknown {
		t.Errorf("Classify(missing dir) = %q, want unknown", guess4)
	}
}

func TestFill(t *testing.T) {
	lib := newFakeFiller()
	ctx := context.Background()

	tests := []struct {
		name     string
		discName string
		match    *naming.Result
		isTV     bool
		want     Position
	}{
		{"episode marker wins", "KLOVN - S02E05 - X", &naming.Result{Title: "KLOVN", IsTV: true}, true, Position{2, 5}},
		{"season-only marker continues", "KLOVN S02", &naming.Result{Title: "KLOVN", IsTV: true}, true, Position{2, 5}},
		{"no marker continues after highest", "KLOVN", &naming.Result{Title: "KLOVN", IsTV: true}, true, Position{2, 5}},
		{"brand new show floors at one", "Brand New Show", &naming.Result{Title: "Brand New Show", IsTV: true}, true, Position{1, 1}},
		{"movie gets zero", "Inception", nil, false, Position{0, 0}},
		{"generic disc name falls back to floor", "UNKNOWN", nil, true, Position{1, 1}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Fill(ctx, lib, tt.discName, tt.match, tt.isTV); got != tt.want {
				t.Errorf("Fill(%q) = %+v, want %+v", tt.discName, got, tt.want)
			}
		})
	}
}

func TestFillNilLibrary(t *testing.T) {
	// No library history: a TV accept still floors at S1E1 (never stalls).
	got := Fill(context.Background(), nil, "Brand New Show", &naming.Result{Title: "Brand New Show", IsTV: true}, true)
	if got != (Position{1, 1}) {
		t.Errorf("Fill with nil library = %+v, want S1E1", got)
	}
}

func TestSuggest(t *testing.T) {
	lib := newFakeFiller()
	ctx := context.Background()
	tvMatch := &naming.Result{Title: "KLOVN", IsTV: true}

	// Explicit episode marker wins.
	if pos, ok := Suggest(ctx, lib, "KLOVN - S02E05 - X", tvMatch); !ok || pos != (Position{2, 5}) {
		t.Errorf("Suggest(episode marker) = %+v, %v; want S02E05, ok", pos, ok)
	}
	// Season-only marker continues after the highest stored episode.
	if pos, ok := Suggest(ctx, lib, "KLOVN S02", tvMatch); !ok || pos != (Position{2, 5}) {
		t.Errorf("Suggest(season-only) = %+v, %v; want S02E05, ok", pos, ok)
	}
	// No marker, no history: nothing to base a suggestion on.
	if _, ok := Suggest(ctx, lib, "Brand New Show", &naming.Result{Title: "Brand New Show", IsTV: true}); ok {
		t.Error("Suggest(unknown show) = ok, want not-ok")
	}
	// Generic disc name: never suggests.
	if _, ok := Suggest(ctx, lib, "UNKNOWN", nil); ok {
		t.Error("Suggest(generic name) = ok, want not-ok")
	}
	// nil library: no suggestion.
	if _, ok := Suggest(ctx, nil, "KLOVN", tvMatch); ok {
		t.Error("Suggest(nil library) = ok, want not-ok")
	}
}

func TestNextUp(t *testing.T) {
	lib := newFakeFiller()
	ctx := context.Background()

	// Pure library continuation: ignores an episode marker beyond the
	// season hint.
	if pos, ok := NextUp(ctx, lib, "KLOVN - S02E03 - X", &naming.Result{Title: "KLOVN", IsTV: true}); !ok || pos != (Position{2, 5}) {
		t.Errorf("NextUp(marker) = %+v, %v; want S02E05, ok", pos, ok)
	}
	// No history for the series: not ok.
	if _, ok := NextUp(ctx, lib, "Brand New Show", nil); ok {
		t.Error("NextUp(unknown series) = ok, want not-ok")
	}
	// Generic disc name: not ok.
	if _, ok := NextUp(ctx, lib, "UNKNOWN", nil); ok {
		t.Error("NextUp(generic name) = ok, want not-ok")
	}
	// nil library: not ok.
	if _, ok := NextUp(ctx, nil, "KLOVN", nil); ok {
		t.Error("NextUp(nil library) = ok, want not-ok")
	}
}

func TestSeriesName(t *testing.T) {
	if got := SeriesName("KLOVN - S02E05", &naming.Result{Title: "Klovn"}); got != "Klovn" {
		t.Errorf("SeriesName(match) = %q, want %q", got, "Klovn")
	}
	if got := SeriesName("KLOVN - S02E05", nil); got != "KLOVN" {
		t.Errorf("SeriesName(disc) = %q, want %q", got, "KLOVN")
	}
}

func TestGuessMediaType(t *testing.T) {
	if mt, ok := (GuessTV).MediaType(); !ok || mt != naming.TV {
		t.Errorf("GuessTV.MediaType() = %q, %v", mt, ok)
	}
	if _, ok := (GuessUnknown).MediaType(); ok {
		t.Error("GuessUnknown.MediaType() = ok, want not-ok (routes through SearchAuto)")
	}
}
