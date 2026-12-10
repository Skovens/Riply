package move

import (
	"path/filepath"
	"testing"
)

// The planner is the one home for the layout rules; this table pins each
// rule once — the verbs' own tests assert destinations end-to-end.
func TestDestinationPlanner(t *testing.T) {
	const (
		movies = "/library/movies"
		tv     = "/library/tv"
	)
	cases := []struct {
		name  string
		root  string
		title string
		year  int
		season,
		episode int
		base string
		want string
	}{
		{"movie main", movies, "The Mask", 1994, 0, 0, "", filepath.Join(movies, "The Mask (1994)", "The Mask (1994).mkv")},
		{"movie main, unknown year", movies, "KLOVN", 0, 0, 0, "", filepath.Join(movies, "KLOVN", "KLOVN.mkv")},
		{"movie extra", movies, "The Mask", 1994, 0, 0, "trailer.mkv", filepath.Join(movies, "The Mask (1994)", "Extras", "trailer.mkv")},
		{"tv episode, zero-padded", tv, "KLOVN", 2010, 1, 7, "t00", filepath.Join(tv, "KLOVN (2010)", "Season 1", "KLOVN - S01E07 - t00.mkv")},
		{"tv episode, double-digit season", tv, "Show", 2020, 12, 3, "t01", filepath.Join(tv, "Show (2020)", "Season 12", "Show - S12E03 - t01.mkv")},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			root := destRoot(movies, tv, c.season)
			if root != c.root {
				t.Fatalf("destRoot(season=%d) = %q, want %q", c.season, root, c.root)
			}
			var got string
			if c.season > 0 {
				got = episodeFile(root, c.title, c.year, c.season, c.episode, c.base)
			} else if c.base == "" {
				got = movieFile(root, c.title, c.year)
			} else {
				got = extraFile(root, c.title, c.year, c.base)
			}
			if got != c.want {
				t.Errorf("path = %q, want %q", got, c.want)
			}
		})
	}
}
