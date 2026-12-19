package ripcycle

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"riply/internal/accept"
	"riply/internal/drive"
	"riply/internal/logger"
	"riply/internal/metrics"
	"riply/internal/move"
	"riply/internal/naming"
	"riply/internal/placement"
	"riply/internal/rip"
	rs "riply/internal/ripressession"
	"riply/internal/sse"
)

// startRipForPath starts a rip on a drive that is already verified Ready.
// It is used by both the manual StartRip command and the autorip attempt.
func (c *Cycle) startRipForPath(drivePath string) (*rs.Session, error) {
	// Reject non-ready drives before doing any work. This check must not sit
	// behind a makemkvcon probe: an IsAvailable re-probe can block the
	// handler for up to one probeTimeout, and the drive state is already
	// the authority here.
	d, ok := c.scanner.Snapshot(drivePath)
	if !ok || d.State != drive.StateReady {
		return nil, ErrNoDiscReady
	}
	discSize := d.MediaSize
	discName := d.DiscName
	// Warn (without blocking) if library history shows a previous rip of this disc.
	c.duplicateWarning(c.baseCtx, drivePath, discName)

	// Fill-limit check (#101): block the rip when temp_dir usage plus the
	// estimated disc size would exceed temp_fill_limit_percent. Runs before
	// wg.Add so a blocked rip never registers with shutdown.
	if err := c.checkTempFillLimit(drivePath, discSize); err != nil {
		return nil, err
	}

	// Register the rip with the shutdown WaitGroup only after every early
	// return is past; a count added before a 400/404/409 would leak and stall
	// Shutdown for its whole deadline. The lock prevents Add from racing with
	// Wait during shutdown.
	c.ripMu.Lock()
	if c.shuttingDown.Load() {
		c.ripMu.Unlock()
		return nil, ErrShuttingDown
	}
	c.wg.Add(1)
	c.ripMu.Unlock()

	// The scanner owns the transition: the drive card flips to ripping.
	c.scanner.MarkRipping(drivePath, discName)

	// Build the output directory: canonical_name if set (manual naming),
	// otherwise the disc name (MakeMKV v2.0.0 refuses to overwrite existing
	// directories).
	timestamp := time.Now().Unix()
	dirName := discName
	// Snapshot TempDir before taking the cycle lock: the config accessor
	// takes the server's config mutex, and the lock order is cfg mutex →
	// cycle mutex, never reversed.
	tempDir := c.cfg().TempDir
	if match, ok := c.positions.Match(drivePath); ok && match.Title != "" {
		dirName = match.Title
	}
	outDir := filepath.Join(tempDir, fmt.Sprintf("%s_%d", move.SanitizeName(dirName), timestamp))

	// L7: best-effort preflight on the temp volume. A full temp dir fails the
	// rip midway (ripped titles, partial state); an early warning is better.
	// Unavailable stats are "unknown", not "full", so the rip still starts.
	if free, err := move.FreeSpace(tempDir); err != nil {
		logger.Debug("Free-space preflight unavailable", "temp_dir", tempDir, "error", err)
	} else {
		const gib = uint64(2 << 30)
		if free < gib {
			logger.Warn("Low free space on temp dir", "temp_dir", tempDir, "free_bytes", free, "free_mb", free/(1<<20))
		} else {
			logger.Info("Free-space preflight", "temp_dir", tempDir, "free_bytes", free, "free_mb", free/(1<<20))
		}
	}

	// Create cancel context before session struct. Drive addressing uses the
	// OS device path; the ripper maps it to its own enumeration (L4).
	ripCtx, ripCancel := context.WithCancel(c.baseCtx)
	done := make(chan struct{})

	// Create rip session
	c.mu.Lock()
	c.ripCount++
	session := rs.New(c.ripCount, drivePath, discName, outDir, discSize, ripCancel, done)
	c.adoptPosition(session, drivePath)
	// Consume pre-accept if present (wins over auto-match). N1: carry the
	// explicit TV position through PendingAccept so the move lands Season N/.
	if acc, ok := c.positions.TakeAccept(drivePath); ok {
		a := acc.result
		session.SetMatch(&a)
		session.QueueRequest(&rs.QueuedRequest{Match: &a, Season: acc.season, Episode: acc.episode})
	}
	c.rips[c.ripCount] = session
	c.mu.Unlock()

	ripCounter := c.metrics.RipStarted()
	go func() {
		defer c.wg.Done()
		c.runRip(ripCtx, session, drivePath, outDir, discName, ripCounter, done)
	}()

	// The start is a UI-visible state change: the drive card flips to
	// ripping and the rip row appears only through this event — every path
	// into this spine (manual StartRip, autorip) publishes it (ADR-0021).
	// Without it the first progress overlays patch a card that still
	// reads Ready, and the row never exists until an unrelated refetch.
	c.sse.Publish(sse.Event{
		Type:    "rip_started",
		RipID:   session.ID,
		Drive:   drivePath,
		Message: "Rip started",
		Views:   []string{"main"},
	})

	return session, nil
}

