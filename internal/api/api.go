package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"riply/internal/accept"
	"riply/internal/config"
	"riply/internal/drive"
	"riply/internal/library"
	"riply/internal/logger"
	"riply/internal/metrics"
	"riply/internal/naming"
	"riply/internal/rip"
	"riply/internal/ripcycle"
	"riply/internal/scan"
	"riply/internal/sse"
	"riply/internal/version"
	"riply/web"
)

// maxRequestBody bounds every request body we decode — all are tiny JSON, so
// the limit only stops abusive or runaway clients (M7).
const maxRequestBody = 2 << 20 // 2 MiB

// decodeJSON decodes the request body into v under maxRequestBody.
// Empty body (io.EOF): required bodies get 400; optional ones (the two Accept
// endpoints — the frontend POSTs them with no body, see commands.js
// rip.accept / drive.accept in web/static/riply) keep zero values and
// succeed. Malformed or oversized JSON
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
	// assetHash/assetHashOnce memoise the embedded asset tree's content
	// hash (GLOSSARY: Liveness (page)); computed once, read on every
	// status response.
	assetHash     string
	assetHashOnce sync.Once

	store   *config.Store // owns the settings spec (ADR-0004)
	scanner *drive.Scanner
	ripper  rip.Ripper
	namer   *naming.Chain
	sseMgr  *sse.Manager
	metrics *metrics.Metrics
	lib     *library.Store
	cycle   *ripcycle.Cycle
	live    *liveSettings

	// scan owns the Library scan lifecycle (ADR-0011): validation,
	// scan/reset serialisation, shutdown cancellation and the events.
	scan *scan.Engine
}

