package naming

import "strings"

// Auto-adoption ranking: a provider's top hit is its own relevance opinion,
// and for marketing-shaped disc labels ("MARVELS THE AVENGERS") the top hit
// can be junk that merely shares a token ("Marvel's Doctor Doom vs. The
// Avengers...") while the real film sits third. The adoption rule compares
// each result's title against the disc label: the title whose tokens the
// label accounts for wins — a tight title ("The Avengers") outscores a long
// junk one — and ties keep the provider's own order. The manual search
// never ranks: the user picks from the full list.

// PickBest returns the result to auto-adopt for a disc label.
func PickBest(results []Result, label string) (Result, bool) {
	if len(results) == 0 {
		return Result{}, false
	}
	labelTokens := tokenSet(label)
	best, bestScore := results[0], titleCoverage(results[0].Title, labelTokens)
	for _, r := range results[1:] {
		if s := titleCoverage(r.Title, labelTokens); s > bestScore {
			best, bestScore = r, s
		}
	}
	return best, true
}

// titleCoverage scores a result title: the fraction of the title's own
// tokens the disc label accounts for. A title with no tokens scores 0.
func titleCoverage(title string, labelTokens map[string]bool) float64 {
	tokens := titleTokens(title)
	if len(tokens) == 0 {
		return 0
	}
	covered := 0
	for _, t := range tokens {
		if labelTokens[t] {
			covered++
		}
	}
	return float64(covered) / float64(len(tokens))
}

// tokenSet splits a disc label into lowercase title words. Punctuation
// splits tokens, so "AVENGERS:" contributes "avengers"; possessives keep
// their stem ("MARVEL'S" → "marvel", which cannot inflate a "marvels" match
// in either direction).
func tokenSet(s string) map[string]bool {
	set := make(map[string]bool)
	for _, t := range titleTokens(s) {
		set[t] = true
	}
	return set
}

// titleTokens splits any title-like string into lowercase alphanumeric
// runs. Possessive markers split off: "Disney's" → "disney", "s".
func titleTokens(s string) []string {
	s = strings.ToLower(strings.ReplaceAll(s, "'", " "))
	return strings.FieldsFunc(s, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9')
	})
}
