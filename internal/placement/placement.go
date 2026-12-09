// Package placement owns the Placement decision: for one rip, is it a movie
// or a TV show, and at which season/episode does it land?
//
// Before this module the answer was computed in ~7 places across 4 packages,
// with the trust order (explicit request signal > naming match > library
// history > file-size guess > floor at 1) re-encoded four times —
// inconsistently. Every site that needs the answer now asks this module; the
// ordering rules, the "single-episode discs fool the size guess" caveat and
// the never-stall fallback all live here, in one place.
//
// The trust order, in one sentence: what you explicitly told Riply wins over
// the naming match, the naming match is authoritative over the file-size
// guess, the library history fills in what's missing, and everything floors
// at season 1 / episode 1 because content that cannot be identified still
// has to land somewhere — the accept queue never stalls on an unknown disc.
package placement

import (
	"context"
	"os"
	"sort"
	"strings"

	"riply/internal/naming"
)

// Kind is the resolved placement kind: where content lands in the library
// layout. The zero value is not valid; Resolve and TitleKind always return
// Movie or TV — a guess of "unknown" floors to Movie.
type Kind string

const (
	Movie Kind = "movie"
	TV    Kind = "tv"
)

// Guess is the raw file-size classification, before any authority overrides
// it. GuessUnknown is the honest value: content nothing could classify. It
// is distinct from GuessMovie because the two mean different things to the
// naming search (unknown discs search both types) even though both floor to
// the movie layout.
type Guess string

const (
	GuessMovie   Guess = "movie"
	GuessTV      Guess = "tv"
	GuessUnknown Guess = "unknown"
)

// MediaType reports the provider-search filter for a guess. GuessUnknown has
// no direct provider query; naming routes it through SearchAuto (movie pass,
// then TV pass).
func (g Guess) MediaType() (naming.MediaType, bool) {
	return naming.MediaTypeOf(string(g))
}

// Classify runs the file-size heuristic over a rip's output directory:
// one or two similarly-sized .mkv files look like a movie with extras,
// several wildly different sizes look like episodes. A single-episode TV
// disc fools this — it looks exactly like a movie — which is why the guess
// is only an input to Resolve, never the answer.
func Classify(outDir string) (Guess, float64) {
	entries, err := os.ReadDir(outDir)
	if err != nil {
		return GuessUnknown, 0
	}

	var sizes []float64
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(strings.ToLower(e.Name()), ".mkv") {
			info, err := e.Info()
			if err == nil {
				sizes = append(sizes, float64(info.Size())/1024/1024)
			}
		}
	}

	if len(sizes) == 0 {
		return GuessUnknown, 0
	}

	// Sort and find median.
	sort.Float64s(sizes)
	median := sizes[len(sizes)/2]

	// If all files are similar size → movie (single title).
	// If files vary significantly → TV (multiple episodes).
	if len(sizes) <= 2 {
		return GuessMovie, median
	}

	// Multiple files: check if sizes are similar (movie with extras) or
	// varied (TV episodes).
	maxSize, minSize := sizes[len(sizes)-1], sizes[0]
	ratio := float64(minSize) / float64(maxSize)

	if ratio > 0.5 {
		// Files are similar size — likely extras, not TV.
		return GuessMovie, median
	}
	return GuessTV, median
}

// Resolve returns the final Kind: an explicit request signal (the user
// forced TV or picked a season) wins over the naming match, the naming
// match is authoritative over the size guess, and an unknown guess floors
// to Movie — unidentified content still lands in the Movies folder so the
// accept queue never stalls.
func Resolve(guess Guess, match *naming.Result, requestIsTV bool, overrideSeason int) Kind {
	if requestIsTV || overrideSeason > 0 {
		return TV
	}
	if match != nil {
		if match.IsTV {
			return TV
		}
		return Movie
	}
	if guess == GuessTV {
		return TV
	}
	return Movie
}

// TitleKind resolves the Kind for a single-title accept: the request's
// explicit season is the only signal there.
func TitleKind(season int) Kind {
	return Resolve(GuessUnknown, nil, false, season)
}

// Position is a resolved TV position.
type Position struct {
	Season  int
	Episode int
}

// Filler is the library history placement consults: the next unseen episode
// of a series. A seasonHint of 0 means "highest season with history" (the
// library's own semantics). library.Store satisfies this; tests use a fake.
type Filler interface {
	NextUp(ctx context.Context, series, provider, providerID string, seasonHint int) (season, episode int, ok bool)
}

// SeriesName derives the series title for library lookups: the naming
// match's title when present, otherwise parsed from the disc name.
func SeriesName(discName string, match *naming.Result) string {
	if match != nil {
		return match.Title
	}
	return naming.ParseSeriesTitle(discName)
}

// Fill resolves the position for a full-rip Accept (the queued/autofill
// shape): an explicit episode marker on the disc wins over library history,
// and both season and episode floor at 1 so a TV accept always has a place
// to land — the queue never stalls. Returns the zero Position for a movie.
func Fill(ctx context.Context, lib Filler, discName string, match *naming.Result, isTV bool) Position {
	if !isTV {
		return Position{}
	}
	seasonHint, episodeHint := naming.ParseSeasonEpisode(discName)

	libSeason, libEpisode := 0, 0
	if lib != nil {
		if season, episode, ok := lib.NextUp(ctx, SeriesName(discName, match), matchProvider(match), matchID(match), seasonHint); ok && naming.Searchable(SeriesName(discName, match)) {
			libSeason, libEpisode = season, episode
		}
	}

	season := seasonHint
	if season <= 0 {
		season = libSeason
	}
	if season <= 0 {
		season = 1
	}

	episode := episodeHint
	if episode <= 0 {
		episode = libEpisode
	}
	if episode <= 0 {
		episode = 1
	}

	return Position{Season: season, Episode: episode}
}

// Suggest resolves the search-suggestion shape: an explicit episode marker
// wins; otherwise continue after the library's highest episode. Unlike Fill
// it does not floor: a suggestion with nothing to base it on reports
// ok=false instead of inventing S01E01 — a modal suggestion for an unknown
// show is noise.
func Suggest(ctx context.Context, lib Filler, discName string, match *naming.Result) (Position, bool) {
	seasonHint, episodeHint := naming.ParseSeasonEpisode(discName)
	if episodeHint > 0 {
		return Position{Season: seasonHint, Episode: episodeHint}, true
	}
	if lib == nil {
		return Position{}, false
	}
	series := SeriesName(discName, match)
	if !naming.Searchable(series) {
		return Position{}, false
	}
	season, episode, ok := lib.NextUp(ctx, series, matchProvider(match), matchID(match), seasonHint)
	return Position{Season: season, Episode: episode}, ok
}

// NextUp resolves the drive-card "up next" line: pure library continuation
// (disc markers are ignored beyond the season hint), ok=false when the
// library has no history for the series.
func NextUp(ctx context.Context, lib Filler, discName string, match *naming.Result) (Position, bool) {
	if lib == nil {
		return Position{}, false
	}
	series := SeriesName(discName, match)
	if !naming.Searchable(series) {
		return Position{}, false
	}
	hint, _ := naming.ParseSeasonEpisode(discName)
	season, episode, ok := lib.NextUp(ctx, series, matchProvider(match), matchID(match), hint)
	return Position{Season: season, Episode: episode}, ok
}

func matchProvider(match *naming.Result) string {
	if match == nil {
		return ""
	}
	return match.Provider
}

func matchID(match *naming.Result) string {
	if match == nil {
		return ""
	}
	return match.MatchID()
}
