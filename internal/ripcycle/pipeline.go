package ripcycle

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"riply/internal/accept"
	"riply/internal/drive"
	"riply/internal/logger"
	"riply/internal/move"
	"riply/internal/naming"
	"riply/internal/placement"
	"riply/internal/rip"
	"riply/internal/ripressession"
	"riply/internal/sse"
)

// startRipForPath starts a rip on a drive that is already verified Ready.
// It is used by both the manual StartRip command and the autorip attempt.
func (c *Cycle) startRipForPath(drivePath string) (*ripressession.Session, error) {
	// Reject non-ready drives before doing any work. This check must not sit
	// behind a makemkvcon probe: that probe retries for up to ~54s.
	d, ok := c.scanner.Snapshot(drivePath)
	if !ok || d.State != drive.StateReady {
		return nil, ErrNoDiscReady
	}
	discSize := d.MediaSize
	discName := d.DiscName
	discHash := d.DiscHash
	// Warn (without blocking) if library history shows a previous rip of this disc.
	c.duplicateWarning(c.baseCtx, drivePath, discName, discHash)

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
	session := ripressession.New(c.ripCount, drivePath, discName, discHash, outDir, discSize, ripCancel, done)
	if match, ok := c.positions.Match(drivePath); ok {
		session.SetMatch(&match)
	}
	// Consume pre-accept if present (wins over auto-match). N1: carry the
	// explicit TV position through PendingAccept so the move lands Season N/.
	if acc, ok := c.positions.TakeAccept(drivePath); ok {
		a := acc.result
		session.SetMatch(&a)
		session.QueueRequest(&ripressession.QueuedRequest{Match: &a, Season: acc.season, Episode: acc.episode})
	}
	c.rips[c.ripCount] = session
	c.mu.Unlock()

	ripCounter := c.metrics.RipStarted()
	go func() {
		defer c.wg.Done()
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
					Drive:    drivePath,
					Message:  msg,
					Progress: p,
				})
			case rip.Failed:
				session.MarkError(e.Message)
			}
		}

		// A context cancellation counts as cancelled even before the state
		// flips, and in that case the session keeps its current state —
		// exactly as before: the complete-marking is skipped, not undone.
		var failed, cancelled bool
		var errMsg string
		if ripCtx.Err() != nil {
			snap := session.Snapshot()
			failed = snap.State == ripressession.StateError
			cancelled = true
			errMsg = snap.Error
		} else {
			failed, cancelled, errMsg = session.MarkComplete()
		}

		// The rip process has ended — the bookkeeping module owns what
		// that means for each counter (total counts every outcome; only a
		// failed rip counts as failed).
		ripCounter.Ended(failed)

		if failed {
			logger.Warn("Rip failed", "drive", drivePath, "error", errMsg)
			c.scanner.MarkRipEnded(drivePath, drive.RipFailed, session.DiscName)
			c.sse.Publish(sse.Event{Type: "rip_failed", Drive: drivePath, Message: fmt.Sprintf("Rip failed: %s", errMsg)})
			return
		}

		if cancelled {
			logger.Info("Rip cancelled", "drive", drivePath)
			c.scanner.MarkRipEnded(drivePath, drive.RipCanceled, session.DiscName)
			c.sse.Publish(sse.Event{Type: "rip_cancelled", Drive: drivePath, Message: "Rip cancelled"})
			return
		}

		logger.Info("Rip complete", "drive", drivePath)

		// Smart classification
		guess, medianMB := placement.Classify(outDir)
		logger.Debug("Classified rip", "guess", string(guess), "median_mb", fmt.Sprintf("%.1f", medianMB))

		// Parse title for display
		parsedTitle := naming.ParseTitle(discName)

		// Snapshot classification; if no auto-naming match exists, the
		// fallback search runs on ripcycle's own goroutine — SearchAuto may
		// chain movie and TV passes across rate-limited providers and must
		// never block every other HTTP handler and the drive poller for
		// seconds (the pre-adapter client had the same shape but only ever
		// made one call).
		autoMatch, hasAutoMatch := c.positions.Match(drivePath)
		session.SetClassification(string(guess), parsedTitle)
		if hasAutoMatch {
			session.SetMatch(&autoMatch)
			logger.Info("Auto-naming match available", "title", autoMatch.Title, "year", autoMatch.Year)
		}
		sessionMatch := session.CurrentMatch()
		cleanName := parsedTitle
		if cleanName == "" {
			cleanName = discName
		}
		shouldSearch := sessionMatch == nil && c.namer != nil && c.namer.Enabled() &&
			naming.Searchable(cleanName)

		if !shouldSearch && sessionMatch == nil && c.namer != nil && c.namer.Enabled() {
			logger.Info("Skipping post-rip metadata search", "drive", drivePath, "parsed", parsedTitle, "disc", discName)
		}

		var match *naming.Result
		if sessionMatch != nil {
			match = sessionMatch
		} else if shouldSearch {
			// Fallback: search after rip if no auto-match was found. A
			// classified type runs exactly that type's order; unclassified
			// runs the auto path (movie pass, then immediate TV pass).
			var (
				results []naming.Result
				err     error
			)
			if mt, ok := guess.MediaType(); ok {
				results, err = c.namer.Search(c.baseCtx, cleanName, mt)
			} else {
				results, err = c.namer.SearchAuto(c.baseCtx, cleanName)
			}
			if err == nil && len(results) > 0 {
				match = &results[0]
				logger.Info("Naming suggestion", "title", results[0].Title, "year", results[0].Year, "disc", discName)
			} else if err != nil {
				logger.Error("Metadata search after rip failed", "error", err)
			}
		}

		// Persist the search result onto the session. A manual name set or
		// drive accept that arrived while the search was in flight wins over
		// the automatic suggestion.
		if match != nil {
			session.AdoptMatchIfUnnamed(*match)
		}

		// Snapshot dirs (config accessor is itself race-safe vs a concurrent
		// PUT); the session fields are read through the record's interface.
		dirs := c.dirs()
		sessionMatch = session.CurrentMatch()

		// The Placement decision, resolved in one call and stored on the
		// record: the naming match is authoritative over the file-size
		// guess; an unknown guess floors to movie so the queued accept still
		// lands (the queue never stalls). Accept re-resolves only when a
		// request signal says otherwise. A nil library.Store must convert to
		// a nil Filler interface, not a typed-nil the fill would call into.
		var lib placement.Filler
		if c.lib != nil {
			lib = c.lib
		}
		d := placement.Decide(c.baseCtx, lib, session.DiscName,
			placement.Guess(session.Classification()), sessionMatch,
			placement.Request{}, placement.Decision{})
		logger.Info("Resolved media type", "guess", session.Classification(), "match_is_tv", sessionMatch != nil && sessionMatch.IsTV, "kind", string(d.Kind))
		if d.Kind == placement.TV {
			logger.Info("Autofilled TV position", "disc", session.DiscName, "season", d.Season, "episode", d.Episode)
		}

		// Populate per-title list
		titles := populateTitles(outDir, dirs.MoviesDir, dirs.TVDir, sessionMatch, string(d.Kind), d.Season, d.Episode)
		session.SetDecision(d, titles)

		// Auto-execute a queued accept if one is pending. The coordinator owns
		// the move, the Ripped-entry recording and the rip_accepted event; the
		// typed Result carries the decision (ADR-0005, ADR-0013) and the
		// pipeline switches on it once:
		//   NotQueued / Moved — completion bookkeeping proceeds.
		//   Held — a held Transfer keeps the Override question on the rip
		//     row; the drive still frees up (eject now, not on accept success
		//     — the rip itself is complete and its files are safely on disk).
		//   Blocked — the session errored inside ExecuteQueued; skip the
		//     completion bookkeeping below.
		//   Failed — no state change; completion bookkeeping proceeds.
		switch res := c.accepts.ExecuteQueued(session, dirs).(type) {
		case accept.Blocked:
			return
		case accept.Held:
			c.maybeAutoEject(drivePath, discName)
		case accept.Failed:
			logger.Warn("Queued accept failed; keeping completion bookkeeping", "id", session.ID, "error", res.Err)
		}

		// The scanner owns the transition (eject-during-rip drops it).
		c.scanner.MarkRipEnded(drivePath, drive.RipComplete, discName)
		ripCounter.Accepted()

		c.sse.Publish(sse.Event{
			Type:    "rip_complete",
			Drive:   drivePath,
			Message: "Rip completed",
		})
	}()

	return session, nil
}

