package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"riply/internal/accept"
	"riply/internal/config"
	"riply/internal/drive"
	"riply/internal/library"
	"riply/internal/logger"
	"riply/internal/metrics"
	"riply/internal/move"
	"riply/internal/naming"
	"riply/internal/placement"
	"riply/internal/rip"
	"riply/internal/ripressession"
	"riply/internal/sse"
	"riply/internal/version"
	"riply/web"
)

// maxRequestBody bounds every request body we decode — all are tiny JSON, so
// the limit only stops abusive or runaway clients (M7).
const maxRequestBody = 2 << 20 // 2 MiB

// decodeJSON decodes the request body into v under maxRequestBody.
// Empty body (io.EOF): required bodies get 400; optional ones (the two Accept
// endpoints — the frontend POSTs them with no body, see app.js acceptRip/
// acceptName) keep zero values and succeed. Malformed or oversized JSON
// answers 400 and returns false. 400 is the documented response to an
// oversized body: MaxBytesReader surfaces the failure mid-decode and these
// handlers treat any undecodable body the same way.
func decodeJSON(w http.ResponseWriter, r *http.Request, v any, required bool) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBody)
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		if errors.Is(err, io.EOF) && !required {
			return true // no body provided; zero values are the contract
		}
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return false
	}
	return true
}

// Server holds all dependencies and serves HTTP requests.
type Server struct {
	cfg     *config.Config
	cfgPath string // path to config file for persistence
	scanner *drive.Scanner
	ripper  rip.Ripper
	namer   *naming.Chain
	sseMgr  *sse.Manager
	metrics *metrics.Metrics
	lib     *library.Store

	// scanMu serialises library scans; reset refuses to overlap a running scan.
	scanMu sync.Mutex

	// providerMatches maps drivePath → best TMDb match found by auto-naming.
	// Populated when a disc is inserted and TMDb search completes.
	providerMatches map[string]naming.Result
	// driveAccepts maps drivePath → name the user accepted before/without a rip.
	// Cleared on disc insert/eject and on manual rename; consumed when a rip starts.
	driveAccepts map[string]driveAccept
	// lastAutoEjectedDisc guards against auto-ripping the same disc that was
	// just auto-ejected. Keyed by drive path; value is the disc name.
	lastAutoEjectedDisc map[string]string
	mu                  sync.Mutex
	rips                map[int]*ripressession.Session
	ripCount            int

	// accepts owns the Accept (a rip) state machine: queueing, queued
	// auto-execution, title accepts and undo. HTTP handlers decode requests
	// and map outcomes; the pipeline itself lives in internal/accept.
	accepts *accept.Coordinator

	// Graceful shutdown fields.
	baseCtx      context.Context
	cancelBase   context.CancelFunc
	wg           sync.WaitGroup
	ripMu        sync.Mutex
	shuttingDown atomic.Bool

	// manualRipStarted is set true the first time the user manually starts a
	// rip. Until then, MaybeStartAutoRip is a no-op so Riply does not auto-rip
	// a disc that was already in the tray at startup.
	manualRipStarted atomic.Bool
}

// driveAccept is a pre-rip drive-level accept. Season/Episode (N1) carry an
// explicit TV position from the accept request; 0 means unset.
type driveAccept struct {
	result  naming.Result
	season  int
	episode int
}

// New creates a new Server.
func New(cfg *config.Config, cfgPath string, scanner *drive.Scanner, ripper rip.Ripper, namer *naming.Chain, sseMgr *sse.Manager, m *metrics.Metrics, lib *library.Store) *Server {
	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{
		cfg:                 cfg,
		cfgPath:             cfgPath,
		scanner:             scanner,
		ripper:              ripper,
		namer:               namer,
		sseMgr:              sseMgr,
		metrics:             m,
		lib:                 lib,
		rips:                make(map[int]*ripressession.Session),
		driveAccepts:        make(map[string]driveAccept),
		lastAutoEjectedDisc: make(map[string]string),
		providerMatches:     make(map[string]naming.Result),
		baseCtx:             ctx,
		cancelBase:          cancel,
	}
	// The accept coordinator owns the whole Accept pipeline; the fill-limit
	// policy and auto-eject stay here — they are config/drive concerns, not
	// accept concerns.
	s.accepts = accept.NewCoordinator(ctx, lib, sseMgr, s.checkMoveFillLimit, s.maybeAutoEject)
	return s
}

// dirs snapshots the destination directories under the server lock so a
// concurrent config PUT cannot race the move.
func (s *Server) dirs() accept.Dirs {
	s.mu.Lock()
	defer s.mu.Unlock()
	return accept.Dirs{MoviesDir: s.cfg.MoviesDir, TVDir: s.cfg.TVDir()}
}

// resolveDrive maps the {index} URL parameter to a drive path. When the
// client echoes ?path= (the frontend stores it per drive card), a mismatch
// means the drive list changed since the page rendered — e.g. a USB device
// was replugged and index N now addresses a different drive. Reject with 409
// instead of acting on the wrong device. On failure the error response is
// written here; ok=false means the caller must return immediately.
func (s *Server) resolveDrive(w http.ResponseWriter, r *http.Request) (string, bool) {
	index, err := strconv.Atoi(r.PathValue("index"))
	if err != nil {
		http.Error(w, "invalid drive index", http.StatusBadRequest)
		return "", false
	}
	drives := s.scanner.All()
	if index < 0 || index >= len(drives) {
		http.Error(w, "drive not found", http.StatusNotFound)
		return "", false
	}
	drivePath := drives[index].Path
	if want := r.URL.Query().Get("path"); want != "" && want != drivePath {
		logger.Warn("Drive changed since page render", "index", index, "expected", want, "found", drivePath)
		http.Error(w, "drive changed, refresh", http.StatusConflict)
		return "", false
	}
	return drivePath, true
}

// StartAutoNaming is a public wrapper for startAutoNaming.
func (s *Server) StartAutoNaming(drivePath, discName string) {
	s.startAutoNaming(drivePath, discName)
}

// DuplicateCheck publishes a warning if this disc was ripped before. The
// hash comes from the scanner state set during resolveDiscName.
func (s *Server) DuplicateCheck(ctx context.Context, drivePath, discName string) {
	hash := ""
	if d, ok := s.scanner.Snapshot(drivePath); ok {
		hash = d.DiscHash
	}
	s.duplicateWarning(ctx, drivePath, discName, hash)
}

// AutoSequenceDefault reports the global Auto-Sequence config default for a
// newly inserted disc.
func (s *Server) AutoSequenceDefault() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg.AutoSequence
}

// AutoRipDefault reports the global Autorip config default for a newly
// inserted disc.
func (s *Server) AutoRipDefault() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg.AutoRip
}

// MaybeStartAutoRip is called by the drive event loop when a new disc becomes
// Ready and Autorip is enabled for that drive. It guards against loops and
// races before starting the rip.
func (s *Server) MaybeStartAutoRip(drivePath, discName string) {
	if !s.manualRipStarted.Load() {
		logger.Debug("Autorip skipped: no manual rip started yet", "drive", drivePath)
		return
	}
	if s.ripper == nil || !s.ripper.IsAvailable() {
		logger.Debug("Autorip skipped: MakeMKV unavailable", "drive", drivePath)
		return
	}
	if s.shuttingDown.Load() {
		logger.Debug("Autorip skipped: shutting down", "drive", drivePath)
		return
	}

	d, ok := s.scanner.Snapshot(drivePath)
	if !ok || d.State != drive.StateReady || !d.AutoRipEnabled {
		logger.Debug("Autorip skipped: drive not ready or disabled", "drive", drivePath, "state", d.State, "enabled", d.AutoRipEnabled)
		return
	}

	s.mu.Lock()
	if last, ok := s.lastAutoEjectedDisc[drivePath]; ok && strings.EqualFold(last, discName) {
		delete(s.lastAutoEjectedDisc, drivePath)
		s.mu.Unlock()
		logger.Info("Autorip skipped: same disc just auto-ejected", "drive", drivePath, "disc", discName)
		return
	}
	for _, sess := range s.rips {
		if sess.DrivePath == drivePath && sess.Active() {
			s.mu.Unlock()
			logger.Debug("Autorip skipped: rip already active", "drive", drivePath)
			return
		}
	}
	s.mu.Unlock()

	logger.Info("Auto-starting rip", "drive", drivePath, "disc", discName)
	s.sseMgr.Publish(sse.Event{
		Type:    "drive_loading",
		Drive:   drivePath,
		Message: "Autorip starting...",
	})
	if _, err := s.startRipForPath(drivePath); err != nil {
		logger.Warn("Autorip failed to start rip", "drive", drivePath, "error", err)
	}
}

