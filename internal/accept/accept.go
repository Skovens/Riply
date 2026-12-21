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
// Both execution verbs delegate the shared Transfer choreography (fill
// limit, transfer controls, canceled triage, Collision hold parking) to
// one internal spine (runTransfer); each verb owns its success side
// (Placement resolution, entry recording, state commit) and its on-failure
// state reset.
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
	"os"
	"path/filepath"
	"strings"
	"time"

	"riply/internal/library"
	"riply/internal/logger"
	"riply/internal/move"
	"riply/internal/placement"
	// rs aliases riply/internal/ripressession deliberately: under the local
	// dev jail the bare package name fails to bind in freshly edited files
	// (see the note in internal/ripcycle/taxonomy.go, PR #151).
	rs "riply/internal/ripressession"
	"riply/internal/sse"
)

// Coordinator executes accepts against rip sessions. lib and sse may be
// nil (library history / events disabled); fillLimit is the caller's seam:
// the fill-limit policy reads live config and probes the filesystem,
// drive-lifecycle business that does not belong inside the accept state
// machine. The eject itself is the Rip cycle's disc-finished stage
// (ADR-0028) — the accept runs after the drive is already free.
//
// A running Transfer's identity (cancel handle, speed math, publication)
// lives in internal/move's Transfer module; the record stamps the handle
// (Session.SetTransfer) so POST /cancel-transfer reaches it — no
// coordinator-side registry, matching how the Collision hold is a record
// slot (ADR-0010).
type Coordinator struct {
	ctx       context.Context
	lib       *library.Store
	sse       *sse.Manager
	fillLimit func(drivePath, destRoot, ripDir string) error
}

// NewCoordinator wires a coordinator. ctx is the long-lived server context
// used for library writes.
func NewCoordinator(ctx context.Context, lib *library.Store, sseMgr *sse.Manager,
	fillLimit func(drivePath, destRoot, ripDir string) error) *Coordinator {
	return &Coordinator{
		ctx:       ctx,
		lib:       lib,
		sse:       sseMgr,
		fillLimit: fillLimit,
	}
}

// Handle processes an accept request against a session: a request naming a
// title replaces the stored match; while the rip runs the request is
// queued or (if already queued) replaces the queued request; on a complete
// rip it executes immediately. The typed Result is the whole answer
// (ADR-0013): the success-shaped variants map to a Reply in one place
// (ripcycle's acceptOutcome, ADR-0009), every failure variant's Err crosses
// the classifier untouched.
func (c *Coordinator) Handle(sess *rs.Session, req Request, dirs Dirs) Result {
	if req.Title != "" {
		m := req.Result()
		sess.SetMatch(&m)
	}

	match := sess.CurrentMatch()
	if match == nil {
		return Refused{Err: ErrNoNamingSuggestion}
	}

	switch sess.Status() {
	case rs.StateAccepted:
		return Refused{Err: ErrAlreadyAccepted}
	case rs.StateError:
		return Refused{Err: ErrRipFailed}
	case rs.StateQueued:
		// A second accept while the rip is still running must update the
		// queued request, not move files out from under the ripper.
		if req.Title != "" {
			sess.QueueRequest(&rs.QueuedRequest{
				Match:   sess.CurrentMatch(),
				Season:  req.TvSeason,
				Episode: req.TvEpisode,
				Count:   req.TvCount,
			})
			// The queued request's match is a UI-visible fact (ADR-0021).
			c.publish(sse.Event{
				Type:    "accept_queued",
				RipID:   sess.ID,
				Drive:   sess.DrivePath,
				Message: "Queued accept updated",
				Views:   []string{"main"},
			})
		}
		return Queued{Updated: true}
	case rs.StateRipping:
		sess.QueueRequest(&rs.QueuedRequest{
			Match:   sess.CurrentMatch(),
			Season:  req.TvSeason,
			Episode: req.TvEpisode,
			Count:   req.TvCount,
		})
		// Queue-time is otherwise silent: the row's "queued" badge appears
		// only through this event (ADR-0021).
		c.publish(sse.Event{
			Type:    "accept_queued",
			RipID:   sess.ID,
			Drive:   sess.DrivePath,
			Message: "Accept queued — will run when the rip completes",
			Views:   []string{"main"},
		})
		return Queued{Updated: false}
	}

	// session state is complete — execute immediately. One Override
	// question per session (the record enforces it, ADR-0010): a parked
	// Collision hold (a title accept or a previous whole-rip accept waiting
	// on its Override answer) outranks a fresh accept — refusing beats
	// silently superseding it (see GLOSSARY.md, Collision hold).
	if snap := sess.Snapshot(); snap.Collision != nil {
		return Refused{Err: rs.ErrQuestionPending}
	}
	// Clear any pending accept first: a queued request that raced the
	// completion is superseded by this explicit accept. Execute reads
	// everything session-derived off the record itself.
	sess.ClearQueued()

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
			return Held{Err: ce}
		}
		return Failed{Err: err}
	}
	return Moved{Result: result}
}