// runRip is the background spine of one started rip: it pumps the rip's
// progress events to the session and the SSE stream until the process
// ends, then hands the outcome to completeRip. The lock and WaitGroup
// discipline is the caller's (startRipForPath registered both before this
// goroutine exists); the sequence itself is the Rip cycle's completion
// bookkeeping, named so its ordering rules are pinned by tests through a
// second-class seam instead of only through a full fake rip.
func (c *Cycle) runRip(ripCtx context.Context, session *rs.Session, drivePath, outDir, discName string, ripCounter *metrics.RipCounter, done chan struct{}) {
	defer close(done)
	logger.Info("Rip", "drive_path", drivePath, "operation", "rip")
	progressCh := c.ripper.Rip(ripCtx, drivePath, outDir, session.DiscSizeBytes)
	for ev := range progressCh {
		switch e := ev.(type) {
		case rip.Progress:
			p, msg := progressPayload(e)
			session.SetProgress(p)
			logger.Debug("Rip progress", "phase", e.Phase, "percent", fmt.Sprintf("%.1f", e.Percent), "title_index", e.TitleIndex, "title_total", e.TitleTotal)
			c.sse.Publish(sse.Event{
				Type:     "rip_progress",
				RipID:    session.ID,
				Drive:    drivePath,
				Message:  msg,
				Progress: p,
			})
		case rip.Failed:
			session.MarkError(e.Message)
		}
	}

	c.finishRip(session, drivePath, outDir, discName, c.classifyEnded(ripCtx, session, outDir), ripCounter)
}

// classifyEnded turns the pump's end into the ripOutcome sum: exit
// classification (the session's terminal state) and, on the ended path,
// the rip dir's classification facts. Side effects beyond the record's
// own state transitions are finishRip's — this is the boundary, not the
// choreography.
func (c *Cycle) classifyEnded(ripCtx context.Context, session *rs.Session, outDir string) ripOutcome {
	// A context cancellation counts as cancelled even before the state
	// flips, and in that case the session keeps its current state —
	// exactly as before: the complete-marking is skipped, not undone.
	if ripCtx.Err() != nil {
		snap := session.Snapshot()
		if snap.State == rs.StateError {
			return ripOutcome{kind: ripFailed, err: errors.New(snap.Error)}
		}
		return ripOutcome{kind: ripCanceled}
	}
	failed, cancelled, errMsg := session.MarkComplete()
	switch {
	case failed:
		return ripOutcome{kind: ripFailed, err: errors.New(errMsg)}
	case cancelled:
		return ripOutcome{kind: ripCanceled}
	}
	guess, medianMB := placement.Classify(outDir)
	return ripOutcome{kind: ripEnded, stats: mkvStats{guess: guess, medianMB: medianMB}}
}

// mkvStats are the classification facts classifyEnded finds in the rip
// dir: the file-size heuristic's guess and its median-size evidence.
// Zero for failed/canceled — their outcome never reads the dir.
type mkvStats struct {
	guess    placement.Guess
	medianMB float64
}

