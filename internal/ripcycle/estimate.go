package ripcycle

import (
	"riply/internal/logger"
	"riply/internal/placement"
	"riply/internal/sse"
)

// estimateDrive starts the pre-rip Episode-estimate title scan
// (GLOSSARY.md: Episode estimate (cluster)): a full MakeMKV scan
// (minutes-class, background) whose title sizes cluster into an episode
// count, stored beside the drive's naming position and published as an
// episode_estimate event.
//
// The command answers immediately (Done) and never errors: every guard
// failure is a silent no-op, because the frontend's estimate affordance is
// one click and nothing useful — a 4xx/5xx — comes out of "no disc here" or
// "not a TV pick".
func (c *Cycle) estimateDrive(drivePath string) (Reply, error) {
	// Disc present: the readiness check reuses startRipForPath's authority —
	// the scanner, never a makemkvcon probe.
	d, ok := c.scanner.Snapshot(drivePath)
	if !ok || !d.HasDisc {
		return Done{}, nil
	}
	// The estimate is the naming position's disc fact: it scans only for a
	// TV pick; the View's gate (cluster ≥ 2) stays separate, because the
	// scan may still land at 0/1 — a cluster of 1 is indistinguishable
	// from a movie (GLOSSARY.md) and the stored count records that honestly.
	match, haveMatch := c.positions.Match(drivePath)
	if !haveMatch || !match.IsTV {
		return Done{}, nil
	}
	if _, stored := c.positions.Estimate(drivePath); stored {
		return Done{}, nil
	}

	c.mu.Lock()
	if c.estimating[drivePath] {
		c.mu.Unlock()
		return Done{}, nil
	}
	// MakeMKV-less server: no resolver, no scan, silently (the drive card
	// never offered the affordance without a ripper anyway).
	if c.resolver == nil {
		c.mu.Unlock()
		return Done{}, nil
	}
	// Register with the shutdown bookkeeping like every other background
	// work: a count added past Shutdown's Wait would leak and stall it.
	c.ripMu.Lock()
	if c.shuttingDown.Load() {
		c.ripMu.Unlock()
		c.mu.Unlock()
		return Done{}, nil
	}
	c.wg.Add(1)
	c.ripMu.Unlock()
	c.estimating[drivePath] = true
	c.mu.Unlock()

	logger.Info("Episode estimate scan started", "drive", drivePath)
	go func() {
		defer func() {
			c.mu.Lock()
			delete(c.estimating, drivePath)
			c.mu.Unlock()
			c.wg.Done()
		}()
		// The scan runs under ripcycle's base context, not the HTTP call's:
		// the caller's context dies when the reply is written, and a
		// minutes-class scan must survive it (and die with Shutdown).
		sizes, err := c.resolver.GetTitleSizes(c.baseCtx, drivePath)
		if err != nil {
			if c.baseCtx.Err() != nil {
				return // shutting down; the estimate dies with the disc anyway
			}
			logger.Error("Episode estimate scan failed", "drive", drivePath, "error", err)
			return
		}
		// The count is stored even when 0/1 — the cluster-of-1 rule
		// (GLOSSARY.md: indistinguishable from a movie) is the View's
		// gate, not the store's: the disc fact is honest about what the
		// scan saw. A scan with no sizes stores 0 (none).
		count := 0
		if n, ok := placement.EstimateSizes(sizes); ok {
			count = n
		}
		c.positions.SetEstimate(drivePath, count)
		logger.Info("Episode estimate stored", "drive", drivePath, "count", count)
		// ADR-0022: the event names the views it invalidates; the Store
		// refetches the drive row and picks the estimate up.
		c.sse.Publish(sse.EpisodeEstimate(drivePath))
	}()
	return Done{}, nil
}
