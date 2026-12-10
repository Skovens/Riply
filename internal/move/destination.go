package move

import (
	"fmt"
	"path/filepath"
	"strconv"
)

// destination.go is the one home for the Jellyfin library layout rules.
// Every path the verbs (Move, moveTV, MoveTitleFile, PreviewTitles)
// construct goes through this planner:
//
//	movie: {Title} ({Year})/{Title} ({Year}).mkv, extras in Extras/
//	TV:    {Show} ({Year})/Season {N}/{Show} - S{NN}E{NN} - {base}.mkv
//
// season > 0 selects the TV layout rooted at tvDir, season == 0 the movie
// layout rooted at moviesDir — the verbs apply the same rule, so callers
// pass both roots and never pre-pick one for path construction. The
// verbs' own signatures stay the stable interface; the planner is their
// internal seam. Titles arrive SanitizeName'd from the verbs.

// destRoot returns the library root a title of the given season lands in.
func destRoot(moviesDir, tvDir string, season int) string {
	if season > 0 {
		return tvDir
	}
	return moviesDir
}

// yearStr renders the folder year; 0 means unknown and renders empty.
func yearStr(year int) string {
	if year <= 0 {
		return ""
	}
	return strconv.Itoa(year)
}

// titleDir returns {Title} ({Year})/ — or {Title}/ when the year is unknown.
func titleDir(root, title string, year int) string {
	return filepath.Join(root, folderName(title, yearStr(year)))
}

// movieFile returns the main-feature file path:
// {Title} ({Year})/{Title} ({Year}).mkv.
func movieFile(root, title string, year int) string {
	return filepath.Join(titleDir(root, title, year), folderName(title, yearStr(year))+".mkv")
}

// extrasDir returns the Extras/ subfolder of a movie title dir.
func extrasDir(root, title string, year int) string {
	return filepath.Join(titleDir(root, title, year), "Extras")
}

// extraFile returns an extra's destination: {Title} ({Year})/Extras/{base}.
func extraFile(root, title string, year int, base string) string {
	return filepath.Join(extrasDir(root, title, year), base)
}

// episodeFile returns a TV episode's destination:
// {Show} ({Year})/Season {N}/{Show} - S{NN}E{NN} - {base}.mkv. The base is
// the source file's name minus its ".mkv" suffix, keeping the per-title
// label the disc scan gave it.
func episodeFile(root, title string, year, season, episode int, base string) string {
	return filepath.Join(titleDir(root, title, year), fmt.Sprintf("Season %d", season),
		fmt.Sprintf("%s - S%02dE%02d - %s.mkv", title, season, episode, base))
}
