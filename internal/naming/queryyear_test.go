package naming

import "testing"

func TestParseQueryYear(t *testing.T) {
	tests := []struct {
		name      string
		query     string
		wantTitle string
		wantYear  int
	}{
		{"bare year", "Cinderella 1950", "Cinderella", 1950},
		{"parenthesized year", "Askepot (1950)", "Askepot", 1950},
		{"parenthesized after numeral title", "Yakari 3 (1988)", "Yakari 3", 1988},
		{"partial typed year stays", "Cinderella 195", "Cinderella 195", 0},
		{"no year", "Cinderella", "Cinderella", 0},
		{"bare year alone is a title", "1941", "1941", 0},
		{"glued year alone is a title", "2012", "2012", 0},
		{"trailing spaces", "Cinderella 1950 ", "Cinderella", 1950},
		{"TV year", "Dark 2017", "Dark", 2017},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			title, year := ParseQueryYear(tt.query)
			if title != tt.wantTitle || year != tt.wantYear {
				t.Errorf("ParseQueryYear(%q) = (%q, %d), want (%q, %d)",
					tt.query, title, year, tt.wantTitle, tt.wantYear)
			}
		})
	}
}

func TestPreferYear(t *testing.T) {
	a := Result{Title: "A", Year: 2022}
	b := Result{Title: "B", Year: 1950}
	c := Result{Title: "C", Year: 1950}
	d := Result{Title: "D", Year: 2022}

	orig := []Result{a, b, c, d}
	got := PreferYear(orig, 1950)
	want := []Result{b, c, a, d}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("PreferYear order = %+v, want %+v", got, want)
		}
	}
	if orig[0] != a || orig[3] != d {
		t.Error("PreferYear must not mutate its input")
	}

	if got := PreferYear([]Result{a, b}, 0); got[0] != a {
		t.Error("year 0 must be a no-op")
	}
}
