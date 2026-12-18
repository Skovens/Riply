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
//  3. the label cleaned of marketing noise ("MARMADUKE 2020" →
//     "MARMADUKE", "YAKARI4 NORSK" → "YAKARI", "MARMADUKE DVD3" →
//     "MARMADUKE"): tokens with glued trailing digits stripped, bare year
//     tokens and language-marker and format-marker tokens dropped
//  4. the last cleaned token alone, when the label is long enough to have
//     a head worth dropping ("DISNEY PIXAR CARS" → "CARS")
//
// Cap: four candidates per provider pass — each miss is a real rate-limited
// request (OMDb free tier: 1 req/s). A manual search never walks the ladder:
// the user's own query is their intent.

var articleTokens = map[string]bool{"the": true, "a": true, "an": true}

// formatTokens are the disc-format markers labels carry ("MARMADUKE_DVD3"
// = the third DVD of the title). Checked after digit-stripping, so glued
// numbers come off first ("DVD3" → "dvd"). Extend as labels show new ones.
var formatTokens = map[string]bool{
	"dvd": true, "bluray": true, "uhd": true, "bd": true,
}

// languageTokens are the language markers disc labels carry to name an
// audio or subtitle track ("YAKARI4 NORSK" = the Norwegian release). The
// list is the observed marketing vocabulary, not an enumeration of every
// language; extend it as labels show new markers.
var languageTokens = map[string]bool{
	"norsk": true, "svensk": true, "svenska": true, "dansk": true,
	"suomi": true, "islensk": true, "deutsch": true, "english": true,
	"francais": true, "espanol": true, "italiano": true, "nederlands": true,
}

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
	baseTokens := strings.Split(base, " ")

	// Tier 2: everything before an article is a marketing prefix — but only
	// when the head looks like one (a possessive token, "MARVELS",
	// "DISNEY'S"); a plain "LORD OF" head must not be dropped ("LORD OF THE
	// RINGS" is a title, "THE RINGS" is a different film).
	for i := 1; i < len(baseTokens); i++ {
		if articleTokens[strings.ToLower(baseTokens[i])] {
			head := strings.Join(baseTokens[:i], " ")
			if possessiveHead(head) {
				if rem := strings.Join(baseTokens[i:], " "); !sameQuery(rem, base) {
					candidates = append(candidates, rem)
				}
			}
			break
		}
	}

	// Tier 3: marketing noise off the tail — a glued episode/disc number
	// ("YAKARI4"), a bare release year ("MARMADUKE 2020"), a language
	// marker ("NORSK"). A token never loses its only content: a lone
	// all-digit token ("2012", a real title) survives.
	cleaned := cleanTokens(baseTokens)
	if joined := strings.Join(cleaned, " "); len(cleaned) > 0 && !sameQuery(joined, base) {
		candidates = append(candidates, joined)
	}
	// Tier 4: the last cleaned token alone — the head of a long label is
	// the part providers choke on; the tail is the title word. Read off the
	// cleaned tokens so a trailing year is never the candidate.
	if len(cleaned) >= 3 {
		if last := cleaned[len(cleaned)-1]; !sameQuery(last, base) {
			candidates = append(candidates, last)
		}
	}

	return candidates
}

// cleanTokens applies the tier-3 rules to one normalized label's tokens,
// preserving order.
func cleanTokens(tokens []string) []string {
	out := make([]string, 0, len(tokens))
	for _, t := range tokens {
		stripped := stripTrailingDigits(t)
		if len(tokens) > 1 && noiseToken(stripped) {
			continue
		}
		out = append(out, stripped)
	}
	return out
}

// noiseToken reports whether a cleaned token is marketing noise (a year, a
// language marker, a disc-format marker) rather than a title word.
func noiseToken(t string) bool {
	lower := strings.ToLower(t)
	return isYear(lower) || languageTokens[lower] || formatTokens[lower]
}

// isYear reports whether a token is a bare four-digit year ("19xx"/"20xx").
func isYear(t string) bool {
	if len(t) != 4 {
		return false
	}
	for i := range 4 {
		if t[i] < '0' || t[i] > '9' {
			return false
		}
	}
	return t[0] == '1' || t[0] == '2'
}

// stripTrailingDigits removes a digit run glued to the end of an otherwise
// alphabetic token ("YAKARI4" → "YAKARI"); an all-digit token ("2012") and
// a token without digits pass through unchanged.
func stripTrailingDigits(t string) string {
	i := len(t)
	for i > 0 && t[i-1] >= '0' && t[i-1] <= '9' {
		i--
	}
	if i == 0 || i == len(t) {
		return t
	}
	return t[:i]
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
