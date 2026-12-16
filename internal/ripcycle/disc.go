package ripcycle

import (
	"context"
	"fmt"
	"strings"

	"riply/internal/drive"
	"riply/internal/logger"
	"riply/internal/naming"
	"riply/internal/sse"
)

// Disc is the drive face: the internal/drive event loop's single hook,
// called exactly where the six application hooks used to be. Discovered /
// Inserted / Gone clear the naming-position store for the drive and return
// the live config defaults for the scanner toggles; Ready reacts to the
// resolved disc (duplicate warning, auto-naming, autorip). Disc never
// blocks on MakeMKV or metadata providers — async work runs on ripcycle's
// own goroutines.
func (c *Cycle) Disc(n drive.DiscNotice) drive.DiscPlan {
	switch n.Kind {
	case drive.NoticeDiscovered, drive.NoticeInserted, drive.NoticeGone:
		c.positions.Clear(n.Drive)
		snap := c.cfg()
		return drive.DiscPlan{AutoSequence: snap.AutoSequence, AutoRip: snap.AutoRip}
	case drive.NoticeReady:
		c.discReady(n)
	case drive.NoticeHash:
		c.discHashSettled(n)
	}
	return drive.DiscPlan{}
}

// discHashSettled reacts to the background title scan that settled the
// disc fingerprint: the duplicate warning (hash-based when one resolved,
// name-based otherwise — the old at-ready check) runs here, once per
// resolved disc, gated on the drive's Auto-Sequence toggle as before.
// It runs after the card is ready, so a slow scan never delays naming.
func (c *Cycle) discHashSettled(n drive.DiscNotice) {
	if d, ok := c.scanner.Snapshot(n.Drive); ok && d.AutoSequenceEnabled {
		go c.duplicateWarning(c.baseCtx, n.Drive, n.DiscName, n.DiscHash)
	}
}

// discReady handles one resolved disc: the auto-naming gate checks and the
// naming_started event publish synchronously (the event loop publishes
// drive_ready right after this call, as before), while the provider search
// and the autorip attempt run on ripcycle goroutines.
func (c *Cycle) discReady(n drive.DiscNotice) {
	if c.namer != nil && c.namer.Enabled() {
		if d, ok := c.scanner.Snapshot(n.Drive); ok && d.AutoNamingEnabled {
			cleanName := naming.ParseTitle(n.DiscName)
			if naming.Searchable(cleanName) {
				logger.Info("Auto-naming started", "drive", n.Drive, "query", cleanName)
				c.positions.SetPending(n.Drive)
				c.sse.Publish(sse.Event{
					Type:    "naming_started",
					Drive:   n.Drive,
					Message: fmt.Sprintf("Searching metadata providers for %q%s...", cleanName, c.coverageSuffix("")),
				})
				go c.autoNamingSearch(n.Drive, n.DiscName, cleanName)
			} else {
				logger.Debug("Skipping auto-naming", "drive", n.Drive, "reason", "empty/unknown disc name")
			}
		} else {
			logger.Debug("Auto-naming disabled", "drive", n.Drive)
		}
	}

	go c.maybeStartAutoRip(n.Drive, n.DiscName)
}

// autoNamingSearch runs the insert-time provider search (movie pass first,
// TV pass on shortfall) off the cycle lock, stores the top match for the
// drive and adopts it into any active session on that drive that is still
// unnamed — a manual name or drive accept that landed meanwhile wins.
func (c *Cycle) autoNamingSearch(drivePath, discName, cleanName string) {
	defer c.positions.ClearPending(drivePath)
	// The suggestion module owns the gates, the auto pass, the adoption
	// (drive-scoped here: the position store plus unnamed active sessions)
	// and the naming_match / naming_failed events; this site owns only the
	// insert timing — the pending flag and the naming_started event were
	// published synchronously in discReady.
	c.suggest(c.baseCtx, drivePath, discName, cleanName, "", nil, true)
}