// transferFailureKind classifies a failed Transfer for the verb that owns
// the state around it.
type transferFailureKind int

const (
	fillLimited       transferFailureKind = iota // fill-limit check refused; err is the FillLimitError
	transferCanceled                             // canceled Transfer, published; the verb resets its own state
	transferCollision                            // refused move — the Collision hold parked (err is the move.CollisionError) or the park was refused (err is the record's ErrQuestionPending); the verb's reaction is the same either way
	moveFailed                                   // any other move failure; nothing was recorded
)

// transferFailure carries the classified failure; err is what the verb
// returns upstream.
type transferFailure struct {
	kind transferFailureKind
	err  error
}

// runTransfer is the one Transfer spine both accept verbs delegate to —
// the choreography that must not drift between them (the #98 class of bug
// hid in exactly this copy): the fill-limit check, opening the Transfer
// module's runtime (the move.Options.Transfer handle, stamped on the
// record so the cancel path reaches it, cleared as soon as the move
// returns), the verb's move call, and the failure triage. The move
// answers with its typed sum (ADR-0016) and the spine reads the arms
// directly — Canceled publishes the cancel event, Collision parks the
// hold built by the verb's holdFor, Failed/Partial are a plain failure;
// no caller re-derives Canceled or Collision by probing the error. On
// success it returns the outcome for the verb's closure — a Moved or a
// MovedTitle, the arm the verb called for — and a *transferFailure
// otherwise; the verb decides what its own state does with each kind (a
// whole-rip accept resets nothing, a title accept returns its row to
// pending).
func (c *Coordinator) runTransfer(sess *rs.Session, destRoot string, label string,
	moveCall func(tr *move.Transfer) move.Outcome,
	holdFor func(ce move.CollisionError, planned []rs.PlannedFile) rs.Hold) (*transferFailure, move.Outcome) {
	if err := c.fillLimit(sess.DrivePath, destRoot, sess.OutputDir); err != nil {
		return &transferFailure{kind: fillLimited, err: FillLimitError{err}}, nil
	}
	tr := move.StartTransfer(c.ctx, c.publisher(sess, label))
	sess.SetTransfer(tr)
	// The record's Transfer slot (GLOSSARY.md: Transfer) is stamped for the
	// whole copy — 0% before the first staged byte, named for what moves
	// (the verb's label: the whole rip's match title, or a title accept's
	// own accepted name) — and unstamped at the spine's exit whatever the
	// outcome: the slot exists exactly while the copy is in flight, never
	// after.
	sess.SetTransferProgress(&sse.Progress{Phase: "transfer", Name: label})
	defer sess.ClearTransferProgress()
	defer sess.ClearTransfer()
	outc := moveCall(tr)
	switch o := outc.(type) {
	case move.Canceled:
		c.triageCanceled(sess, move.ErrCanceled)
		return &transferFailure{kind: transferCanceled, err: move.ErrCanceled}, nil
	case move.Collision:
		if herr := c.holdCollision(sess, holdFor(o.Err, nil)); herr != nil {
			return &transferFailure{kind: transferCollision, err: herr}, nil
		}
		return &transferFailure{kind: transferCollision, err: o.Err}, nil
	case move.HeldPartial:
		// H2 at the accept seam, per-episode: every non-colliding file WAS
		// moved in this pass (the Landing is not recorded yet and the
		// session stays unaccepted), the colliding destinations are held
		// back. The planned pairs (derived from the held move's report)
		// travel with the hold so the override continuation moves exactly
		// them, never re-deriving the numbering.
		if herr := c.holdCollision(sess, holdFor(o.Err, plannedPairs(sess.OutputDir, o.Err.Paths))); herr != nil {
			return &transferFailure{kind: transferCollision, err: herr}, nil
		}
		return &transferFailure{kind: transferCollision, err: o.Err}, nil
	case move.Failed:
		return &transferFailure{kind: moveFailed, err: o.Err}, nil
	case move.Partial:
		// H2 at the accept seam: nothing was recorded by either verb, the
		// session is untouched, the arm's Err is the failure the verb
		// reports — the landing's fate stays a move-module fact.
		return &transferFailure{kind: moveFailed, err: o.Err}, nil
	}
	return nil, outc
}

