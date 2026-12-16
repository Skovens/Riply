package ripcycle

import (
	"fmt"

	"riply/internal/logger"
	"riply/internal/move"
	"riply/internal/sse"
)

// fillGate is the one Fill-limit policy: would adding the bytes incoming()
// reports to the filesystem holding dir push its used share above limit
// percent (0–100; a limit of 0 never blocks, whatever the probes say)?
//
// Everything the rule owns lives here: the volume probe (the Cycle's
// diskUsageFn test seam), the size probe (incoming(), so the temp check
// supplies the disc size and the move check walks the rip dir through
// dirSizeFn), the "unavailable stats mean unknown: proceed" rule, the
// OverLimit comparison, and the projected used percent. The callers keep
// only their distinct surfaces: which dir and limit, the warn log, the
// rip_failed event wording, and the error text.
func (c *Cycle) fillGate(dir string, incoming func() (int64, error), limit int) (blocked bool, projectedPct int) {
	if limit <= 0 {
		return false, 0
	}
	total, free, err := c.diskUsageFn(dir)
	if err != nil {
		logger.Debug("Disk usage unavailable; skipping fill-limit check", "dir", dir, "error", err)
		return false, 0 // unknown: proceed
	}
	size, err := incoming()
	if err != nil {
		logger.Debug("Incoming size unavailable; skipping fill-limit check", "dir", dir, "error", err)
		return false, 0 // unknown: proceed
	}
	used := total - free
	if !move.OverLimit(used, uint64(size), total, limit) {
		return false, 0
	}
	return true, int((float64(used) + float64(size)) / float64(total) * 100)
}

// checkTempFillLimit blocks the rip (returns an error and publishes
// rip_failed) when current temp_dir usage plus the estimated disc size would
// push the temp filesystem above temp_fill_limit_percent. Ripping is
// unaffected; only the move is gated by checkMoveFillLimit.
func (c *Cycle) checkTempFillLimit(drivePath string, discSize int64) error {
	snap := c.cfg()
	blocked, projected := c.fillGate(snap.TempDir, func() (int64, error) { return discSize, nil }, snap.TempFillLimit)
	if !blocked {
		return nil
	}
	logger.Warn("Rip blocked: temp volume would exceed fill limit",
		"temp_dir", snap.TempDir, "limit_pct", snap.TempFillLimit, "projected_pct", projected, "disc_bytes", discSize)
	c.sse.Publish(sse.Event{
		Type:    "rip_failed",
		Drive:   drivePath,
		Message: fmt.Sprintf("Rip blocked: temp volume would exceed %d%% fill limit (%d%% projected)", snap.TempFillLimit, projected),
		Views:   []string{"main"},
	})
	return fmt.Errorf("temp dir would exceed %d%% fill limit (%d%% projected with this disc)", snap.TempFillLimit, projected)
}

// checkMoveFillLimit blocks the move (returns an error, logs, publishes
// rip_failed) when moving ripDir into moviesDir would push the destination
// filesystem above move_fill_limit_percent. Unavailable stats mean
// "unknown": the move proceeds. Supplied to the accept coordinator as its
// fillLimit seam.
func (c *Cycle) checkMoveFillLimit(drivePath, moviesDir, ripDir string) error {
	snap := c.cfg()
	var ripBytes int64
	blocked, projected := c.fillGate(moviesDir, func() (int64, error) {
		size, err := c.dirSizeFn(ripDir)
		ripBytes = int64(size)
		return int64(size), err
	}, snap.MoveFillLimit)
	if !blocked {
		return nil
	}
	logger.Warn("Move blocked: destination volume would exceed fill limit",
		"movies_dir", moviesDir, "limit_pct", snap.MoveFillLimit, "projected_pct", projected, "rip_bytes", ripBytes)
	c.sse.Publish(sse.Event{
		Type:    "rip_failed",
		Drive:   drivePath,
		Message: fmt.Sprintf("Move blocked: destination volume would exceed %d%% fill limit (%d%% projected)", snap.MoveFillLimit, projected),
		Views:   []string{"main"},
	})
	return fmt.Errorf("destination would exceed %d%% fill limit (%d%% projected)", snap.MoveFillLimit, projected)
}
