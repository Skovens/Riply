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
// Locking: the coordinator serialises accepts on a session through that
// session's WithAcceptLock (the same discipline the executor always
// enforced, so two accepts cannot race over the rip directory or claim the
// same destination folder), and mutates session state only through
// ripressession methods.
package accept

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"time"

	"riply/internal/library"
	"riply/internal/logger"
	"riply/internal/move"
	"riply/internal/placement"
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

	// transfers tracks the in-flight Transfer per session so the HTTP shell
	// can cancel it (POST /cancel-transfer). An evicted runtime registry —
	// entries are removed when the Transfer ends — with no ordering
	// invariant. Session identity itself is not re-derived here: the
	// accept serialisation lives on the record (Session.WithAcceptLock).
	mu        sync.Mutex
	transfers map[*ripressession.Session]*transferHandle
}

// transferHandle is one in-flight Transfer's cancel handle plus the state
// the progress publisher needs to compute speed. The cancel func is read
// from any goroutine; the byte bookkeeping is owned by the mover.
type transferHandle struct {
	cancel    context.CancelFunc
	lastSent  time.Time
	lastBytes int64
}

// NewCoordinator wires a coordinator. ctx is the long-lived server context
// used for library writes.
func NewCoordinator(ctx context.Context, lib *library.Store, sseMgr *sse.Manager,
	fillLimit func(drivePath, destRoot, ripDir string) error,
	afterAccept func(drivePath, discName string)) *Coordinator {
	return &Coordinator{
		ctx:         ctx,
		lib:         lib,
		sse:         sseMgr,
		fillLimit:   fillLimit,
		afterAccept: afterAccept,
		transfers:   make(map[*ripressession.Session]*transferHandle),
	}
}

