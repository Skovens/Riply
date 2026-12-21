package ripcycle

import (
	"context"
	"fmt"
	"time"

	"riply/internal/accept"
	"riply/internal/drive"
	"riply/internal/logger"
	"riply/internal/naming"
	"riply/internal/sse"
)

// cancelRip cancels an active rip by id.
func (c *Cycle) cancelRip(id int) (Reply, error) {
	c.mu.Lock()
	session, ok := c.rips[id]
	if !ok {
		c.mu.Unlock()
		return nil, ErrNotFound
	}
	if !session.Active() {
		c.mu.Unlock()
		return nil, ErrRipNotActive
	}
	c.mu.Unlock()

	cancelActiveRip(session, 0)
	// Abort = cancel + disarm (GLOSSARY.md: Armed (auto-rip)): the same
	// button that stops the rip stops the auto cycle for the drive.
	c.setArmed(session.DrivePath, false)
	logger.Info("Rip cancel requested", "id", id, "drive", session.DrivePath)
	return Done{}, nil
}

// disarm clears a drive's auto-rip gate; idempotent (Abort's idle arm).
func (c *Cycle) disarm(drivePath string) (Reply, error) {
	c.setArmed(drivePath, false)
	logger.Info("Auto-rip disarmed", "drive", drivePath)
	return Done{}, nil
}

// eject ejects the disc: cancel any active rip with a bounded wait, clear
// the drive accept, then the physical eject with scanner state and SSE.
func (c *Cycle) eject(ctx context.Context, drivePath string) (Reply, error) {
	c.mu.Lock()
	active, _ := c.busySession(drivePath)
	c.mu.Unlock()
	c.positions.ClearAccept(drivePath)

	if active != nil {
		logger.Info("Eject cancelling active rip", "drive_path", drivePath)
		cancelActiveRip(active, 15*time.Second)
	}

	if err := c.ejectDrive(ctx, drivePath); err != nil {
		return nil, err
	}
	return Done{}, nil
}

// ejectDrive performs the physical eject and updates scanner state. It is
// used by both the Eject command and the auto-eject path.
func (c *Cycle) ejectDrive(ctx context.Context, drivePath string) error {
	logger.Info("Eject", "drive_path", drivePath, "operation", "eject")
	if err := c.ripper.Eject(ctx, drivePath); err != nil {
		logger.Error("Eject failed", "drive_path", drivePath, "error", err)
		return err
	}

	c.scanner.MarkEjected(drivePath)
	// ADR-0021: the mutation site publishes — eagerly, so the card flips to
	// no_disc in the same beat. MarkEjected also leaves the scanner's
	// ejected-by-us fact, which makes the event loop skip the poller's echo
	// (one drive_ejected per physical eject). Physical ejects publish
	// through the event loop with the same constructor.
	c.sse.Publish(sse.DriveEjected(drivePath))

	return nil
}

// maybeAutoEject ejects the drive after a successful accept when Autorip is
// enabled. It records the disc name so the next insert of the same disc does
// not immediately auto-rip again. Supplied to the accept coordinator as its
// afterAccept hook.
func (c *Cycle) maybeAutoEject(drivePath, discName string) {
	if drivePath == "" || discName == "" {
		return
	}
	d, ok := c.scanner.Snapshot(drivePath)
	if !ok || !d.AutoRipEnabled {
		logger.Debug("Auto-eject skipped: autorip disabled", "drive", drivePath)
		return
	}

	c.mu.Lock()
	c.lastAutoEjectedDisc[drivePath] = discName
	c.mu.Unlock()

	logger.Info("Auto-ejecting drive after accept", "drive", drivePath, "disc", discName)
	if err := c.ejectDrive(c.baseCtx, drivePath); err != nil {
		logger.Error("Auto-eject failed", "drive", drivePath, "error", err)
	}
}

