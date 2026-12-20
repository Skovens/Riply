package naming

import (
	"regexp"
	"strings"
)

// Query-ladder rules: the ranked candidate queries derived from one disc
// label. The ladder owns the whole disc-label translation: callers pass
// the raw disc name ("FIREFLYUS_D1", "SHOW_-_S01E01"), never a
// pre-cleaned form. Disc labels are marketing strings
// ("MARVELS_THE_AVENGERS"), not titles; providers' fuzzy search answers
// the label as-is only when it happens to equal the title (GONE_GIRL).
// The ladder's tiers:
//
//  1. the label normalized, episode markers stripped ("SHOW - S01E01 -
//     Pilot" → "SHOW"; the same strip ParseTitle applies, applied here
//     after normalization so underscore-glued markers strip too)
//  2. everything before an article dropped ("MARVELS THE AVENGERS" →
//     "THE AVENGERS", "WALT DISNEY'S THE LION KING" → "THE LION KING")
//  3. the label cleaned of marketing noise ("MARMADUKE 2020" →
//     "MARMADUKE", "YAKARI4 NORSK" → "YAKARI", "MARMADUKE DVD3" →
//     "MARMADUKE", "FIREFLYUS D1" → "FIREFLYUS"): tokens with glued
//     trailing digits stripped, bare year tokens and language-marker,
//     format-marker and disc-number tokens dropped
//  4. the last cleaned token alone, when the label is long enough to have
//     a head worth dropping ("DISNEY PIXAR CARS" → "CARS")
//  5. the cleaned form's trailing glued region code stripped
//     ("FIREFLYUS" → "FIREFLY") — the deepest rung: a false positive
//     ("STATUS" → "STAT") only costs one rate-limited request, never a
//     wrong match at a higher rung
//
// Cap: five candidates per provider pass — each miss is a real
// rate-limited request (OMDb free tier: 1 req/s). A manual search never
// walks the ladder: the user's own query is their intent.

var articleTokens = map[string]bool{"the": true, "a": true, "an": true}

// formatTokens are the disc-format markers labels carry ("MARMADUKE_DVD3"
// = the third DVD of the title). Checked after digit-stripping, so glued
// numbers come off first ("DVD3" → "dvd"). Extend as labels show new ones.
var formatTokens = map[string]bool{
	"dvd": true, "bluray": true, "uhd": true, "bd": true,
	"disc": true, "disk": true,
}

// discNumberRe matches a disc-number marker token ("D1", "DISC3",
// "DISK2") — the box-set position marker labels carry
// ("FIREFLYUS_D1" = the US release, disc 1). Checked before
// digit-stripping, so the digit survives as the marker's payload.
var discNumberRe = regexp.MustCompile(`(?i)^(?:d|disc|disk)\d+$`)

// regionCodes are the market markers labels glue onto the title token
// ("FIREFLYUS" = the US release). Extend as labels show new codes.
var regionCodes = []string{
	"us", "uk", "de", "fr", "it", "se", "dk", "no", "nl", "ca", "au", "jp",
}

// minRegionStem is the shortest stem a glued region strip may leave
// ("FIREFLYUS" → "FIREFLY" passes; "TITUS" would leave "TIT" — refused).
// A 2-letter code is a common English ending, so the stem guard keeps
// the rung from spawning junk queries for words like "STATUS" (→ "STAT"
// still passes: an accepted wasted request) or "TITUS" (refused).
const minRegionStem = 4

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
// label — or one that is only episode-marker furniture — yields no
// candidates.
func Ladder(label string) []string {
	base := ParseTitle(NormalizeLabel(label))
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

	// Tier 5: the cleaned form's trailing glued region code off — the
	// deepest rung, appended last so a legit deeper rung ("AVENGERS")
	// is never preempted by its own suffix ("AVENGER").
	if region := stripRegionSuffix(strings.Join(cleaned, " ")); region != "" && !sameQuery(region, base) {
		candidates = append(candidates, region)
	}

	return candidates
}

// tvMarker reports whether a normalized disc label carries a TV signal: an
// episode/season marker ("SHOW - S01E01", "KLOVN S01", "EP 4") or a
// disc-number token ("FIREFLYUS_D1") — a box-set position, the shape
// season boxes are labelled with. The auto path's pass order reads it.
func tvMarker(label string) bool {
	if season, episode := ParseSeasonEpisode(label); season > 0 || episode > 0 {
		return true
	}
	for _, tok := range strings.Fields(label) {
		if discNumberRe.MatchString(tok) {
			return true
		}
	}
	return false
}

// stripRegionSuffix strips a glued region code off the label's last token:
// "FIREFLYUS" → "FIREFLY". A standalone region token ("FIREFLY US") is
// left alone — the code must be glued to a stem of at least
// minRegionStem characters, else the label returns unchanged.
func stripRegionSuffix(label string) string {
	tokens := strings.Fields(label)
	if len(tokens) == 0 {
		return ""
	}
	last := tokens[len(tokens)-1]
	lower := strings.ToLower(last)
	for _, code := range regionCodes {
		if strings.HasSuffix(lower, code) && len(last)-len(code) >= minRegionStem {
			tokens[len(tokens)-1] = last[:len(last)-len(code)]
			return strings.Join(tokens, " ")
		}
	}
	return ""
}

// cleanTokens applies the tier-3 rules to one normalized label's tokens,
// preserving order.
func cleanTokens(tokens []string) []string {
	out := make([]string, 0, len(tokens))
	for _, t := range tokens {
		if len(tokens) > 1 && discNumberRe.MatchString(t) {
			continue
		}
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
