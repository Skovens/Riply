package api

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"riply/internal/library"
	"riply/internal/logger"
	"riply/internal/move"
	"riply/internal/naming"
	"riply/internal/sse"
)

// acceptInput carries the context a caller resolves before handing an
// Accept (a rip) to acceptRip. Everything is snapshotted under s.mu by the
// caller — config dirs, the match, the session's classified media type — so
// the executor never races a concurrent config PUT or rip completion, and
// its own locking stays confined to the session state it writes.
type acceptInput struct {
	drivePath       string
	discName        string
	discHash        string
	ripDir          string
	match           *naming.Result // non-nil: the Accept moves under this match
	classifiedType  string         // session.MediaType as classified after the rip
	requestIsTV     bool           // the accept request explicitly says TV
	overrideSeason  int            // explicit position from the accept request; 0 = unspecified
	overrideEpisode int
	moviesDir       string
	tvDir           string
}

// fillLimitError marks a blocked fill-limit check. The shells use it to pick
// their failure surface: the HTTP shell answers 507, the queued
// auto-execute marks the session StateError and skips completion
// bookkeeping. Any other error from acceptRip is a failed move.
type fillLimitError struct{ err error }

func (e fillLimitError) Error() string { return e.err.Error() }
func (e fillLimitError) Unwrap() error { return e.err }

// acceptRip performs one Accept (a rip): derives the effective media type
// and TV position, checks the destination fill limit, moves the rip output
// into the library, records the moved files as Ripped (title) entries,
// publishes rip_accepted and auto-ejects when configured. It takes the
// session's acceptMu itself so callers cannot forget the serialisation that
// keeps two accepts from racing over the rip directory or the destination
// folder.
//
// On success the session is left StateAccepted with OutputPath, CompletedAt
// and (for TV) SeasonNumber/EpisodeNumber set. A fill-limit failure leaves
// the session state untouched (the queued shell marks it StateError); a
// failed move likewise leaves the state untouched, with nothing recorded.
func (s *Server) acceptRip(sess *RipSession, in acceptInput) (*move.MoveResult, error) {
	acceptMu := sess.acceptLock()
	acceptMu.Lock()
	defer acceptMu.Unlock()

	// N1: TV when the request says TV, the match is TV, or the request
	// carries an explicit season. An explicit request position overrides
	// the value classified/autofilled during the rip; positions floor at 1
	// because a single-episode disc can fool classifyRip's size heuristic
	// into "movie" and season/episode 0 never names a real file.
	//
	// The queued auto-execute passes requestIsTV=false: the IsTV of the
	// request it queued is already folded into the match (the accept
	// handler replaces session.Match from the request body), and its
	// explicit season arrives in overrideSeason. That reproduces what each
	// copy enforced before the unification.
	effectiveTV := in.requestIsTV || in.match.IsTV || in.overrideSeason > 0

	s.mu.Lock()
	tvSeason, tvEpisode := 0, 0
	if effectiveTV {
		tvSeason = in.overrideSeason
		if tvSeason <= 0 {
			tvSeason = sess.SeasonNumber
		}
		if tvSeason <= 0 {
			tvSeason = 1
		}
		tvEpisode = in.overrideEpisode
		if tvEpisode <= 0 {
			tvEpisode = sess.EpisodeNumber
		}
		if tvEpisode <= 0 {
			tvEpisode = 1
		}
		sess.SeasonNumber = tvSeason
		sess.EpisodeNumber = tvEpisode
	}
	destRoot := in.moviesDir
	if tvSeason > 0 {
		destRoot = in.tvDir
	}
	s.mu.Unlock()

	if err := s.checkMoveFillLimit(in.drivePath, destRoot, in.ripDir); err != nil {
		return nil, fillLimitError{err}
	}

	result, err := move.Move(in.ripDir, in.moviesDir, in.tvDir, in.match.Title, strconv.Itoa(in.match.Year), tvSeason, tvEpisode)
	if err != nil {
		failed := 0
		if result != nil {
			failed = result.FailedExtras
		}
		logger.Error("Move failed", "title", in.match.Title, "failed_extras", failed, "error", err)
		return nil, err
	}

	s.mu.Lock()
	sess.State = string(StateAccepted)
	sess.OutputPath = result.Destination
	sess.CompletedAt = time.Now()
	s.mu.Unlock()

	// Record the moved files as Ripped (title) entries before the event so
	// SSE consumers reading the library see the Accept complete.
	movedAt := time.Now().UTC().Format(time.RFC3339)
	base := library.Entry{
		DiscName:   in.discName,
		DiscHash:   in.discHash,
		Title:      in.match.Title,
		Year:       in.match.Year,
		Provider:   in.match.Provider,
		ProviderID: in.match.MatchID(),
		TMDBID:     in.match.ID,
		MovedAt:    movedAt,
	}
	if len(result.Episodes) > 0 {
		// N1: a TV move landed one file per episode; record each so the
		// series next-up advances over all of them.
		for _, me := range result.Episodes {
			e := base
			e.OutputPath = me.Path
			e.MediaType = "tv"
			e.Season = tvSeason
			e.Episode = me.Episode
			s.recordRipEntry(e)
		}
	} else {
		e := base
		e.OutputPath = result.MainFile
		e.MediaType = ripMediaType(tvSeason, resolveMediaType(in.classifiedType, in.match))
		e.Season = tvSeason
		e.Episode = tvEpisode
		s.recordRipEntry(e)
	}

	logger.Info("Moved to", "destination", result.Destination, "media_type", resolveMediaType(in.classifiedType, in.match), "season", tvSeason, "episode", tvEpisode)

	s.sseMgr.Publish(sse.Event{
		Type:    "rip_accepted",
		Drive:   in.drivePath,
		Message: fmt.Sprintf("Moved to %s", result.Destination),
	})
	s.maybeAutoEject(in.drivePath, in.discName)

	return result, nil
}

// mapAcceptError answers an HTTP error for an acceptRip failure: 507 when
// the fill limit blocked the move, 500 for a failed move.
func mapAcceptError(w http.ResponseWriter, err error) {
	var fle fillLimitError
	if errors.As(err, &fle) {
		http.Error(w, err.Error(), http.StatusInsufficientStorage)
		return
	}
	http.Error(w, err.Error(), http.StatusInternalServerError)
}
