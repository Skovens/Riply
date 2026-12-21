package placement

import (
	"context"
	"errors"
	"fmt"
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

func (f *fakeFiller) NextUp(_ context.Context, series, _, _ string, seasonHint int) (int, int, bool, error) {
	h, ok := f.history[series]
	if !ok {
		return 0, 0, false, nil
	}
	if seasonHint > 0 {
		eps, ok := h.seasons[seasonHint]
		if !ok {
			return seasonHint, 1, true, nil
		}
		highest := eps[len(eps)-1]
		return seasonHint, highest + 1, true, nil
	}
	// Hint 0: highest season with history, next after its highest episode.
	highestSeason := 0
	for s := range h.seasons {
		if s > highestSeason {
			highestSeason = s
		}
	}
	if highestSeason == 0 {
		return 0, 0, false, nil
	}
	eps := h.seasons[highestSeason]
	return highestSeason, eps[len(eps)-1] + 1, true, nil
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
			d := Decide(context.Background(), nil, "", tt.guess, tt.match,
				Request{IsTV: tt.requestIsTV, Season: tt.overrideSeason}, Decision{})
			if got := d.Kind; got != tt.want {
				t.Errorf("Decide(%q, %+v, %v, %d).Kind = %q, want %q", tt.guess, tt.match, tt.requestIsTV, tt.overrideSeason, got, tt.want)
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

// writeMKV sizes a .mkv file in dir at mb megabytes.
func writeMKV(t *testing.T, dir, name string, mb int64) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), make([]byte, mb*1024*1024), 0644); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
}

// TestEstimate pins the Episode estimate (cluster): sizes within 25% of
// the largest count as episodes, smaller titles are extras, and an
// empty/unreadable/MKV-less directory reports not-ok.
func TestEstimate(t *testing.T) {
	tests := []struct {
		name   string
		setup  func(t *testing.T) string
		wantN  int
		wantOK bool
	}{
		{"empty dir", func(t *testing.T) string { return t.TempDir() }, 0, false},
		{"unreadable dir", func(t *testing.T) string {
			return filepath.Join(t.TempDir(), "missing")
		}, 0, false},
		{"no mkv files", func(t *testing.T) string {
			dir := t.TempDir()
			writeMKV(t, dir, "note.txt", 1)
			return dir
		}, 0, false},
		{"single episode", func(t *testing.T) string {
			dir := t.TempDir()
			writeMKV(t, dir, "main.mkv", 400)
			return dir
		}, 1, true},
		{"two similar + one extra", func(t *testing.T) string {
			dir := t.TempDir()
			writeMKV(t, dir, "ep0.mkv", 400)
			writeMKV(t, dir, "ep1.mkv", 350)  // ≥ 75% of 400 → member
			writeMKV(t, dir, "extra.mkv", 40) // extra
			return dir
		}, 2, true},
		{"four episodes", func(t *testing.T) string {
			dir := t.TempDir()
			for i, mb := range []int64{400, 380, 420, 360} {
				writeMKV(t, dir, fmt.Sprintf("ep%d.mkv", i), mb)
			}
			return dir
		}, 4, true},
		{"tiny files only", func(t *testing.T) string {
			dir := t.TempDir()
			for i := range 3 {
				writeMKV(t, dir, fmt.Sprintf("x%d.mkv", i), 2)
			}
			return dir
		}, 3, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			n, ok := Estimate(tt.setup(t))
			if n != tt.wantN || ok != tt.wantOK {
				t.Errorf("Estimate = %d, %v; want %d, %v", n, ok, tt.wantN, tt.wantOK)
			}
		})
	}
}