// setName sets a canonical name for a drive, overwriting any auto-named
// match and clearing a pending drive accept. The request shape validated
// at the seam (SetName.Validate, ADR-0009); the manual escape normalizes
// here, not in the transport (ADR-0024): provider "manual", no ext_id,
// and the typed trailing year splits off the name ("Yakari 3 (1988)"
// keeps its "3") unless an explicit Year rode along.
func (c *Cycle) setName(cmd SetName) (Reply, error) {
	name := cmd.CanonicalName
	if name == "" {
		name = cmd.Title
	}
	provider, extID := cmd.Provider, cmd.ExtID
	year := cmd.Year
	// The escape is the manual name without a full match: a full provider
	// match picked with manual: true stores unchanged.
	manualEscape := cmd.Manual && (provider == "" || extID == "")
	if manualEscape {
		provider = "manual"
		// Same split as the manual search: a typed trailing year is
		// metadata, not title text ("Yakari 3 (1988)" keeps its "3").
		var splitYear int
		name, splitYear = naming.ParseQueryYear(name)
		if year == 0 {
			year = splitYear
		}
	}
	match := naming.Result{
		Provider: provider,
		ExtID:    extID,
		Title:    name,
		Year:     year,
		Poster:   cmd.Poster,
		IsTV:     cmd.IsTV,
	}
	if manualEscape {
		logger.Info("Manual name set", "drive", cmd.DrivePath, "title", match.Title, "year", match.Year, "is_tv", match.IsTV)
	}

	// A manual rename overwrites the position and every active session
	// (the match-adoption seam's renameMatch); it displaces a pending
	// drive accept on the way.
	// The anchor rides the pick: a TV pick's TvSeason/TvEpisode/TvCount
	// store with the match (a later pick replaces it); a movie pick passes
	// zeros — no anchor stored.
	c.renameMatch(cmd.DrivePath, match, cmd.TvSeason, cmd.TvEpisode, cmd.TvCount)
	// An anchor save must not displace a pending drive accept that names
	// the same match: the anchor row sits beside the Accept button, so the
	// save often lands after the user accepted. The pending accept's TV
	// position follows the anchor dims the save provided (>0 wins, zeros
	// keep what the accept held). A rename to a different match still
	// displaces it — the old accept named another show.
	if acc, ok := c.positions.PeekAccept(cmd.DrivePath); ok && sameMatch(acc.result, match) {
		if cmd.TvSeason > 0 {
			acc.season = cmd.TvSeason
		}
		if cmd.TvEpisode > 0 {
			acc.episode = cmd.TvEpisode
		}
		if cmd.TvCount > 0 {
			acc.count = cmd.TvCount
		}
		c.positions.Accept(cmd.DrivePath, acc)
	} else {
		c.positions.ClearAccept(cmd.DrivePath)
	}

	c.sse.Publish(sse.Event{
		Type:    "naming_match",
		Drive:   cmd.DrivePath,
		Message: fmt.Sprintf("Name set: %s", match.Title),
		Views:   []string{"main"},
	})
	logger.Info("Manual name set", "drive", cmd.DrivePath, "name", match.Title)
	return Accepted{Title: match.Title}, nil
}

// adoptAnchor fills the request's empty anchor dims from the drive's naming
// position: a stored pre-rip accept's position first, else the naming
// match's anchor (the Anchor a pick carried, GLOSSARY.md: Anchor). The
// empty-body accept the frontend sends after a pick adopts the position's
// stored values wholesale; an explicit request value wins.
func (c *Cycle) adoptAnchor(drivePath string, req accept.Request) (season, episode, count int) {
	season, episode, count = req.TvSeason, req.TvEpisode, req.TvCount
	if acc, ok := c.positions.PeekAccept(drivePath); ok {
		if season == 0 {
			season = acc.season
		}
		if episode == 0 {
			episode = acc.episode
		}
		if count == 0 {
			count = acc.count
		}
	}
	if season == 0 && episode == 0 && count == 0 {
		return c.positions.Anchor(drivePath)
	}
	return season, episode, count
}

