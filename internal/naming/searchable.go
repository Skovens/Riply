package naming

import "strings"

// Searchable reports whether name is usable as a metadata-provider query:
// non-empty and not the generic "unknown" placeholder some disc labels use.
// Callers gate library lookups and provider searches on it so a meaningless
// disc name never produces a junk query.
func Searchable(name string) bool {
	name = strings.TrimSpace(name)
	return name != "" && !strings.EqualFold(name, "unknown")
}
