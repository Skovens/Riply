package ripcycle

import (
	"context"
	"fmt"

	"riply/internal/logger"
	"riply/internal/naming"
	"riply/internal/ripressession"
	"riply/internal/sse"
)

// The naming-suggestion module: one home for the rules both trigger sites —
// a disc becoming ready, a rip completing — used to re-state: whether a
// provider search is worth running, which provider passes run, and what
// the result may adopt. internal/naming owns the search itself (the seam:
// rate-limited passes across the configured providers); this module owns
// the suggestion policy around it.

// shouldSearch reports whether a provider search is worth running for
// cleanName: the naming chain must be enabled and the name searchable.
// A drive's AutoNaming toggle is the insert-time site's own gate — it does
// not belong here (the completion site has no drive toggle).
func (c *Cycle) shouldSearch(cleanName string) bool {
	return c.namer != nil && c.namer.Enabled() && naming.Searchable(cleanName)
}

// suggest runs one naming search for a disc and adopts the result —
// everything the two trigger sites used to re-state:
//
//   - The pass choice: a classified media type runs exactly that type's
//     provider order (Search); unclassified runs the auto path (SearchAuto:
//     movie pass, then immediate TV pass on shortfall).
//   - The adoption rule: a manual name or drive accept that landed while
//     the search ran wins — the record's own rule (AdoptMatchIfUnnamed).
//   - The events: naming_match / naming_failed for the caller that speaks
//     to the user; the rip-completion site runs silent — its outcome shows
//     on the rip row (events=false logs instead of publishing).
//
// The adoption target: sess non-nil (the rip-completion site) adopts into
// that session only — the fallback suggestion never writes the drive's
// naming position, so the drive card's Disc-info disposition is untouched.
// sess nil (the disc-insert site) adopts drive-scoped: the position store
// plus every unnamed active session on the drive.
//
// Returns the adopted match, or nil (gates refused, search failed or came
// up empty). Runs off the cycle lock; the provider passes are rate-limited
// and slow, so callers must not be on the cycle lock or the drive event
// loop's critical path.
func (c *Cycle) suggest(ctx context.Context, drivePath, discName, cleanName, mediaType string, sess *ripressession.Session, events bool) *naming.Result {
	if !c.shouldSearch(cleanName) {
		if !events && c.namer != nil && c.namer.Enabled() {
			// The completion site's skip log: the chain was willing, the
			// name was not searchable. (The insert-time site logs its own
			// skip before publishing naming_started.)
			logger.Info("Skipping post-rip metadata search", "drive", drivePath, "disc", discName)
		}
		return nil
	}

	results, err := c.searchPasses(ctx, cleanName, mediaType)
	if err != nil {
		logger.Error("Metadata search failed", "drive", drivePath, "query", cleanName, "error", err)
		if events {
			c.sse.Publish(sse.Event{
				Type:    "naming_failed",
				Drive:   drivePath,
				Message: fmt.Sprintf("Auto-naming failed: %v", err),
				Views:   []string{"main"},
			})
		}
		return nil
	}
	if len(results) == 0 {
		logger.Info("Metadata search found no match", "drive", drivePath, "query", cleanName)
		if events {
			c.sse.Publish(sse.Event{
				Type:    "naming_failed",
				Drive:   drivePath,
				Message: "Auto-naming: no metadata match found",
				Views:   []string{"main"},
			})
		}
		return nil
	}

	m := results[0]
	if sess != nil {
		sess.AdoptMatchIfUnnamed(m)
	} else {
		c.positions.SetMatch(drivePath, m)
		c.mu.Lock()
		for _, s := range c.rips {
			if s.DrivePath == drivePath && s.Active() {
				s.AdoptMatchIfUnnamed(m)
			}
		}
		c.mu.Unlock()
	}

	logger.Info("Naming suggestion", "title", m.Title, "year", m.Year, "disc", discName, "drive", drivePath)
	if events {
		c.sse.Publish(sse.Event{
			Type:    "naming_match",
			Drive:   drivePath,
			Message: fmt.Sprintf("Found match: %s (%d)", m.Title, m.Year),
			Views:   []string{"main"},
		})
	}
	return &m
}

// searchPasses runs the provider passes for one suggestion: a classified
// media type runs exactly that type's order; unclassified runs the auto
// path (movie pass first, TV pass immediately on shortfall).
func (c *Cycle) searchPasses(ctx context.Context, cleanName, mediaType string) ([]naming.Result, error) {
	if mediaType == "" {
		return c.namer.SearchAuto(ctx, cleanName)
	}
	return c.namer.Search(ctx, cleanName, naming.MediaType(mediaType))
}