// Execute performs one full-rip Accept (a rip): resolves the Placement
// decision (placement.Decide — the stored decision backs what the request
// leaves unspecified), checks the destination fill limit, moves the rip
// output into the library, records the moved files as Ripped (title)
// entries and publishes rip_accepted. The eject is the Rip cycle's
// disc-finished stage (ADR-0028): the accept runs after the drive is
// already free.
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
func (c *Coordinator) Execute(sess *rs.Session, in Signals, dirs Dirs) (*move.MoveResult, error) {
	var result *move.MoveResult
	var err error
	sess.WithAcceptLock(func() {
		result, err = c.executeLocked(sess, in, dirs)
	})
	return result, err
}

func (c *Coordinator) executeLocked(sess *rs.Session, in Signals, dirs Dirs) (*move.MoveResult, error) {

	// The queued request is authoritative at execution time and every
	// QueueAccept is accompanied by SetMatch, so the record's match is the
	// match to move with.
	match := sess.CurrentMatch()

	// The Placement decision, resolved in one place: the request signal
	// wins, the stored decision backs the dimensions it leaves
	// unspecified, the match wins over the size guess.
	d := placement.Decide(c.ctx, placement.LibraryFiller(c.lib), sess.DiscName,
		placement.Guess(sess.Classification()), match,
		placement.Request{IsTV: in.IsTV, Season: in.Season, Episode: in.Episode, Count: in.Count},
		sess.Plan())
	tvSeason, tvEpisode := d.Season, d.Episode
	if d.Kind == placement.TV {
		// The re-resolved answer replaces the stored one. A movie decision
		// stores nothing: it carries no position, and a movie accept leaves
		// the session's stored position untouched.
		sess.SetDecision(d, nil)
	}

	// The Transfer spine owns the shared choreography (fill limit,
	// controls, triage, hold parking); this verb supplies its move call
	// and the hold's request shape. On failure the verb owns the logging
	// and its state — a failed whole-rip accept leaves the session
	// untouched. The Target is the planned landing: the fill limit and
	// the move read the same root, built once from the Placement decision.
	// A TV decision is anchored by the first episode and capped by the
	// decision's episode count (the Anchor estimate; 0 = no cap).
	target := move.Plan(dirs.MoviesDir, dirs.TVDir, match.Title, match.Year, tvSeason, tvEpisode)
	if d.Kind == placement.TV && tvSeason > 0 {
		target = move.PlanTV(dirs.MoviesDir, dirs.TVDir, match.Title, match.Year, tvSeason, tvEpisode, d.Count)
	}
	fail, outc := c.runTransfer(sess, target.Root, match.Title, func(tr *move.Transfer) move.Outcome {
		return move.Move(sess.OutputDir, target, move.Options{
			Override: in.Override,
			Transfer: tr,
		})
	}, func(ce move.CollisionError, planned []rs.PlannedFile) rs.Hold {
		logger.Info("Transfer blocked by existing destination", "id", sess.ID, "title", match.Title, "paths", ce.Paths)
		// The record's match is the match every queued request adopted,
		// and the request signals arrived as Signals. For a partially-held
		// TV move the planned pairs name the files the override
		// continuation still has to place.
		return rs.Hold{
			Request: rs.QueuedRequest{Match: match, Season: in.Season, Episode: in.Episode, Count: in.Count},
			Paths:   ce.Paths,
			Planned: planned,
		}
	})
	if fail != nil {
		if fail.kind == moveFailed {
			logger.Error("Move failed", "title", match.Title, "error", fail.err)
		}
		return nil, fail.err
	}
	landed, ok := outc.(move.Moved)
	if !ok {
		return nil, fmt.Errorf("accept: move answered %T, want a move.Moved", outc)
	}
	result := landed.Landing

	sess.MarkAccepted(result.Destination)

	// Record the moved files as Ripped (title) entries before the event so
	// SSE consumers reading the library see the Accept complete. The base
	// entry is the landing's identity; recordLanding turns it into one
	// entry per landed file.
	base := library.Entry{
		Title:      match.Title,
		Year:       match.Year,
		Provider:   match.Provider,
		ProviderID: match.MatchID(),
		TMDBID:     match.ID,
		MediaType:  string(d.Kind),
		Season:     tvSeason,
		Episode:    tvEpisode,
	}
	files := []entryFile{{Path: result.MainFile, Episode: tvEpisode}}
	if len(result.Episodes) > 0 {
		// N1: a TV move landed one file per episode; record each so the
		// series next-up advances over all of them.
		files = files[:0]
		for _, me := range result.Episodes {
			files = append(files, entryFile{Path: me.Path, Episode: me.Episode})
		}
	}
	c.recordLanding(sess, base, files)

	logger.Info("Moved to", "destination", result.Destination, "media_type", string(d.Kind), "season", tvSeason, "episode", tvEpisode)

	c.publish(sse.Event{
		Type:    "rip_accepted",
		RipID:   sess.ID,
		Drive:   sess.DrivePath,
		Message: fmt.Sprintf("Moved to %s", result.Destination),
		Views:   []string{"main", "library"},
	})

	return result, nil
}

