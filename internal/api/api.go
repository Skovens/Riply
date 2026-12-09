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
	"strconv"
	"sync"
	"time"

	"riply/internal/accept"
	"riply/internal/config"
	"riply/internal/drive"
	"riply/internal/library"
	"riply/internal/logger"
	"riply/internal/metrics"
	"riply/internal/move"
	"riply/internal/naming"
	"riply/internal/rip"
	"riply/internal/ripcycle"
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

// Server holds all dependencies and serves HTTP requests. The rip lifecycle
// (sessions, naming positions, completion pipeline, autorip, eject,
// shutdown) lives behind cycle — handlers only decode, Apply and map
// outcomes.
type Server struct {
	cfg     *config.Config
	cfgPath string // path to config file for persistence
	scanner *drive.Scanner
	ripper  rip.Ripper
	namer   *naming.Chain
	sseMgr  *sse.Manager
	metrics *metrics.Metrics
	lib     *library.Store
	cycle   *ripcycle.Cycle

	// scanMu serialises library scans; reset refuses to overlap a running scan.
	scanMu sync.Mutex

	// scanCtx is the library scans' context, cancelled with the rest of the
	// graceful shutdown so a running scan cannot outlive the server.
	scanCtx    context.Context
	cancelScan context.CancelFunc

	// mu guards cfg reads and writes (config PUT vs ripcycle's snapshot
	// accessor, drive-card reads, and the handlers below).
	mu sync.Mutex
}

// New creates a new Server and the ripcycle module behind it. The Cycle is
// constructed here because its config accessor reads cfg under this
// server's mutex — ripcycle never caches config.
func New(cfg *config.Config, cfgPath string, scanner *drive.Scanner, ripper rip.Ripper, namer *naming.Chain, sseMgr *sse.Manager, m *metrics.Metrics, lib *library.Store) *Server {
	scanCtx, cancelScan := context.WithCancel(context.Background())
	s := &Server{
		cfg:        cfg,
		cfgPath:    cfgPath,
		scanner:    scanner,
		ripper:     ripper,
		namer:      namer,
		sseMgr:     sseMgr,
		metrics:    m,
		lib:        lib,
		scanCtx:    scanCtx,
		cancelScan: cancelScan,
	}
	s.cycle = ripcycle.New(ripcycle.Deps{
		Cfg:     s.ripSnapshot,
		Scanner: scanner,
		Ripper:  ripper,
		Namer:   namer,
		Lib:     lib,
		SSE:     sseMgr,
		Metrics: m,
	})
	return s
}

// Cycle exposes the rip lifecycle module, for wiring the drive event loop.
func (s *Server) Cycle() *ripcycle.Cycle { return s.cycle }

// ripSnapshot is ripcycle's config accessor: a coherent snapshot read under
// the server mutex so a concurrent config PUT cannot race a rip decision.
func (s *Server) ripSnapshot() ripcycle.Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return ripcycle.Snapshot{
		TempDir:        s.cfg.TempDir,
		MoviesDir:      s.cfg.MoviesDir,
		TVDir:          s.cfg.TVDir(),
		AutoSequence:   s.cfg.AutoSequence,
		AutoRip:        s.cfg.AutoRip,
		TempFillLimit:  s.cfg.TempFillLimitPercent,
		MoveFillLimit:  s.cfg.MoveFillLimitPercent,
		MinTitleLength: s.cfg.MinTitleLength,
	}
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

// handleDrives lists all drives — the whole enrichment (canonical match,
// accepted name, media-type preview, next-up, suggest, needs-input,
// last-rip merge) lives in ripcycle's View.
func (s *Server) handleDrives(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, s.cycle.View(r.Context()).Drives)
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

	rep, err := s.cycle.Apply(r.Context(), ripcycle.StartRip{DrivePath: drivePath})
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	writeJSON(w, map[string]int{"rip_id": rep.(ripcycle.Started).Rip})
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

	match := naming.Result{
		Provider: body.Provider,
		ExtID:    body.ExtID,
		Title:    name,
		Year:     body.Year,
		Poster:   body.Poster,
		IsTV:     body.IsTV,
	}
	if _, err := s.cycle.Apply(r.Context(), ripcycle.SetName{DrivePath: drivePath, Match: match}); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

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

	rep, err := s.cycle.Apply(r.Context(), ripcycle.AcceptDrive{DrivePath: drivePath, Req: req})
	if err != nil {
		switch {
		case errors.Is(err, ripcycle.ErrRipActive):
			http.Error(w, err.Error(), http.StatusConflict)
		case errors.Is(err, ripcycle.ErrNoSuggestion):
			http.Error(w, err.Error(), http.StatusBadRequest)
		default:
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
		return
	}

	writeJSON(w, map[string]string{"status": "accepted", "title": rep.(ripcycle.Accepted).Title})
}

// handleDriveUndoAccept cancels a pre-accepted name for a drive.
func (s *Server) handleDriveUndoAccept(w http.ResponseWriter, r *http.Request) {
	drivePath, ok := s.resolveDrive(w, r)
	if !ok {
		return
	}

	if _, err := s.cycle.Apply(r.Context(), ripcycle.UndoDriveAccept{DrivePath: drivePath}); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	writeJSON(w, map[string]string{"status": "ok", "message": "Accept cancelled"})
}

