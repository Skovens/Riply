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
	store   *config.Store // owns the settings spec (ADR-0004)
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
}

// New creates a new Server and the ripcycle module behind it. The Cycle is
// constructed here because its config accessor reads the store's snapshot
// at decision time — ripcycle never caches config.
func New(cfg *config.Config, cfgPath string, scanner *drive.Scanner, ripper rip.Ripper, namer *naming.Chain, sseMgr *sse.Manager, m *metrics.Metrics, lib *library.Store) *Server {
	scanCtx, cancelScan := context.WithCancel(context.Background())
	s := &Server{
		store:      config.NewStore(cfg, cfgPath, realCheckDirWritable),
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

// cfg returns the store's current config for simple reads and tests.
func (s *Server) cfg() config.Config { return s.store.Config() }

// Cycle exposes the rip lifecycle module, for wiring the drive event loop.
func (s *Server) Cycle() *ripcycle.Cycle { return s.cycle }

// ripSnapshot is ripcycle's config accessor: a coherent snapshot read from
// the store so a concurrent config PUT cannot race a rip decision.
func (s *Server) ripSnapshot() ripcycle.Snapshot {
	c := s.store.Config()
	return ripcycle.Snapshot{
		TempDir:        c.TempDir,
		MoviesDir:      c.MoviesDir,
		TVDir:          c.TVDir(),
		AutoSequence:   c.AutoSequence,
		AutoRip:        c.AutoRip,
		TempFillLimit:  c.TempFillLimitPercent,
		MoveFillLimit:  c.MoveFillLimitPercent,
		MinTitleLength: c.MinTitleLength,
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

// handleGetConfig returns the current config, provider API keys scrubbed.
func (s *Server) handleGetConfig(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, s.store.Scrubbed())
}

// realCheckDirWritable creates dir when absent and verifies the server
// process can write a probe file into it. Lazy creation matches the rip
// start path (temp dirs are made on demand), so "absent but creatable" is
// accepted and only a real permission/existence failure is rejected.
// Injected into the config store as its DirProbe — the settings rule
// ("dirs must be usable") lives in config; the mechanism lives here.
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

// handlePutConfig updates config values and persists to disk. It holds no
// settings spec: decode → store.Apply (validate + mutate, ADR-0004) →
// propagate what changed to the live naming chain and ripper → store.Save
// → respond. ripcycle reads the live config through its snapshot accessor,
// so no rip-lifecycle propagation happens here.
func (s *Server) handlePutConfig(w http.ResponseWriter, r *http.Request) {
	var updates map[string]interface{}
	if !decodeJSON(w, r, &updates, true) {
		return
	}

	props, err := s.store.Apply(updates)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	// Propagate what Apply changed to the live consumers so Settings takes
	// effect without a restart (ADR-0004: config reports, consumers apply).
	if s.namer != nil {
		if len(props.ProviderKeysChanged) > 0 {
			c := s.store.Config()
			for _, name := range props.ProviderKeysChanged {
				s.namer.SetAPIKey(name, c.ProviderKey(name))
			}
		}
		if props.OrdersChanged {
			m := s.store.Config().Metadata
			s.namer.SetOrders(m.Movies, m.TV)
			logger.Info("Metadata provider orders updated")
		}
	}
	if props.MinTitleLengthChanged {
		if setter, ok := s.ripper.(rip.MinLengthSetter); ok {
			setter.SetMinTitleLength(s.store.Config().MinTitleLength)
		}
	}

	// Persist to disk (the store's atomic save, outside any critical path)
	if s.store.Path() != "" {
		if err := s.store.Save(); err != nil {
			logger.Error("Failed to save config", "error", err)
			http.Error(w, "config saved in memory but not to disk", http.StatusInternalServerError)
			return
		}
	}

	writeJSON(w, s.store.Scrubbed())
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
