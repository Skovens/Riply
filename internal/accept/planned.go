package accept

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"

	// rs aliases riply/internal/ripressession deliberately: under the local
	// dev jail the bare package name fails to bind in freshly edited files
	// (see the note in internal/ripcycle/taxonomy.go, PR #151).
	rs "riply/internal/ripressession"
)

// planned.go derives the planned file pairs a partially-held whole-rip TV
// move leaves behind. The move answers HeldPartial with the colliding
// destination paths (Err.Paths) and the landing of the files that moved —
// not the colliding pairs themselves — so the accept module reconstructs
// them from the paths plus the rip dir's leftovers. The naming it parses
// is the move module's one home for library layout rules
// (internal/move/destination.go): episode destinations are
// "{Show} - S{NN}E{NN} - {base}.mkv" under "Season {N}", extras keep the
// source file's name under "Extras/".

// episodeDestRe matches the greedy parse of an episode destination's base
// name: the show title, the season/episode numbers, the source label.
var episodeDestRe = regexp.MustCompile(`^(.*) - S(\d+)E(\d+) - (.+)\.mkv$`)

// episodeDestShortRe is the non-greedy alternative, for a source label
// that itself contains " - SxxEyy - " (the greedy parse then swallows part
// of the label into the show title).
var episodeDestShortRe = regexp.MustCompile(`^(.*?) - S(\d+)E(\d+) - (.+)\.mkv$`)

// plannedPairs turns a held move's colliding destination paths into the
// planned file pairs the override continuation (MovePlanned) moves: the
// source base name the file still has in the rip dir and the episode
// number it was planned under (0 for extras). Paths that cannot be
// explained are skipped with a warning — the honest fallback, never a
// guessed pair.
func plannedPairs(ripDir string, colliding []string) []rs.PlannedFile {
	var planned []rs.PlannedFile
	for _, dest := range colliding {
		name := filepath.Base(dest)
		if filepath.Base(filepath.Dir(dest)) == "Extras" {
			// An extra's destination keeps the source file's name.
			planned = append(planned, rs.PlannedFile{SourceBase: name, DestPath: dest})
			continue
		}
		m := parseEpisodeDest(ripDir, name)
		if m == nil {
			continue
		}
		episode, _ := strconv.Atoi(m[3])
		planned = append(planned, rs.PlannedFile{
			SourceBase: m[4] + ".mkv",
			DestPath:   dest,
			Episode:    episode,
		})
	}
	return planned
}

// parseEpisodeDest parses an episode destination's base name into
// [full, showTitle, season, episode, sourceLabel], preferring the parse
// whose source file actually still sits in the rip dir. Returns nil when
// neither parse yields a file the rip dir holds.
func parseEpisodeDest(ripDir, name string) []string {
	m := episodeDestRe.FindStringSubmatch(name)
	if m == nil {
		return nil
	}
	if _, err := os.Stat(filepath.Join(ripDir, m[4]+".mkv")); err == nil {
		return m
	}
	// The greedy parse split on a separator inside the source label; try
	// the non-greedy split, which finds the first separator instead.
	if short := episodeDestShortRe.FindStringSubmatch(name); short != nil {
		if _, err := os.Stat(filepath.Join(ripDir, short[4]+".mkv")); err == nil {
			return short
		}
	}
	// The greedy parse's source file is gone (or never existed) — a stale
	// or foreign path; report the unexplained pair instead of guessing.
	return nil
}