// TestEstimateSizes pins the exported size-array face of the cluster rule
// (one source of truth, shared with the title-scan path): empty input is
// not-ok, similar sizes cluster, small extras and tiny-only inputs behave
// exactly as Estimate's dir fixtures do.
func TestEstimateSizes(t *testing.T) {
	tests := []struct {
		name   string
		sizes  []int64
		wantN  int
		wantOK bool
	}{
		{"empty", nil, 0, false},
		{"single title", []int64{400 << 20}, 1, true},
		{"two similar + one extra", []int64{400 << 20, 350 << 20, 40 << 20}, 2, true},
		{"four similar", []int64{400, 380, 420, 360}, 4, true},
		{"tiny only", []int64{2, 2, 2}, 3, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			n, ok := EstimateSizes(tt.sizes)
			if n != tt.wantN || ok != tt.wantOK {
				t.Errorf("EstimateSizes = %d, %v; want %d, %v", n, ok, tt.wantN, tt.wantOK)
			}
		})
	}
}

// TestEstimateSizesWholeDiscTrap pins the captured Firefly disc 1 shape
// (RIPLY_MAKEMKV_LOG, 2026-12-21): MakeMKV lists an "everything" title
// (18.2 GB) larger than any single episode (8.3/8.4/8.7 GB), plus small
// extras. "Within 25% of the largest" would take the joined title as the
// reference and see one member; the byte-dominant episode group counts 3.
func TestEstimateSizesWholeDiscTrap(t *testing.T) {
	sizes := []int64{8_340_000_000, 18_200_875_008, 8_430_000_000, 8_711_602_176, 335_032_320, 2_089_033_728}
	n, ok := EstimateSizes(sizes)
	if !ok || n != 3 {
		t.Errorf("EstimateSizes(whole-disc trap) = %d, %v; want 3, true", n, ok)
	}

	// The mirror image: a movie feature plus small extras keeps counting
	// the feature alone — three 100 MB extras never outweigh 8 GB.
	n, ok = EstimateSizes([]int64{8 << 30, 100 << 20, 100 << 20, 100 << 20})
	if !ok || n != 1 {
		t.Errorf("EstimateSizes(movie+extras) = %d, %v; want 1, true", n, ok)
	}
}

// TestClassifyRebased pins Classify on the cluster: 2+ members → TV, one
// member (or none) → movie floor / unknown, with the largest title's size
// as the second return.
func TestIsTVCluster(t *testing.T) {
	for _, tc := range []struct {
		count int
		want  bool
	}{{0, false}, {1, false}, {2, true}, {3, true}} {
		if got := IsTVCluster(tc.count); got != tc.want {
			t.Errorf("IsTVCluster(%d) = %v, want %v", tc.count, got, tc.want)
		}
	}
}

func TestClassifyRebased(t *testing.T) {
	dir := t.TempDir()
	writeMKV(t, dir, "main.mkv", 400)
	if g, mb := Classify(dir); g != GuessMovie || mb != 400 {
		t.Errorf("Classify(single) = %q, %v; want movie, 400", g, mb)
	}

	// Two similarly-sized titles are a 2-member cluster → TV (the old
	// one-or-two-look-like-a-movie rule is gone).
	dir2 := t.TempDir()
	writeMKV(t, dir2, "ep0.mkv", 400)
	writeMKV(t, dir2, "ep1.mkv", 350)
	writeMKV(t, dir2, "extra.mkv", 40)
	if g, mb := Classify(dir2); g != GuessTV || mb != 400 {
		t.Errorf("Classify(2+extra) = %q, %v; want tv, 400", g, mb)
	}

	// One big title with small extras: cluster of 1 → movie.
	dir3 := t.TempDir()
	writeMKV(t, dir3, "main.mkv", 400)
	writeMKV(t, dir3, "e1.mkv", 40)
	writeMKV(t, dir3, "e2.mkv", 40)
	if g, _ := Classify(dir3); g != GuessMovie {
		t.Errorf("Classify(big + extras) = %q, want movie", g)
	}

	if g, mb := Classify(filepath.Join(t.TempDir(), "missing")); g != GuessUnknown || mb != 0 {
		t.Errorf("Classify(missing dir) = %q, %v; want unknown, 0", g, mb)
	}
}

