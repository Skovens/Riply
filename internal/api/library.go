package api

import (
	"errors"
	"net/http"

	"riply/internal/logger"
	"riply/internal/scan"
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

// handleScanLibrary starts an asynchronous scan of movies_dir into the
// library. The lifecycle lives in the scan engine (ADR-0011); this shell
// maps the engine's sentinels to status codes, byte-identical bodies.
func (s *Server) handleScanLibrary(w http.ResponseWriter, r *http.Request) {
	if s.lib == nil {
		http.Error(w, "library database unavailable", http.StatusServiceUnavailable)
		return
	}
	c := s.cfg()
	if err := s.scan.Start(c.MoviesDir, c.TVDir()); err != nil {
		switch {
		case errors.Is(err, scan.ErrNoMoviesDir), errors.Is(err, scan.ErrNotDirectory):
			http.Error(w, err.Error(), http.StatusBadRequest)
		case errors.Is(err, scan.ErrBusy):
			http.Error(w, err.Error(), http.StatusConflict)
		default:
			logger.Error("Library scan refused", "error", err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
		return
	}
	w.WriteHeader(http.StatusAccepted)
	writeJSON(w, map[string]string{"status": "scanning"})
}

// handleResetLibrary clears the library index via the scan engine — a
// reset refuses to overlap a running scan (ADR-0011). It performs no
// filesystem calls: the database is an index of media, not the media
// itself.
func (s *Server) handleResetLibrary(w http.ResponseWriter, r *http.Request) {
	if s.lib == nil {
		http.Error(w, "library database unavailable", http.StatusServiceUnavailable)
		return
	}
	if err := s.scan.Reset(r.Context()); err != nil {
		if errors.Is(err, scan.ErrBusy) {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		logger.Error("Library reset failed", "error", err)
		http.Error(w, "library reset failed", http.StatusInternalServerError)
		return
	}
	writeJSON(w, map[string]string{"status": "reset"})
}
