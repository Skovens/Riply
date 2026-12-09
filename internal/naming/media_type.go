package naming

// ResolveMediaType determines whether a rip is a movie or TV show. The
// naming match is authoritative when present: a TV match forces the "tv"
// layout, a movie match forces the "movie" layout (extras go to Extras/).
// Without a match, the file-size heuristic's classification is used as-is.
func ResolveMediaType(classified string, match *Result) string {
	if match == nil {
		return classified
	}
	if match.IsTV {
		return "tv"
	}
	return "movie"
}
