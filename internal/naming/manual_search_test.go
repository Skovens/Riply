package naming

import (
	"context"
	"errors"
	"testing"
)

// ManualSearch is the manual-search entry point: it owns the request-shape
// rules the transport handler used to carry — trailing-year split, type
// routing (classified type → that type's provider order, anything else →
// the auto path) and the year reorder. These cases pin those rules at the
// Chain, no HTTP.

// A trailing release year is selection intent, not title text: the provider
// sees the split title, and the results reorder so the year match comes
// first — verbatim, one query, no ladder.
func TestManualSearchSplitsTrailingYear(t *testing.T) {
	for _, tt := range []struct {
		name  string
		query string
	}{
		{"trailing year", "Cinderella 1950"},
		{"parenthesized year", "Askepot (1950)"},
		{"numeral title with year", "Yakari 3 (1988)"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, wantYear := ParseQueryYear(tt.query)
			p := &fakeProvider{
				name:    "fake",
				enabled: true,
				byType: map[MediaType]func() ([]Result, error){
					Movie: func() ([]Result, error) {
						// A newer namesake first, as TMDb's
						// popularity ranking would return it.
						return []Result{
							{Title: "Cinderella", Year: wantYear + 10},
							{Title: "Cinderella", Year: wantYear},
						}, nil
					},
				},
			}
			c := newTestChain([]string{"fake"}, []string{"fake"}, p)

			results, err := c.ManualSearch(context.Background(), tt.query, "movie")
			if err != nil {
				t.Fatalf("ManualSearch(%q, movie) error: %v", tt.query, err)
			}
			if len(p.calls) != 1 {
				t.Fatalf("provider calls = %v, want exactly one verbatim query", p.calls)
			}
			wantTitle, _ := ParseQueryYear(tt.query)
			if p.calls[0] != string(Movie)+":"+wantTitle {
				t.Errorf("provider saw %q, want %q (year must be split off)", p.calls[0], string(Movie)+":"+wantTitle)
			}
			if len(results) != 2 || results[0].Year != wantYear {
				t.Errorf("results = %+v, want the year-%d entry first", results, wantYear)
			}
		})
	}
}

// A classified type runs exactly that type's provider order: a movie-classed
// search must not fall through to the TV pass even when the movie side
// comes up empty — the auto path is the unclassified branch only.
func TestManualSearchClassifiedTypeRunsThatOrder(t *testing.T) {
	p := &fakeProvider{
		name:    "fake",
		enabled: true,
		byType: map[MediaType]func() ([]Result, error){
			Movie: func() ([]Result, error) { return nil, nil },
			TV:    func() ([]Result, error) { return []Result{{Title: "Dark"}}, nil },
		},
	}
	c := newTestChain([]string{"fake"}, []string{"fake"}, p)

	results, err := c.ManualSearch(context.Background(), "Cinderella", "movie")
	if err != nil {
		t.Fatalf("ManualSearch(movie) error: %v", err)
	}
	if len(results) != 0 {
		t.Errorf("results = %+v, want empty (no TV fallthrough for classified movie)", results)
	}
	for _, call := range p.calls {
		if call[:len(TV)] == string(TV) {
			t.Errorf("classified movie search ran the TV pass: %v", p.calls)
		}
	}
}

// An unclassified type runs the auto path: movie pass first, TV pass
// immediately on shortfall.
func TestManualSearchUnclassifiedRunsAutoPath(t *testing.T) {
	for _, searchType := range []string{"", "bogus"} {
		// A fresh provider per run: the search cache serves the second
		// pass, which would hide the TV-pass provider call.
		p := &fakeProvider{
			name:    "fake",
			enabled: true,
			byType: map[MediaType]func() ([]Result, error){
				Movie: func() ([]Result, error) { return nil, nil },
				TV:    func() ([]Result, error) { return []Result{{Title: "Dark"}}, nil },
			},
		}
		c := newTestChain([]string{"fake"}, []string{"fake"}, p)
		results, err := c.ManualSearch(context.Background(), "Dark", searchType)
		if err != nil {
			t.Fatalf("ManualSearch(%q) error: %v", searchType, err)
		}
		if len(results) != 1 || results[0].Title != "Dark" {
			t.Errorf("ManualSearch(%q) results = %+v, want the TV-pass match", searchType, results)
		}
		if len(p.calls) != 2 {
			t.Fatalf("ManualSearch(%q) provider calls = %v, want movie pass then TV pass", searchType, p.calls)
		}
	}
}

// An empty result set is a normal outcome, not an error.
func TestManualSearchEmptyResults(t *testing.T) {
	p := &fakeProvider{name: "fake", enabled: true}
	c := newTestChain([]string{"fake"}, []string{"fake"}, p)

	results, err := c.ManualSearch(context.Background(), "Cinderella 1950", "movie")
	if err != nil {
		t.Fatalf("ManualSearch error: %v", err)
	}
	if len(results) != 0 {
		t.Errorf("results = %+v, want empty, no error", results)
	}
}

// Provider errors propagate to the caller; the transport sanitizes them.
func TestManualSearchProviderError(t *testing.T) {
	sentinel := errors.New("TMDb API key not set")
	p := &fakeProvider{
		name:    "fake",
		enabled: true,
		byType: map[MediaType]func() ([]Result, error){
			Movie: func() ([]Result, error) { return nil, sentinel },
		},
	}
	c := newTestChain([]string{"fake"}, []string{"fake"}, p)

	if _, err := c.ManualSearch(context.Background(), "Cinderella", "movie"); !errors.Is(err, sentinel) {
		t.Errorf("ManualSearch error = %v, want %v", err, sentinel)
	}
}