// TestDecideCount pins Count threading: kind==TV only; the request's
// count wins over the stored decision's, and neither invents one.
func TestDecideCount(t *testing.T) {
	ctx := context.Background()
	tvMatch := &naming.Result{Title: "KLOVN", IsTV: true}
	prev := Decision{Kind: TV, Season: 2, Episode: 5}

	// Request count wins.
	if got := Decide(ctx, nil, "KLOVN", GuessUnknown, tvMatch, Request{Count: 6}, prev); got.Count != 6 {
		t.Errorf("Decide(req count) = %+v, want Count 6", got)
	}
	// Stored count backs the unspecified request.
	if got := Decide(ctx, nil, "KLOVN", GuessUnknown, tvMatch, Request{}, Decision{Kind: TV, Count: 3}); got.Count != 3 {
		t.Errorf("Decide(prev count) = %+v, want Count 3", got)
	}
	// Nothing specified anywhere: no invented count.
	if got := Decide(ctx, nil, "KLOVN", GuessUnknown, tvMatch, Request{}, Decision{}); got.Count != 0 {
		t.Errorf("Decide(unspecified) = %+v, want Count 0", got)
	}
	// Request beats prev when both are set.
	if got := Decide(ctx, nil, "KLOVN", GuessUnknown, tvMatch, Request{Count: 2}, Decision{Kind: TV, Count: 9}); got.Count != 2 {
		t.Errorf("Decide(req over prev) = %+v, want Count 2", got)
	}
	// A movie decision carries no count.
	if got := Decide(ctx, nil, "Inception", GuessMovie, nil, Request{Count: 5}, prev); got != (Decision{Kind: Movie}) {
		t.Errorf("Decide(movie with count) = %+v, want movie, no count", got)
	}
	// Count threads through the library-autofill branch too.
	if got := Decide(ctx, newFakeFiller(), "KLOVN - S02E05 - X", GuessUnknown, tvMatch, Request{Count: 4}, Decision{}); got != (Decision{Kind: TV, Season: 2, Episode: 5, Count: 4}) {
		t.Errorf("Decide(autofill with count) = %+v, want S02E05 count 4", got)
	}
}

// TestDecideAutofill pins the library-consultation shape: with nothing
// requested and nothing stored, the disc marker and the library history
// fill the position, floored at 1 — the queue never stalls.
func TestDecideAutofill(t *testing.T) {
	lib := newFakeFiller()
	ctx := context.Background()

	tests := []struct {
		name     string
		discName string
		guess    Guess
		match    *naming.Result
		want     Decision
	}{
		{"episode marker wins", "KLOVN - S02E05 - X", GuessUnknown, &naming.Result{Title: "KLOVN", IsTV: true}, Decision{Kind: TV, Season: 2, Episode: 5}},
		{"season-only marker continues", "KLOVN S02", GuessUnknown, &naming.Result{Title: "KLOVN", IsTV: true}, Decision{Kind: TV, Season: 2, Episode: 5}},
		{"no marker continues after highest", "KLOVN", GuessUnknown, &naming.Result{Title: "KLOVN", IsTV: true}, Decision{Kind: TV, Season: 2, Episode: 5}},
		{"brand new show floors at one", "Brand New Show", GuessUnknown, &naming.Result{Title: "Brand New Show", IsTV: true}, Decision{Kind: TV, Season: 1, Episode: 1}},
		{"movie gets no position", "Inception", GuessMovie, nil, Decision{Kind: Movie}},
		{"generic disc name falls back to floor", "UNKNOWN", GuessTV, nil, Decision{Kind: TV, Season: 1, Episode: 1}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Decide(ctx, lib, tt.discName, tt.guess, tt.match, Request{}, Decision{})
			if got != tt.want {
				t.Errorf("Decide(%q) = %+v, want %+v", tt.discName, got, tt.want)
			}
		})
	}
}

func TestDecideNilLibrary(t *testing.T) {
	// No library history: a TV accept still floors at S1E1 (never stalls).
	got := Decide(context.Background(), nil, "Brand New Show", GuessUnknown, &naming.Result{Title: "Brand New Show", IsTV: true}, Request{}, Decision{})
	if got != (Decision{Kind: TV, Season: 1, Episode: 1}) {
		t.Errorf("Decide with nil library = %+v, want S1E1", got)
	}
}