// ExecuteQueued auto-executes a queued accept from the rip-completion
// goroutine. The outcome carries the decision — the caller switches on it
// once and never re-derives the error taxonomy (ADR-0005):
//
//	Moved — the accept ran; the result carries the move result.
//	Held — held Transfer; the popped request re-parks as the
//	  Collision hold with the Override question on the rip row (err is the
//	  move.CollisionError).
//	Blocked — the fill-limit check refused and the failure is parked on
//	  the record (FailTransfer): the session stays complete and the row's
//	  Accept is the Retry; the drive is already free (ADR-0028).
//	Failed — canceled transfer or a failed move with no state
//	  change; the queued request was dropped and completion proceeds as
//	  if no accept had existed.
func (c *Coordinator) ExecuteQueued(sess *rs.Session, dirs Dirs) Result {
	if snap := sess.Snapshot(); snap.Collision != nil {
		// A parked Override question outranks auto-execution: the user owns
		// the hold until they answer it. The queue never stalls on it — the
		// question stays on the rip row and completion proceeds.
		logger.Info("Queued accept deferred to a parked Override question", "id", sess.ID)
		return NotQueued{}
	}
	// Take-first: popping the request before the move is the record's
	// "queued request is authoritative at execution time" contract (the
	// pop adopts its match), so no Commit step exists — success needs
	// nothing more, and a failed move or a blocked fill limit leaves the
	// request simply gone (ADR-0010).
	pa, ok, dropped := sess.TakeQueuedRequest()
	if !ok {
		if dropped {
			logger.Warn("Dropped queued accept with no stored match", "id", sess.ID)
		}
		return NotQueued{}
	}
	logger.Info("Auto-executing queued accept", "id", sess.ID, "title", pa.Match.Title, "year", pa.Match.Year)

	// The queued request's explicit position is the request signal; its
	// match is the session's (the pop adopted it), so Execute reads it off
	// the record.
	result, err := c.Execute(sess, Signals{Season: pa.Season, Episode: pa.Episode, Count: pa.Count}, dirs)
	var ce move.CollisionError
	if errors.As(err, &ce) {
		// Hold, never stall: Execute parked the hold (the popped request is
		// re-parked from the record's match) with the Override question on
		// the rip row, while the ripping queue moves on and the drive
		// ejects (the caller's hook).
		return Held{Err: ce}
	}
	if err != nil {
		var fle FillLimitError
		if errors.As(err, &fle) {
			// Parked, not errored: the rip itself completed and the drive
			// is already free (ADR-0028) — the row's Accept is the Retry.
			sess.FailTransfer(fle.Error())
			return Blocked{Err: err}
		}
		return Failed{Err: err}
	}
	return Moved{Result: result}

}

