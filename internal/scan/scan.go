// Package scan owns the Library scan lifecycle: validating the scan spec,
// serialising scans and resets against each other, running the scan on its
// own goroutine under a shutdown-cancelled context, and publishing the
// scanned/failed/reset events. Before this module the lifecycle was half
// an HTTP concern — the handler carried the validation, a Server-held
// mutex, the goroutine, the context pair and the event strings, and reset
// borrowed the scan's lock by accident. The store stays pure storage: it
// walks, parses and applies a found-files diff, but knows nothing about
// scheduling, cancellation or events.
package scan

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"

	"riply/internal/library"
	"riply/internal/logger"
	"riply/internal/sse"
)

// Sentinels the HTTP shell maps 1:1. The messages are the response bodies,
// byte-identical to the pre-engine handler.
var (
	ErrBusy         = errors.New("scan already running")
	ErrNoMoviesDir  = errors.New("movies_dir is not configured")
	ErrNotDirectory = errors.New("movies_dir is not a directory")
)

// ScanFn executes one scan end to end: walk, parse, apply. Production
// wires the store adapter; tests inject a stub — the two adapters that
// make the seam real.
type ScanFn func(moviesDir, tvDir string) (library.ScanResult, error)

// Engine owns the Library scan lifecycle. The zero value is not usable;
// construct with New.
type Engine struct {
	ctx context.Context
	st  *library.Store
	sse *sse.Manager
	run ScanFn

	mu      sync.Mutex
	running bool
}

// New wires an engine. ctx is the shutdown-cancelled context every scan
// runs under; with run == nil the store adapter is used (Collect + ApplyScan
// on ctx). st may be nil only when the server runs without a library
// database — the HTTP shell answers 503 before reaching the engine.
func New(ctx context.Context, st *library.Store, sseMgr *sse.Manager, run ScanFn) *Engine {
	if run == nil {
		run = func(moviesDir, tvDir string) (library.ScanResult, error) {
			found, absRoots, err := st.Collect(ctx, moviesDir, tvDir)
			if err != nil {
				return library.ScanResult{}, err
			}
			return st.ApplyScan(ctx, found, absRoots)
		}
	}
	return &Engine{ctx: ctx, st: st, sse: sseMgr, run: run}
}

// Start validates the scan spec, refuses to overlap a running scan or a
// reset, and schedules the scan on its own goroutine; completion or failure
// is published as an SSE event. It returns once the scan is scheduled —
// the HTTP shell answers 202.
func (e *Engine) Start(moviesDir, tvDir string) error {
	if strings.TrimSpace(moviesDir) == "" {
		return ErrNoMoviesDir
	}
	if info, err := os.Stat(moviesDir); err != nil || !info.IsDir() {
		return ErrNotDirectory
	}
	e.mu.Lock()
	if e.running {
		e.mu.Unlock()
		return ErrBusy
	}
	e.running = true
	e.mu.Unlock()

	go func() {
		defer func() {
			e.mu.Lock()
			e.running = false
			e.mu.Unlock()
		}()
		res, err := e.run(moviesDir, tvDir)
		if err != nil {
			logger.Error("Library scan failed", "dir", moviesDir, "error", err)
			e.publish(sse.Event{
				Type:    "library_scan_failed",
				Message: fmt.Sprintf("Library scan failed: %v", err),
				Views:   []string{"library"},
			})
			return
		}
		logger.Info("Library scan finished", "added", res.Added, "updated", res.Updated, "missing", res.Missing)
		e.publish(sse.Event{
			Type:    "library_scanned",
			Message: fmt.Sprintf("Scanned %d files: %d added, %d updated, %d missing", res.Added+res.Updated, res.Added, res.Updated, res.Missing),
			Views:   []string{"library"},
		})
	}()
	return nil
}

// Reset clears the library index, refusing to overlap a running scan. It
// performs no filesystem calls: the database is an index of media, not the
// media itself. The reset event publishes here — the engine owns the
// lifecycle, the shell owns status codes.
func (e *Engine) Reset(ctx context.Context) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.running {
		return ErrBusy
	}
	if err := e.st.Reset(ctx); err != nil {
		return err
	}
	logger.Info("Library database reset")
	e.publish(sse.Event{Type: "library_reset", Message: "Library database reset", Views: []string{"library"}})
	return nil
}

// publish is a nil-safe SSE publish.
func (e *Engine) publish(ev sse.Event) {
	if e.sse == nil {
		return
	}
	e.sse.Publish(ev)
}