// acceptOutcome is the one home where a coordinator Result becomes a
// Reply: both accept verbs (acceptRip, acceptTitle) map through it, so the
// sum is read in one place (ADR-0009, ADR-0013). The success-shaped
// variants map directly; every failure variant's Err crosses classify
// untouched — including a Held move whose CollisionError classifies to
// the closed KindCollision with the held paths (one collision body,
// respondError's). NotQueued never crosses the reply seam; reaching it
// here is a caller bug, not a representable reply.
func acceptOutcome(res accept.Result) (Reply, error) {
	switch r := res.(type) {
	case accept.Queued:
		return Queued{Updated: r.Updated}, nil
	case accept.Moved:
		return Moved{Result: r.Result}, nil
	case accept.MovedTitles:
		return MovedTitle{Dest: r.Result.Dest}, nil
	}
	err, ok := accept.ErrOf(res)
	if !ok {
		return nil, fmt.Errorf("accept: result %T carries neither a reply nor an error", res)
	}
	return nil, err
}

// acceptDrive accepts a naming suggestion for a drive before or without a
// rip. While a rip runs on the drive the accept lands on that rip instead —
// the same surface the rip row uses: the coordinator adopts the resolved
// position (request > stored match) onto the session and queues it while
// the rip runs, executing at completion (the old behaviour refused with
// 409, losing the user's pick entirely). 400 when neither the request nor
// the stored match names anything. The command validated itself at Apply
// (ADR-0009).
func (c *Cycle) acceptDrive(drivePath string, req accept.Request) (Reply, error) {
	c.mu.Lock()

	// An active rip on the drive: carry the resolved drive position onto
	// the rip's accept (queued mid-rip, executed at completion).
	if sess, ok := c.busySession(drivePath); ok {
		var stored *naming.Result
		if match, ok := c.positions.Match(drivePath); ok {
			m := match
			stored = &m
		}
		res, ok := req.MatchForDriveAccept(stored)
		if !ok {
			c.mu.Unlock()
			return nil, ErrNoSuggestion
		}
		season, episode, count := c.adoptAnchor(drivePath, req)
		c.mu.Unlock()
		ripReq := req
		ripReq.Provider = res.Provider
		ripReq.ExtID = res.ExtID
		ripReq.Title = res.Title
		ripReq.Year = res.Year
		ripReq.Poster = res.Poster
		ripReq.IsTV = res.IsTV
		ripReq.TvSeason = season
		ripReq.TvEpisode = episode
		ripReq.TvCount = count
		logger.Info("Drive accept routed to active rip", "drive", drivePath, "rip", sess.ID, "title", res.Title)
		return c.acceptRip(sess.ID, ripReq)
	}

	// Resolve name: request title > stored match. On fallback the stored
	// match is adopted wholesale (see accept.Request.MatchForDriveAccept) so
	// a bodyless Accept of a TMDb-matched TV disc still lands the Season N/
	// layout even if the Placement guess is "movie" (single-episode discs
	// fool the size heuristic).
	var stored *naming.Result
	if match, ok := c.positions.Match(drivePath); ok {
		m := match
		stored = &m
	}
	res, ok := req.MatchForDriveAccept(stored)
	if !ok {
		c.mu.Unlock()
		return nil, ErrNoSuggestion
	}

	season, episode, count := c.adoptAnchor(drivePath, req)
	c.positions.Accept(drivePath, driveAccept{
		result:  res,
		season:  season,
		episode: episode,
		count:   count,
	})
	c.mu.Unlock()

	c.sse.Publish(sse.Event{
		Type:    "drive_accepted",
		Drive:   drivePath,
		Message: fmt.Sprintf("Name accepted: %s", res.Title),
		Views:   []string{"main"},
	})
	logger.Info("Drive accept", "drive", drivePath, "title", res.Title)
	return Accepted{Title: res.Title}, nil
}

// undoDriveAccept cancels a pre-accepted name for a drive. Idempotent: with
// nothing stored it is still Done.
func (c *Cycle) undoDriveAccept(drivePath string) (Reply, error) {
	c.positions.ClearAccept(drivePath)

	// The naming position's accepted state is a UI-visible fact: the card
	// returns to the Accept affordance only through this event (ADR-0021).
	c.sse.Publish(sse.Event{
		Type:    "accept_undone",
		Drive:   drivePath,
		Message: "Name accept cancelled",
		Views:   []string{"main"},
	})
	logger.Info("Drive undo-accept", "drive", drivePath)
	return Done{}, nil
}

