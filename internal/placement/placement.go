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
	"strings"

	"riply/internal/library"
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

// Estimate is the Episode estimate (cluster) (GLOSSARY.md): the disc's own
// answer to "how many episodes are on me, and which are extras?". The rip
// dir's .mkv file sizes are clustered — the byte-dominant group of
// similar-sized titles counts as the episodes, everything else is an
// extra — and the count is the group's membership. ok=false when the
// directory is empty, unreadable, or holds no .mkv files.
func Estimate(outDir string) (count int, ok bool) {
	sizes, ok := dirSizes(outDir)
	if !ok {
		return 0, false
	}
	return EstimateSizes(sizes)
}

// Partition is THE Episode estimate (cluster) — the one rule, both sources
// (GLOSSARY.md): group the sizes around each candidate reference (every
// size within ±25% of the reference is a member) and pick the group with
// the largest total size — the byte-dominant group. It returns the input
// indices of the group (episodes) and of everything else (extras), both in
// input order. cap truncates the episodes to their first cap members
// (cap ≤ 0 → all members); the truncated members become extras, behind the
// natural extras — the cap the Placement decision supplies.
//
// Byte-dominance is the fix for the whole-disc trap: MakeMKV lists an
// "everything" title larger than any single episode (captured: Firefly
// disc 1 — episodes 8.3/8.4/8.7 GB plus an 18.2 GB whole-disc title), so
// "within 25% of the largest" would take the joined title as the reference
// and see one member. The episode group wins on bytes (3×8.4 GB > 18.2 GB)
// while a movie-with-extras disc still picks the feature (one 8 GB title
// outweighs three 100 MB extras), and a lone joined title over equal
// episodes keeps counting the episodes.
//
// Every consumer of the rule goes through Partition — nothing re-derives
// the cluster (the move consumed a stale copy once; the cross-check tests
// pin both callers to the same answer).
func Partition(sizes []int64, cap int) (episodes, extras []int) {
	if len(sizes) == 0 {
		return nil, nil
	}
	// ±25% of the reference both ways: 4s ≥ 3·ref and 4·ref ≥ 3s in
	// integers, so an int64 disc size never truncates through a float and
	// the rule stays exact.
	best, bestTotal := -1, int64(0)
	for refIdx, ref := range sizes {
		members, total := 0, int64(0)
		for _, s := range sizes {
			if 4*s >= 3*ref && 4*ref >= 3*s {
				members++
				total += s
			}
		}
		if total > bestTotal {
			best, bestTotal = refIdx, total
		}
	}
	ref := sizes[best]
	for i, s := range sizes {
		if 4*s >= 3*ref && 4*ref >= 3*s {
			episodes = append(episodes, i)
		} else {
			extras = append(extras, i)
		}
	}
	if cap > 0 && cap < len(episodes) {
		extras = append(append([]int{}, episodes[cap:]...), extras...)
		episodes = episodes[:cap]
	}
	return episodes, extras
}

// EstimateSizes is the Episode estimate (cluster) count over
// already-read title sizes — Partition with no cap. Sizes may carry any
// unit as long as every entry uses the same one — the rule is relative.
// ok=false with no sizes (an empty dir or a scan that found no titles),
// the same answer Partition's empty input produces.
func EstimateSizes(sizes []int64) (count int, ok bool) {
	if len(sizes) == 0 {
		return 0, false
	}
	episodes, _ := Partition(sizes, 0)
	return len(episodes), true
}

// dirSizes reads the rip dir's .mkv sizes in bytes, one entry per file;
// ok=false when the directory is unreadable or holds no .mkv files.
func dirSizes(outDir string) ([]int64, bool) {
	entries, err := os.ReadDir(outDir)
	if err != nil {
		return nil, false
	}
	var sizes []int64
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(strings.ToLower(e.Name()), ".mkv") {
			info, err := e.Info()
			if err == nil {
				sizes = append(sizes, info.Size())
			}
		}
	}
	return sizes, len(sizes) > 0
}

// cluster scans the rip dir once for .mkv sizes and clusters them: every
// title within 25% of the largest (size ≥ 75% of largest) is an episode,
// everything smaller an extra. It returns the member count and the
// cluster's representative size (the largest title's, in MB — Classify's
// second-return evidence, ripcycle's mkvStats). ok=false when the
// directory is empty, unreadable, or holds no .mkv files.
func cluster(outDir string) (count int, largest float64, ok bool) {
	byteSizes, ok := dirSizes(outDir)
	if !ok {
		return 0, 0, false
	}
	count, ok = EstimateSizes(byteSizes)
	if !ok {
		return 0, 0, false
	}
	for _, s := range byteSizes {
		if mb := float64(s) / 1024 / 1024; mb > largest {
			largest = mb
		}
	}
	return count, largest, true
}

// IsTVCluster is THE "cluster >= 2 means TV" rule: a cluster of 2 or
// more similarly-sized titles means TV; 0/1 is indistinguishable from
// a movie. Every kind-from-cluster decision goes through here —
// Classify, the View's estimate gate — so the threshold lives once.
func IsTVCluster(count int) bool { return count >= 2 }