// New creates a new Server and the ripcycle module behind it. The Cycle is
// constructed here because its config accessor reads the store's snapshot
// at decision time — ripcycle never caches config.
func New(cfg *config.Config, cfgPath string, scanner *drive.Scanner, ripper rip.Ripper, namer *naming.Chain, sseMgr *sse.Manager, m *metrics.Metrics, lib *library.Store, scanEng *scan.Engine, activity rip.ActivityTracker) *Server {
	s := &Server{
		store:   config.NewStore(cfg, cfgPath, realCheckDirWritable),
		scanner: scanner,
		ripper:  ripper,
		namer:   namer,
		sseMgr:  sseMgr,
		metrics: m,
		lib:     lib,
		scan:    scanEng,
	}
	// The live-settings registry seeds the current values onto the push-style
	// consumers (namer, ripper) once — construction-time seeding lives here,
	// not in main (ADR-0004: config reports, consumers apply).
	s.live = newLiveSettings(s.store.Config, namer, func() rip.Ripper { return s.ripper })
	s.cycle = ripcycle.New(ripcycle.Deps{
		Cfg:      s.ripSnapshot,
		Scanner:  scanner,
		Ripper:   ripper,
		Namer:    namer,
		Lib:      lib,
		SSE:      sseMgr,
		Metrics:  m,
		Activity: activity,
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
	mux.HandleFunc("GET /api/view", s.handleView)
	mux.HandleFunc("GET /api/drives", s.handleDrives)
	mux.HandleFunc("POST /api/drives/{index}/start", s.handleStartRip)
	mux.HandleFunc("POST /api/drives/{index}/eject", s.handleEject)
	mux.HandleFunc("POST /api/drives/{index}/retract", s.handleRetract)
	mux.HandleFunc("POST /api/drives/{index}/disarm", s.handleDisarm)
	for route, field := range driveToggles {
		mux.HandleFunc("PUT /api/drives/{index}/"+route, s.handleToggleDrive(field))
	}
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
	mux.Handle("GET /static/", http.StripPrefix("/static/", s.staticCache(staticFS)))

	// Frontend
	mux.HandleFunc("GET /", s.handleIndex)
}

// assetsHash identifies the embedded frontend asset tree's contents: SHA-256
// over the sorted (path, content) pairs. The release version string is
// tag-driven and a plain `go build` reports the dev default for every
// rebuild, so it cannot tell a dev that the binary changed — the content
// hash can. GLOSSARY.md: Liveness (page) — the page compares the hash it
// booted with against the heartbeat's to answer "am I running the server's
// current code".
func (s *Server) assetsHash() string {
	s.assetHashOnce.Do(func() {
		sub, err := fs.Sub(web.FS, "static")
		if err != nil {
			return // cannot happen for the embedded tree; hash stays empty
		}
		s.assetHash = assetsHashOf(sub)
	})
	return s.assetHash
}

// assetsHashOf hashes an asset tree's (path, content) pairs in walk order.
func assetsHashOf(fsys fs.FS) string {
	h := sha256.New()
	err := fs.WalkDir(fsys, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := fs.ReadFile(fsys, path)
		if err != nil {
			return err
		}
		fmt.Fprintf(h, "%s\x00", path)
		h.Write(data)
		return nil
	})
	if err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// staticCache stamps cache headers on the asset tree: a URL carrying the
// current content hash is immutable (the hash changes with every byte of
// the tree); everything else revalidates.
func (s *Server) staticCache(next fs.FS) http.Handler {
	fileServer := http.FileServerFS(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("v") == s.assetsHash() {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			w.Header().Set("Cache-Control", "no-cache")
		}
		fileServer.ServeHTTP(w, r)
	})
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

	cmd := ripcycle.StartRip{DrivePath: drivePath}
	rep, err := s.cycle.Apply(r.Context(), cmd)
	respond(w, cmd, rep, err)
}

// handleDisarm clears a drive's auto-rip gate (Abort while idle; GLOSSARY.md:
// Armed (auto-rip)).
func (s *Server) handleDisarm(w http.ResponseWriter, r *http.Request) {
	drivePath, ok := s.resolveDrive(w, r)
	if !ok {
		return
	}

	cmd := ripcycle.DisarmRip{DrivePath: drivePath}
	rep, err := s.cycle.Apply(r.Context(), cmd)
	respond(w, cmd, rep, err)
}

// driveToggles is the drive-toggle command table: the route suffix each
// toggle PUTs under, and the ToggleDrivePlan field the decoded bool
// selects. The mirror of the frontend's commands.js — one row per intent;
// a fourth toggle is one row here, not a fourth handler.
var driveToggles = map[string]func(*ripcycle.ToggleDrivePlan, *bool){
	"auto-naming":   func(p *ripcycle.ToggleDrivePlan, b *bool) { p.AutoNaming = b },
	"auto-sequence": func(p *ripcycle.ToggleDrivePlan, b *bool) { p.AutoSequence = b },
	"autorip":       func(p *ripcycle.ToggleDrivePlan, b *bool) { p.AutoRip = b },
}

// handleToggleDrive is the one handler all drive-toggle routes share:
// resolveDrive, decode {enabled}, select the plan field from the table,
// Apply, respond.
func (s *Server) handleToggleDrive(field func(*ripcycle.ToggleDrivePlan, *bool)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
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

		cmd := ripcycle.ToggleDrivePlan{DrivePath: drivePath}
		field(&cmd, &body.Enabled)
		rep, err := s.cycle.Apply(r.Context(), cmd)
		respond(w, cmd, rep, err)
	}
}

// handleSetName sets a canonical name for a drive, overwriting any auto-named
// match. A full match (provider + ext_id) is the normal write path, picked in
// the search modal (ADR-0024). The body may instead carry manual: true — the
// modal's explicit escape for discs no provider can answer ("Yakari"): the
// name stores with Provider "manual", no ext_id, and the modal's Movie/TV
// toggle rides along as IsTV so the placement decision keeps its input.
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
		Manual        bool   `json:"manual"`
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
	provider, extID := body.Provider, body.ExtID
	if provider == "" || extID == "" {
		if !body.Manual {
			http.Error(w, "provider and ext_id are required: matches must come from the search", http.StatusBadRequest)
			return
		}
		provider = "manual"
		// Same split as the manual search: a typed trailing year is
		// metadata, not title text ("Yakari 3 (1988)" keeps its "3").
		var year int
		name, year = naming.ParseQueryYear(name)
		if body.Year == 0 {
			body.Year = year
		}
		logger.Info("Manual name set", "drive", drivePath, "title", name, "year", body.Year, "is_tv", body.IsTV)
	}

	match := naming.Result{
		Provider: provider,
		ExtID:    extID,
		Title:    name,
		Year:     body.Year,
		Poster:   body.Poster,
		IsTV:     body.IsTV,
	}
	cmd := ripcycle.SetName{DrivePath: drivePath, Match: match}
	rep, err := s.cycle.Apply(r.Context(), cmd)
	respond(w, cmd, rep, err)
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

	cmd := ripcycle.AcceptDrive{DrivePath: drivePath, Req: req}
	rep, err := s.cycle.Apply(r.Context(), cmd)
	respond(w, cmd, rep, err)
}