// ClearNamingMatch removes any stored TMDb match for the drive.
func (s *Server) ClearNamingMatch(drivePath string) {
	s.mu.Lock()
	delete(s.providerMatches, drivePath)
	delete(s.driveAccepts, drivePath)
	s.mu.Unlock()
}

// RegisterRoutes sets up all HTTP routes on the stdlib http.ServeMux.
func (s *Server) RegisterRoutes(mux *http.ServeMux) {
	// API routes
	mux.HandleFunc("GET /api/status", s.handleStatus)
	mux.HandleFunc("GET /api/drives", s.handleDrives)
	mux.HandleFunc("POST /api/drives/{index}/start", s.handleStartRip)
	mux.HandleFunc("POST /api/drives/{index}/eject", s.handleEject)
	mux.HandleFunc("PUT /api/drives/{index}/auto-naming", s.handleToggleAutoNaming)
	mux.HandleFunc("PUT /api/drives/{index}/auto-sequence", s.handleToggleAutoSequence)
	mux.HandleFunc("PUT /api/drives/{index}/autorip", s.handleToggleAutoRip)
	mux.HandleFunc("PUT /api/drives/{index}/name", s.handleSetName)
	mux.HandleFunc("POST /api/drives/{index}/accept", s.handleDriveAccept)
	mux.HandleFunc("POST /api/drives/{index}/undo-accept", s.handleDriveUndoAccept)
	mux.HandleFunc("GET /api/rips", s.handleListRips)
	mux.HandleFunc("POST /api/rips/{id}/cancel", s.handleCancelRip)
	mux.HandleFunc("POST /api/rips/{id}/accept", s.handleAccept)
	mux.HandleFunc("POST /api/rips/{id}/accept-title", s.handleAcceptTitle)
	mux.HandleFunc("POST /api/rips/{id}/undo-accept", s.handleUndoAccept)
	mux.HandleFunc("POST /api/rips/{id}/resolve-collision", s.handleResolveCollision)
	mux.HandleFunc("POST /api/rips/{id}/cancel-transfer", s.handleCancelTransfer)
	mux.HandleFunc("GET /api/search", s.handleSearch)
	mux.HandleFunc("GET /api/library", s.handleGetLibrary)
	mux.HandleFunc("POST /api/library/scan", s.handleScanLibrary)
	mux.HandleFunc("POST /api/library/reset", s.handleResetLibrary)
	mux.HandleFunc("GET /api/paths", s.handlePaths)
	mux.HandleFunc("GET /api/paths/browse", s.handlePathsBrowse)
	mux.HandleFunc("GET /api/config", s.handleGetConfig)
	mux.HandleFunc("PUT /api/config", s.handlePutConfig)
	mux.HandleFunc("GET /api/metrics", s.handleMetrics)

	// SSE endpoint
	mux.HandleFunc("GET /events", s.handleSSE)

	// Static files from the embedded asset tree.
	staticFS, err := fs.Sub(web.FS, "static")
	if err != nil {
		// Cannot happen for an embedded path; serve API routes only.
		logger.Error("Embedded static filesystem unavailable", "error", err)
		return
	}
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(staticFS)))

	// Frontend
	mux.HandleFunc("GET /", s.handleIndex)
}

// handleDrives lists all drives, merging auto-naming matches.
func (s *Server) handleDrives(w http.ResponseWriter, r *http.Request) {
	drives := s.scanner.All()

	// Merge naming matches into drive responses
	outMediaTypes := make([]string, len(drives))
	s.mu.Lock()
	for i := range drives {
		if match, ok := s.providerMatches[drives[i].Path]; ok {
			drives[i].CanonicalName = match.Title
			drives[i].CanonicalYear = match.Year
			drives[i].CanonicalProvider = match.Provider
			drives[i].CanonicalExtID = match.MatchID()
			drives[i].Poster = match.Poster
			// Snapshot the resolved type under lock; the out loop below runs
			// without s.mu and must not touch providerMatches again.
			outMediaTypes[i] = string(placement.Resolve(placement.GuessMovie, &match, false, 0))
		}
	}
	// Merge drive-level accepts (pre-accepted before rip started)
	for i := range drives {
		if acc, ok := s.driveAccepts[drives[i].Path]; ok {
			drives[i].AcceptedName = acc.result.Title
			drives[i].AcceptedYear = acc.result.Year
		}
	}
	s.mu.Unlock()

	s.mu.Lock()
	autoSeq := s.cfg.AutoSequence
	s.mu.Unlock()

	var lastRip *lastRipInfo
	if autoSeq && s.lib != nil {
		if lr, ok := s.lib.LastRip(r.Context()); ok {
			lastRip = &lastRipInfo{Title: lr.Title, Year: lr.Year, MediaType: lr.MediaType, Season: lr.Season, Episode: lr.Episode, Provider: lr.Provider, MatchID: matchIDOrLegacy(lr)}
		}
	}

	out := make([]driveResponse, len(drives))
	for i, d := range drives {
		resp := driveResponse{Drive: d}
		if outMediaTypes[i] != "" {
			resp.MediaType = outMediaTypes[i]
		}
		s.mu.Lock()
		match, haveMatch := s.providerMatches[d.Path]
		s.mu.Unlock()
		var matchPtr *naming.Result
		if haveMatch {
			m := match
			matchPtr = &m
		}
		if s.lib != nil {
			// Up next: pure library continuation for the series on this disc.
			if pos, ok := placement.NextUp(r.Context(), s.lib, d.DiscName, matchPtr); ok {
				resp.NextUp = &nextUpInfo{
					Series:  placement.SeriesName(d.DiscName, matchPtr),
					Season:  pos.Season,
					Episode: pos.Episode,
				}
			}
		}
		if lastRip != nil && resp.AutoSequenceEnabled {
			resp.LastRip = lastRip
			if d.HasDisc {
				// Suggested for this disc: episode marker or library next-up,
				// never floored — no basis means no suggestion.
				if pos, ok := placement.Suggest(r.Context(), s.lib, d.DiscName, matchPtr); ok {
					resp.Suggest = &suggestInfo{Season: pos.Season, Episode: pos.Episode}
				}
			}
		}
		// Needs your input: a disc is sitting in the drive and Riply could
		// produce neither a title match nor any usable suggestion — nothing
		// to auto-place with, nothing to show. The frontend hides the cue
		// while a rip is in progress on the drive.
		resp.NeedsInput = d.HasDisc && resp.MediaType == "" && resp.Suggest == nil && resp.NextUp == nil
		out[i] = resp
	}

	writeJSON(w, out)
}