// ripOutcome is the rip→ended boundary's typed sum, mirroring accept's
// typed-result style (ADR-0013/0016): exactly one of ended, failed,
// canceled, with the failed variant carrying the classified error and the
// ended variant the rip dir's classification facts.
type ripOutcome struct {
	kind  ripOutcomeKind
	err   error    // for failed: the classified rip error
	stats mkvStats // for ended: files/bytes found in outDir (or zero)
}

type ripOutcomeKind string

const (
	ripEnded    ripOutcomeKind = "ended"
	ripFailed   ripOutcomeKind = "failed"
	ripCanceled ripOutcomeKind = "canceled"
)

// finishRip is the ADR-0028 choreography, entered with the outcome in
// hand: the outcome's counter, then the per-outcome drive transition and
// event — stage one, synchronous (the drive frees, the completed rip's
// classification/naming/placement run, rip_complete publishes, the
// auto-eject fires) — and the async publish (stage two: the queued
// accept). Called by runRip and by tests (the order pin lives in
// finish_test.go). Everything session- and drive-derived is re-read
// through the record's interface — a manual name or accept that landed
// while the rip ran wins over the values the rip started with.
func (c *Cycle) finishRip(session *rs.Session, drivePath, outDir, discName string, out ripOutcome, ripCounter *metrics.RipCounter) {
	// The rip process has ended — the bookkeeping module owns what
	// that means for each counter (total counts every outcome; only a
	// failed rip counts as failed).
	ripCounter.Ended(out.kind == ripFailed)

	switch out.kind {
	case ripFailed:
		logger.Warn("Rip failed", "drive", drivePath, "error", out.err)
		c.scanner.MarkRipEnded(drivePath, drive.RipFailed, session.DiscName)
		c.sse.Publish(sse.Event{Type: "rip_failed", Drive: drivePath, Message: fmt.Sprintf("Rip failed: %s", out.err), Views: []string{"main"}})
		return

	case ripCanceled:
		logger.Info("Rip cancelled", "drive", drivePath)
		// An aborted rip never completed: its partial MKV is unusable, so
		// the output dir is removed instead of leaking the temp volume.
		if err := os.RemoveAll(outDir); err != nil {
			logger.Warn("Failed to remove cancelled rip dir", "path", outDir, "error", err)
		} else {
			logger.Info("Removed cancelled rip dir", "path", outDir)
		}
		c.scanner.MarkRipEnded(drivePath, drive.RipCanceled, session.DiscName)
		c.sse.Publish(sse.Event{Type: "rip_cancelled", Drive: drivePath, Message: "Rip cancelled", Views: []string{"main"}})
		return
	}

	logger.Info("Rip complete", "drive", drivePath)
	guess, medianMB := out.stats.guess, out.stats.medianMB
	logger.Debug("Classified rip", "guess", string(guess), "median_mb", fmt.Sprintf("%.1f", medianMB))

	// Parse title for display
	parsedTitle := naming.ParseTitle(discName)

	// Snapshot classification; if no auto-naming match exists, the
	// fallback search runs on ripcycle's own goroutine — SearchAuto may
	// chain movie and TV passes across rate-limited providers and must
	// never block every other HTTP handler and the drive poller for
	// seconds (the pre-adapter client had the same shape but only ever
	// made one call).
	session.SetClassification(string(guess), parsedTitle)
	if autoMatch, ok := c.adoptPosition(session, drivePath); ok {
		logger.Info("Auto-naming match available", "title", autoMatch.Title, "year", autoMatch.Year)
	}
	sessionMatch := session.CurrentMatch()
	cleanName := parsedTitle
	if cleanName == "" {
		cleanName = discName
	}

	// The fallback: when the session carries no match (no auto-match at
	// insert time), the suggestion module searches and adopts — session-
	// scoped here, so the drive's naming position is untouched, and
	// silent: the outcome shows on the rip row. A manual name set or
	// drive accept that arrived while the search was in flight wins
	// (the record's own rule, inside the module).
	if sessionMatch == nil {
		mediaType := ""
		if mt, ok := guess.MediaType(); ok {
			mediaType = string(mt)
		}
		// The adopted result lands on the session inside the module.
		c.suggest(c.baseCtx, drivePath, discName, cleanName, mediaType, session, false)
	}

	// Snapshot dirs (config accessor is itself race-safe vs a concurrent
	// PUT); the session fields are read through the record's interface.
	dirs := c.dirs()
	sessionMatch = session.CurrentMatch()

	// The Placement decision, resolved in one call and stored on the
	// record: the naming match is authoritative over the file-size
	// guess; an unknown guess floors to movie so the queued accept still
	// lands (the queue never stalls). Accept re-resolves only when a
	// request signal says otherwise. The store converts through
	// placement.LibraryFiller, so a nil library (history disabled) is a
	// nil Filler, not a typed-nil the fill would call into.
	d := placement.Decide(c.baseCtx, placement.LibraryFiller(c.lib), session.DiscName,
		placement.Guess(session.Classification()), sessionMatch,
		placement.Request{}, placement.Decision{})
	logger.Info("Resolved media type", "guess", session.Classification(), "match_is_tv", sessionMatch != nil && sessionMatch.IsTV, "kind", string(d.Kind))
	if d.Kind == placement.TV {
		logger.Info("Autofilled TV position", "disc", session.DiscName, "season", d.Season, "episode", d.Episode)
	}

	// Populate per-title list
	titles := populateTitles(outDir, dirs.MoviesDir, dirs.TVDir, sessionMatch, string(d.Kind), d.Season, d.Episode)
	session.SetDecision(d, titles)

	// Disc-finished stage (ADR-0028): the drive frees the moment the rip
	// finishes writing — the queued accept publishes in the background,
	// reading only the record's own fields (the files are temp-staged and
	// nothing after MakeMKV exits touches the drive hardware). Order inside
	// the stage: the transition, the event at its mutation site (ADR-0021),
	// then the auto-eject; the publishing stage spawns last and never
	// depends on the eject's outcome (a failed eject is logged, the
	// transfer proceeds).
	//
	// The scanner owns the transition (eject-during-rip drops it).
	c.scanner.MarkRipEnded(drivePath, drive.RipComplete, discName)
	ripCounter.Accepted()

	c.sse.Publish(sse.Event{
		Type:    "rip_complete",
		Drive:   drivePath,
		Message: "Rip completed",
		Views:   []string{"main"},
	})
	c.maybeAutoEject(drivePath, discName)

	// Publishing stage: the queued accept, asynchronous. Registered with
	// the shutdown WaitGroup (under the Add/Wait lock) so Shutdown waits
	// for the move; the accept lock keeps it serialized against any
	// manual accept on the record.
	c.ripMu.Lock()
	c.wg.Add(1)
	c.ripMu.Unlock()
	go func() {
		defer c.wg.Done()
		switch res := c.accepts.ExecuteQueued(session, dirs).(type) {
		case accept.Blocked:
			// The failure is parked on the record (FailTransfer); the
			// drive is already free (ADR-0028).
		case accept.Held:
			// The Override question stays on the rip row; nothing moves
			// until it is answered, and the queue never stalls on it.
		case accept.Failed:
			// The failure parks on the record — the row's Accept is the
			// Retry (ADR-0028) — unless the user canceled the transfer
			// themselves; a cancellation is not a failure.
			if !errors.Is(res.Err, move.ErrCanceled) {
				logger.Warn("Queued accept failed; parked for retry", "id", session.ID, "error", res.Err)
				session.FailTransfer(fmt.Sprintf("Transfer failed: %v", res.Err))
			}
		}
	}()
}

