package ripcycle

import (
	"context"
	"fmt"
	"strings"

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
// discName: the naming chain must be enabled and the name searchable.
// The raw name is the gate — the Query ladder owns all label cleaning
// (a label that is only episode-marker furniture empties to no
// candidates and fails honestly rather than silently). A drive's
// AutoNaming toggle is the insert-time site's own gate — it does not
// belong here (the completion site has no drive toggle).
func (c *Cycle) shouldSearch(discName string) bool {
	return c.namer != nil && c.namer.Enabled() && naming.Searchable(discName)
}

// suggest runs one naming search for a disc and adopts the result —
// everything the two trigger sites used to re-state:
//
//   - The label translation: the raw disc name goes to the Query ladder
//     as-is; naming owns every cleaning rule, the two sites pre-clean
//     nothing.
//   - The pass choice: a classified media type runs exactly that type's
//     provider order (Search); unclassified runs the auto path — the TV
//     pass first when the label carries a TV marker, the movie pass
//     otherwise, the other pass immediately on shortfall.
//   - The adoption rule: a manual name or drive accept that landed while
//     the search ran wins — the record's own rule (AdoptMatchIfUnnamed).
//   - The events: naming_match / naming_failed for the caller that speaks
//     to the user; the rip-completion site runs silent — its outcome shows
//     on the rip row (events=false logs instead of publishing).
//
// The adoption target: sess non-nil (the rip-completion site) adopts into
// that session only — the fallback suggestion never writes the drive's
// naming position, so the drive card's Disc-info disposition is untouched.
// sess nil (the disc-insert site) adopts drive-scoped, through the
// match-adoption seam's suggestMatch arm: the position store plus every
// unnamed active session on the drive.
//
// Returns the adopted match, or nil (gates refused, search failed or came
// up empty). Runs off the cycle lock; the provider passes are rate-limited
// and slow, so callers must not be on the cycle lock or the drive event
// loop's critical path.
func (c *Cycle) suggest(ctx context.Context, drivePath, discName, mediaType string, sess *ripressession.Session, events bool) *naming.Result {
	if !c.shouldSearch(discName) {
		if !events && c.namer != nil && c.namer.Enabled() {
			// The completion site's skip log: the chain was willing, the
			// name was not searchable. (The insert-time site logs its own
			// skip before publishing naming_started.)
			logger.Info("Skipping post-rip metadata search", "drive", drivePath, "disc", discName)
		}
		return nil
	}

	hits, err := c.searchPasses(ctx, discName, mediaType)
	if err != nil {
		logger.Error("Metadata search failed", "drive", drivePath, "query", discName, "error", err)
		if events {
			c.sse.Publish(sse.Event{
				Type:    "naming_failed",
				Drive:   drivePath,
				Message: fmt.Sprintf("Auto-naming failed: %v%s", err, c.coverageSuffix(mediaType)),
				Views:   []string{"main"},
			})
		}
		return nil
	}
	if len(hits.Results) == 0 {
		logger.Info("Metadata search found no match", "drive", drivePath, "query", discName)
		if events {
			c.sse.Publish(sse.Event{
				Type:    "naming_failed",
				Drive:   drivePath,
				Message: fmt.Sprintf("Auto-naming: no metadata match found%s", c.coverageSuffix(mediaType)),
				Views:   []string{"main"},
			})
		}
		return nil
	}

	// The provider's top hit is its relevance opinion, not ours: the
	// adoption rule prefers a title the winning rung accounts for tightly
	// (a junk title sharing one token scores low). The scoring label is
	// the winning query — the ladder's cleaned form — because the raw
	// label's noise tokens ("FIREFLYUS_D1") share nothing with a real
	// title. Manual search never ranks — the user picks from the full
	// list.
	m, _ := naming.PickBest(hits.Results, hits.Query)
	if sess != nil {
		sess.AdoptMatchIfUnnamed(m)
	} else {
		c.suggestMatch(drivePath, m)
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

// searchPasses runs the provider passes for one suggestion: the Query
// ladder derived from the raw disc label, walked per provider. A
// classified media type runs exactly that type's order; unclassified
// runs the auto path (TV pass first when the label carries a TV marker,
// movie pass otherwise, the other pass immediately on shortfall). The
// disc label is marketing text — the ladder is what turns it into
// findable queries, and its winning rung crosses back inside the Hits
// for adoption scoring; a manual search never comes through here.
func (c *Cycle) searchPasses(ctx context.Context, discName, mediaType string) (naming.Hits, error) {
	mt, _ := naming.MediaTypeOf(mediaType)
	return c.namer.SearchDisc(ctx, discName, mt)
}

// coverageSuffix renders who will run the search and who was skipped, for
// the naming events: " (searching OMDb; skipped: tmdb (no API key))" —
// parenthesised, or empty when nothing is skipped or the namer cannot
// report. The unlabeled media type reads the movie order, the auto path's
// first leg.
func (c *Cycle) coverageSuffix(mediaType string) string {
	mt, _ := naming.MediaTypeOf(mediaType)
	running, skipped := c.namer.Coverage(mt)
	if len(skipped) == 0 {
		return ""
	}
	parts := make([]string, 0, len(running)+len(skipped))
	if len(running) > 0 {
		parts = append(parts, "searching "+strings.Join(running, ", "))
	}
	for _, s := range skipped {
		parts = append(parts, "skipped: "+s.Name+" ("+s.Reason+")")
	}
	return " (" + strings.Join(parts, "; ") + ")"
}
