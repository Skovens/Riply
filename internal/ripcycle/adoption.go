package ripcycle

import (
	"riply/internal/logger"
	"riply/internal/naming"
	"riply/internal/ripressession"
)

// The match-adoption seam: the one home for "which naming match does this
// disc carry" (GLOSSARY.md: Naming position). The match lives in two homes —
// the drive's naming position and each active rip session's match — and
// every adoption moves both in one place; no caller syncs the two homes by
// hand. Three entries, one per adoption rule:
//
//   - renameMatch: a manual rename overwrites — the position and every
//     active session take the new match, and a queued session refreshes
//     its queued request or completion would still move with the match
//     the queue captured earlier.
//   - suggestMatch: auto-naming fills what is unnamed — the position
//     records the result, sessions adopt only where none is stored (a
//     manual pick that landed while the search ran wins: the record's
//     own rule, AdoptMatchIfUnnamed).
//   - recordMatch: a pick records back — the session's match becomes the
//     drive's position, so the card follows the row.
//
// The lifecycle arms (a rip adopting the position at rip start and at rip
// completion) go through adoptPosition; the pre-rip accept consume stays
// its own one-time operation beside it (startRip).
//
// State only: the seam publishes nothing (ADR-0021) — the mutation sites
// keep their own events, and the completion arm runs silent.

// sameMatch reports whether two matches name the same show: the identity
// the library lookups key on (provider + id), falling back to name + year
// for the identity-light manual match. The anchor-save path uses it to
// keep a pending accept that names the same show.
func sameMatch(a, b naming.Result) bool {
	if a.Provider == b.Provider && a.ExtID != "" && a.ExtID == b.ExtID {
		return true
	}
	return a.Title == b.Title && a.Year == b.Year && a.IsTV == b.IsTV
}

// renameMatch applies a manual rename: the position and every active
// session on the drive overwrite their match. The anchor (GLOSSARY.md:
// Anchor) rides along: a TV pick's anchor replaces the position's, zeros
// (a movie pick) leave none stored.
func (c *Cycle) renameMatch(drivePath string, m naming.Result, season, episode, count int) {
	c.positions.SetMatchWithAnchor(drivePath, m, season, episode, count)

	c.mu.Lock()
	for _, sess := range c.rips {
		if sess.DrivePath != drivePath || !sess.Active() {
			continue
		}
		sess.SetMatch(&m)
		if snap := sess.Snapshot(); snap.State == ripressession.StateQueued {
			sess.QueueRequest(&ripressession.QueuedRequest{
				Match:   &m,
				Season:  snap.SeasonNumber,
				Episode: snap.EpisodeNumber,
				Count:   count,
			})
		}
	}
	c.mu.Unlock()
	logger.Debug("Match renamed", "drive", drivePath, "title", m.Title)
}

// suggestMatch records an auto-naming result: the position takes it and
// unnamed active sessions adopt it.
func (c *Cycle) suggestMatch(drivePath string, m naming.Result) {
	c.positions.SetMatch(drivePath, m)

	c.mu.Lock()
	for _, s := range c.rips {
		if s.DrivePath == drivePath && s.Active() {
			s.AdoptMatchIfUnnamed(m)
		}
	}
	c.mu.Unlock()
}

// recordMatch writes a session's match back into its drive's position:
// whichever surface the user picks from, the card and the row read one
// match.
func (c *Cycle) recordMatch(sess *ripressession.Session) {
	if m := sess.CurrentMatch(); m != nil {
		c.positions.SetMatch(sess.DrivePath, *m)
	}
}

// adoptPosition gives a rip the drive's current naming position, if one is
// stored. The lifecycle arm of the seam: the stored match is a floor the
// rip's own decisions win over — startRip consumes a pre-rip accept
// separately, and it wins over the auto-match.
func (c *Cycle) adoptPosition(session *ripressession.Session, drivePath string) (naming.Result, bool) {
	m, ok := c.positions.Match(drivePath)
	if ok {
		session.SetMatch(&m)
	}
	return m, ok
}