// progressPayload converts one rip progress event to the wire payload and
// its display message — built once per event: the session's live record and
// the rip_progress publication share the same struct, so a field added to
// rip.Progress is threaded in one place.
func progressPayload(e rip.Progress) (*sse.Progress, string) {
	msg := fmt.Sprintf("Ripping: %.0f%%", e.Percent)
	if e.RipPhase == rip.RipScanning {
		msg = fmt.Sprintf("Scanning disc: %s", e.Phase)
	} else {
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
	}, msg
}

// startRip executes the manual StartRip command: the pipeline start plus the
// autorip gate — the first manual rip enables autorip for later inserts.
func (c *Cycle) startRip(drivePath string) (Reply, error) {
	session, err := c.startRipForPath(drivePath)
	if err != nil {
		return nil, err
	}
	c.manualRipStarted.Store(true)
	logger.Info("Manual rip started; autorip enabled for session", "drive", drivePath)
	return Started{Rip: session.ID}, nil
}

// populateTitles builds the per-title list with proposed destinations.
func populateTitles(ripDir, moviesDir, tvDir string, match *naming.Result, mediaType string, season, episode int) []*ripressession.Title {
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

	var titles []*ripressession.Title
	for _, p := range previews {
		titles = append(titles, &ripressession.Title{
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
func listFilesAsTitles(ripDir, mediaType string, season, episode int, acceptedName string, year int, match *naming.Result) []*ripressession.Title {
	var titles []*ripressession.Title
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
		titles = append(titles, &ripressession.Title{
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