// startRipForPath starts a rip on a drive that is already verified Ready.
// It is used by both the manual HTTP handler and the Autorip hook.
func (s *Server) startRipForPath(drivePath string) (*ripressession.Session, error) {
	// Reject non-ready drives before doing any work. This check must not sit
	// behind a makemkvcon probe: that probe retries for up to ~54s.
	d, ok := s.scanner.Snapshot(drivePath)
	if !ok || d.State != drive.StateReady {
		return nil, errors.New("no disc ready")
	}
	discSize := d.MediaSize
	discName := d.DiscName
	discHash := d.DiscHash
	// Warn (without blocking) if library history shows a previous rip of this disc.
	s.duplicateWarning(s.baseCtx, drivePath, discName, discHash)

	// Fill-limit check (#101): block the rip when temp_dir usage plus the
	// estimated disc size would exceed temp_fill_limit_percent. Runs before
	// wg.Add so a blocked rip never registers with shutdown.
	if err := s.checkTempFillLimit(drivePath, discSize); err != nil {
		return nil, err
	}

	// Register the rip with the shutdown WaitGroup only after every early
	// return is past; a count added before a 400/404/409 would leak and stall
	// Shutdown for its whole deadline. The lock prevents Add from racing with
	// Wait during shutdown.
	s.ripMu.Lock()
	if s.shuttingDown.Load() {
		s.ripMu.Unlock()
		return nil, errors.New("shutting down")
	}
	s.wg.Add(1)
	s.ripMu.Unlock()

	// Update drive state
	s.scanner.UpdateState(drivePath, drive.StateRipping, discName)

	// Build the output directory: canonical_name if set (manual naming),
	// otherwise the disc name (MakeMKV v2.0.0 refuses to overwrite existing
	// directories).
	timestamp := time.Now().Unix()
	dirName := discName
	s.mu.Lock()
	if match, ok := s.providerMatches[drivePath]; ok && match.Title != "" {
		dirName = match.Title
	}
	// Snapshot TempDir under lock to avoid race with concurrent PUT
	tempDir := s.cfg.TempDir
	s.mu.Unlock()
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
	ripCtx, ripCancel := context.WithCancel(s.baseCtx)
	done := make(chan struct{})

	// Create rip session
	s.mu.Lock()
	s.ripCount++
	session := ripressession.New(s.ripCount, drivePath, discName, discHash, outDir, discSize, ripCancel, done)
	if match, ok := s.providerMatches[drivePath]; ok {
		session.SetMatch(&match)
	}
	// Consume pre-accept if present (wins over auto-match). N1: carry the
	// explicit TV position through PendingAccept so the move lands Season N/.
	if acc, ok := s.driveAccepts[drivePath]; ok {
		a := acc.result
		session.SetMatch(&a)
		session.QueueAccept(&ripressession.PendingAccept{Match: &a, Season: acc.season, Episode: acc.episode})
		delete(s.driveAccepts, drivePath)
	}
	s.rips[s.ripCount] = session
	s.mu.Unlock()

	s.metrics.ActiveRips.Add(1)
	go func() {
		defer s.wg.Done()
		defer close(done)
		logger.Info("Rip", "drive_path", drivePath, "operation", "rip")
		progressCh := s.ripper.Rip(ripCtx, drivePath, outDir, session.DiscSizeBytes)
		for p := range progressCh {
			switch p.Status {
			case "ripping":
				session.SetProgress(&sse.Progress{Title: p.Title, Percent: p.Percent, SpeedMBPS: p.SpeedMBPS, TotalBytes: p.TotalBytes, EstimatedTotal: p.EstimatedTotal, Phase: p.Phase, TitleIndex: p.TitleIndex, TitleTotal: p.TitleTotal, RipPhase: p.RipPhase})
			case "error":
				session.MarkError(p.Message)
			}

			if p.Status == "ripping" {
				logger.Debug("Rip progress", "phase", p.Phase, "percent", fmt.Sprintf("%.1f", p.Percent), "title_index", p.TitleIndex, "title_total", p.TitleTotal)
				var msg string
				if p.RipPhase == "scanning" {
					msg = fmt.Sprintf("Scanning disc: %s", p.Phase)
				} else {
					msg = fmt.Sprintf("Ripping: %.0f%%", p.Percent)
					if p.Phase != "" {
						msg = fmt.Sprintf("%s: %.0f%%", p.Phase, p.Percent)
					}
					if p.TitleTotal > 0 {
						msg = fmt.Sprintf("%s · saving title %d of %d", msg, p.TitleIndex, p.TitleTotal)
					}
				}
				s.sseMgr.Publish(sse.Event{
					Type:     "rip_progress",
					Drive:    drivePath,
					Message:  msg,
					Progress: &sse.Progress{Title: p.Title, Percent: p.Percent, SpeedMBPS: p.SpeedMBPS, TotalBytes: p.TotalBytes, EstimatedTotal: p.EstimatedTotal, Phase: p.Phase, TitleIndex: p.TitleIndex, TitleTotal: p.TitleTotal, RipPhase: p.RipPhase},
				})
			}
		}

		s.metrics.ActiveRips.Add(-1)
		s.metrics.TotalRips.Add(1)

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

		if failed {
			logger.Warn("Rip failed", "drive", drivePath, "error", errMsg)
			s.metrics.FailedRips.Add(1)
			s.scanner.UpdateState(drivePath, drive.StateError, session.DiscName)
			s.sseMgr.Publish(sse.Event{Type: "rip_failed", Drive: drivePath, Message: fmt.Sprintf("Rip failed: %s", errMsg)})
			return
		}

		if cancelled {
			logger.Info("Rip cancelled", "drive", drivePath)
			s.scanner.UpdateState(drivePath, drive.StateReady, session.DiscName)
			s.sseMgr.Publish(sse.Event{Type: "rip_cancelled", Drive: drivePath, Message: "Rip cancelled"})
			return
		}

		logger.Info("Rip complete", "drive", drivePath)

		// Smart classification
		guess, medianMB := placement.Classify(outDir)
		logger.Debug("Classified rip", "guess", string(guess), "median_mb", fmt.Sprintf("%.1f", medianMB))

		// Parse title for display
		parsedTitle := naming.ParseTitle(discName)

		// Snapshot classification under lock; if no auto-naming match exists,
		// the fallback search runs OUTSIDE s.mu — SearchAuto may chain movie
		// and TV passes across rate-limited providers and must never block
		// every other HTTP handler and the drive poller for seconds (the
		// pre-adapter client had the same shape but only ever made one call).
		s.mu.Lock()
		autoMatch, hasAutoMatch := s.providerMatches[drivePath]
		s.mu.Unlock()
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
		shouldSearch := sessionMatch == nil && s.namer != nil && s.namer.Enabled() &&
			naming.Searchable(cleanName)

		if !shouldSearch && sessionMatch == nil && s.namer != nil && s.namer.Enabled() {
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
				results, err = s.namer.Search(s.baseCtx, cleanName, mt)
			} else {
				results, err = s.namer.SearchAuto(s.baseCtx, cleanName)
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

		// Snapshot MoviesDir and session fields under lock to avoid races with concurrent PUT/accept
		dirs := s.dirs()
		snap := session.Snapshot()
		sessionMatch = snap.Match

		// The Placement decision, made once: the naming match is
		// authoritative over the file-size guess; an unknown guess floors to
		// movie so the queued accept still lands (the queue never stalls).
		kind := placement.Resolve(placement.Guess(snap.Classification), sessionMatch, false, 0)
		logger.Info("Resolved media type", "guess", snap.Classification, "match_is_tv", sessionMatch != nil && sessionMatch.IsTV, "kind", string(kind))

		// Fill the TV position from library history: an explicit marker on
		// the disc wins, otherwise continue after the highest stored episode.
		pos := placement.Fill(s.baseCtx, s.lib, session.DiscName, sessionMatch, kind == placement.TV)
		if kind == placement.TV {
			logger.Info("Autofilled TV position", "disc", session.DiscName, "season", pos.Season, "episode", pos.Episode)
		}

		// Populate per-title list
		destRoot := dirs.MoviesDir
		if kind == placement.TV {
			destRoot = dirs.TVDir
		}
		titles := populateTitles(outDir, destRoot, sessionMatch, string(kind), pos.Season, pos.Episode)
		session.SetPlan(string(kind), pos.Season, pos.Episode, titles)

		// Auto-execute a queued accept if one is pending. The coordinator owns
		// the move, the Ripped-entry recording and the rip_accepted event; the
		// fill-limit surface here is the session itself (no HTTP caller to
		// answer), so a blocked move marks the session errored (inside
		// ExecuteQueued) and skips the completion bookkeeping below.
		if !failed && !cancelled {
			if _, err := s.accepts.ExecuteQueued(session, dirs); err != nil {
				var fle accept.FillLimitError
				if errors.As(err, &fle) {
					return
				}
				var ce move.CollisionError
				if errors.As(err, &ce) {
					// A held Transfer keeps the Override question on the rip
					// row; the ripping queue moves on and the drive still
					// frees up (eject now, not on accept success — the rip
					// itself is complete and its files are safely on disk).
					s.maybeAutoEject(drivePath, discName)
					// Fall through: the completion bookkeeping below
					// proceeds exactly as before the hold existed.
				}
				// Move failure: no state change; the completion bookkeeping
				// below proceeds exactly as before the coordinator existed.
			}
		}

		// Update drive state
		s.scanner.UpdateState(drivePath, drive.StateComplete, discName)
		s.metrics.SuccessfulRips.Add(1)

		s.sseMgr.Publish(sse.Event{
			Type:    "rip_complete",
			Drive:   drivePath,
			Message: "Rip completed",
		})
	}()

	return session, nil
}

// handleStartRip starts a rip on the given drive.
func (s *Server) handleStartRip(w http.ResponseWriter, r *http.Request) {
	if s.ripper == nil || !s.ripper.IsAvailable() {
		http.Error(w, "MakeMKV not installed", http.StatusServiceUnavailable)
		return
	}

	drivePath, ok := s.resolveDrive(w, r)
	if !ok {
		return
	}

	session, err := s.startRipForPath(drivePath)
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}

	// First manual rip of the session enables autorip for later inserts.
	s.manualRipStarted.Store(true)
	logger.Info("Manual rip started; autorip enabled for session", "drive", drivePath)

	writeJSON(w, map[string]int{"rip_id": session.ID})
}