// acceptRip accepts a rip's naming suggestion and moves to the library;
// while the rip runs it queues instead of moving files under the ripper.
// A refused move leaves the Override question held on the rip row; the
// error crosses classify to the one collision body (ADR-0009).
func (c *Cycle) acceptRip(id int, req accept.Request) (Reply, error) {
	session, ok := c.session(id)
	if !ok {
		return nil, ErrNotFound
	}

	res, err := acceptOutcome(c.accepts.Handle(session, req, c.dirs()))
	// A named request is a naming decision for the disc on this drive, not
	// just for the rip row: the drive card renders the canonical position
	// while the row renders the session. The pick records back through the
	// match-adoption seam, so both surfaces read one match.
	if err == nil && req.Title != "" {
		c.recordMatch(session)
	}
	return res, err
}

// acceptTitle accepts a single title from a multi-title rip. A held title
// collision parks on the session and the question renders on the title's
// row; the error crosses classify to the one collision body (ADR-0009).
func (c *Cycle) acceptTitle(id int, req accept.TitleRequest) (Reply, error) {
	session, ok := c.session(id)
	if !ok {
		return nil, ErrNotFound
	}

	return acceptOutcome(c.accepts.ExecuteTitle(session, req, c.dirs()))
}

// undoAccept cancels a queued accept for a rip that is still in progress.
func (c *Cycle) undoAccept(id int) (Reply, error) {
	session, ok := c.session(id)
	if !ok {
		return nil, ErrNotFound
	}

	if err := c.accepts.UndoQueued(session); err != nil {
		return nil, err
	}
	return Done{}, nil
}

// resolveCollision answers the Override question a held Transfer is waiting
// on: override=true executes the held request with the colliding files
// replaced; override=false drops it — nothing ever moved.
func (c *Cycle) resolveCollision(id int, override bool) (Reply, error) {
	session, ok := c.session(id)
	if !ok {
		return nil, ErrNotFound
	}

	result, err := c.accepts.ResolveCollision(session, override, c.dirs())
	if err != nil {
		return nil, err
	}
	// The declined override is an arm of the reply (ADR-0017), not a nil
	// inside a typed sum.
	if result == nil {
		// A declined hold parks nothing and moves nothing; the row returns
		// to pending only through this event (ADR-0021).
		c.sse.Publish(sse.Event{
			Type:    "accept_undone",
			RipID:   id,
			Drive:   session.DrivePath,
			Message: "Collision declined — nothing moved",
			Views:   []string{"main"},
		})
		return Declined{}, nil
	}
	return Moved{Result: result}, nil
}

// cancelTransfer cancels the session's in-flight Transfer: the mover stops,
// removes what it created, and the rip returns to unaccepted.
func (c *Cycle) cancelTransfer(id int) (Reply, error) {
	session, ok := c.session(id)
	if !ok {
		return nil, ErrNotFound
	}

	c.accepts.CancelTransfer(session)
	return Done{}, nil
}

// toggleDrivePlan lands a toggle on the scanner's per-drive plan state —
// the one mutation face for the drive toggles (the event loop seeds the
// same state from a DiscPlan).
func (c *Cycle) toggleDrivePlan(cmd ToggleDrivePlan) (Reply, error) {
	c.scanner.SetDrivePlan(cmd.DrivePath, drive.DrivePlan{
		AutoNaming:   cmd.AutoNaming,
		AutoSequence: cmd.AutoSequence,
		AutoRip:      cmd.AutoRip,
	})
	fields := make([]string, 0, 3)
	if cmd.AutoNaming != nil {
		fields = append(fields, "auto_naming")
	}
	if cmd.AutoSequence != nil {
		fields = append(fields, "auto_sequence")
	}
	if cmd.AutoRip != nil {
		fields = append(fields, "autorip")
		// Armed without the plan is meaningless: an Autorip-off toggle
		// disarms the drive (GLOSSARY.md: Armed (auto-rip)).
		if !*cmd.AutoRip {
			c.setArmed(cmd.DrivePath, false)
		}
	}
	logger.Info("Drive plan toggled", "drive", cmd.DrivePath, "fields", fields)
	return Done{}, nil
}