// handleDriveUndoAccept cancels a pre-accepted name for a drive.
func (s *Server) handleDriveUndoAccept(w http.ResponseWriter, r *http.Request) {
	drivePath, ok := s.resolveDrive(w, r)
	if !ok {
		return
	}

	cmd := ripcycle.UndoDriveAccept{DrivePath: drivePath}
	rep, err := s.cycle.Apply(r.Context(), cmd)
	respond(w, cmd, rep, err)
}

// handleCancelRip cancels an active rip by ID.
func (s *Server) handleCancelRip(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil {
		http.Error(w, "invalid rip id", http.StatusBadRequest)
		return
	}

	cmd := ripcycle.CancelRip{Rip: id}
	rep, err := s.cycle.Apply(r.Context(), cmd)
	respond(w, cmd, rep, err)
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

	cmd := ripcycle.Eject{DrivePath: drivePath}
	rep, err := s.cycle.Apply(r.Context(), cmd)
	respond(w, cmd, rep, err)
}

// handleRetract closes the tray the last Eject on this drive opened
// (GLOSSARY.md: Retract (a tray)). The cycle refuses a drive with no
// outstanding eject of ours (409); a MakeMKV-less server offers no
// retract either, mirroring eject.
func (s *Server) handleRetract(w http.ResponseWriter, r *http.Request) {
	if s.ripper == nil || !s.ripper.IsAvailable() {
		http.Error(w, "MakeMKV not installed", http.StatusServiceUnavailable)
		return
	}

	drivePath, ok := s.resolveDrive(w, r)
	if !ok {
		return
	}

	cmd := ripcycle.Retract{DrivePath: drivePath}
	rep, err := s.cycle.Apply(r.Context(), cmd)
	respond(w, cmd, rep, err)
}

// handleListRips lists all rips (including in-progress), newest first —
// filtering and sorting live in ripcycle's View.
func (s *Server) handleListRips(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, s.cycle.View(r.Context()).Rips)
}

// Shutdown gracefully shuts down the server: stops accepting new rips,
// publishes an SSE shutdown event, closes all SSE connections, and waits
// for active rips to finish. The rip lifecycle half lives in ripcycle;
// the scan engine's context is cancelled by main alongside this.
func (s *Server) Shutdown(shutdownCtx context.Context) error {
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

	cmd := ripcycle.Accept{Rip: id, Req: req}
	rep, err := s.cycle.Apply(r.Context(), cmd)
	respond(w, cmd, rep, err)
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

	cmd := ripcycle.AcceptTitle{Rip: id, Req: req}
	rep, err := s.cycle.Apply(r.Context(), cmd)
	respond(w, cmd, rep, err)
}

// handleUndoAccept cancels a queued accept for a rip that is still in progress.
func (s *Server) handleUndoAccept(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil {
		http.Error(w, "invalid rip ID", http.StatusBadRequest)
		return
	}

	cmd := ripcycle.UndoAccept{Rip: id}
	rep, err := s.cycle.Apply(r.Context(), cmd)
	respond(w, cmd, rep, err)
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

	cmd := ripcycle.ResolveCollision{Rip: id, Override: body.Override}
	rep, err := s.cycle.Apply(r.Context(), cmd)
	respond(w, cmd, rep, err)
}