// startAutoNaming kicks off a metadata-provider search when a disc is
// inserted. It checks the auto-naming toggle for the drive before proceeding.
func (s *Server) startAutoNaming(drivePath, discName string) {
	if s.namer == nil || !s.namer.Enabled() {
		return
	}

	drive, ok := s.scanner.Snapshot(drivePath)
	if !ok || !drive.AutoNamingEnabled {
		logger.Debug("Auto-naming disabled", "drive", drivePath)
		return
	}

	// Clean the disc name for better search results
	cleanName := naming.ParseTitle(discName)
	if !naming.Searchable(cleanName) {
		logger.Debug("Skipping auto-naming", "drive", drivePath, "reason", "empty/unknown disc name")
		return
	}

	logger.Info("Auto-naming started", "drive", drivePath, "query", cleanName)

	s.sseMgr.Publish(sse.Event{
		Type:    "naming_started",
		Drive:   drivePath,
		Message: fmt.Sprintf("Searching metadata providers for %q...", cleanName),
	})

	go func() {
		// Movie pass first; when it comes up short, the TV pass runs
		// immediately — naming never waits for the rip.
		results, err := s.namer.SearchAuto(s.baseCtx, cleanName)
		if err != nil {
			s.sseMgr.Publish(sse.Event{
				Type:    "naming_failed",
				Drive:   drivePath,
				Message: fmt.Sprintf("Auto-naming failed: %v", err),
			})
			return
		}
		if len(results) == 0 {
			s.sseMgr.Publish(sse.Event{
				Type:    "naming_failed",
				Drive:   drivePath,
				Message: "Auto-naming: no metadata match found",
			})
			return
		}

		// Store the top match on the drive for later use
		s.mu.Lock()
		s.providerMatches[drivePath] = results[0]
		for _, sess := range s.rips {
			if sess.DrivePath == drivePath && sess.Active() {
				sess.AdoptMatchIfUnnamed(results[0])
			}
		}
		s.mu.Unlock()

		logger.Info("Auto-named", "title", results[0].Title, "year", results[0].Year, "disc", discName)

		s.sseMgr.Publish(sse.Event{
			Type:    "naming_match",
			Drive:   drivePath,
			Message: fmt.Sprintf("Found match: %s (%d)", results[0].Title, results[0].Year),
		})
	}()
}

// handleToggleAutoNaming toggles auto-naming for a drive.
func (s *Server) handleToggleAutoNaming(w http.ResponseWriter, r *http.Request) {
	drivePath, ok := s.resolveDrive(w, r)
	if !ok {
		return
	}

	var body struct {
		Enabled bool `json:"enabled"`
	}
	if !decodeJSON(w, r, &body, true) {
		return
	}

	s.scanner.SetAutoNaming(drivePath, body.Enabled)
	logger.Info("Auto-naming set", "enabled", body.Enabled, "drive", drivePath)

	writeJSON(w, map[string]string{"status": "ok", "auto_naming": fmt.Sprintf("%v", body.Enabled)})
}

// handleToggleAutoSequence toggles Auto-Sequence for a drive.
func (s *Server) handleToggleAutoSequence(w http.ResponseWriter, r *http.Request) {
	drivePath, ok := s.resolveDrive(w, r)
	if !ok {
		return
	}

	var body struct {
		Enabled bool `json:"enabled"`
	}
	if !decodeJSON(w, r, &body, true) {
		return
	}

	s.scanner.SetAutoSequence(drivePath, body.Enabled)
	logger.Info("Auto-sequence set", "enabled", body.Enabled, "drive", drivePath)

	writeJSON(w, map[string]string{"status": "ok", "auto_sequence": fmt.Sprintf("%v", body.Enabled)})
}

// handleToggleAutoRip toggles Autorip for a drive.
func (s *Server) handleToggleAutoRip(w http.ResponseWriter, r *http.Request) {
	drivePath, ok := s.resolveDrive(w, r)
	if !ok {
		return
	}

	var body struct {
		Enabled bool `json:"enabled"`
	}
	if !decodeJSON(w, r, &body, true) {
		return
	}

	s.scanner.SetAutoRip(drivePath, body.Enabled)
	logger.Info("Autorip set", "enabled", body.Enabled, "drive", drivePath)

	writeJSON(w, map[string]string{"status": "ok", "autorip": fmt.Sprintf("%v", body.Enabled)})
}

// handleSetName sets a canonical name for a drive, overwriting any auto-named match.
func (s *Server) handleSetName(w http.ResponseWriter, r *http.Request) {
	drivePath, ok := s.resolveDrive(w, r)
	if !ok {
		return
	}

	var body struct {
		CanonicalName string `json:"canonical_name"`
		Provider      string `json:"provider"`
		ExtID         string `json:"ext_id"`
		Title         string `json:"title"`
		Year          int    `json:"year"`
		Poster        string `json:"poster"`
		IsTV          bool   `json:"is_tv"`
	}
	if !decodeJSON(w, r, &body, true) {
		return
	}

	name := body.CanonicalName
	if name == "" {
		name = body.Title
	}
	if name == "" {
		http.Error(w, "canonical_name or title is required", http.StatusBadRequest)
		return
	}

	s.mu.Lock()
	s.providerMatches[drivePath] = naming.Result{
		Provider: body.Provider,
		ExtID:    body.ExtID,
		Title:    name,
		Year:     body.Year,
		Poster:   body.Poster,
		IsTV:     body.IsTV,
	}
	delete(s.driveAccepts, drivePath)
	s.mu.Unlock()

	s.sseMgr.Publish(sse.Event{
		Type:    "naming_match",
		Drive:   drivePath,
		Message: fmt.Sprintf("Name set: %s", name),
	})
	logger.Info("Manual name set", "drive", drivePath, "name", name)

	writeJSON(w, map[string]string{"status": "ok", "canonical_name": name})
}

