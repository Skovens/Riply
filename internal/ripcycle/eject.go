package ripcycle

import (
	"context"
	"errors"
	"fmt"
	"time"

	"riply/internal/accept"
	"riply/internal/drive"
	"riply/internal/logger"
	"riply/internal/move"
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
	session.MarkCancelled()
	cancel := session.Cancel
	c.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	logger.Info("Rip cancel requested", "id", id)
	return Done{}, nil
}

// eject ejects the disc: cancel any active rip with a bounded wait, clear
// the drive accept, then the physical eject with scanner state and SSE.
func (c *Cycle) eject(ctx context.Context, drivePath string) (Reply, error) {
	c.mu.Lock()
	var done chan struct{}
	var cancel context.CancelFunc
	for _, sess := range c.rips {
		if sess.DrivePath == drivePath && sess.Active() {
			sess.MarkCancelled()
			done, cancel = sess.Done, sess.Cancel
			break
		}
	}
	delete(c.driveAccepts, drivePath)
	c.mu.Unlock()

	if cancel != nil {
		logger.Info("Eject cancelling active rip", "drive_path", drivePath)
		cancel()
		if done != nil {
			select {
			case <-done:
			case <-time.After(15 * time.Second):
				logger.Warn("Timed out waiting for rip to stop before eject", "drive_path", drivePath)
			}
		}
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

	c.scanner.UpdateState(drivePath, drive.StateNoDisc, "")
	c.sse.Publish(sse.Event{
		Type:    "drive_ejected",
		Drive:   drivePath,
		Message: "Disc ejected",
	})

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
// match and clearing a pending drive accept.
func (c *Cycle) setName(drivePath string, match naming.Result) (Reply, error) {
	c.mu.Lock()
	c.providerMatches[drivePath] = match
	delete(c.driveAccepts, drivePath)
	c.mu.Unlock()

	c.sse.Publish(sse.Event{
		Type:    "naming_match",
		Drive:   drivePath,
		Message: fmt.Sprintf("Name set: %s", match.Title),
	})
	logger.Info("Manual name set", "drive", drivePath, "name", match.Title)
	return Done{}, nil
}

// acceptDrive accepts a naming suggestion for a drive before or without a
// rip. 409 while a rip runs on that drive (the rip's own accept endpoint is
// the right surface); 400 when neither the request nor the stored match
// names anything.
func (c *Cycle) acceptDrive(drivePath string, req accept.Request) (Reply, error) {
	// Defensive position check in front of the HTTP shell's own validation:
	// garbage season/episode never reaches the store or the move layer.
	if err := req.Validate(); err != nil {
		return nil, err
	}

	c.mu.Lock()

	// 409 if a rip is already running for this drive
	for _, sess := range c.rips {
		if sess.DrivePath == drivePath && sess.Active() {
			c.mu.Unlock()
			return nil, ErrRipActive
		}
	}

	// Resolve name: request title > stored match. On fallback the stored
	// match is adopted wholesale (see accept.Request.MatchForDriveAccept) so
	// a bodyless Accept of a TMDb-matched TV disc still lands the Season N/
	// layout even if the Placement guess is "movie" (single-episode discs
	// fool the size heuristic).
	var stored *naming.Result
	if match, ok := c.providerMatches[drivePath]; ok {
		m := match
		stored = &m
	}
	res, ok := req.MatchForDriveAccept(stored)
	if !ok {
		c.mu.Unlock()
		return nil, ErrNoSuggestion
	}

	c.driveAccepts[drivePath] = driveAccept{
		result:  res,
		season:  req.TvSeason,
		episode: req.TvEpisode,
	}
	c.mu.Unlock()

	c.sse.Publish(sse.Event{
		Type:    "drive_accepted",
		Drive:   drivePath,
		Message: fmt.Sprintf("Name accepted: %s", res.Title),
	})
	logger.Info("Drive accept", "drive", drivePath, "title", res.Title)
	return Accepted{Title: res.Title}, nil
}

// undoDriveAccept cancels a pre-accepted name for a drive. Idempotent: with
// nothing stored it is still Done.
func (c *Cycle) undoDriveAccept(drivePath string) (Reply, error) {
	c.mu.Lock()
	delete(c.driveAccepts, drivePath)
	c.mu.Unlock()

	logger.Info("Drive undo-accept", "drive", drivePath)
	return Done{}, nil
}

// acceptRip accepts a rip's naming suggestion and moves to the library;
// while the rip runs it queues instead of moving files under the ripper.
func (c *Cycle) acceptRip(id int, req accept.Request) (Reply, error) {
	// Defensive position check (the HTTP shell validates first; non-HTTP
	// callers get the same guard).
	if err := req.Validate(); err != nil {
		return nil, err
	}

	session, ok := c.session(id)
	if !ok {
		return nil, ErrNotFound
	}

	outcome, result, err := c.accepts.Handle(session, req, c.dirs())
	// The outcome decides; the error only carries detail (ADR-0005). The
	// one errors.As here extracts the held paths' payload, not the
	// taxonomy.
	switch outcome {
	case accept.OutcomeCollision:
		var ce move.CollisionError
		if errors.As(err, &ce) {
			// The rip row now holds the Override question; the frontend
			// re-renders it from the session's collision field.
			return Collided{Paths: ce.Paths}, nil
		}
		return nil, err
	case accept.OutcomeQueued:
		return Queued{Updated: false}, nil
	case accept.OutcomeUpdated:
		return Queued{Updated: true}, nil
	default:
		if err != nil {
			return nil, err
		}
		return Moved{Result: result}, nil
	}
}

// acceptTitle accepts a single title from a multi-title rip.
func (c *Cycle) acceptTitle(id int, req accept.TitleRequest) (Reply, error) {
	// Defensive position check (the HTTP shell validates first; non-HTTP
	// callers get the same guard).
	if err := req.Validate(); err != nil {
		return nil, err
	}

	session, ok := c.session(id)
	if !ok {
		return nil, ErrNotFound
	}

	outcome, result, err := c.accepts.ExecuteTitle(session, req, c.dirs())
	// The outcome decides; the error only carries detail (ADR-0005). A held
	// title collision arrives as OutcomeCollision with the CollisionError
	// as detail: the shell answers 409 + collision body and the question
	// renders on the title's row (the hold is parked on the session).
	switch outcome {
	case accept.OutcomeCollision:
		return nil, err
	default:
		if err != nil {
			return nil, err
		}
		return Moved{Dest: result.Dest}, nil
	}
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
	// result == nil: the override was declined; the reply carries no result
	// so the caller answers with the declined body.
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
	}
	logger.Info("Drive plan toggled", "drive", cmd.DrivePath, "fields", fields)
	return Done{}, nil
}
