package api

import (
	"fmt"
	"net/http"
	"os"
	"strings"

	"riply/internal/logger"
	"riply/internal/sse"
)

// handleGetLibrary returns the full library snapshot.
func (s *Server) handleGetLibrary(w http.ResponseWriter, r *http.Request) {
	if s.lib == nil {
		http.Error(w, "library database unavailable", http.StatusServiceUnavailable)
		return
	}
	snap, err := s.lib.Snapshot(r.Context())
	if err != nil {
		logger.Error("Library snapshot failed", "error", err)
		http.Error(w, "library snapshot failed", http.StatusInternalServerError)
		return
	}
	writeJSON(w, snap)
}

// handleScanLibrary starts an asynchronous scan of movies_dir into the library.
func (s *Server) handleScanLibrary(w http.ResponseWriter, r *http.Request) {
	if s.lib == nil {
		http.Error(w, "library database unavailable", http.StatusServiceUnavailable)
		return
	}
	s.mu.Lock()
	moviesDir := s.cfg.MoviesDir
	tvDir := s.cfg.TVDir()
	s.mu.Unlock()
	if strings.TrimSpace(moviesDir) == "" {
		http.Error(w, "movies_dir is not configured", http.StatusBadRequest)
		return
	}
	if info, err := os.Stat(moviesDir); err != nil || !info.IsDir() {
		http.Error(w, "movies_dir is not a directory", http.StatusBadRequest)
		return
	}
	if !s.scanMu.TryLock() {
		http.Error(w, "scan already running", http.StatusConflict)
		return
	}

	w.WriteHeader(http.StatusAccepted)
	writeJSON(w, map[string]string{"status": "scanning"})

	go func() {
		defer s.scanMu.Unlock()
		res, err := s.lib.Scan(s.scanCtx, moviesDir, tvDir)
		if err != nil {
			logger.Error("Library scan failed", "dir", moviesDir, "error", err)
			s.sseMgr.Publish(sse.Event{
				Type:    "library_scan_failed",
				Message: fmt.Sprintf("Library scan failed: %v", err),
			})
			return
		}
		s.sseMgr.Publish(sse.Event{
			Type: "library_scanned",
			Message: fmt.Sprintf("Scanned %d files: %d added, %d updated, %d missing",
				res.Added+res.Updated, res.Added, res.Updated, res.Missing),
		})
	}()
}

// handleResetLibrary clears the library index. It performs no filesystem
// calls: the database is an index of media, not the media itself.
func (s *Server) handleResetLibrary(w http.ResponseWriter, r *http.Request) {
	if s.lib == nil {
		http.Error(w, "library database unavailable", http.StatusServiceUnavailable)
		return
	}
	if !s.scanMu.TryLock() {
		http.Error(w, "scan already running", http.StatusConflict)
		return
	}
	defer s.scanMu.Unlock()

	if err := s.lib.Reset(r.Context()); err != nil {
		logger.Error("Library reset failed", "error", err)
		http.Error(w, "library reset failed", http.StatusInternalServerError)
		return
	}
	logger.Info("Library database reset", "path", s.cfgPath)
	s.sseMgr.Publish(sse.Event{Type: "library_reset", Message: "Library database reset"})
	writeJSON(w, map[string]string{"status": "reset"})
}