// handleDriveAccept accepts a naming suggestion for a drive before or without a rip.
func (s *Server) handleDriveAccept(w http.ResponseWriter, r *http.Request) {
	drivePath, ok := s.resolveDrive(w, r)
	if !ok {
		return
	}

	// Parse optional request body
	var req accept.Request
	if !decodeJSON(w, r, &req, false) {
		return
	}

	// N1: an accept may carry the disc's TV position; validate the same
	// bounds accept-title uses so garbage never reaches Move (autofill can
	// still classify the rip as TV later, at which point a stored negative
	// season would produce Season -1/ paths).
	if err := req.Validate(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	s.mu.Lock()

	// 409 if a rip is already running for this drive
	for _, sess := range s.rips {
		if sess.DrivePath == drivePath && sess.Active() {
			s.mu.Unlock()
			http.Error(w, "rip in progress, use /api/rips/{id}/accept", http.StatusConflict)
			return
		}
	}

	// Resolve name: request title > stored match. On fallback the stored
	// match is adopted wholesale (see accept.Request.MatchForDriveAccept) so
	// a bodyless Accept of a TMDb-matched TV disc still lands the Season N/
	// layout even if the Placement guess is "movie" (single-episode discs
	// fool the size heuristic).
	var stored *naming.Result
	if match, ok := s.providerMatches[drivePath]; ok {
		m := match
		stored = &m
	}
	res, ok := req.MatchForDriveAccept(stored)
	if !ok {
		s.mu.Unlock()
		http.Error(w, "no naming suggestion available", http.StatusBadRequest)
		return
	}

	s.driveAccepts[drivePath] = driveAccept{
		result:  res,
		season:  req.TvSeason,
		episode: req.TvEpisode,
	}
	s.mu.Unlock()

	s.sseMgr.Publish(sse.Event{
		Type:    "drive_accepted",
		Drive:   drivePath,
		Message: fmt.Sprintf("Name accepted: %s", res.Title),
	})
	logger.Info("Drive accept", "drive", drivePath, "title", res.Title)

	writeJSON(w, map[string]string{"status": "accepted", "title": res.Title})
}

// handleDriveUndoAccept cancels a pre-accepted name for a drive.
func (s *Server) handleDriveUndoAccept(w http.ResponseWriter, r *http.Request) {
	drivePath, ok := s.resolveDrive(w, r)
	if !ok {
		return
	}

	s.mu.Lock()
	delete(s.driveAccepts, drivePath)
	s.mu.Unlock()

	logger.Info("Drive undo-accept", "drive", drivePath)
	writeJSON(w, map[string]string{"status": "ok", "message": "Accept cancelled"})
}

// handleCancelRip cancels an active rip by ID.
func (s *Server) handleCancelRip(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil {
		http.Error(w, "invalid rip id", http.StatusBadRequest)
		return
	}

	s.mu.Lock()
	session, ok := s.rips[id]
	if !ok {
		s.mu.Unlock()
		http.Error(w, "rip not found", http.StatusNotFound)
		return
	}
	if !session.Active() {
		s.mu.Unlock()
		http.Error(w, "rip is not running", http.StatusConflict)
		return
	}
	session.MarkCancelled()
	cancel := session.Cancel
	s.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	logger.Info("Rip cancel requested", "id", id)
	writeJSON(w, map[string]string{"status": "cancelled"})
}

// ejectDrive performs the physical eject and updates scanner state. It is used
// by both the manual HTTP handler and the Autorip auto-eject path.
func (s *Server) ejectDrive(ctx context.Context, drivePath string) error {
	logger.Info("Eject", "drive_path", drivePath, "operation", "eject")
	if err := s.ripper.Eject(ctx, drivePath); err != nil {
		logger.Error("Eject failed", "drive_path", drivePath, "error", err)
		return err
	}

	s.scanner.UpdateState(drivePath, drive.StateNoDisc, "")
	s.sseMgr.Publish(sse.Event{
		Type:    "drive_ejected",
		Drive:   drivePath,
		Message: "Disc ejected",
	})

	return nil
}

// maybeAutoEject ejects the drive after a successful accept when Autorip is
// enabled. It records the disc name so the next insert of the same disc does
// not immediately auto-rip again.
func (s *Server) maybeAutoEject(drivePath, discName string) {
	if drivePath == "" || discName == "" {
		return
	}
	d, ok := s.scanner.Snapshot(drivePath)
	if !ok || !d.AutoRipEnabled {
		logger.Debug("Auto-eject skipped: autorip disabled", "drive", drivePath)
		return
	}

	s.mu.Lock()
	s.lastAutoEjectedDisc[drivePath] = discName
	s.mu.Unlock()

	logger.Info("Auto-ejecting drive after accept", "drive", drivePath, "disc", discName)
	if err := s.ejectDrive(s.baseCtx, drivePath); err != nil {
		logger.Error("Auto-eject failed", "drive", drivePath, "error", err)
	}
}

// handleEject ejects the disc from the given drive.
func (s *Server) handleEject(w http.ResponseWriter, r *http.Request) {
	if s.ripper == nil || !s.ripper.IsAvailable() {
		http.Error(w, "MakeMKV not installed", http.StatusServiceUnavailable)
		return
	}

	drivePath, ok := s.resolveDrive(w, r)
	if !ok {
		return
	}

	// Cancel any active rip for this drive before ejecting
	s.mu.Lock()
	var done chan struct{}
	var cancel context.CancelFunc
	for _, sess := range s.rips {
		if sess.DrivePath == drivePath && sess.Active() {
			sess.MarkCancelled()
			done, cancel = sess.Done, sess.Cancel
			break
		}
	}
	delete(s.driveAccepts, drivePath)
	s.mu.Unlock()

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

	if err := s.ejectDrive(r.Context(), drivePath); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	writeJSON(w, map[string]string{"status": "ok"})
}

// handleListRips lists all rips (including in-progress), newest first.
func (s *Server) handleListRips(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	result := make([]ripressession.Snapshot, 0, len(s.rips))
	for _, rip := range s.rips {
		snap := rip.Snapshot()
		if snap.State == ripressession.StateAccepted {
			continue
		}
		result = append(result, snap)
	}
	s.mu.Unlock()

	sort.Slice(result, func(i, j int) bool { return result[i].ID > result[j].ID })
	writeJSON(w, result)
}

// Shutdown gracefully shuts down the server: stops accepting new rips,
// cancels the base context (killing in-flight makemkvcon), publishes
// an SSE shutdown event, closes all SSE connections, and waits for
// active rips to finish.
func (s *Server) Shutdown(shutdownCtx context.Context) error {
	// 1. Lock ripMu, set shuttingDown — no new Add can occur.
	s.ripMu.Lock()
	s.shuttingDown.Store(true)
	s.ripMu.Unlock()

	// 2. Cancel base context — kills makemkvcon via exec.CommandContext.
	s.cancelBase()

	// 3. Publish SSE shutdown event.
	s.sseMgr.Publish(sse.Event{Type: "shutdown", Message: "Server shutting down"})

	// 4. Close all SSE connections.
	s.sseMgr.CloseAll()

	// 5. Wait for active rips with deadline.
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-shutdownCtx.Done():
		return shutdownCtx.Err()
	}

	// 6. Snapshot sessions under lock, then do filesystem work outside.
	s.mu.Lock()
	sessions := make([]ripressession.Snapshot, 0, len(s.rips))
	for _, session := range s.rips {
		sessions = append(sessions, session.Snapshot())
	}
	s.mu.Unlock()

	for _, session := range sessions {
		if session.State == ripressession.StateComplete || session.State == ripressession.StateAccepted {
			continue
		}
		matches, err := filepath.Glob(filepath.Join(session.OutputDir, "*.mkv"))
		if err != nil {
			logger.Warn("Glob failed for partial rip dir", "path", session.OutputDir, "error", err)
			continue
		}
		if len(matches) == 0 {
			if err := os.RemoveAll(session.OutputDir); err != nil {
				logger.Warn("Failed to remove empty rip dir", "path", session.OutputDir, "error", err)
			} else {
				logger.Info("removed empty rip dir", "path", session.OutputDir)
			}
		} else {
			logger.Info("partial rip kept", "path", session.OutputDir)
		}
	}

	return nil
}

