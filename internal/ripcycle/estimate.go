package ripcycle

import (
	"time"

	"riply/internal/logger"
	"riply/internal/naming"
	"riply/internal/placement"
	rs "riply/internal/ripressession"
	"riply/internal/sse"
)

// estimateDrive runs the pre-rip Episode-estimate fact for a drive
// (GLOSSARY.md: Episode estimate (cluster)): the disc's title sizes cluster
// into an episode count, stored beside the drive's naming position and
// published as an episode_estimate event. Every disc gets measured once —
// the naming match is the identity's authority, not the kind's, so there is
// no IsTV guard: a movie-named Firefly disc gets measured too, and the
// View serves the count so the user can see the contradiction.
//
// The count is a cached disc fact (library.db disc_facts, keyed by disc
// name): a cache hit stores it instantly without a scan; a miss scans and
// lands the count in the cache. A failed scan leaves the cache untouched.
//
// The command answers immediately (Done) and never errors: every guard
// failure is a silent no-op, because the estimate is one background click
// and nothing useful — a 4xx/5xx — comes out of "no disc here" or "already
// measured".
func (c *Cycle) estimateDrive(drivePath string) (Reply, error) {
	// Disc present: the readiness check reuses startRipForPath's authority —
	// the scanner, never a makemkvcon probe.
	d, ok := c.scanner.Snapshot(drivePath)
	if !ok || !d.HasDisc {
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
		// The disc name captured here is the cache key: a generic name
		// ("DVD_VIDEO") is not a disc identity, so the cache stays off for
		// it — identically-named siblings would share one count.
		discName := d.DiscName
		cached := naming.Searchable(discName) && c.lib != nil
		if cached {
			if count, ok := c.lib.GetDiscFacts(discName); ok {
				// Cache hit: the disc was measured before — the count
				// lands instantly, no minutes-class scan.
				c.positions.SetEstimate(drivePath, count)
				logger.Info("Episode estimate cache hit", "drive", drivePath, "disc", discName, "count", count)
				// ADR-0022: the event names the views it invalidates; the
				// Store refetches the drive row and picks the estimate up.
				c.sse.Publish(sse.EpisodeEstimate(drivePath))
				return
			}
		}
		// MakeMKV is a single-instance resource: an `info` scan while
		// another drive rips fails and, unretried, left the modal on
		// "estimating…" for the rip's whole duration. Defer the scan
		// until no other rip is running; the disc staying in place is
		// the only condition for waiting.
		for c.otherRipRunning(drivePath) {
			if d, ok := c.scanner.Snapshot(drivePath); !ok || !d.HasDisc {
				return
			}
			select {
			case <-c.baseCtx.Done():
				return
			case <-time.After(15 * time.Second):
			}
		}
		// The scan runs under ripcycle's base context, not the HTTP call's:
		// the caller's context dies when the reply is written, and a
		// minutes-class scan must survive it (and die with Shutdown).
		sizes, err := c.resolver.GetTitleSizes(c.baseCtx, drivePath)
		if err != nil {
			if c.baseCtx.Err() != nil {
				return // shutting down; the estimate dies with the disc anyway
			}
			// A failed scan leaves the cache untouched — the disc stays
			// unmeasured and a later insert re-tries from scratch.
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
		if cached {
			c.lib.SaveDiscFacts(discName, count)
		}
		// ADR-0022: the event names the views it invalidates; the Store
		// refetches the drive row and picks the estimate up.
		c.sse.Publish(sse.EpisodeEstimate(drivePath))
	}()
	return Done{}, nil
}

// otherRipRunning reports whether a rip on a different drive is in
// progress — the condition under which an estimate scan must defer.
func (c *Cycle) otherRipRunning(except string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, s := range c.rips {
		if s.DrivePath != except && s.Status() == rs.StateRipping {
			return true
		}
	}
	return false
}