// handleCancelRip cancels an active rip by ID.
func (s *Server) handleCancelRip(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil {
		http.Error(w, "invalid rip id", http.StatusBadRequest)
		return
	}

	_, err = s.cycle.Apply(r.Context(), ripcycle.CancelRip{Rip: id})
	if err != nil {
		switch {
		case errors.Is(err, ripcycle.ErrNotFound):
			http.Error(w, err.Error(), http.StatusNotFound)
		case errors.Is(err, ripcycle.ErrRipNotActive):
			http.Error(w, err.Error(), http.StatusConflict)
		default:
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
		return
	}

	writeJSON(w, map[string]string{"status": "cancelled"})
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

	if _, err := s.cycle.Apply(r.Context(), ripcycle.Eject{DrivePath: drivePath}); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	writeJSON(w, map[string]string{"status": "ok"})
}

// handleListRips lists all rips (including in-progress), newest first —
// filtering and sorting live in ripcycle's View.
func (s *Server) handleListRips(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, s.cycle.View(r.Context()).Rips)
}

// Shutdown gracefully shuts down the server: stops accepting new rips,
// cancels the contexts (killing in-flight makemkvcon and library scans),
// publishes an SSE shutdown event, closes all SSE connections, and waits for
// active rips to finish. The rip lifecycle half lives in ripcycle.
func (s *Server) Shutdown(shutdownCtx context.Context) error {
	s.cancelScan()
	return s.cycle.Shutdown(shutdownCtx)
}

// handleAccept accepts a naming suggestion and moves to library.
// If the rip is still in progress, the accept is queued and will execute
// when the rip completes. The user can undo the queued accept via
// POST /api/rips/{id}/undo-accept. The accept state machine itself lives
// in internal/accept behind ripcycle; this shell decodes the request and
// maps outcomes.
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

	rep, err := s.cycle.Apply(r.Context(), ripcycle.Accept{Rip: id, Req: req})
	if err != nil {
		if errors.Is(err, ripcycle.ErrNotFound) {
			http.Error(w, "rip not found", http.StatusNotFound)
			return
		}
		mapAcceptError(w, err)
		return
	}
	switch rep := rep.(type) {
	case ripcycle.Collided:
		// 409 with the colliding paths: the rip row now holds the
		// Override question; the frontend re-renders it from the
		// session's collision field.
		w.WriteHeader(http.StatusConflict)
		writeJSON(w, map[string]any{
			"collision": rep.Paths,
			"message":   "Destination file(s) already exist — override?",
		})
	case ripcycle.Queued:
		w.WriteHeader(http.StatusAccepted)
		if rep.Updated {
			writeJSON(w, map[string]string{
				"status":  "queued",
				"message": "Accept updated, will execute when rip completes",
			})
		} else {
			writeJSON(w, map[string]string{
				"status":  "queued",
				"message": "Accept queued, will execute when rip completes",
			})
		}
	case ripcycle.Moved:
		writeJSON(w, rep.Result)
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

	rep, err := s.cycle.Apply(r.Context(), ripcycle.AcceptTitle{Rip: id, Req: req})
	if err != nil {
		switch {
		case errors.Is(err, ripcycle.ErrNotFound):
			http.Error(w, "rip not found", http.StatusNotFound)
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

	writeJSON(w, map[string]string{"status": "ok", "destination": rep.(ripcycle.Moved).Dest})
}

// handleUndoAccept cancels a queued accept for a rip that is still in progress.
func (s *Server) handleUndoAccept(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil {
		http.Error(w, "invalid rip ID", http.StatusBadRequest)
		return
	}

	_, err = s.cycle.Apply(r.Context(), ripcycle.UndoAccept{Rip: id})
	if err != nil {
		switch {
		case errors.Is(err, ripcycle.ErrNotFound):
			http.Error(w, "rip not found", http.StatusNotFound)
		default:
			http.Error(w, err.Error(), http.StatusConflict)
		}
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

	rep, err := s.cycle.Apply(r.Context(), ripcycle.ResolveCollision{Rip: id, Override: body.Override})
	if err != nil {
		switch {
		case errors.Is(err, ripcycle.ErrNotFound):
			http.Error(w, "rip not found", http.StatusNotFound)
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
	if result := rep.(ripcycle.Moved).Result; result == nil {
		writeJSON(w, map[string]string{"status": "declined", "message": "Accept dropped, files untouched"})
		return
	} else {
		writeJSON(w, result)
	}
}

// handleCancelTransfer cancels the session's in-flight Transfer: the mover
// stops, removes what it created, and the rip returns to unaccepted.
func (s *Server) handleCancelTransfer(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil {
		http.Error(w, "invalid rip ID", http.StatusBadRequest)
		return
	}

	_, err = s.cycle.Apply(r.Context(), ripcycle.CancelTransfer{Rip: id})
	if err != nil {
		if errors.Is(err, ripcycle.ErrNotFound) {
			http.Error(w, "rip not found", http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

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
// values are rejected with 400 before anything changes (L13). ripcycle
// reads the live config through its snapshot accessor, so no rip-lifecycle
// propagation happens here; provider keys/orders and the ripper's
// min-title-length stay handler business.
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