// Classify re-bases the raw file-size guess on the Episode estimate
// (cluster): a cluster of 2 or more similarly-sized titles means TV, a
// cluster of 1 (or nothing) falls back to the movie floor — a
// single-episode disc is indistinguishable from a movie by size, which is
// why the guess is only an input to Resolve, never the answer. The second
// return is the cluster's representative size (the largest title's), in
// MB; 0 when the guess is unknown. Callers hold it as the size evidence
// (ripcycle's mkvStats), so it stays.
func Classify(outDir string) (Guess, float64) {
	count, largest, ok := cluster(outDir)
	if !ok {
		return GuessUnknown, 0
	}
	if IsTVCluster(count) {
		return GuessTV, largest
	}
	return GuessMovie, largest
}

// resolve ranks the naming match and the request signal over the file-size
// guess: an explicit request signal (the user forced TV or picked a
// season) wins over the naming match, the naming match is authoritative
// over the size guess, and an unknown guess floors to Movie —
// unidentified content still lands in the Movies folder so the accept
// queue never stalls.
func resolve(guess Guess, match *naming.Result, requestIsTV bool, overrideSeason int) Kind {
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
	return resolve(GuessUnknown, nil, false, season)
}

// KindFor answers the drive card's media-type preview: what kind does this
// naming match imply? It is the one-question seam for callers that hold a
// match and need only the kind — the rest of the trust order (request
// signal, library history, floors) is irrelevant there, so the full Decide
// is not invoked for a preview. A nil match floors to Movie, like every
// unidentifiable answer.
func KindFor(match *naming.Result) Kind {
	return resolve(GuessUnknown, match, false, 0)
}

// Request is the explicit signal an accept carries: what the user (or a
// queued request) asked for, before any authority ranking. Zero values mean
// "not specified".
type Request struct {
	IsTV    bool
	Season  int
	Episode int
	// Count is how many episodes the user says this disc holds
	// (GLOSSARY.md: Anchor (first episode) — the count the Episode
	// estimate pre-fills). 0 = unspecified.
	Count int
}

// Decision is the resolved Placement decision: where the content lands and,
// for TV, at which season/episode. Resolved once per rip and stored on the
// rip session record; an accept carrying an explicit request re-resolves
// through Decide and the stored answer is replaced.
type Decision struct {
	Kind    Kind
	Season  int
	Episode int
	// Count is the episode count the decision carries for TV: the
	// request's count wins, else the previous decision's, else 0 —
	// placement never invents one (the estimate is the UI's pre-fill, not
	// a decision input). 0 for a movie.
	Count int
}

// Decide resolves the Placement decision in one call from all its inputs:
// the file-size guess, the naming match, the explicit request signal, the
// previously resolved decision, and the library history for what nothing
// else specified. The trust order: the request signal wins over the naming
// match, the match is authoritative over the guess, the library history
// (with the disc's own episode marker) fills in what is missing, and
// everything floors at season 1 / episode 1 — the accept queue never
// stalls. Dimensions the request leaves unspecified keep the previous
// decision's answer; with nothing specified and nothing stored, the
// library autofills the position.
func Decide(ctx context.Context, lib Filler, discName string, guess Guess, match *naming.Result, req Request, prev Decision) Decision {
	kind := resolve(guess, match, req.IsTV, req.Season)
	if kind != TV {
		return Decision{Kind: kind}
	}
	season := req.Season
	if season <= 0 {
		season = prev.Season
	}
	episode := req.Episode
	if episode <= 0 {
		episode = prev.Episode
	}
	// Count threads like the position dimensions: the request's count
	// wins, else the stored decision's, else 0 — no invented count.
	count := req.Count
	if count <= 0 {
		count = prev.Count
	}
	if season <= 0 && episode <= 0 {
		pos := fill(ctx, lib, discName, match, true)
		return Decision{Kind: kind, Season: pos.Season, Episode: pos.Episode, Count: count}
	}
	if season <= 0 {
		season = 1
	}
	if episode <= 0 {
		episode = 1
	}
	return Decision{Kind: kind, Season: season, Episode: episode, Count: count}
}

// Position is a resolved TV position.
type Position struct {
	Season  int
	Episode int
}

// Filler is the library history placement consults: the next unseen episode
// of a series. A seasonHint of 0 means "highest season with history" (the
// library's own semantics). library.Store satisfies this; tests use a fake.
//
// A non-nil err is an infrastructure failure, not "no history" (ADR-0012):
// every consumer treats it exactly as ok=false — the queue never stalls
// (ADR-0001) — the difference is only that the store logged the fault.
type Filler interface {
	NextUp(ctx context.Context, series, provider, providerID string, seasonHint int) (season, episode int, ok bool, err error)
}

// LibraryFiller adapts the library store to the Filler interface — the one
// conversion site for the "library history disabled" mode. A nil store
// returns a nil Filler: a typed nil *library.Store inside a non-nil
// interface would defeat fill's nil check and call NextUp on a nil
// receiver. Callers hold the concrete store, so they convert through here.
func LibraryFiller(lib *library.Store) Filler {
	if lib == nil {
		return nil
	}
	return lib
}

