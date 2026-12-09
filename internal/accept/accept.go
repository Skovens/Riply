// Package accept owns the whole Accept (a rip) state machine: queueing an
// accept while the rip still runs (Queued accept), executing it when the
// rip completes, accepting a single title, and undoing a queued accept.
// Before this module, the pipeline had four surfaces — the executor, a
// queued-execute copy inside the rip-completion goroutine, the accept HTTP
// shell, and accept-title which bypassed the executor entirely — and the
// #98 class of bug hid in the copies. All of it now lives behind one
// interface; HTTP handlers are thin shells that decode a Request and map
// outcomes to status codes.
//
// Locking: the coordinator serialises accepts on a session with that
// session's AcceptMu (the same discipline the executor always enforced, so
// two accepts cannot race over the rip directory or claim the same
// destination folder), and mutates session state only through
// ripressession methods.
package accept

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"time"

	"riply/internal/library"
	"riply/internal/logger"
	"riply/internal/move"
	"riply/internal/naming"
	"riply/internal/ripressession"
	"riply/internal/sse"
)

// Coordinator executes accepts against rip sessions. lib and sse may be
// nil (library history / events disabled); fillLimit and afterAccept are
// the caller's seams: the fill-limit policy reads live config and probes
// the filesystem, and auto-eject is drive-lifecycle business, neither of
// which belongs inside the accept state machine.
type Coordinator struct {
	ctx         context.Context
	lib         *library.Store
	sse         *sse.Manager
	fillLimit   func(drivePath, destRoot, ripDir string) error
	afterAccept func(drivePath, discName string)
}

// NewCoordinator wires a coordinator. ctx is the long-lived server context
// used for library writes.
func NewCoordinator(ctx context.Context, lib *library.Store, sseMgr *sse.Manager,
	fillLimit func(drivePath, destRoot, ripDir string) error,
	afterAccept func(drivePath, discName string)) *Coordinator {
	return &Coordinator{ctx: ctx, lib: lib, sse: sseMgr, fillLimit: fillLimit, afterAccept: afterAccept}
}

// Handle processes an accept request against a session: a request naming a
// title replaces the stored match; while the rip runs the request is
// queued or (if already queued) replaces the queued request; on a complete
// rip it executes immediately. The HTTP shell maps Outcome to status codes
// and the sentinel errors to 400/409.
func (c *Coordinator) Handle(sess *ripressession.Session, req Request, dirs Dirs) (Outcome, *move.MoveResult, error) {
	if req.Title != "" {
		m := req.Result()
		sess.SetMatch(&m)
	}

	match := sess.CurrentMatch()
	if match == nil {
		return OutcomeExecuted, nil, ErrNoNamingSuggestion
	}

	switch sess.Status() {
	case ripressession.StateAccepted:
		return OutcomeExecuted, nil, ErrAlreadyAccepted
	case ripressession.StateError:
		return OutcomeExecuted, nil, ErrRipFailed
	case ripressession.StateQueued:
		// A second accept while the rip is still running must update the
		// queued request, not move files out from under the ripper.
		if req.Title != "" {
			sess.UpdateQueuedAccept(&ripressession.PendingAccept{
				Match:   sess.CurrentMatch(),
				Season:  req.TvSeason,
				Episode: req.TvEpisode,
			})
		}
		return OutcomeUpdated, nil, nil
	case ripressession.StateRipping:
		sess.QueueAccept(&ripressession.PendingAccept{
			Match:   sess.CurrentMatch(),
			Season:  req.TvSeason,
			Episode: req.TvEpisode,
		})
		return OutcomeQueued, nil, nil
	}

	// session state is complete — execute immediately. Clear any pending
	// accept first, then snapshot the session: a queued request that raced
	// the completion is superseded by this explicit accept.
	sess.ClearPendingAccept()
	snap := sess.Snapshot()
	in := Input{
		DrivePath:       snap.DrivePath,
		DiscName:        snap.DiscName,
		DiscHash:        snap.DiscHash,
		RipDir:          snap.OutputDir,
		Match:           match,
		ClassifiedType:  snap.MediaType,
		RequestIsTV:     req.IsTV,
		OverrideSeason:  req.TvSeason,
		OverrideEpisode: req.TvEpisode,
		MoviesDir:       dirs.MoviesDir,
		TVDir:           dirs.TVDir,
	}

	logger.Info("Rip accepted", "id", sess.ID, "title", match.Title, "year", match.Year)

	result, err := c.Execute(sess, in)
	return OutcomeExecuted, result, err
}