// TestDecidePrecedence pins the re-resolution shape at the one entry: a
// stored decision backs what the request leaves unspecified, an explicit
// request position wins, and a movie decision ignores positions entirely.
func TestDecidePrecedence(t *testing.T) {
	ctx := context.Background()
	tvMatch := &naming.Result{Title: "KLOVN", IsTV: true}

	// Nothing specified consumes the stored decision as-is (no fresh
	// library consult, so a concurrent accept cannot move the answer).
	prev := Decision{Kind: TV, Season: 2, Episode: 5}
	if got := Decide(ctx, nil, "KLOVN", GuessUnknown, tvMatch, Request{}, prev); got != prev {
		t.Errorf("Decide(no request) = %+v, want stored %+v", got, prev)
	}
	// An explicit position wins; the unspecified dimension keeps the
	// stored answer.
	if got := Decide(ctx, nil, "KLOVN", GuessUnknown, tvMatch, Request{Episode: 4}, prev); got != (Decision{Kind: TV, Season: 2, Episode: 4}) {
		t.Errorf("Decide(episode override) = %+v, want S02E04", got)
	}
	// A partial override with nothing stored floors the missing dimension.
	if got := Decide(ctx, nil, "KLOVN", GuessUnknown, tvMatch, Request{Season: 3}, Decision{}); got != (Decision{Kind: TV, Season: 3, Episode: 1}) {
		t.Errorf("Decide(season override, nothing stored) = %+v, want S03E01", got)
	}
	// A movie decision ignores positions entirely.
	if got := Decide(ctx, nil, "X", GuessUnknown, nil, Request{}, Decision{Kind: Movie, Season: 2, Episode: 9}); got != (Decision{Kind: Movie}) {
		t.Errorf("Decide(movie) = %+v, want movie, no position", got)
	}
}