// SeriesName derives the series title for library lookups: the naming
// match's title when present, otherwise parsed from the disc name.
func SeriesName(discName string, match *naming.Result) string {
	if match != nil {
		return match.Title
	}
	return naming.ParseSeriesTitle(discName)
}

// fill resolves the position for a full-rip Accept (the queued/autofill
// shape): an explicit episode marker on the disc wins over library history,
// and both season and episode floor at 1 so a TV accept always has a place
// to land — the queue never stalls. Returns the zero Position for a movie.
func fill(ctx context.Context, lib Filler, discName string, match *naming.Result, isTV bool) Position {
	if !isTV {
		return Position{}
	}
	seasonHint, episodeHint := naming.ParseSeasonEpisode(discName)

	libSeason, libEpisode := 0, 0
	if lib != nil {
		if season, episode, ok, err := lib.NextUp(ctx, SeriesName(discName, match), matchProvider(match), matchID(match), seasonHint); err == nil && ok && naming.Searchable(SeriesName(discName, match)) {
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

// Basis records what drove a suggestion: the disc's own episode marker, or
// the library's continuation of the disc's series.
type Basis int

const (
	// BasisMarker: the disc label carries an explicit SxxEyy marker and it
	// decided the position outright.
	BasisMarker Basis = iota
	// BasisLibrary: the library's continuation decided the position.
	BasisLibrary
)

// Suggestion is the drive-card suggestion (GLOSSARY.md: Suggestion
// disposition): one position plus what decided it. Resolved once per disc
// in the View's read projection.
type Suggestion struct {
	Basis    Basis
	Position Position
}

// Suggest resolves the drive-card suggestion: an explicit episode marker on
// the disc wins (BasisMarker — the Placement trust order's explicit signal);
// otherwise the library continues the disc's series (BasisLibrary). A
// season-only marker feeds the season hint but the library still picks the
// episode, so it reports BasisLibrary. Unlike fill it does not floor: a
// suggestion with nothing to base it on reports ok=false instead of
// inventing S01E01 — a suggestion for an unknown show is noise.
func Suggest(ctx context.Context, lib Filler, discName string, match *naming.Result) (Suggestion, bool) {
	return SuggestReserved(ctx, lib, discName, match, nil)
}

// Reservation is a position another drive or in-flight rip already claims
// for the same series (its Anchor, or a TV rip's stored Plan). A
// reservation reserves Count episodes starting at Position — Count 0
// reserves exactly one. Source identifies the claiming drive/session so a
// drive's own reservation never offsets its own suggestion. Manual
// matches (identity-light, ADR-0024) never reserve or consume.
type Reservation struct {
	Source   string
	Provider string
	ExtID    string
	Title    string
	Year     int
	Position Position
	Count    int
}

// SuggestReserved is Suggest offset by in-flight reservations: after the
// landed library continuation, the first unclaimed position is the max
// reservation end + 1 in the same season. Reservations never roll a
// season. With no landed history a reservation alone is a basis.
func SuggestReserved(ctx context.Context, lib Filler, discName string, match *naming.Result, reservations []Reservation) (Suggestion, bool) {
	seasonHint, episodeHint := naming.ParseSeasonEpisode(discName)
	if episodeHint > 0 {
		return Suggestion{Basis: BasisMarker, Position: Position{Season: seasonHint, Episode: episodeHint}}, true
	}
	series := SeriesName(discName, match)
	if !naming.Searchable(series) {
		return Suggestion{}, false
	}
	var season, episode int
	ok := false
	if lib != nil {
		if s, e, has, err := lib.NextUp(ctx, series, matchProvider(match), matchID(match), seasonHint); err == nil && has {
			season, episode, ok = s, e, true
		}
	}
	// Offset by reservations for this series. Without landed history the
	// reservation's own season is the basis; with it, only same-season
	// reservations push the episode forward.
	for _, r := range reservations {
		if !reservationMatches(match, r) || r.Position.Season <= 0 || r.Position.Episode <= 0 {
			continue
		}
		if ok && r.Position.Season != season {
			continue
		}
		end := r.Position.Episode + max(r.Count, 1) - 1
		if !ok || end+1 > episode {
			season, episode, ok = r.Position.Season, end+1, true
		}
	}
	return Suggestion{Basis: BasisLibrary, Position: Position{Season: season, Episode: episode}}, ok
}

func reservationMatches(match *naming.Result, r Reservation) bool {
	if match == nil || match.Provider == "manual" || r.Provider == "manual" {
		return false
	}
	if id := match.MatchID(); id != "" && r.ExtID != "" {
		return id == r.ExtID && (match.Provider == "" || r.Provider == "" || match.Provider == r.Provider)
	}
	return r.Title != "" && strings.EqualFold(strings.TrimSpace(r.Title), strings.TrimSpace(match.Title)) &&
		(match.Year == 0 || r.Year == 0 || match.Year == r.Year)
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