// Execute performs one full-rip Accept (a rip): derives the effective media
// type and TV position, checks the destination fill limit, moves the rip
// output into the library, records the moved files as Ripped (title)
// entries, publishes rip_accepted and auto-ejects via the caller's hook.
// It takes the session's accept mutex itself so callers cannot forget the
// serialisation that keeps two accepts from racing over the rip directory
// or the destination folder.
//
// On success the session is left Accepted with OutputPath, CompletedAt and
// (for TV) SeasonNumber/EpisodeNumber set. A fill-limit failure or a failed
// move leaves the session state untouched, with nothing recorded.
func (c *Coordinator) Execute(sess *ripressession.Session, in Input) (*move.MoveResult, error) {
	acceptMu := sess.AcceptMu()
	acceptMu.Lock()
	defer acceptMu.Unlock()

	// N1: TV when the request says TV, the match is TV, or the request
	// carries an explicit season.
	isTV := in.RequestIsTV || in.Match.IsTV || in.OverrideSeason > 0
	tvSeason, tvEpisode := sess.EffectivePosition(in.OverrideSeason, in.OverrideEpisode, isTV)

	destRoot := in.MoviesDir
	if tvSeason > 0 {
		destRoot = in.TVDir
	}
	if err := c.fillLimit(in.DrivePath, destRoot, in.RipDir); err != nil {
		return nil, FillLimitError{err}
	}

	result, err := move.Move(in.RipDir, in.MoviesDir, in.TVDir, in.Match.Title, strconv.Itoa(in.Match.Year), tvSeason, tvEpisode)
	if err != nil {
		failed := 0
		if result != nil {
			failed = result.FailedExtras
		}
		logger.Error("Move failed", "title", in.Match.Title, "failed_extras", failed, "error", err)
		return nil, err
	}

	sess.MarkAccepted(result.Destination, tvSeason, tvEpisode)

	// Record the moved files as Ripped (title) entries before the event so
	// SSE consumers reading the library see the Accept complete.
	movedAt := time.Now().UTC().Format(time.RFC3339)
	base := library.Entry{
		DiscName:   in.DiscName,
		DiscHash:   in.DiscHash,
		Title:      in.Match.Title,
		Year:       in.Match.Year,
		Provider:   in.Match.Provider,
		ProviderID: in.Match.MatchID(),
		TMDBID:     in.Match.ID,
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
			c.recordEntry(e)
		}
	} else {
		e := base
		e.OutputPath = result.MainFile
		e.MediaType = ripMediaType(tvSeason, naming.ResolveMediaType(in.ClassifiedType, in.Match))
		e.Season = tvSeason
		e.Episode = tvEpisode
		c.recordEntry(e)
	}

	logger.Info("Moved to", "destination", result.Destination, "media_type", naming.ResolveMediaType(in.ClassifiedType, in.Match), "season", tvSeason, "episode", tvEpisode)

	c.publish(sse.Event{
		Type:    "rip_accepted",
		Drive:   in.DrivePath,
		Message: fmt.Sprintf("Moved to %s", result.Destination),
	})
	c.afterAccept(in.DrivePath, in.DiscName)

	return result, nil
}

// ExecuteQueued auto-executes a queued accept from the rip-completion
// goroutine. The fill-limit surface here is the session itself (no HTTP
// caller to answer): a blocked move marks the session errored and the
// caller skips its completion bookkeeping. A failed move leaves the state
// untouched and the caller proceeds exactly as if no queued accept had
// existed. Returns nil,nil when nothing was queued.
func (c *Coordinator) ExecuteQueued(sess *ripressession.Session, dirs Dirs) (*move.MoveResult, error) {
	pa, ok := sess.TakeQueuedAccept()
	if !ok {
		return nil, nil
	}
	snap := sess.Snapshot()
	in := Input{
		DrivePath:       snap.DrivePath,
		DiscName:        snap.DiscName,
		DiscHash:        snap.DiscHash,
		RipDir:          snap.OutputDir,
		Match:           pa.Match,
		ClassifiedType:  snap.MediaType,
		RequestIsTV:     false, // the queued match already carries the request's IsTV
		OverrideSeason:  pa.Season,
		OverrideEpisode: pa.Episode,
		MoviesDir:       dirs.MoviesDir,
		TVDir:           dirs.TVDir,
	}
	logger.Info("Auto-executing queued accept", "id", sess.ID, "title", pa.Match.Title, "year", pa.Match.Year)

	result, err := c.Execute(sess, in)
	if err != nil {
		var fle FillLimitError
		if errors.As(err, &fle) {
			sess.Fail(fle.Error())
		}
	}
	return result, err
}