// handleCancelTransfer cancels the session's in-flight Transfer: the mover
// stops, removes what it created, and the rip returns to unaccepted.
func (s *Server) handleCancelTransfer(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil {
		http.Error(w, "invalid rip ID", http.StatusBadRequest)
		return
	}

	cmd := ripcycle.CancelTransfer{Rip: id}
	rep, err := s.cycle.Apply(r.Context(), cmd)
	respond(w, cmd, rep, err)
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

	// A trailing release year ("Cinderella 1950", "Askepot (1950)") is
	// selection intent, not title text: the raw string finds nothing on
	// TMDb, so it splits off and only reorders the results.
	title, year := naming.ParseQueryYear(query)

	logger.Debug("Manual search", "query", title, "year", year, "type", searchType)

	var (
		results []naming.Result
		err     error
	)
	if mt, ok := naming.MediaTypeOf(searchType); ok {
		results, err = s.namer.Search(r.Context(), title, mt)
	} else {
		results, err = s.namer.SearchAuto(r.Context(), title)
	}
	if err != nil {
		logger.Error("Manual search failed", "error", err)
		// Upstream failure text (wrapped URLs, status bodies) must never reach
		// the browser; the full error is in the server log above.
		http.Error(w, "search failed", http.StatusInternalServerError)
		return
	}

	writeJSON(w, naming.PreferYear(results, year))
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
	// effect without a restart (ADR-0004: config reports, consumers apply;
	// the registry owns the how).
	s.live.Changed(props)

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
	// MakemkvBackend is the configured MakeMKV backend command (ADR-0027)
	// when makemkv_command is set. The browser uses it to say "the
	// configured backend failed" instead of "not installed" — a failing
	// wrapper must not be reported as a missing binary.
	MakemkvBackend string `json:"makemkv_backend,omitempty"`
	// AssetsHash identifies the frontend code the server embeds (GLOSSARY:
	// Liveness (page)); the page compares it against the hash it booted
	// with and offers a reload when they drift.
	AssetsHash string `json:"assets_hash,omitempty"`
}

// handleStatus reports backend status. Currently that is MakeMKV
// availability; IsAvailable re-probes when the verdict is stale, so a
// machine that installs MakeMKV without restarting the server is reflected
// on the next poll.
func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, s.statusBody())
}

// statusBody builds the status payload; shared by handleStatus and the
// composite /api/view response.
func (s *Server) statusBody() statusResponse {
	avail := s.ripper != nil && s.ripper.IsAvailable()
	resp := statusResponse{MakemkvAvailable: avail, AssetsHash: s.assetsHash()}
	resp.Version = version.Version
	if cmd := s.cfg().MakemkvCommand; len(cmd) > 0 {
		resp.MakemkvBackend = strings.Join(cmd, " ")
	}
	if avail {
		resp.MakemkvVersion = s.ripper.Version()
	}
	return resp
}

// viewResponse is GET /api/view: the atomic composite read the frontend Store
// (frontend) consumes — drives + rips + status in one response, so a snapshot
// apply is one fetch instead of two racing ones.
type viewResponse struct {
	Drives []ripcycle.DriveRow `json:"drives"`
	Rips   []ripcycle.RipRow   `json:"rips"`
	Status statusResponse      `json:"status"`
}

// handleView serves the composite read projection. Both enrichment policies
// live in ripcycle's View; this shell only adds the status payload.
func (s *Server) handleView(w http.ResponseWriter, r *http.Request) {
	v := s.cycle.View(r.Context())
	writeJSON(w, viewResponse{Drives: v.Drives, Rips: v.Rips, Status: s.statusBody()})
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
	// Stamp asset URLs with the content hash so a reload after a server
	// rebuild actually fetches the new module graph (GLOSSARY: Liveness
	// (page)); the shell itself is never cached, so a fresh load always
	// sees the current stamp.
	if hash := s.assetsHash(); hash != "" {
		data = assetURLRegex.ReplaceAll(data, []byte("$1?v="+hash))
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Write(data)
}

// assetURLRegex matches an embedded asset path inside a quoted attribute
// value ("/static/style.css", "/static/app.js") so it can carry the
// content-hash cache stamp.
var assetURLRegex = regexp.MustCompile(`(/static/[A-Za-z0-9_./-]+)`)

// writeJSON writes a JSON response.
func writeJSON(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		logger.Error("Failed to encode JSON response", "error", err)
	}
}