// ExecuteTitle accepts a single title from a multi-title rip: fill limit,
// move exactly the selected title's source file (MoveTitleFile never
// re-picks by name/size heuristics), and record it as a Ripped (title)
// entry — the eject is the Rip cycle's disc-finished stage (ADR-0028).
//
// The typed Result decides (the sum, ADR-0013): MovedTitles on success,
// Held when the move was refused and the Collision hold parked on the
// session — the Override question renders on the title's row until
// ResolveCollision answers it. A fill-limit failure leaves the title row
// marked "accepting" (the caller answers 507 and the row is retried); a
// canceled transfer or a refused move returns the row to pending; a
// failed move marks the row errored; the session is marked accepted once
// every title has landed.
func (c *Coordinator) ExecuteTitle(sess *rs.Session, req TitleRequest, dirs Dirs) Result {
	idx, title, err := sess.FindPendingTitle(req.Index, req.TitleName)
	if err != nil {
		return Refused{Err: err}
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
	var res Result
	allAccepted := false
	sess.WithAcceptLock(func() {
		// Move exactly the selected title's source file. The single signal
		// here is the request's explicit season; Plan turns it into the
		// planned landing the fill limit and the move read.
		target := move.Plan(dirs.MoviesDir, dirs.TVDir, title.AcceptedName, year, req.TvSeason, req.TvEpisode)
		// The Transfer spine owns the shared choreography; this verb
		// supplies its move call and the hold's title reference. On failure
		// the verb owns the logging and resets its title row.
		fail, outc := c.runTransfer(sess, target.Root, title.AcceptedName, func(tr *move.Transfer) move.Outcome {
			return move.MoveTitleFile(sess.OutputDir, target, title.SourceFile, title.IsMainFile, move.Options{
				Override: req.Override,
				Transfer: tr,
			})
		}, func(ce move.CollisionError, planned []rs.PlannedFile) rs.Hold {
			// The question renders on this title's row and survives a
			// refresh; ResolveCollision answers it with the title reference
			// the hold carries. The title's own match may be unset — the
			// hold moves with whatever the title has. A single-file move
			// cannot be partially held, so planned is always nil here.
			return rs.Hold{
				Request: rs.QueuedRequest{
					Match:   title.Match,
					Season:  req.TvSeason,
					Episode: req.TvEpisode,
				},
				TitleIndex: idx,
				TitleName:  title.SourceFile,
				Paths:      ce.Paths,
			}
		})
		if fail != nil {
			switch fail.kind {
			case fillLimited:
				res = Failed{Err: fail.err}
			case transferCanceled:
				// Nothing landed: the title row stays pending, retriable.
				sess.ResetTitle(idx)
				res = Failed{Err: fail.err}
			case transferCollision:
				sess.ResetTitle(idx)
				var ce move.CollisionError
				if errors.As(fail.err, &ce) {
					res = Held{Err: fail.err}
				} else {
					// the park was refused (the record's ErrQuestionPending)
					res = Refused{Err: fail.err}
				}
			default: // moveFailed
				logger.Error("Move failed", "title", req.TitleName, "error", fail.err)
				sess.TitleFailed(idx, fail.err.Error())
				res = Failed{Err: fail.err}
			}
			return
		}

		landed, ok := outc.(move.MovedTitle)
		if !ok {
			logger.Error("Move answered an unexpected arm", "id", sess.ID, "arm", fmt.Sprintf("%T", outc))
			sess.TitleFailed(idx, fmt.Sprintf("move answered %T, want a move.MovedTitle", outc))
			res = Failed{Err: fmt.Errorf("accept: title move answered %T, want a move.MovedTitle", outc)}
			return
		}
		result := landed.Result

		allAccepted = sess.TitleAccepted(idx, result.Dest)

		recordTitle := title.AcceptedName
		if recordTitle == "" {
			recordTitle = req.TitleName
		}
		// The per-title media type is placement's one-question seam: the
		// request's explicit season is the only signal there.
		mediaType := string(placement.TitleKind(req.TvSeason))
		// The base entry is the landing's identity; recordLanding owns the
		// record's disc facts and the per-file fields.
		c.recordLanding(sess, library.Entry{
			Title:      recordTitle,
			Year:       year,
			MediaType:  mediaType,
			Season:     req.TvSeason,
			Episode:    req.TvEpisode,
			Provider:   entryProvider,
			ProviderID: entryMatchID,
			TMDBID:     entryTMDBID,
		}, []entryFile{{Path: result.Dest, Episode: req.TvEpisode}})

		logger.Info("Moved title to", "destination", result.Dest)

		res = MovedTitles{Result: result}
		// Last title landed: the rip dir holds nothing the library lacks,
		// so it leaves the temp volume too.
		if allAccepted {
			if err := os.RemoveAll(sess.OutputDir); err != nil {
				logger.Warn("Failed to remove rip dir after last title", "path", sess.OutputDir, "error", err)
			} else {
				logger.Info("Removed rip dir after last title landed", "path", sess.OutputDir)
			}
		}
	})
	return res
}

// UndoQueued cancels a queued accept for a rip that is still in progress.
// ErrNoQueuedAccept when there is nothing to undo (409 at the respond
// mapper, internal/api).
func (c *Coordinator) UndoQueued(sess *rs.Session) error {
	if !sess.CancelQueued() {
		return ErrNoQueuedAccept
	}
	logger.Info("Undo accept", "id", sess.ID, "message", "queued accept cancelled")
	// The row returns from "queued" to pending only through this event
	// (ADR-0021).
	c.publish(sse.Event{
		Type:    "accept_undone",
		RipID:   sess.ID,
		Drive:   sess.DrivePath,
		Message: "Queued accept cancelled",
		Views:   []string{"main"},
	})
	return nil
}

// entryFile is one landed file that becomes a library entry. Episode > 0
// overrides the base entry's episode for that file (a whole-rip TV move
// lands every episode with its own number).
type entryFile struct {
	Path    string
	Episode int
}

// recordLanding turns a move's landed files into Ripped (title) entries —
// one entry per file — from a base entry carrying the landing's identity.
// It owns the record's disc facts and the shared fields both accept verbs
// previously re-assembled per call; recordEntry enforces the hidden
// invariants (source "rip", absolute path, CreatedAt).
func (c *Coordinator) recordLanding(sess *rs.Session, e library.Entry, files []entryFile) {
	e.DiscName = sess.DiscName
	e.MovedAt = time.Now().UTC().Format(time.RFC3339)
	for _, f := range files {
		landed := e
		landed.OutputPath = f.Path
		if f.Episode != 0 {
			landed.Episode = f.Episode
		}
		c.recordEntry(landed)
	}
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
func (c *Coordinator) triageCanceled(sess *rs.Session, err error) bool {
	if !errors.Is(err, move.ErrCanceled) {
		return false
	}
	logger.Info("Transfer canceled", "id", sess.ID)
	c.publish(sse.Event{
		Type:    "transfer_canceled",
		RipID:   sess.ID,
		Drive:   sess.DrivePath,
		Message: "Transfer canceled — destination file(s) cleaned up",
		Views:   []string{"main"},
	})
	return true
}

// holdCollision parks the Collision hold for a refused move and publishes
// accept_collision. The one-question invariant lives in the record (ADR-0010):
// a second hold while one is parked is refused with ErrQuestionPending, the
// check and the write atomic under the record's own lock — no accept-lock
// discipline is needed for it.
func (c *Coordinator) holdCollision(sess *rs.Session, h rs.Hold) error {
	if err := sess.Hold(h); err != nil {
		return err
	}
	c.publish(sse.Event{
		Type:       "accept_collision",
		RipID:      sess.ID,
		Drive:      sess.DrivePath,
		TitleIndex: h.TitleIndex,
		TitleName:  h.TitleName,
		Message:    "Destination file(s) already exist — override?",
		Views:      []string{"main"},
	})
	return nil
}

// publisher adapts the Transfer module's reports to the SSE vocabulary:
// the byte totals, cadence, and speed math live in internal/move; only the
// wire event leaves here. Events with no staged bytes are never published.
func (c *Coordinator) publisher(sess *rs.Session, label string) move.Publisher {
	return func(eventType string, p move.Progress) {
		if p.Total <= 0 {
			return
		}
		prog := &sse.Progress{
			Phase:          "transfer",
			Name:           label,
			Percent:        float64(p.Done) / float64(p.Total) * 100,
			TotalBytes:     p.Done,
			EstimatedTotal: p.Total,
			SpeedMBPS:      p.SpeedMBPS,
		}
		// The Transfer slot is the mutation site (ADR-0021): the View reads
		// it in the snapshot, the event carries the same facts.
		sess.SetTransferProgress(prog)
		c.publish(sse.Event{
			Type:     eventType,
			RipID:    sess.ID,
			Progress: prog,
		})
	}

}

// CancelTransfer cancels the session's in-flight Transfer: the mover
// removes what it created and returns ErrCanceled. The handle lives in the
// record's slot (SetTransfer/ClearTransfer); with no Transfer in flight —
// or one that already ended — this is a safe no-op.
func (c *Coordinator) CancelTransfer(sess *rs.Session) {
	if h := sess.Transfer(); h != nil {
		logger.Info("Transfer cancel requested", "id", sess.ID)
		h.Cancel()
	}
}

// ResolveCollision answers a held Override question: with override the
// held request executes with the colliding files replaced; without it the
// request and the question drop — nothing ever moved. The hold is popped
// atomically (TakeHold/DeclineHold, ADR-0010): the question never outlives
// its request, so a failed re-run leaves no question behind — a fresh
// accept re-asks cleanly.
func (c *Coordinator) ResolveCollision(sess *rs.Session, override bool, dirs Dirs) (*move.MoveResult, error) {
	if snap := sess.Snapshot(); snap.Collision == nil {
		return nil, ErrNoCollision
	}
	if !override {
		sess.DeclineHold()
		// For a partially-held whole-rip TV move the held pass already
		// moved the non-colliding files into the library; only the
		// colliding pairs stay in the rip dir.
		logger.Info("Collision declined", "id", sess.ID, "message", "accept dropped; files the held pass moved stay in the library")
		return nil, nil
	}
	h, ok := sess.TakeHold()
	if !ok {
		return nil, ErrNoCollision
	}
	if h.TitleName != "" {
		// The hold is a per-title accept: re-run the title verb with the
		// stored position, replacing the colliding file. The held request
		// was coherent when it parked, so no re-validation; the title hold
		// moves with the title's own match, which may be unset.
		mt, ok := c.ExecuteTitle(sess, TitleRequest{
			Index:     new(h.TitleIndex),
			TitleName: h.TitleName,
			TvSeason:  h.Request.Season,
			TvEpisode: h.Request.Episode,
			Override:  true,
		}, dirs).(MovedTitles)
		if !ok {
			return nil, fmt.Errorf("accept: title re-run answered %T, want MovedTitles", mt)
		}
		return &move.MoveResult{Destination: mt.Result.Dest}, nil
	}
	if len(h.Planned) > 0 {
		// A partially-held whole-rip TV move: a full re-run would re-scan
		// and renumber, so the continuation moves exactly the planned
		// pairs with Override (the destinations collided, they exist).
		return c.continuePlanned(sess, h, dirs)
	}
	result, err := c.Execute(sess, Signals{Season: h.Request.Season, Episode: h.Request.Episode, Count: h.Request.Count, Override: true}, dirs)
	if err != nil {
		return nil, err
	}
	return result, nil
}

// continuePlanned executes the override continuation of a held TV move:
// move.MovePlanned moves exactly the hold's planned pairs (the colliding
// destinations of the held pass) with their original episode numbers, then
// the accept completes as executeLocked does — the session is marked
// accepted, the landed files are recorded as entries and rip_accepted is
// published. The held pass's Landing stays unrecorded: only the pairs the
// continuation placed become entries. On failure the hold stays dropped
// (the question never outlives its request) and the session stays
// unaccepted — a fresh accept re-asks cleanly. Serialised against
// concurrent accepts like every other verb (see Execute).
func (c *Coordinator) continuePlanned(sess *rs.Session, h rs.Hold, dirs Dirs) (*move.MoveResult, error) {
	var result *move.MoveResult
	var err error
	// Serialise against concurrent accepts on this session (see Execute):
	// the continuation's move and the state commit below need the same
	// discipline every other accept verb takes.
	sess.WithAcceptLock(func() {
		result, err = c.continuePlannedLocked(sess, h, dirs)
	})
	return result, err
}

func (c *Coordinator) continuePlannedLocked(sess *rs.Session, h rs.Hold, dirs Dirs) (*move.MoveResult, error) {
	match := h.Request.Match
	if match == nil {
		match = sess.CurrentMatch()
	}
	pairs := make([]move.Planned, len(h.Planned))
	for i, pf := range h.Planned {
		pairs[i] = move.Planned{SourceBase: pf.SourceBase, DestPath: pf.DestPath, Episode: pf.Episode}
	}
	// The continuation is a TV move into the show's season dir; the fill
	// limit reads the root the planned destinations live under.
	destRoot := dirs.MoviesDir
	if len(dirs.TVDir) > 0 && strings.HasPrefix(h.Planned[0].DestPath, dirs.TVDir) {
		destRoot = dirs.TVDir
	}
	fail, outc := c.runTransfer(sess, destRoot, match.Title, func(tr *move.Transfer) move.Outcome {
		return move.MovePlanned(sess.OutputDir, pairs, move.Options{Override: true, Transfer: tr})
	}, func(move.CollisionError, []rs.PlannedFile) rs.Hold {
		// MovePlanned with Override replaces destinations by contract;
		// a collision here would be a move-module bug, not a question.
		return rs.Hold{}
	})
	if fail != nil {
		if fail.kind == moveFailed {
			logger.Error("Move failed", "title", match.Title, "error", fail.err)
		}
		return nil, fail.err
	}
	landed, ok := outc.(move.Moved)
	if !ok {
		return nil, fmt.Errorf("accept: planned continuation answered %T, want a move.Moved", outc)
	}
	result := landed.Landing

	sess.MarkAccepted(result.Destination)

	base := library.Entry{
		Title:      match.Title,
		Year:       match.Year,
		Provider:   match.Provider,
		ProviderID: match.MatchID(),
		TMDBID:     match.ID,
		MediaType:  string(placement.TV),
		Season:     h.Request.Season,
	}
	files := make([]entryFile, 0, len(h.Planned))
	for _, pf := range h.Planned {
		files = append(files, entryFile{Path: pf.DestPath, Episode: pf.Episode})
	}
	c.recordLanding(sess, base, files)

	logger.Info("Moved to", "destination", result.Destination, "media_type", string(placement.TV), "season", h.Request.Season)

	c.publish(sse.Event{
		Type:    "rip_accepted",
		RipID:   sess.ID,
		Drive:   sess.DrivePath,
		Message: fmt.Sprintf("Moved to %s", result.Destination),
		Views:   []string{"main", "library"},
	})

	return result, nil
}