// ExecuteTitle accepts a single title from a multi-title rip: fill limit,
// move exactly the selected title's source file (MoveTitleFile never
// re-picks by name/size heuristics), record it as a Ripped (title) entry,
// and auto-eject when this was the last pending title.
//
// Mirroring the previous handler's contract: a fill-limit failure leaves
// the title row marked "accepting" (the caller answers 507 and the row is
// retried), a failed move marks the row errored, and the session is marked
// accepted once every title has landed.
func (c *Coordinator) ExecuteTitle(sess *ripressession.Session, req TitleRequest, dirs Dirs) (*move.MoveTitlesResult, error) {
	idx, title, err := sess.FindPendingTitle(req.Index, req.TitleName)
	if err != nil {
		return nil, err
	}

	year := req.Year
	if year == 0 {
		year = title.Year
	}
	if req.Match != nil {
		sess.AdoptTitleMatch(idx, req.Match)
	}

	// Snapshot session-derived context before the executor locks anything:
	// config dirs are snapshotted by the caller, session fields here.
	snap := sess.Snapshot()
	var entryProvider, entryMatchID string
	var entryTMDBID int
	if title.Match != nil {
		entryProvider = title.Match.Provider
		entryMatchID = title.Match.MatchID()
		entryTMDBID = title.Match.ID
	}
	if entryMatchID == "" && snap.Match != nil {
		entryProvider = snap.Match.Provider
		entryMatchID = snap.Match.MatchID()
		entryTMDBID = snap.Match.ID
	}

	sess.BeginTitle(idx)
	logger.Info("Accepting title", "title", req.TitleName, "rip_id", sess.ID)

	// Serialise against concurrent accepts on this session (see Execute).
	acceptMu := sess.AcceptMu()
	acceptMu.Lock()
	defer acceptMu.Unlock()

	// Move exactly the selected title's source file.
	destRoot := dirs.MoviesDir
	if req.TvSeason > 0 {
		destRoot = dirs.TVDir
	}
	if err := c.fillLimit(sess.DrivePath, destRoot, snap.OutputDir); err != nil {
		return nil, FillLimitError{err}
	}
	result, err := move.MoveTitleFile(snap.OutputDir, dirs.MoviesDir, dirs.TVDir, title.AcceptedName, year, title.SourceFile, title.IsMainFile, req.TvSeason, req.TvEpisode)
	if err != nil {
		logger.Error("Move failed", "title", req.TitleName, "error", err)
		sess.TitleFailed(idx, err.Error())
		return nil, err
	}

	allAccepted := sess.TitleAccepted(idx, result.Dest)

	recordTitle := title.AcceptedName
	if recordTitle == "" {
		recordTitle = req.TitleName
	}
	mediaType := "movie"
	if req.TvSeason > 0 {
		mediaType = "tv"
	}
	c.recordEntry(library.Entry{
		OutputPath: result.Dest,
		DiscName:   snap.DiscName,
		DiscHash:   snap.DiscHash,
		Title:      recordTitle,
		Year:       year,
		MediaType:  mediaType,
		Season:     req.TvSeason,
		Episode:    req.TvEpisode,
		Provider:   entryProvider,
		ProviderID: entryMatchID,
		TMDBID:     entryTMDBID,
		MovedAt:    time.Now().UTC().Format(time.RFC3339),
	})

	logger.Info("Moved title to", "destination", result.Dest)
	if allAccepted {
		c.afterAccept(sess.DrivePath, snap.DiscName)
	}

	return result, nil
}

// UndoQueued cancels a queued accept for a rip that is still in progress.
// ErrNoQueuedAccept (409 in the shell) when there is nothing to undo.
func (c *Coordinator) UndoQueued(sess *ripressession.Session) error {
	if !sess.UndoQueuedAccept() {
		return ErrNoQueuedAccept
	}
	logger.Info("Undo accept", "id", sess.ID, "message", "queued accept cancelled")
	return nil
}

// recordEntry persists one moved file. Recording failures are logged and
// never fail the accept.
func (c *Coordinator) recordEntry(e library.Entry) {
	if c.lib == nil {
		logger.Debug("Library history disabled", "title", e.Title)
		return
	}
	e.Source = "rip"
	if e.CreatedAt == "" {
		e.CreatedAt = time.Now().UTC().Format(time.RFC3339)
	}
	// Store an absolute path: Scan records absolute paths and detects
	// vanished files by prefix against the absolute movies_dir, so a
	// relative movies_dir would otherwise leave rip entries that can never
	// be flagged missing.
	if abs, err := filepath.Abs(e.OutputPath); err == nil {
		e.OutputPath = abs
	}
	if err := c.lib.Add(c.ctx, e); err != nil {
		logger.Warn("Failed to record library entry", "title", e.Title, "path", e.OutputPath, "error", err)
	}
}

// publish is a nil-safe SSE publish.
func (c *Coordinator) publish(ev sse.Event) {
	if c.sse == nil {
		return
	}
	c.sse.Publish(ev)
}

// ripMediaType maps a season number and classified media type to the
// library media_type: TV when either marks it as such, movie otherwise.
func ripMediaType(season int, mediaType string) string {
	if season > 0 || mediaType == "tv" {
		return "tv"
	}
	return "movie"
}