// handleAccept accepts a naming suggestion and moves to library.
// If the rip is still in progress, the accept is queued and will execute
// when the rip completes. The user can undo the queued accept via
// POST /api/rips/{id}/undo-accept. The accept state machine itself lives
// in internal/accept; this shell decodes the request and maps outcomes.
func (s *Server) handleAccept(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil {
		http.Error(w, "invalid rip ID", http.StatusBadRequest)
		return
	}

	// Parse optional search body (from manual TMDb search via selectSearchResult)
	var req accept.Request
	if !decodeJSON(w, r, &req, false) {
		return
	}

	// N1: same bounds as accept-title/accept-drive — garbage season/episode
	// must never reach the move layer.
	if err := req.Validate(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	s.mu.Lock()
	session, ok := s.rips[id]
	s.mu.Unlock()
	if !ok {
		http.Error(w, "rip not found", http.StatusNotFound)
		return
	}

	outcome, result, err := s.accepts.Handle(session, req, s.dirs())
	if err != nil {
		var ce move.CollisionError
		if errors.As(err, &ce) {
			// 409 with the colliding paths: the rip row now holds the
			// Override question; the frontend re-renders it from the
			// session's collision field.
			w.WriteHeader(http.StatusConflict)
			writeJSON(w, map[string]any{
				"collision": ce.Paths,
				"message":   "Destination file(s) already exist — override?",
			})
			return
		}
		mapAcceptError(w, err)
		return
	}
	switch outcome {
	case accept.OutcomeCollision:
		w.WriteHeader(http.StatusConflict)
		writeJSON(w, map[string]string{"message": "Destination file(s) already exist — override?"})
	case accept.OutcomeQueued:
		w.WriteHeader(http.StatusAccepted)
		writeJSON(w, map[string]string{
			"status":  "queued",
			"message": "Accept queued, will execute when rip completes",
		})
	case accept.OutcomeUpdated:
		w.WriteHeader(http.StatusAccepted)
		writeJSON(w, map[string]string{
			"status":  "queued",
			"message": "Accept updated, will execute when rip completes",
		})
	default:
		writeJSON(w, result)
	}
}

// mapAcceptError answers an HTTP error for an accept failure: 400/409 for
// state errors, 507 when the fill limit blocked the move, 500 for a failed
// move.
func mapAcceptError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, accept.ErrNoNamingSuggestion):
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	case errors.Is(err, accept.ErrAlreadyAccepted), errors.Is(err, accept.ErrRipFailed):
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	var fle accept.FillLimitError
	if errors.As(err, &fle) {
		http.Error(w, err.Error(), http.StatusInsufficientStorage)
		return
	}
	http.Error(w, err.Error(), http.StatusInternalServerError)
}

