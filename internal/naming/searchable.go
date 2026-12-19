package naming

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Searchable reports whether name is usable as a metadata-provider query:
// non-empty and not the generic "unknown" placeholder some disc labels use.
// Callers gate library lookups and provider searches on it so a meaningless
// disc name never produces a junk query.
func Searchable(name string) bool {
	name = strings.TrimSpace(name)
	return name != "" && !strings.EqualFold(name, "unknown")
}

// trailingYear matches a release year a user glues onto a manual search
// query: "Cinderella 1950" or "Cinderella (1950)". A bare year alone
// ("1941") is a real title and only strips when a separator precedes it.
var trailingYear = regexp.MustCompile(`^(.*?)[\s(]+((?:19|20)\d{2})\)?\s*$`)

// ParseQueryYear splits a manual search query into its title part and a
// trailing release year, so "Cinderella 1950" searches TMDb as
// "Cinderella" (the raw string with the year glued on finds nothing).
// Queries without a trailing 19xx/20xx year return (q, 0).
func ParseQueryYear(q string) (string, int) {
	if m := trailingYear.FindStringSubmatch(strings.TrimSpace(q)); m != nil {
		year, err := strconv.Atoi(m[2])
		if err == nil {
			return strings.TrimSpace(m[1]), year
		}
	}
	return strings.TrimSpace(q), 0
}

// preferYear stably reorders results so entries whose year equals year
// come first; a non-positive year is a no-op. TMDb ranks by popularity,
// which can bury an old title below newer namesakes.
//
// Internal to the manual-search entry point (Chain.ManualSearch): the
// transport handler used to apply it, now the entry point does.
func preferYear(results []Result, year int) []Result {
	if year <= 0 || len(results) < 2 {
		return results
	}
	out := slices.Clone(results)
	slices.SortStableFunc(out, func(a, b Result) int {
		ay, by := a.Year == year, b.Year == year
		switch {
		case ay && !by:
			return -1
		case !ay && by:
			return 1
		}
		return 0
	})
	return out
}