// progressPayload converts one rip progress event to the wire payload and
// its display message — built once per event: the session's live record and
// the rip_progress publication share the same struct, so a field added to
// rip.Progress is threaded in one place.
func progressPayload(e rip.Progress) (*sse.Progress, string) {
	msg := fmt.Sprintf("Ripping: %.0f%%", e.Percent)
	switch {
	case e.RipPhase == rip.RipPreparing && e.Detail == rip.DetailWaitingInfo:
		msg = "Waiting for disc info"
	case e.RipPhase == rip.RipPreparing:
		msg = "Preparing to rip"
	case e.RipPhase == rip.RipAnalyzing:
		msg = "Analyzing disc"
	default:
		if e.Phase != "" {
			msg = fmt.Sprintf("%s: %.0f%%", e.Phase, e.Percent)
		}
		if e.TitleTotal > 0 {
			msg = fmt.Sprintf("%s · saving title %d of %d", msg, e.TitleIndex, e.TitleTotal)
		}
	}
	return &sse.Progress{
		Title:          e.Title,
		Percent:        e.Percent,
		SpeedMBPS:      e.SpeedMBPS,
		TotalBytes:     e.TotalBytes,
		EstimatedTotal: e.EstimatedTotal,
		Phase:          e.Phase,
		TitleIndex:     e.TitleIndex,
		TitleTotal:     e.TitleTotal,
		RipPhase:       string(e.RipPhase),
		Detail:         e.Detail,
		PhaseStarted:   e.PhaseStarted,
	}, msg
}