// Handle processes an accept request against a session: a request naming a
// title replaces the stored match; while the rip runs the request is
// queued or (if already queued) replaces the queued request; on a complete
// rip it executes immediately. The contract is "err decides": a non-nil
// error is the answer and the outcome is ignored; with err == nil the
// outcome (Queued/Updated/Executed) and the result are the whole answer,
// mapped to a Reply in one place (ripcycle's acceptOutcome, ADR-0009).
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
			sess.QueueAccept(&ripressession.PendingAccept{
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

	// session state is complete — execute immediately. One Override
	// question per session: a parked Collision hold (a title accept or a
	// previous whole-rip accept waiting on its Override answer) outranks a
	// fresh accept — refusing beats silently superseding it (see
	// GLOSSARY.md, Collision hold).
	if snap := sess.Snapshot(); snap.Collision != nil {
		return OutcomeExecuted, nil, ErrQuestionPending
	}
	// Clear any pending accept first: a queued request that raced the
	// completion is superseded by this explicit accept. Execute reads
	// everything session-derived off the record itself.
	sess.DropQueuedRequest()

	logger.Info("Rip accepted", "id", sess.ID, "title", match.Title, "year", match.Year)

	result, err := c.Execute(sess, Signals{
		IsTV:     req.IsTV,
		Season:   req.TvSeason,
		Episode:  req.TvEpisode,
		Override: req.Override,
	}, dirs)
	if err != nil {
		var ce move.CollisionError
		if errors.As(err, &ce) {
			// Execute parked the hold and published the event; the rip row
			// keeps the Override question until ResolveCollision answers it.
			return OutcomeCollision, nil, ce
		}
	}
	return OutcomeExecuted, result, err
}

// Execute performs one full-rip Accept (a rip): resolves the Placement
// decision (placement.Decide — the stored decision backs what the request
// leaves unspecified), checks the destination fill limit, moves the rip
// output into the library, records the moved files as Ripped (title)
// entries, publishes rip_accepted and auto-ejects via the caller's hook.
// It takes the session's accept mutex itself so callers cannot forget the
// serialisation that keeps two accepts from racing over the rip directory
// or the destination folder.
//
// Everything session-derived — the match, the classification, the stored
// decision, disc identity, the rip dir — is read off the record here;
// Signals carries only what the request itself said. On success the
// session is left Accepted with OutputPath and CompletedAt set, and a TV
// decision is stored back. A fill-limit failure or a failed move leaves
// the session state untouched, with nothing recorded.
func (c *Coordinator) Execute(sess *ripressession.Session, in Signals, dirs Dirs) (*move.MoveResult, error) {
	var result *move.MoveResult
	var err error
	sess.WithAcceptLock(func() {
		result, err = c.executeLocked(sess, in, dirs)
	})
	return result, err
}

func (c *Coordinator) executeLocked(sess *ripressession.Session, in Signals, dirs Dirs) (*move.MoveResult, error) {

	// The queued request is authoritative at execution time and every
	// QueueAccept is accompanied by SetMatch, so the record's match is the
	// match to move with.
	match := sess.CurrentMatch()

	// The Placement decision, resolved in one place: the request signal
	// wins, the stored decision backs the dimensions it leaves
	// unspecified, the match wins over the size guess.
	d := placement.Decide(c.ctx, c.lib, sess.DiscName,
		placement.Guess(sess.Classification()), match,
		placement.Request{IsTV: in.IsTV, Season: in.Season, Episode: in.Episode},
		sess.Plan())
	tvSeason, tvEpisode := d.Season, d.Episode
	if d.Kind == placement.TV {
		// The re-resolved answer replaces the stored one. A movie decision
		// stores nothing: it carries no position, and a movie accept leaves
		// the session's stored position untouched.
		sess.SetDecision(d, nil)
	}

	destRoot := dirs.MoviesDir
	if d.Kind == placement.TV {
		destRoot = dirs.TVDir
	}
	if err := c.fillLimit(sess.DrivePath, destRoot, sess.OutputDir); err != nil {
		return nil, FillLimitError{err}
	}

	// Transfer controls: live progress on the rip's row, cancellation via
	// POST /cancel-transfer with full rollback in the mover.
	progress, canceled := c.startTransfer(sess)
	defer c.stopTransfer(sess)
	result, err := move.Move(sess.OutputDir, dirs.MoviesDir, dirs.TVDir, match.Title, match.Year, tvSeason, tvEpisode, move.Options{
		Override: in.Override,
		Progress: progress,
		Canceled: canceled,
	})
	if err != nil {
		if c.triageCanceled(sess, err) {
			return nil, err
		}
		var ce move.CollisionError
		if errors.As(err, &ce) {
			logger.Info("Transfer blocked by existing destination", "id", sess.ID, "title", match.Title, "paths", ce.Paths)
			// Park the hold here, under the accept lock, so the
			// parked-check and the write are atomic against the other
			// accept paths. The stored request is equivalent for every
			// caller: the record's match is the match every QueueAccept
			// adopted, and the request signals arrived as Signals.
			pa := &ripressession.PendingAccept{Match: match, Season: in.Season, Episode: in.Episode}
			if herr := c.holdCollision(sess, pa, ce); herr != nil {
				return nil, herr
			}
			return nil, ce
		}
		failed := 0
		if result != nil {
			failed = result.FailedExtras
		}
		logger.Error("Move failed", "title", match.Title, "failed_extras", failed, "error", err)
		return nil, err
	}

	sess.ClearCollision()
	sess.MarkAccepted(result.Destination)

	// Record the moved files as Ripped (title) entries before the event so
	// SSE consumers reading the library see the Accept complete.
	movedAt := time.Now().UTC().Format(time.RFC3339)
	base := library.Entry{
		DiscName:   sess.DiscName,
		DiscHash:   sess.DiscHash,
		Title:      match.Title,
		Year:       match.Year,
		Provider:   match.Provider,
		ProviderID: match.MatchID(),
		TMDBID:     match.ID,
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
		e.MediaType = string(d.Kind)
		e.Season = tvSeason
		e.Episode = tvEpisode
		c.recordEntry(e)
	}

	logger.Info("Moved to", "destination", result.Destination, "media_type", string(d.Kind), "season", tvSeason, "episode", tvEpisode)

	c.publish(sse.Event{
		Type:    "rip_accepted",
		RipID:   sess.ID,
		Drive:   sess.DrivePath,
		Message: fmt.Sprintf("Moved to %s", result.Destination),
	})
	c.afterAccept(sess.DrivePath, sess.DiscName)

	return result, nil
}

// ExecuteQueued auto-executes a queued accept from the rip-completion
// goroutine. The outcome carries the decision — the caller switches on it
// once and never re-derives the error taxonomy (ADR-0005):
//
//	OutcomeNotQueued — nothing was queued; nil, nil, nil.
//	OutcomeExecuted — the accept ran; result carries the move result.
//	OutcomeCollision — held Transfer; the request stays queued with the
//	  Override question on the rip row (err is the move.CollisionError).
//	OutcomeBlocked — the fill-limit check refused and the session errored
//	  inside ExecuteQueued; the caller skips its completion bookkeeping.
//	OutcomeFailed — canceled transfer or a failed move with no state
//	  change; the queued request was dropped and completion proceeds as
//	  if no accept had existed.
func (c *Coordinator) ExecuteQueued(sess *ripressession.Session, dirs Dirs) (Outcome, *move.MoveResult, error) {
	if snap := sess.Snapshot(); snap.Collision != nil {
		// A parked Override question outranks auto-execution: the user owns
		// the request slot until they answer it (PeekQueuedRequest would
		// otherwise drop the held request as a match-less queued accept).
		// The queue never stalls on it — the question stays on the rip row
		// and completion proceeds.
		logger.Info("Queued accept deferred to a parked Override question", "id", sess.ID)
		return OutcomeNotQueued, nil, nil
	}
	pa, ok, dropped := sess.PeekQueuedRequest()
	if !ok {
		if dropped {
			logger.Warn("Dropped queued accept with no stored match", "id", sess.ID)
		}
		return OutcomeNotQueued, nil, nil
	}
	logger.Info("Auto-executing queued accept", "id", sess.ID, "title", pa.Match.Title, "year", pa.Match.Year)

	// The queued request's explicit position is the request signal; its
	// match is already the session's (every QueueAccept is accompanied by
	// SetMatch), so Execute reads it off the record.
	result, err := c.Execute(sess, Signals{Season: pa.Season, Episode: pa.Episode}, dirs)
	var ce move.CollisionError
	if errors.As(err, &ce) {
		// Hold, never stall: Execute parked the hold (the stored request is
		// the queued one) with the Override question on the rip row, while
		// the ripping queue moves on and the drive ejects (the caller's
		// hook).
		return OutcomeCollision, nil, ce
	}
	if err != nil {
		var fle FillLimitError
		if errors.As(err, &fle) {
			sess.Fail(fle.Error())
			return OutcomeBlocked, result, err
		}
		// A failed move drops the queued request, exactly as the pre-hold
		// executor did.
		sess.DropQueuedRequest()
		return OutcomeFailed, result, err
	}
	// Success: commit the request now that it ran (the queued request was
	// authoritative at execution time, so the session's match adopts it).
	sess.CommitQueued(pa)
	return OutcomeExecuted, result, nil
}

// ExecuteTitle accepts a single title from a multi-title rip: fill limit,
// move exactly the selected title's source file (MoveTitleFile never
// re-picks by name/size heuristics), record it as a Ripped (title) entry,
// and auto-eject when this was the last pending title.
//
// The outcome decides (the typed outcome union, ADR-0005): OutcomeExecuted
// on success, OutcomeCollision when the move was refused and the Collision
// hold parked on the session — the Override question renders on the
// title's row until ResolveCollision answers it. A fill-limit failure
// leaves the title row marked "accepting" (the caller answers 507 and the
// row is retried); a canceled transfer or a refused move returns the row
// to pending; a failed move marks the row errored; the session is marked
// accepted once every title has landed.
func (c *Coordinator) ExecuteTitle(sess *ripressession.Session, req TitleRequest, dirs Dirs) (Outcome, *move.MoveTitlesResult, error) {
	idx, title, err := sess.FindPendingTitle(req.Index, req.TitleName)
	if err != nil {
		return OutcomeFailed, nil, err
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
	var outcome Outcome
	var result *move.MoveTitlesResult
	var execErr error
	sess.WithAcceptLock(func() {
		// Move exactly the selected title's source file. The single signal
		// here is the request's explicit season.
		kind := placement.TitleKind(req.TvSeason)
		destRoot := dirs.MoviesDir
		if kind == placement.TV {
			destRoot = dirs.TVDir
		}
		if err := c.fillLimit(sess.DrivePath, destRoot, sess.OutputDir); err != nil {
			outcome, result, execErr = OutcomeFailed, nil, FillLimitError{err}
			return
		}
		// Transfer controls: same progress/cancel surface as a full accept.
		progress, canceled := c.startTransfer(sess)
		defer c.stopTransfer(sess)
		result, err = move.MoveTitleFile(sess.OutputDir, dirs.MoviesDir, dirs.TVDir, title.AcceptedName, year, title.SourceFile, title.IsMainFile, req.TvSeason, req.TvEpisode, move.Options{
			Override: req.Override,
			Progress: progress,
			Canceled: canceled,
		})
		if err != nil {
			if c.triageCanceled(sess, err) {
				// Nothing landed: the title row stays pending, retriable.
				sess.ResetTitle(idx)
				outcome, execErr = OutcomeFailed, err
				return
			}
			var ce move.CollisionError
			if errors.As(err, &ce) {
				// Park the Collision hold on the session: the question
				// renders on this title's row and survives a refresh, and
				// ResolveCollision answers it with the title reference the
				// hold carries. Same spine as the whole-rip paths.
				pa := &ripressession.PendingAccept{
					Match:      title.Match,
					Season:     req.TvSeason,
					Episode:    req.TvEpisode,
					TitleIndex: idx,
					TitleName:  title.SourceFile,
				}
				if herr := c.holdCollision(sess, pa, ce); herr != nil {
					sess.ResetTitle(idx)
					outcome, execErr = OutcomeFailed, herr
					return
				}
				sess.ResetTitle(idx)
				outcome, execErr = OutcomeCollision, ce
				return
			}
			logger.Error("Move failed", "title", req.TitleName, "error", err)
			sess.TitleFailed(idx, err.Error())
			outcome, execErr = OutcomeFailed, err
			return
		}

		allAccepted := sess.TitleAccepted(idx, result.Dest)

		recordTitle := title.AcceptedName
		if recordTitle == "" {
			recordTitle = req.TitleName
		}
		c.recordEntry(library.Entry{
			OutputPath: result.Dest,
			DiscName:   sess.DiscName,
			DiscHash:   sess.DiscHash,
			Title:      recordTitle,
			Year:       year,
			MediaType:  string(kind),
			Season:     req.TvSeason,
			Episode:    req.TvEpisode,
			Provider:   entryProvider,
			ProviderID: entryMatchID,
			TMDBID:     entryTMDBID,
			MovedAt:    time.Now().UTC().Format(time.RFC3339),
		})

		logger.Info("Moved title to", "destination", result.Dest)
		if allAccepted {
			c.afterAccept(sess.DrivePath, sess.DiscName)
		}

		outcome = OutcomeExecuted
	})
	return outcome, result, execErr
}

// UndoQueued cancels a queued accept for a rip that is still in progress.
// ErrNoQueuedAccept when there is nothing to undo (409 at the respond
// mapper, internal/api).
func (c *Coordinator) UndoQueued(sess *ripressession.Session) error {
	if !sess.CancelQueued() {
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

// triageCanceled handles the canceled-transfer leg of the move-error
// triage every accept path shares: it publishes transfer_canceled and
// reports whether the error was a canceled transfer. The caller resets
// whatever state the path owns (a title row, a queued request).
func (c *Coordinator) triageCanceled(sess *ripressession.Session, err error) bool {
	if !errors.Is(err, move.ErrCanceled) {
		return false
	}
	logger.Info("Transfer canceled", "id", sess.ID)
	c.publish(sse.Event{
		Type:    "transfer_canceled",
		RipID:   sess.ID,
		Drive:   sess.DrivePath,
		Message: "Transfer canceled — destination file(s) cleaned up",
	})
	return true
}

// holdCollision parks the Collision hold for a refused move and publishes
// accept_collision. One Override question per session: when a hold is
// already parked it refuses with ErrQuestionPending instead of silently
// replacing the parked question. Call it with the accept lock held, so
// the parked-check and the write are atomic against the other accept
// paths.
func (c *Coordinator) holdCollision(sess *ripressession.Session, pa *ripressession.PendingAccept, ce move.CollisionError) error {
	if snap := sess.Snapshot(); snap.Collision != nil {
		return ErrQuestionPending
	}
	sess.HoldCollision(pa, ce.Paths)
	c.publish(sse.Event{
		Type:       "accept_collision",
		RipID:      sess.ID,
		Drive:      sess.DrivePath,
		TitleIndex: pa.TitleIndex,
		TitleName:  pa.TitleName,
		Message:    "Destination file(s) already exist — override?",
	})
	return nil
}

// startTransfer registers a Transfer for the session: the cancel handle
// backs POST /cancel-transfer, and the progress callback publishes
// transfer_progress events with the speed computed between reports.
func (c *Coordinator) startTransfer(sess *ripressession.Session) (progress func(done, total int64), canceled <-chan struct{}) {
	ctx, cancel := context.WithCancel(c.ctx)
	h := &transferHandle{cancel: cancel, lastSent: time.Now()}
	c.mu.Lock()
	c.transfers[sess] = h
	c.mu.Unlock()

	progress = func(done, total int64) {
		// Owned by the mover goroutine; CancelTransfer only closes the
		// context channel, so the bookkeeping needs no lock.
		if total <= 0 {
			return
		}
		p := &sse.Progress{
			Phase:          "transfer",
			Percent:        float64(done) / float64(total) * 100,
			TotalBytes:     done,
			EstimatedTotal: total,
		}
		if elapsed := time.Since(h.lastSent); elapsed > 0 && done > h.lastBytes {
			p.SpeedMBPS = float64(done-h.lastBytes) / 1e6 / elapsed.Seconds()
		}
		h.lastSent = time.Now()
		h.lastBytes = done
		c.publish(sse.Event{Type: "transfer_progress", RipID: sess.ID, Progress: p})
	}
	return progress, ctx.Done()
}

// stopTransfer unregisters the session's Transfer, whatever the outcome.
func (c *Coordinator) stopTransfer(sess *ripressession.Session) {
	c.mu.Lock()
	if h := c.transfers[sess]; h != nil {
		h.cancel()
		delete(c.transfers, sess)
	}
	c.mu.Unlock()
}

// CancelTransfer cancels the session's in-flight Transfer: the mover
// removes what it created and returns ErrCanceled.
func (c *Coordinator) CancelTransfer(sess *ripressession.Session) {
	c.mu.Lock()
	h := c.transfers[sess]
	c.mu.Unlock()
	if h != nil {
		logger.Info("Transfer cancel requested", "id", sess.ID)
		h.cancel()
	}
}

// ResolveCollision answers a held Override question: with override the
// held request executes with the colliding files replaced; without it the
// request and the question drop — nothing ever moved.
func (c *Coordinator) ResolveCollision(sess *ripressession.Session, override bool, dirs Dirs) (*move.MoveResult, error) {
	snap := sess.Snapshot()
	if snap.Collision == nil {
		return nil, ErrNoCollision
	}
	if !override {
		pa := snap.PendingAccept
		sess.DropQueuedRequest()
		sess.ClearCollision()
		if pa != nil && pa.TitleName != "" {
			// A declined title hold returns its row to pending: nothing
			// moved, the row stays retriable.
			if idx, _, terr := sess.FindPendingTitle(&pa.TitleIndex, pa.TitleName); terr == nil {
				sess.ResetTitle(idx)
			}
		}
		logger.Info("Collision declined", "id", sess.ID, "message", "accept dropped, files untouched")
		return nil, nil
	}
	// The hold's kind decides how its request is popped: a title hold
	// carries its own (possibly unset) match, a whole-rip hold adopts the
	// session's match at pop time.
	if snap.PendingAccept != nil && snap.PendingAccept.TitleName != "" {
		// The hold is a per-title accept: re-run the title verb with the
		// stored position, replacing the colliding file.
		pa := snap.PendingAccept
		if _, ok := sess.TakeHeldRequest(); !ok {
			sess.ClearCollision()
			return nil, ErrNoCollision
		}
		_, result, err := c.ExecuteTitle(sess, TitleRequest{
			Index:     new(pa.TitleIndex),
			TitleName: pa.TitleName,
			TvSeason:  pa.Season,
			TvEpisode: pa.Episode,
			Override:  true,
		}, dirs)
		if err != nil {
			if errors.Is(err, move.ErrCanceled) {
				// The held request was consumed by the canceled attempt; the
				// question goes with it. A fresh accept re-asks cleanly.
				sess.ClearCollision()
			}
			return nil, err
		}
		sess.ClearCollision()
		return &move.MoveResult{Destination: result.Dest, Success: true}, nil
	}
	pa, ok, dropped := sess.TakeQueuedRequest()
	if !ok {
		sess.ClearCollision()
		if dropped {
			logger.Warn("Dropped queued accept with no stored match", "id", sess.ID)
		}
		return nil, ErrNoQueuedAccept
	}
	result, err := c.Execute(sess, Signals{Season: pa.Season, Episode: pa.Episode, Override: true}, dirs)
	if err != nil {
		if errors.Is(err, move.ErrCanceled) {
			// The held request was consumed by the canceled attempt; the
			// question goes with it. A fresh accept re-asks cleanly.
			sess.ClearCollision()
			return nil, err
		}
		return nil, err
	}
	sess.ClearCollision()
	return result, nil
}