// handleAcceptTitle accepts a single title from a rip and moves it to the library.
func (s *Server) handleAcceptTitle(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil {
		http.Error(w, "invalid rip ID", http.StatusBadRequest)
		return
	}

	var req accept.TitleRequest
	if !decodeJSON(w, r, &req, true) {
		return
	}

	// M8: 0 means "not TV" (movie); negative or absurd values used to reach
	// MoveTitleFile verbatim, producing Season -1/ paths and S-1E-3 names.
	if err := req.Validate(); err != nil {
		logger.Info("accept-title rejected: season/episode out of bounds",
			"rip_id", id, "tv_season", req.TvSeason, "tv_episode", req.TvEpisode)
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	s.mu.Lock()
	session, ok := s.rips[id]
	s.mu.Unlock()
	if !ok {
		http.Error(w, "rip not found", http.StatusNotFound)
		return
	}

	result, err := s.accepts.ExecuteTitle(session, req, s.dirs())
	if err != nil {
		switch {
		case errors.Is(err, ripressession.ErrTitleIndex), errors.Is(err, ripressession.ErrTitleNotFound):
			http.Error(w, err.Error(), http.StatusNotFound)
		case errors.Is(err, move.ErrCanceled):
			http.Error(w, err.Error(), http.StatusConflict)
		default:
			var ce move.CollisionError
			if errors.As(err, &ce) {
				// Nothing moved; the frontend asks whether to override.
				w.WriteHeader(http.StatusConflict)
				writeJSON(w, map[string]any{
					"collision": ce.Paths,
					"message":   "Destination file already exists — override?",
				})
				return
			}
			var fle accept.FillLimitError
			if errors.As(err, &fle) {
				http.Error(w, err.Error(), http.StatusInsufficientStorage)
				return
			}
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
		return
	}

	writeJSON(w, map[string]string{"status": "ok", "destination": result.Dest})
}

// handleUndoAccept cancels a queued accept for a rip that is still in progress.
func (s *Server) handleUndoAccept(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil {
		http.Error(w, "invalid rip ID", http.StatusBadRequest)
		return
	}

	s.mu.Lock()
	session, ok := s.rips[id]
	s.mu.Unlock()
	if !ok {
		http.Error(w, "rip not found", http.StatusNotFound)
		return
	}

	if err := s.accepts.UndoQueued(session); err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}

	writeJSON(w, map[string]string{"status": "ok", "message": "Accept cancelled, rip will continue"})
}

// handleResolveCollision answers the Override question a held Transfer is
// waiting on: override=true executes the held request with the colliding
// files replaced; override=false drops it — nothing ever moved.
func (s *Server) handleResolveCollision(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil {
		http.Error(w, "invalid rip ID", http.StatusBadRequest)
		return
	}

	var body struct {
		Override bool `json:"override"`
	}
	if !decodeJSON(w, r, &body, true) {
		return
	}

	s.mu.Lock()
	session, ok := s.rips[id]
	s.mu.Unlock()
	if !ok {
		http.Error(w, "rip not found", http.StatusNotFound)
		return
	}

	result, err := s.accepts.ResolveCollision(session, body.Override, s.dirs())
	if err != nil {
		switch {
		case errors.Is(err, accept.ErrNoCollision), errors.Is(err, accept.ErrNoQueuedAccept),
			errors.Is(err, move.ErrCanceled):
			http.Error(w, err.Error(), http.StatusConflict)
		default:
			var fle accept.FillLimitError
			if errors.As(err, &fle) {
				http.Error(w, err.Error(), http.StatusInsufficientStorage)
				return
			}
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
		return
	}
	if result == nil {
		writeJSON(w, map[string]string{"status": "declined", "message": "Accept dropped, files untouched"})
		return
	}
	writeJSON(w, result)
}

// handleCancelTransfer cancels the session's in-flight Transfer: the mover
// stops, removes what it created, and the rip returns to unaccepted.
func (s *Server) handleCancelTransfer(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil {
		http.Error(w, "invalid rip ID", http.StatusBadRequest)
		return
	}

	s.mu.Lock()
	session, ok := s.rips[id]
	s.mu.Unlock()
	if !ok {
		http.Error(w, "rip not found", http.StatusNotFound)
		return
	}

	s.accepts.CancelTransfer(session)
	w.WriteHeader(http.StatusAccepted)
	writeJSON(w, map[string]string{"status": "canceling", "message": "Transfer cancel requested"})
}

// handleSearch allows manual metadata search. The optional `type` query
// parameter ("movie" or "tv") selects that type's provider order; anything
// else runs the auto path (movie pass, then immediate TV pass on shortfall).
func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	if s.namer == nil {
		http.Error(w, "naming not configured", http.StatusServiceUnavailable)
		return
	}

	// Parse query parameter
	query := r.URL.Query().Get("q")
	if query == "" {
		http.Error(w, "missing query parameter 'q'", http.StatusBadRequest)
		return
	}
	searchType := r.URL.Query().Get("type")

	logger.Debug("Manual search", "query", query, "type", searchType)

	var (
		results []naming.Result
		err     error
	)
	if mt, ok := naming.MediaTypeOf(searchType); ok {
		results, err = s.namer.Search(r.Context(), query, mt)
	} else {
		results, err = s.namer.SearchAuto(r.Context(), query)
	}
	if err != nil {
		logger.Error("Manual search failed", "error", err)
		// Upstream failure text (wrapped URLs, status bodies) must never reach
		// the browser; the full error is in the server log above.
		http.Error(w, "search failed", http.StatusInternalServerError)
		return
	}

	writeJSON(w, results)
}

// handleGetConfig returns the current config.
func (s *Server) handleGetConfig(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	// Don't expose the provider API keys
	cfg := *s.cfg
	if cfg.Providers != nil {
		providers := make(map[string]config.ProviderConfig, len(cfg.Providers))
		for name := range cfg.Providers {
			providers[name] = config.ProviderConfig{}
		}
		cfg.Providers = providers
	}
	s.mu.Unlock()
	writeJSON(w, cfg)
}

// checkDirWritable probes a candidate directory's writability; seam for
// tests (handlePutConfig, L13).
var checkDirWritable = realCheckDirWritable

// realCheckDirWritable creates dir when absent and verifies the server
// process can write a probe file into it. Lazy creation matches the rip
// start path (temp dirs are made on demand), so "absent but creatable" is
// accepted and only a real permission/existence failure is rejected.
func realCheckDirWritable(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	probe := filepath.Join(dir, ".riply-write-check")
	f, err := os.Create(probe)
	if err != nil {
		return err
	}
	f.Close()
	_ = os.Remove(probe)
	return nil
}

// handlePutConfig updates config values and persists to disk. Invalid
// values are rejected with 400 before anything changes (L13).
func (s *Server) handlePutConfig(w http.ResponseWriter, r *http.Request) {
	var updates map[string]interface{}
	if !decodeJSON(w, r, &updates, true) {
		return
	}

	// L13: reject invalid values before touching the live config — all or
	// nothing. http_port out of range previously persisted and only failed
	// at the next restart's bind; unwritable dirs previously surfaced much
	// later as mid-rip write errors.
	if raw, ok := updates["http_port"]; ok {
		n, isNum := raw.(float64)
		if !isNum || n < 1 || n > 65535 {
			http.Error(w, fmt.Sprintf("http_port must be an integer between 1 and 65535, got %v", raw), http.StatusBadRequest)
			return
		}
	}
	for _, key := range []string{"movies_dir", "temp_dir"} {
		raw, ok := updates[key]
		if !ok {
			continue
		}
		v, isStr := raw.(string)
		if !isStr || v == "" {
			http.Error(w, fmt.Sprintf("%s must be a non-empty string", key), http.StatusBadRequest)
			return
		}
		// Expand "~" to the home directory before the writability check so
		// both the check and the assignment below act on the real path —
		// a raw "~/Movies" would otherwise create a literal "~" dir.
		v = config.ExpandHome(v)
		updates[key] = v
		if err := checkDirWritable(v); err != nil {
			http.Error(w, fmt.Sprintf("%s %q is not usable: %v", key, v, err), http.StatusBadRequest)
			return
		}
	}
	// tv_shows_dir may be empty (falls back to movies_dir), but a non-empty
	// value must survive the same writability probe as movies_dir/temp_dir.
	if raw, ok := updates["tv_shows_dir"]; ok {
		v, isStr := raw.(string)
		if !isStr {
			http.Error(w, fmt.Sprintf("tv_shows_dir must be a string, got %v", raw), http.StatusBadRequest)
			return
		}
		if v != "" {
			v = config.ExpandHome(v)
			if err := checkDirWritable(v); err != nil {
				http.Error(w, fmt.Sprintf("tv_shows_dir %q is not usable: %v", v, err), http.StatusBadRequest)
				return
			}
			updates["tv_shows_dir"] = v
		}
	}
	// L13: the provider keys and metadata orders are validated up front too
	// (all or nothing) — a malformed providers.X or metadata entry must 400
	// without partially mutating the live config.
	if rawProviders, ok := updates["providers"].(map[string]interface{}); ok {
		for name, raw := range rawProviders {
			if _, ok := raw.(map[string]interface{}); !ok {
				http.Error(w, fmt.Sprintf("providers.%s must be an object", name), http.StatusBadRequest)
				return
			}
		}
	}
	if rawMeta, ok := updates["metadata"].(map[string]interface{}); ok {
		for _, key := range []string{"movies", "tv"} {
			rawList, ok := rawMeta[key].([]interface{})
			if !ok {
				continue
			}
			for _, raw := range rawList {
				name, isStr := raw.(string)
				if !isStr || name == "" {
					http.Error(w, fmt.Sprintf("metadata.%s entries must be non-empty provider names", key), http.StatusBadRequest)
					return
				}
			}
		}
	}
	s.mu.Lock()
	if v, ok := updates["movies_dir"].(string); ok && v != "" {
		s.cfg.MoviesDir = v
	}
	if v, ok := updates["tv_shows_dir"].(string); ok {
		s.cfg.TVShowsDir = v
	}
	if v, ok := updates["temp_dir"].(string); ok && v != "" {
		s.cfg.TempDir = v
	}
	newKey, keyPresent := updates["tmdb_api_key"].(string)
	if keyPresent {
		// Legacy flat key: map onto the TMDb provider so old clients keep
		// working until they adopt the nested form.
		if s.cfg.Providers == nil {
			s.cfg.Providers = map[string]config.ProviderConfig{"tmdb": {}, "omdb": {}}
		}
		pc := s.cfg.Providers["tmdb"]
		pc.APIKey = newKey
		s.cfg.Providers["tmdb"] = pc
	}
	// Nested provider keys: {"providers": {"tmdb": {"api_key": "..."},
	// "omdb": {"api_key": "..."}}} — empty string disables a provider.
	// Shape was validated before the lock (L13); apply without early returns.
	if rawProviders, ok := updates["providers"].(map[string]interface{}); ok {
		if s.cfg.Providers == nil {
			s.cfg.Providers = map[string]config.ProviderConfig{"tmdb": {}, "omdb": {}}
		}
		for name, raw := range rawProviders {
			pcMap, _ := raw.(map[string]interface{})
			newProviderKey, _ := pcMap["api_key"].(string)
			pc := s.cfg.Providers[name]
			pc.APIKey = newProviderKey
			s.cfg.Providers[name] = pc
		}
	}
	// Per-media-type provider try-orders: {"metadata": {"movies": [...],
	// "tv": [...]}} — first entry is the primary provider. Entries were
	// validated before the lock (L13); apply without early returns.
	if rawMeta, ok := updates["metadata"].(map[string]interface{}); ok {
		for key, target := range map[string]*[]string{"movies": &s.cfg.Metadata.Movies, "tv": &s.cfg.Metadata.TV} {
			rawList, ok := rawMeta[key].([]interface{})
			if !ok {
				continue
			}
			order := toStringList(rawList)
			if len(order) > 0 {
				*target = order
			}
		}
	}
	if v, ok := updates["http_port"].(float64); ok && v > 0 {
		s.cfg.HTTPPort = int(v)
	}
	if v, ok := updates["http_host"].(string); ok && v != "" {
		s.cfg.HTTPHost = v
	}
	if v, ok := updates["auto_sequence"].(bool); ok {
		s.cfg.AutoSequence = v
	}
	if v, ok := updates["autorip"].(bool); ok {
		s.cfg.AutoRip = v
	}
	if v, ok := updates["min_title_length"].(float64); ok {
		n := int(v)
		if n < 0 {
			n = 0
		}
		s.cfg.MinTitleLength = n
	}
	if v, ok := updates["temp_fill_limit_percent"].(float64); ok {
		n := int(v)
		if n < 0 {
			n = 0
		}
		if n > 100 {
			n = 100
		}
		s.cfg.TempFillLimitPercent = n
	}
	if v, ok := updates["move_fill_limit_percent"].(float64); ok {
		n := int(v)
		if n < 0 {
			n = 0
		}
		if n > 100 {
			n = 100
		}
		s.cfg.MoveFillLimitPercent = n
	}
	// Snapshot the config for saving and response, release lock before I/O
	cfgCopy := *s.cfg

	s.mu.Unlock()

	// Propagate provider keys and orders to the live chain so Settings takes
	// effect without a restart.
	if s.namer != nil {
		if keyPresent {
			s.namer.SetAPIKey("tmdb", newKey)
			logger.Info("TMDb API key updated", "enabled", newKey != "")
		}
		if rawProviders, ok := updates["providers"].(map[string]interface{}); ok {
			for name, raw := range rawProviders {
				if pcMap, ok := raw.(map[string]interface{}); ok {
					key, _ := pcMap["api_key"].(string)
					// Chain.SetAPIKey logs the change; no duplicate line here.
					s.namer.SetAPIKey(name, key)
				}
			}
		}
		if rawMeta, ok := updates["metadata"].(map[string]interface{}); ok {
			movies, _ := rawMeta["movies"].([]interface{})
			tv, _ := rawMeta["tv"].([]interface{})
			if len(movies) > 0 || len(tv) > 0 {
				s.namer.SetOrders(toStringList(movies), toStringList(tv))
				logger.Info("Metadata provider orders updated")
			}
		}
	}

	// Propagate the min-title-length change to the live ripper so Settings
	// takes effect for the next rip without a restart (N2).
	if setter, ok := s.ripper.(rip.MinLengthSetter); ok {
		setter.SetMinTitleLength(cfgCopy.MinTitleLength)
	}

	// Persist to disk (outside mutex to avoid blocking other handlers)
	if s.cfgPath != "" {
		if err := cfgCopy.Save(s.cfgPath); err != nil {
			logger.Error("Failed to save config", "error", err)
			http.Error(w, "config saved in memory but not to disk", http.StatusInternalServerError)
			return
		}
	}

	// Never echo the provider API keys back.
	cfgCopy.Providers = make(map[string]config.ProviderConfig, len(cfgCopy.Providers))
	for name := range cfgCopy.Providers {
		cfgCopy.Providers[name] = config.ProviderConfig{}
	}
	writeJSON(w, cfgCopy)
}

// diskUsageFn and dirSizeFn are seams for the fill-limit checks; tests
// override them instead of depending on real filesystem usage.
var (
	diskUsageFn = move.DiskUsage
	dirSizeFn   = move.DirSize
)

// checkTempFillLimit blocks the rip (returns an error and publishes
// rip_failed) when current temp_dir usage plus the estimated disc size would
// push the temp filesystem above temp_fill_limit_percent. Unavailable usage
// stats mean "unknown": the rip proceeds.
func (s *Server) checkTempFillLimit(drivePath string, discSize int64) error {
	s.mu.Lock()
	limit := s.cfg.TempFillLimitPercent
	tempDir := s.cfg.TempDir
	s.mu.Unlock()
	if limit <= 0 {
		return nil
	}
	total, free, err := diskUsageFn(tempDir)
	if err != nil {
		logger.Debug("Temp-dir usage unavailable; skipping fill-limit check", "temp_dir", tempDir, "error", err)
		return nil
	}
	used := total - free
	if !move.OverLimit(used, uint64(discSize), total, limit) {
		return nil
	}
	projected := (float64(used) + float64(discSize)) / float64(total) * 100
	logger.Warn("Rip blocked: temp volume would exceed fill limit",
		"temp_dir", tempDir, "limit_pct", limit, "projected_pct", int(projected), "disc_bytes", discSize)
	s.sseMgr.Publish(sse.Event{
		Type:    "rip_failed",
		Drive:   drivePath,
		Message: fmt.Sprintf("Rip blocked: temp volume would exceed %d%% fill limit (%.0f%% projected)", limit, projected),
	})
	return fmt.Errorf("temp dir would exceed %d%% fill limit (%.0f%% projected with this disc)", limit, projected)
}

// checkMoveFillLimit blocks the move (returns an error, logs, publishes
// rip_failed) when moving ripDir into moviesDir would push the destination
// filesystem above move_fill_limit_percent. Ripping is unaffected; only the
// move is blocked. Unavailable stats mean "unknown": the move proceeds.
func (s *Server) checkMoveFillLimit(drivePath, moviesDir, ripDir string) error {
	s.mu.Lock()
	limit := s.cfg.MoveFillLimitPercent
	s.mu.Unlock()
	if limit <= 0 {
		return nil
	}
	total, free, err := diskUsageFn(moviesDir)
	if err != nil {
		logger.Debug("Movies-dir usage unavailable; skipping fill-limit check", "movies_dir", moviesDir, "error", err)
		return nil
	}
	size, err := dirSizeFn(ripDir)
	if err != nil {
		logger.Debug("Rip dir size unavailable; skipping fill-limit check", "rip_dir", ripDir, "error", err)
		return nil
	}
	used := total - free
	if !move.OverLimit(used, size, total, limit) {
		return nil
	}
	projected := (float64(used) + float64(size)) / float64(total) * 100
	logger.Warn("Move blocked: destination volume would exceed fill limit",
		"movies_dir", moviesDir, "limit_pct", limit, "projected_pct", int(projected), "rip_bytes", size)
	s.sseMgr.Publish(sse.Event{
		Type:    "rip_failed",
		Drive:   drivePath,
		Message: fmt.Sprintf("Move blocked: destination volume would exceed %d%% fill limit (%.0f%% projected)", limit, projected),
	})
	return fmt.Errorf("destination would exceed %d%% fill limit (%.0f%% projected)", limit, projected)
}

// statusResponse is the GET /api/status body: whether MakeMKV is usable.
// The browser uses it to show a read-only "install MakeMKV" hint — the
// actual install happens in a terminal (it needs sudo), so there is no
// privileged install endpoint.
type statusResponse struct {
	Version          string `json:"version"`
	MakemkvAvailable bool   `json:"makemkv_available"`
	MakemkvVersion   string `json:"makemkv_version,omitempty"`
}

// handleStatus reports backend status. Currently that is MakeMKV
// availability; IsAvailable re-probes when the verdict is stale, so a
// machine that installs MakeMKV without restarting the server is reflected
// on the next poll.
func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	avail := s.ripper != nil && s.ripper.IsAvailable()
	resp := statusResponse{MakemkvAvailable: avail}
	resp.Version = version.Version
	if avail {
		resp.MakemkvVersion = s.ripper.Version()
	}
	writeJSON(w, resp)
}

