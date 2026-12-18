package ripcycle

import (
	"context"
	"os"
	"path/filepath"

	"riply/internal/logger"
	"riply/internal/ripressession"
	"riply/internal/sse"
)

// Shutdown gracefully shuts the rip lifecycle down: stops accepting new
// rips, cancels the base context (killing in-flight makemkvcon), publishes
// an SSE shutdown event, closes all SSE connections, and waits for active
// rips to finish. Empty partial-rip dirs are removed; partial dirs that
// already hold an .mkv are kept.
func (c *Cycle) Shutdown(shutdownCtx context.Context) error {
	// 1. Lock ripMu, set shuttingDown — no new Add can occur.
	c.ripMu.Lock()
	c.shuttingDown.Store(true)
	c.ripMu.Unlock()

	// 2. Cancel base context — kills makemkvcon via exec.CommandContext.
	c.cancelBase()

	// 3. Publish SSE shutdown event.
	c.sse.Publish(sse.Event{Type: "shutdown", Message: "Server shutting down"})

	// 4. Close all SSE connections.
	c.sse.CloseAll()

	// 5. Wait for active rips with deadline.
	done := make(chan struct{})
	go func() {
		c.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-shutdownCtx.Done():
		return shutdownCtx.Err()
	}

	// 6. Collect the records under lock, then do filesystem work outside
	// it: OutputDir is immutable after New and Status takes the record's
	// own lock, so neither read needs c.mu held.
	c.mu.Lock()
	records := make([]*ripressession.Session, 0, len(c.rips))
	for _, session := range c.rips {
		records = append(records, session)
	}
	c.mu.Unlock()

	for _, session := range records {
		if st := session.Status(); st == ripressession.StateComplete || st == ripressession.StateAccepted {
			continue
		}
		if _, err := os.Stat(session.OutputDir); os.IsNotExist(err) {
			continue // already removed by the cancel path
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