// duplicateWarning checks library history for a previous rip of this disc
// and publishes a warning SSE event. A non-empty disc hash is checked first
// — it is reliable even when the disc name is generic ("DVD_VIDEO"); the
// name-based check is the fallback. Failures are logged, never fatal.
func (c *Cycle) duplicateWarning(ctx context.Context, drivePath, discName, discHash string) {
	if c.lib == nil {
		return
	}
	if discHash != "" {
		hashMatches, err := c.lib.HashMatches(ctx, discHash)
		if err != nil {
			logger.Warn("Duplicate hash check failed", "disc", discName, "error", err)
			return
		}
		if len(hashMatches) == 0 {
			return
		}
		m := hashMatches[0]
		label := m.Title
		if label == "" {
			label = m.DiscName
		}
		logger.Info("Disc was ripped before (hash match)", "disc", discName, "hash", discHash, "title", m.Title, "path", m.OutputPath)
		c.sse.Publish(sse.Event{
			Type:    "rip_duplicate",
			Drive:   drivePath,
			Message: fmt.Sprintf("Disc already ripped (hash match): %q → %s", label, m.OutputPath),
		})
		return
	}
	if !naming.Searchable(discName) {
		return
	}
	matches, err := c.lib.RipMatches(ctx, discName)
	if err != nil {
		logger.Warn("Duplicate check failed", "disc", discName, "error", err)
		return
	}
	if len(matches) == 0 {
		return
	}
	m := matches[0]
	label := m.Title
	if label == "" {
		label = m.DiscName
	}
	logger.Info("Disc was ripped before", "disc", discName, "title", m.Title, "season", m.Season, "path", m.OutputPath)
	c.sse.Publish(sse.Event{
		Type:    "rip_duplicate",
		Drive:   drivePath,
		Message: fmt.Sprintf("Looks like you already ripped %q → %s", label, m.OutputPath),
	})
}

// maybeStartAutoRip reacts to a new disc becoming ready when Autorip is
// enabled for that drive. It guards against loops and races before starting
// the rip.
func (c *Cycle) maybeStartAutoRip(drivePath, discName string) {
	if !c.manualRipStarted.Load() {
		logger.Debug("Autorip skipped: no manual rip started yet", "drive", drivePath)
		return
	}
	if c.ripper == nil || !c.ripper.IsAvailable() {
		logger.Debug("Autorip skipped: MakeMKV unavailable", "drive", drivePath)
		return
	}
	if c.shuttingDown.Load() {
		logger.Debug("Autorip skipped: shutting down", "drive", drivePath)
		return
	}

	d, ok := c.scanner.Snapshot(drivePath)
	if !ok || d.State != drive.StateReady || !d.AutoRipEnabled {
		logger.Debug("Autorip skipped: drive not ready or disabled", "drive", drivePath, "state", d.State, "enabled", d.AutoRipEnabled)
		return
	}

	c.mu.Lock()
	if last, ok := c.lastAutoEjectedDisc[drivePath]; ok && strings.EqualFold(last, discName) {
		delete(c.lastAutoEjectedDisc, drivePath)
		c.mu.Unlock()
		logger.Info("Autorip skipped: same disc just auto-ejected", "drive", drivePath, "disc", discName)
		return
	}
	for _, sess := range c.rips {
		if sess.DrivePath == drivePath && sess.Active() {
			c.mu.Unlock()
			logger.Debug("Autorip skipped: rip already active", "drive", drivePath)
			return
		}
	}
	c.mu.Unlock()

	logger.Info("Auto-starting rip", "drive", drivePath, "disc", discName)
	c.sse.Publish(sse.Event{
		Type:    "drive_loading",
		Drive:   drivePath,
		Message: "Autorip starting...",
		Views:   []string{"main"},
	})
	if _, err := c.startRipForPath(drivePath); err != nil {
		logger.Warn("Autorip failed to start rip", "drive", drivePath, "error", err)
	}
}