// handleMetrics returns JSON metrics.
func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Write(s.metrics.ToJSON())
}

// sseKeepaliveInterval bounds idle time between frames. Reverse proxies and
// intermediate NATs drop quiet connections; a comment frame (": ...") is
// ignored by EventSource but refreshes every hop's idle timer (L10). Package
// var so tests can shorten it.
var sseKeepaliveInterval = 25 * time.Second

// handleSSE handles Server-Sent Events connections.
func (s *Server) handleSSE(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "SSE not supported", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	sub := s.sseMgr.Subscribe()
	defer s.sseMgr.Unsubscribe(sub)

	keepalive := time.NewTicker(sseKeepaliveInterval)
	defer keepalive.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-keepalive.C:
			fmt.Fprint(w, ": keepalive\n\n")
			flusher.Flush()
		case event, ok := <-sub.Chan():
			if !ok {
				return
			}
			data, _ := json.Marshal(event)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event.Type, data)
			flusher.Flush()
		}
	}
}

// handleIndex serves the main HTML page from the embedded template.
func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	data, err := web.FS.ReadFile("templates/index.html")
	if err != nil {
		logger.Error("Failed to read embedded index", "error", err)
		http.Error(w, "index unavailable", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(data)
}

// writeJSON writes a JSON response.
func writeJSON(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		logger.Error("Failed to encode JSON response", "error", err)
	}
}

// populateTitles builds the per-title list with proposed destinations.
func populateTitles(ripDir, moviesDir string, match *naming.Result, mediaType string, season, episode int) []*ripressession.Title {
	if match == nil {
		// No naming match — just list files, named after the file itself.
		return listFilesAsTitles(ripDir, mediaType, season, episode, "", 0, nil)
	}

	title := match.Title
	year := match.Year

	previews, err := move.PreviewTitles(ripDir, moviesDir, title, strconv.Itoa(year), mediaType, season, episode)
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

// toStringList converts an interface{} list to a string list.
func toStringList(raw []interface{}) []string {
	out := make([]string, 0, len(raw))
	for _, v := range raw {
		s, ok := v.(string)
		if ok && s != "" {
			out = append(out, s)
		}
	}
	return out
}
