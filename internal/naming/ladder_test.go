package naming

import (
	"context"
	"reflect"
	"strings"
	"testing"
)

// TestLadder pins the Query ladder: the ranked candidates one disc label
// produces, in try order, deduplicated.
func TestLadder(t *testing.T) {
	tests := []struct {
		label string
		want  []string
	}{
		// The live failure: marketing prefix defeats fuzzy search.
		{"MARVELS_THE_AVENGERS", []string{"MARVELS THE AVENGERS", "THE AVENGERS", "AVENGERS"}},
		// Underscores normalize; a bare label gets one candidate.
		{"GONE_GIRL", []string{"GONE GIRL"}},
		// Whitespace collapses.
		{"  Gone   Girl  ", []string{"Gone Girl"}},
		// Multi-token possessive head before the article: whole head drops.
		{"WALT DISNEY'S THE LION KING", []string{"WALT DISNEY'S THE LION KING", "THE LION KING", "KING"}},
		// A title head ("LORD OF") is not marketing: the article split is refused.
		{"LORD OF THE RINGS", []string{"LORD OF THE RINGS", "RINGS"}},
		// No article: only the last-token rung applies.
		{"DISNEY PIXAR CARS", []string{"DISNEY PIXAR CARS", "CARS"}},
		// Trailing year token: the cleaned rung drops it (the live
		// Marmaduke failure — two tokens, no article, nothing else to try).
		{"MARMADUKE_2020", []string{"MARMADUKE 2020", "MARMADUKE"}},
		// Glued trailing digits strip off ("yakari4" = disc 4 of the
		// series); a language marker drops too.
		{"YAKARI4_NORSK", []string{"YAKARI4 NORSK", "YAKARI"}},
		// The second live failure: the glued digits sat on a format marker,
		// not the title — digit-stripping alone left "MARMADUKE DVD".
		{"MARMADUKE_DVD3", []string{"MARMADUKE DVD3", "MARMADUKE"}},
		// A bare format marker drops like the year does.
		{"AVENGERS_DVD", []string{"AVENGERS DVD", "AVENGERS"}},
		// A lone all-digit token is content, not noise ("2012" is a film).
		{"2012", []string{"2012"}},
		// Glued digits mid-label strip without touching the tail.
		{"AVENGERS2_ENDGAME", []string{"AVENGERS2 ENDGAME", "AVENGERS ENDGAME"}},
		// Short labels: no rungs beyond the first.
		{"MASK", []string{"MASK"}},
		{"", nil},
	}
	for _, tt := range tests {
		got := Ladder(tt.label)
		if !reflect.DeepEqual(got, tt.want) {
			t.Errorf("Ladder(%q) = %q, want %q", tt.label, got, tt.want)
		}
	}
}

// SearchDisc walks the ladder per provider: the provider's full candidate
// list runs before the next provider, and the first non-empty set wins.
func TestSearchDiscWalksLadderPerProvider(t *testing.T) {
	var omdb *fakeProvider
	omdb = &fakeProvider{name: "omdb", enabled: true, byType: map[MediaType]func() ([]Result, error){
		// Only the second rung finds the film, like the live case.
		Movie: func() ([]Result, error) {
			if omdbQueryOf(t, omdb) == "THE AVENGERS" {
				return okResults("The Avengers")()
			}
			return nil, nil
		},
	}}
	// An enabled provider registered ahead of omdb: its full ladder runs
	// before omdb gets its turn.
	tmdb := &fakeProvider{name: "tmdb", enabled: true}
	c := newTestChain([]string{"tmdb", "omdb"}, nil, tmdb, omdb)

	results, err := c.SearchDisc(context.Background(), "MARVELS_THE_AVENGERS", Movie)
	if err != nil || len(results) != 1 || results[0].Title != "The Avengers" {
		t.Fatalf("SearchDisc = (%+v, %v)", results, err)
	}
	// tmdb runs its whole ladder first (3 candidates), then omdb answers on
	// its second rung.
	if got := len(tmdb.calls); got != 3 {
		t.Errorf("tmdb calls = %d, want full ladder of 3", got)
	}
	if got := strings.Join(omdb.calls, ","); got != "movie:MARVELS THE AVENGERS,movie:THE AVENGERS" {
		t.Errorf("omdb calls = %q, want ladder until hit", got)
	}
}

// omdbQueryOf returns the last query a fake provider received, for tests
// whose canned answer depends on the query.
func omdbQueryOf(t *testing.T, f *fakeProvider) string {
	t.Helper()
	if len(f.calls) == 0 {
		return ""
	}
	parts := strings.SplitN(f.calls[len(f.calls)-1], ":", 2)
	if len(parts) != 2 {
		t.Fatalf("malformed call record %q", f.calls[len(f.calls)-1])
	}
	return parts[1]
}

// SearchDisc with no media type runs the auto path: movie ladder misses fall
// through to the TV pass immediately.
func TestSearchDiscAutoMovieThenTV(t *testing.T) {
	p := &fakeProvider{name: "p", enabled: true, byType: map[MediaType]func() ([]Result, error){
		Movie: func() ([]Result, error) { return nil, nil },
		TV:    okResults("FromTV"),
	}}
	c := newTestChain([]string{"p"}, []string{"p"}, p)

	results, err := c.SearchDisc(context.Background(), "GONE_GIRL", "")
	if err != nil || len(results) != 1 || results[0].Title != "FromTV" {
		t.Fatalf("SearchDisc = (%+v, %v)", results, err)
	}
	// One rung only: the label produced a single candidate.
	if got := strings.Join(p.calls, ","); got != "movie:GONE GIRL,tv:GONE GIRL" {
		t.Errorf("calls = %q, want one rung per pass", got)
	}
}

// A provider error abandons that provider's remaining candidates and moves
// to the next provider, which the existing per-provider semantics require.
func TestSearchDiscProviderErrorSkipsItsLadder(t *testing.T) {
	boom := &fakeProvider{name: "tmdb", enabled: true, byType: map[MediaType]func() ([]Result, error){
		Movie: func() ([]Result, error) { return nil, context.DeadlineExceeded },
	}}
	fine := &fakeProvider{name: "omdb", enabled: true, byType: map[MediaType]func() ([]Result, error){
		Movie: okResults("FromFine"),
	}}
	c := newTestChain([]string{"tmdb", "omdb"}, nil, boom, fine)

	results, err := c.SearchDisc(context.Background(), "MARVELS_THE_AVENGERS", Movie)
	if err != nil || len(results) != 1 || results[0].Title != "FromFine" {
		t.Fatalf("SearchDisc = (%+v, %v)", results, err)
	}
	if got := len(boom.calls); got != 1 {
		t.Errorf("errored provider ran %d candidates, want 1 then stop", got)
	}
}

// Coverage reports the effective try-order: who runs, who was skipped.
func TestCoverage(t *testing.T) {
	tmdb := &fakeProvider{name: "tmdb", enabled: false}
	omdb := &fakeProvider{name: "omdb", enabled: true}
	c := newTestChain([]string{"tmdb", "omdb"}, nil, tmdb, omdb)

	running, skipped := c.Coverage(Movie)
	if strings.Join(running, ",") != "omdb" {
		t.Errorf("running = %q", running)
	}
	if len(skipped) != 1 || skipped[0].Name != "tmdb" || skipped[0].Reason == "" {
		t.Errorf("skipped = %+v", skipped)
	}
}