// startRip executes the manual StartRip command: the pipeline start plus the
// autorip gate — the manual rip arms that drive (GLOSSARY.md: Armed
// (auto-rip)) for later inserts.
func (c *Cycle) startRip(drivePath string) (Reply, error) {
	session, err := c.startRipForPath(drivePath)
	if err != nil {
		return nil, err
	}
	c.setArmed(drivePath, true)
	logger.Info("Manual rip started; drive armed for autorip", "drive", drivePath)
	return Started{Rip: session.ID}, nil
}

// populateTitles builds the per-title list with proposed destinations.
func populateTitles(ripDir, moviesDir, tvDir string, match *naming.Result, mediaType string, season, episode int) []*rs.Title {
	if match == nil {
		// No naming match — just list files, named after the file itself.
		return listFilesAsTitles(ripDir, mediaType, season, episode, "", 0, nil)
	}

	title := match.Title
	year := match.Year

	previews, err := move.PreviewTitles(ripDir, move.Plan(moviesDir, tvDir, title, year, season, episode))
	if err != nil {
		// Fallback: just list files, named after the naming match.
		return listFilesAsTitles(ripDir, mediaType, season, episode, title, year, match)
	}

	var titles []*rs.Title
	for _, p := range previews {
		titles = append(titles, &rs.Title{
			SourceFile:          p.SourceFile,
			SizeMB:              p.SizeMB,
			IsMainFile:          p.IsMainFile,
			AcceptedName:        title,
			Year:                year,
			Match:               match,
			ProposedDestination: p.ProposedDestination,
			TvSeason:            p.TvSeason,
			TvEpisode:           p.TvEpisode,
			State:               "pending",
		})
	}

	return titles
}

// listFilesAsTitles lists the MKVs in ripDir as pending titles. acceptedName/
// year/tmdb come from a naming match when one exists; without one each title is
// named after its own file.
func listFilesAsTitles(ripDir, mediaType string, season, episode int, acceptedName string, year int, match *naming.Result) []*rs.Title {
	var titles []*rs.Title
	files, err := move.FindMKVs(ripDir)
	if err != nil || len(files) == 0 {
		return titles
	}
	biggest, err := move.BiggestFile(files)
	if err != nil {
		biggest = files[0]
	}
	for i, f := range files {
		info, err := os.Stat(f)
		if err != nil {
			continue
		}
		sizeMB := float64(info.Size()) / 1024 / 1024
		base := filepath.Base(f)
		isMain := f == biggest && mediaType == "movie"
		tvSeason, tvEpisode := 0, 0
		if season > 0 {
			tvSeason = season
			tvEpisode = episode + i
		}
		name := base
		if acceptedName != "" {
			name = acceptedName
		}
		titles = append(titles, &rs.Title{
			SourceFile:   base,
			SizeMB:       sizeMB,
			IsMainFile:   isMain,
			AcceptedName: name,
			Year:         year,
			Match:        match,
			State:        "pending",
			TvSeason:     tvSeason,
			TvEpisode:    tvEpisode,
		})
	}
	return titles
}
