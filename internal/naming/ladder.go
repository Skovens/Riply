package naming

import "strings"

// Query-ladder rules: the ranked candidate queries derived from one disc
// label. Disc labels are marketing strings ("MARVELS_THE_AVENGERS"), not
// titles; providers' fuzzy search answers the label as-is only when it
// happens to equal the title (GONE_GIRL). The ladder's tiers:
//
//  1. the label normalized (underscores → spaces, whitespace collapsed)
//  2. everything before an article dropped ("MARVELS THE AVENGERS" →
//     "THE AVENGERS", "WALT DISNEY'S THE LION KING" → "THE LION KING")
//  3. the last token alone, when the label is long enough to have a head
//     worth dropping ("DISNEY PIXAR CARS" → "CARS")
//
// Cap: three candidates per provider pass — each miss is a real rate-limited
// request (OMDb free tier: 1 req/s). A manual search never walks the ladder:
// the user's own query is their intent.

var articleTokens = map[string]bool{"the": true, "a": true, "an": true}

// NormalizeLabel cleans a raw disc label into canonical query form:
// underscores become spaces, whitespace runs collapse, edges trim.
func NormalizeLabel(label string) string {
	return strings.Join(strings.Fields(strings.ReplaceAll(label, "_", " ")), " ")
}

// Ladder returns the ranked candidate queries for one disc label,
// normalized and deduplicated (case-insensitively), in try order. An empty
// label yields no candidates.
func Ladder(label string) []string {
	base := NormalizeLabel(label)
	if base == "" {
		return nil
	}
	candidates := []string{base}
	tokens := strings.Split(base, " ")

	// Tier 2: everything before an article is a marketing prefix — but only
	// when the head looks like one (a possessive token, "MARVELS",
	// "DISNEY'S"); a plain "LORD OF" head must not be dropped ("LORD OF THE
	// RINGS" is a title, "THE RINGS" is a different film).
	for i := 1; i < len(tokens); i++ {
		if articleTokens[strings.ToLower(tokens[i])] {
			head := strings.Join(tokens[:i], " ")
			if possessiveHead(head) {
				if rem := strings.Join(tokens[i:], " "); !sameQuery(rem, base) {
					candidates = append(candidates, rem)
				}
			}
			break
		}
	}

	// Tier 3: the last token alone — the head of a long label is the part
	// providers choke on; the tail is the title word.
	if len(tokens) >= 3 {
		if last := tokens[len(tokens)-1]; !sameQuery(last, base) {
			candidates = append(candidates, last)
		}
	}

	return candidates
}

// sameQuery compares two query strings case-insensitively after
// normalization, so the ladder never emits duplicate work.
func sameQuery(a, b string) bool {
	return strings.EqualFold(NormalizeLabel(a), NormalizeLabel(b))
}

// possessiveHead reports whether a candidate marketing prefix carries a
// possessive-like token ("MARVELS", "Disney's") — the shape studio labels
// put in front of the article.
func possessiveHead(head string) bool {
	for _, tok := range strings.Fields(head) {
		if s := strings.ToLower(tok); strings.HasSuffix(s, "s") {
			return true
		}
	}
	return false
}