func TestSuggest(t *testing.T) {
	lib := newFakeFiller()
	ctx := context.Background()
	tvMatch := &naming.Result{Title: "KLOVN", IsTV: true}

	// Explicit episode marker wins outright.
	sug, ok := Suggest(ctx, lib, "KLOVN - S02E05 - X", tvMatch)
	if !ok || sug != (Suggestion{Basis: BasisMarker, Position: Position{2, 5}}) {
		t.Errorf("Suggest(episode marker) = %+v, %v; want marker S02E05, ok", sug, ok)
	}
	// Season-only marker continues after the highest stored episode: the
	// library picked the episode, so the basis is library continuation.
	sug, ok = Suggest(ctx, lib, "KLOVN S02", tvMatch)
	if !ok || sug != (Suggestion{Basis: BasisLibrary, Position: Position{2, 5}}) {
		t.Errorf("Suggest(season-only) = %+v, %v; want library S02E05, ok", sug, ok)
	}
	// No marker, library history present: continuation, library basis.
	sug, ok = Suggest(ctx, lib, "KLOVN", tvMatch)
	if !ok || sug != (Suggestion{Basis: BasisLibrary, Position: Position{2, 5}}) {
		t.Errorf("Suggest(continuation) = %+v, %v; want library S02E05, ok", sug, ok)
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

func TestSeriesName(t *testing.T) {
	if got := SeriesName("KLOVN - S02E05", &naming.Result{Title: "Klovn"}); got != "Klovn" {
		t.Errorf("SeriesName(match) = %q, want %q", got, "Klovn")
	}
	if got := SeriesName("KLOVN - S02E05", nil); got != "KLOVN" {
		t.Errorf("SeriesName(disc) = %q, want %q", got, "KLOVN")
	}
}

// TestKindFor pins the media-type preview seam (GLOSSARY.md): the kind a
// naming match implies, asked directly — no trust order, no library, no
// request signal — with a nil match flooring to Movie.
func TestKindFor(t *testing.T) {
	tv := naming.Result{Title: "KLOVN", IsTV: true}
	if got := KindFor(&tv); got != TV {
		t.Errorf("KindFor(tv match) = %q, want %q", got, TV)
	}
	movie := naming.Result{Title: "Inception"}
	if got := KindFor(&movie); got != Movie {
		t.Errorf("KindFor(movie match) = %q, want %q", got, Movie)
	}
	if got := KindFor(nil); got != Movie {
		t.Errorf("KindFor(nil) = %q, want the Movie floor", got)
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

// errFiller reports the infrastructure-failure shape: a query error, not
// "no history" (ADR-0012).
type errFiller struct{}

func (errFiller) NextUp(context.Context, string, string, string, int) (int, int, bool, error) {
	return 0, 0, false, errors.New("db down")
}

// A broken library must never stall the queue (ADR-0001): fill floors at
// S1E1, the suggestion shapes report not-ok — the same answers an empty
// history would give, only logged at the store.
func TestLibraryErrorFloorsNeverStalls(t *testing.T) {
	ctx := context.Background()
	lib := errFiller{}
	tvMatch := &naming.Result{Title: "Brand New Show", IsTV: true}

	if d := fill(ctx, lib, "Brand New Show", tvMatch, true); d != (Position{Season: 1, Episode: 1}) {
		t.Errorf("fill on library error = %+v, want S1E1", d)
	}
	if _, ok := Suggest(ctx, lib, "Brand New Show", tvMatch); ok {
		t.Error("Suggest on library error = ok, want not-ok")
	}
}

// LibraryFiller(nil) must return a nil Filler, not a typed-nil *library.Store
// inside a non-nil interface — a typed nil would defeat fill's nil check and
// call NextUp on a nil receiver ("history disabled" mode).
func TestLibraryFillerNilStore(t *testing.T) {
	var got Filler = LibraryFiller(nil)
	if got != nil {
		t.Fatalf("LibraryFiller(nil) = %#v, want nil", got)
	}
}

func TestSuggestReserved(t *testing.T) {
	ctx := context.Background()
	match := &naming.Result{Title: "Firefly", Year: 2002, Provider: "tmdb", ExtID: "1435", IsTV: true}
	res := []Reservation{{Source: "/dev/sr0", Provider: "tmdb", ExtID: "1435", Title: "Firefly", Year: 2002, Position: Position{1, 1}, Count: 3}}
	// In-flight disc 1 (3 episodes) with no landed history: next is S1E4.
	if sug, ok := SuggestReserved(ctx, nil, "FIREFLY_D1", match, res); !ok || sug.Position != (Position{1, 4}) {
		t.Errorf("reservation-only = %+v, %v; want S1E4", sug, ok)
	}
	// Different series / manual identity never offsets.
	other := []Reservation{{Source: "/dev/sr0", Provider: "tmdb", ExtID: "999", Title: "Other", Year: 2002, Position: Position{1, 1}, Count: 3}}
	if _, ok := SuggestReserved(ctx, nil, "FIREFLY_D1", match, other); ok {
		t.Error("different-series reservation suggested, want not-ok")
	}
	// Landed history (fake: S02E05) is not pushed by a S1 reservation.
	klovn := &naming.Result{Title: "KLOVN", IsTV: true}
	if sug, ok := SuggestReserved(ctx, newFakeFiller(), "KLOVN", klovn, res); !ok || sug.Position != (Position{2, 5}) {
		t.Errorf("landed beats other-season reservation = %+v, %v; want S02E05", sug, ok)
	}
	// Count 0 reserves exactly one episode.
	one := []Reservation{{Source: "/dev/sr0", Provider: "tmdb", ExtID: "1435", Title: "Firefly", Year: 2002, Position: Position{1, 4}, Count: 0}}
	if sug, ok := SuggestReserved(ctx, nil, "FIREFLY_D1", match, one); !ok || sug.Position != (Position{1, 5}) {
		t.Errorf("count-0 reservation = %+v, %v; want S1E5", sug, ok)
	}
}
