package ripcycle

import (
	"fmt"

	"riply/internal/logger"
	"riply/internal/move"
	"riply/internal/sse"
)

// checkTempFillLimit blocks the rip (returns an error and publishes
// rip_failed) when current temp_dir usage plus the estimated disc size would
// push the temp filesystem above temp_fill_limit_percent. Unavailable usage
// stats mean "unknown": the rip proceeds.
func (c *Cycle) checkTempFillLimit(drivePath string, discSize int64) error {
	snap := c.cfg()
	limit := snap.TempFillLimit
	tempDir := snap.TempDir
	if limit <= 0 {
		return nil
	}
	total, free, err := c.diskUsageFn(tempDir)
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
	c.sse.Publish(sse.Event{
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
// Supplied to the accept coordinator as its fillLimit seam.
func (c *Cycle) checkMoveFillLimit(drivePath, moviesDir, ripDir string) error {
	limit := c.cfg().MoveFillLimit
	if limit <= 0 {
		return nil
	}
	total, free, err := c.diskUsageFn(moviesDir)
	if err != nil {
		logger.Debug("Movies-dir usage unavailable; skipping fill-limit check", "movies_dir", moviesDir, "error", err)
		return nil
	}
	size, err := c.dirSizeFn(ripDir)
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
	c.sse.Publish(sse.Event{
		Type:    "rip_failed",
		Drive:   drivePath,
		Message: fmt.Sprintf("Move blocked: destination volume would exceed %d%% fill limit (%.0f%% projected)", limit, projected),
	})
	return fmt.Errorf("destination would exceed %d%% fill limit (%.0f%% projected)", limit, projected)
}
