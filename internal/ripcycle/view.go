package ripcycle

import (
	"context"
	"sort"
	"strings"

	"riply/internal/drive"
	"riply/internal/logger"
	"riply/internal/naming"
	"riply/internal/placement"
	rip "riply/internal/rip"
	rs "riply/internal/ripressession"
	"riply/internal/sse"
)

// RipRow is one /api/rips entry: the session snapshot inlines unchanged,
// plus the row's SearchSeed — a computed display field the record itself
// does not carry (the last-rip fallback is a View fact). The rs alias is
// deliberate: under the local dev jail the bare package name fails to
// bind in rewritten files (PR #151 notes).
// Anchor is the first-episode position a TV pick pinned (GLOSSARY.md:
// Anchor (first episode)): where the disc's first episode lands and how
// many episodes the user says the disc holds.
type Anchor struct {
	Season  int `json:"season"`
	Episode int `json:"episode"`
	Count   int `json:"count"`
}

type RipRow struct {
	rs.Snapshot
	// Action is the rip row's disposition: what the row's one affordance
	// is, decided once server-side (ripAction) — the renderer prints it,
	// never re-derives it.
	Action     string      `json:"action"`
	SearchSeed *SearchSeed `json:"search_seed,omitempty"`
	// Anchor is the session's stored TV decision's Anchor, nil for a
	// movie decision or no decision yet.
	Anchor *Anchor `json:"anchor,omitempty"`
	// EpisodeEstimate is the Episode estimate (cluster) for a completed,
	// not-yet-accepted TV-decision session: how many episodes the rip
	// dir's similar-size MKVs cluster into. 0 = unknown (not complete,
	// not TV, or nothing clusterable).
	EpisodeEstimate int `json:"episode_estimate,omitempty"`
}

// ripEpisodeEstimate is the one gate for a rip row's Episode estimate:
// only a completed TV-decision row carries one, clustered from the rip
// dir's MKVs. A dir that vanished (an accept moving it mid-View) or holds
// nothing clusterable yields 0 — the next View recomputes.
func ripEpisodeEstimate(plan placement.Decision, state rs.State, outputDir string) int {
	if plan.Kind != placement.TV || state != rs.StateComplete {
		return 0
	}
	if n, ok := placement.Estimate(outputDir); ok {
		return n
	}
	return 0
}

// ripAction decides one rip row's disposition: the transcription of the
// old renderer branch chain, the same pattern as the Disc-info
// disposition. "none" prints nothing.
func ripAction(row rs.Snapshot) string {
	// A running Transfer owns the row: the slot's button cancels it — the
	// row never grows extra buttons.
	if row.Transfer != nil {
		return "cancel_transfer"
	}
	switch row.State {
	case rs.StateComplete:
		// Whole-rip Collision hold: the row asks the Override question. A
		// per-title hold keeps its own row (the titles panel's question).
		if len(row.Collision) > 0 && !titlesCollided(row.Titles) {
			return "resolve_collision"
		}
		if len(row.Titles) == 0 {
			if row.Match != nil {
				return "accept"
			}
			return "search"
		}
		// A parked per-title Collision hold blocks the whole-rip arm too:
		// the held title is pending and matched, but accept-all would
		// dispatch it and the Hold refuses a second question
		// (ErrQuestionPending, the record's one-question invariant) — the
		// pending titles after it would never accept. The row offers
		// nothing; the Override question prints on the held title's row
		// and the remaining titles still accept individually.
		if titlesHaveProviderMatch(row.Titles) && anyPendingTitle(row.Titles) {
			if titlesCollided(row.Titles) {
				logger.Info("Accept-all withheld: Collision hold parked", "id", row.ID, "drive", row.DrivePath)
				return "none"
			}
			return "accept_all"
		}
	case rs.StateError:
		// A failed rip re-enters through the search modal.
		return "search"
	}
	return "none"
}

// titleAction decides one title row's disposition: the transcription of
// the old renderer branch chain (the accept button's guard plus the
// Collision hold's row question), the same pattern as ripAction. The
// disable for the accept button is a separate stamped fact (Accepting),
// derived from titlesAccepting — one decision, server-side. "none"
// prints nothing.
func titleAction(row rs.Snapshot, t *rs.Title) string {
	// A parked Collision hold's Override question prints on the held
	// title's row; resolveCollision answers it for the rip.
	if t.Collision {
		return "collision"
	}
	if t.State == "pending" && anyPendingTitle(row.Titles) && !titlesAllAccepted(row.Titles) {
		return "accept"
	}
	return "none"
}

// driveAction decides one drive card's slot-one primary action: the
// transcription of the old renderer branch chain (Abort = cancel the busy
// rip / disarm the armed idle drive; armed = the auto-rip gate set by a
// manual rip AND the drive's Autorip plan), the same pattern as ripAction
// and titleAction. Armed wins over the complete state — the armed card's
// answer to "start or stop" is always Abort. "none" prints the disabled
// placeholder; the placeholder's copy (Loading…/Rip) stays renderer-side.
func driveAction(a *ActiveRip, armed bool, state drive.State) string {
	switch {
	case armed && a != nil && (a.State == string(rs.StateRipping) || a.State == string(rs.StateQueued)):
		return "cancel_rip"
	case armed:
		return "disarm"
	case state == drive.StateReady:
		return "start"
	case state == drive.StateComplete:
		return "complete"
	}
	return "none"
}

// titlesHaveProviderMatch reports whether every title carries a provider
// match — the rule the renderer's allHaveTMDB misnamed: a manual name is
// a match without a provider, and its titles accept through their own
// panel rows, not a whole-rip accept-all.
func titlesHaveProviderMatch(titles []*rs.Title) bool {
	if len(titles) == 0 {
		return false
	}
	for _, t := range titles {
		if t.Match == nil {
			return false
		}
	}
	return true
}

func titlesCollided(titles []*rs.Title) bool {
	for _, t := range titles {
		if t.Collision {
			return true
		}
	}
	return false
}

func anyPendingTitle(titles []*rs.Title) bool {
	for _, t := range titles {
		if t.State == "pending" {
			return true
		}
	}
	return false
}

func titlesAllAccepted(titles []*rs.Title) bool {
	for _, t := range titles {
		if t.State != "accepted" {
			return false
		}
	}
	return len(titles) > 0
}

func titlesAccepting(titles []*rs.Title) bool {
	for _, t := range titles {
		if t.State == "accepting" {
			return true
		}
	}
	return false
}

// SearchMatch is the single pre-selected result a seed can carry: the
// identity the seed's fallback resolved to.
type SearchMatch struct {
	Provider string `json:"provider"`
	ExtID    string `json:"ext_id"`
	Title    string `json:"title"`
	Year     int    `json:"year,omitempty"`
	Poster   string `json:"poster,omitempty"`
}

// SearchSeed answers "what should the search box say" for one row: the
// display title and, when a match backs it, the pre-selected result. The
// fallback order is decided here, once — active rip's match → canonical
// match → disc name → last rip (TV entries only, the box-set workflow) →
// "Movie" — so the frontend reads the seed instead of re-deriving the
// canonical-or-active-rip fallback.
type SearchSeed struct {
	Title   string        `json:"title"`
	Results []SearchMatch `json:"results,omitempty"`
}

// SuggestionInfo is the drive card's one suggestion line (GLOSSARY.md:
// Suggestion disposition): kind "suggested" when an explicit episode marker
// on the disc decided the position, "up_next" when library continuation
// did. Kinds cross the wire, sentences don't.
type SuggestionInfo struct {
	Kind    string `json:"kind"`
	Season  int    `json:"season"`
	Episode int    `json:"episode"`
}

// ActiveRip is the rip occupying a drive: ripping, queued, or
// complete-but-unaccepted (GLOSSARY.md: Active (rip)). It carries the
// display facts every caller wants — the match's identity and poster — so
// the frontend renders the drive card and seeds searches without joining
// the rip rows.
type ActiveRip struct {
	ID       int    `json:"id"`
	State    string `json:"state"`
	Title    string `json:"title,omitempty"`
	Year     int    `json:"year,omitempty"`
	Poster   string `json:"poster,omitempty"`
	Provider string `json:"provider,omitempty"`
	ExtID    string `json:"ext_id,omitempty"`
	// Progress is the session's latest rip progress, snapshot-carried
	// (ADR-0023): a page reload rebuilds every drive card's bar from it
	// instead of waiting for the next progress event. Set only while the
	// rip is actually ripping.
	Progress *sse.Progress `json:"progress,omitempty"`
}

// TransferLine is one of a drive's in-flight Transfers (GLOSSARY.md:
// Transfer): the session's id — the mirror row's live patch key — its
// display title (the moving title's name, stamped by the accept; the
// session match is the fallback), and the record's snapshot-carried
// Transfer slot (ADR-0023's pattern). The list, not the Active (rip) link:
// a new disc ripping mid-transfer coexists with the old transfer's line.
type TransferLine struct {
	ID       int           `json:"id"`
	Title    string        `json:"title,omitempty"`
	Progress *sse.Progress `json:"progress,omitempty"`
}

// DriveRow decorates a drive with its naming match and library positions —
// the same wire shape the /api/drives handler has always served.
type DriveRow struct {
	drive.Drive
	CanonicalName     string          `json:"canonical_name,omitempty"`     // provider/manual canonical name
	CanonicalYear     int             `json:"canonical_year,omitempty"`     // canonical-match year
	CanonicalProvider string          `json:"canonical_provider,omitempty"` // provider of the canonical match ("tmdb", "omdb", …)
	CanonicalExtID    string          `json:"canonical_ext_id,omitempty"`   // provider-native id of the canonical match
	AcceptedName      string          `json:"accepted_name,omitempty"`      // name accepted before rip
	AcceptedYear      int             `json:"accepted_year,omitempty"`      // year of accepted year
	Poster            string          `json:"poster,omitempty"`             // TMDb poster URL from the naming match
	Suggestion        *SuggestionInfo `json:"suggestion,omitempty"`         // the card's one suggestion line, decided here
	ActiveRip         *ActiveRip      `json:"active_rip,omitempty"`         // the rip occupying this drive, if any
	SearchSeed        *SearchSeed     `json:"search_seed,omitempty"`        // what the search box says for this card
	Activity          *sse.Activity   `json:"activity,omitempty"`           // MakeMKV activity (ADR-0026), seeded from the tracker's snapshot
	Transfers         []*TransferLine `json:"transfers,omitempty"`          // the drive's in-flight Transfers (GLOSSARY.md: Transfer)
	Anchor            *Anchor         `json:"anchor,omitempty"`             // the naming position's Anchor (GLOSSARY.md: Anchor), when one is stored
	MediaType         string          `json:"media_type,omitempty"`         // "movie" or "tv" from the naming match
	EpisodeEstimate   int             `json:"episode_estimate,omitempty"`   // pre-rip Episode estimate (cluster), 0 = none
	DiscInfo          *DiscInfo       `json:"disc_info,omitempty"`          // the card's title line, decided here
	ShowNeedsInput    bool            `json:"show_needs_input,omitempty"`   // naming tried, nothing derivable, no input affordance
	AutoripArmed      bool            `json:"autorip_armed,omitempty"`      // the auto-rip gate set by a manual rip (GLOSSARY.md: Armed (auto-rip))
	// Primary is the card's slot-one verb (GLOSSARY.md: Disc-info
	// disposition's sibling, driveAction): what the fixed action slot
	// prints, decided once here — the renderer prints it, never re-derives.
	Primary string `json:"primary"` // cancel_rip | disarm | start | complete | none
}

// DiscInfo is the drive card's title line: one display decision made once in
// the read projection. The kind selects the card's branch (the named card
// offers the action), the display strings are what the card prints, and the
// raw disc name rides along so the frontend never re-derives the
// canonical-or-active-rip fallback. Copy ("Reading disc…", "Disc present",
// "No disc") stays in the renderer — kinds cross the wire, sentences don't.
type DiscInfo struct {
	Kind   string `json:"kind"`             // named | ask_name | reading | plain | empty
	Title  string `json:"title,omitempty"`  // display title: the naming match or the active rip's
	Year   int    `json:"year,omitempty"`   // display year
	Raw    string `json:"raw,omitempty"`    // the raw disc name, when one resolved
	Action string `json:"action,omitempty"` // accept | undo_accept | undo_rip (named cards only)
	Poster string `json:"poster,omitempty"` // the decided poster for the card thumbnail
}

// View is the read projection: the enriched drive cards and the rip rows
// (newest first, accepted rows excluded) — both policies live here, not in
// callers.
type View struct {
	Drives []DriveRow
	Rips   []RipRow
}

// seedTitle applies the search seed's fallback order: the first non-empty
// string, ending at the "Movie" placeholder.
func seedTitle(parts ...string) string {
	for _, p := range parts {
		if p != "" {
			return p
		}
	}
	return "Movie"
}

// activityWire translates a resolver-side Activity into its wire shape —
// the same seam discipline as rip.Progress → sse.Progress (pipeline.go).
func activityWire(a rip.Activity) *sse.Activity {
	return &sse.Activity{State: a.State, Detail: a.Detail, Holder: a.Holder}
}

// driveSearchSeed seeds a drive card's search. With an active rip the
// card's match is the active rip's match; otherwise the canonical naming
// match — and only a match produces a pre-selected result, mirroring the
// fallback the frontend used to re-derive.
func driveSearchSeed(a *ActiveRip, canon naming.Result, d drive.Drive, lastSeed string) *SearchSeed {
	if a != nil {
		seed := &SearchSeed{Title: seedTitle(a.Title, canon.Title, d.DiscName)}
		if a.Title != "" {
			seed.Results = []SearchMatch{{Provider: a.Provider, ExtID: a.ExtID, Title: a.Title, Year: a.Year, Poster: a.Poster}}
		}
		return seed
	}
	seed := &SearchSeed{Title: seedTitle(canon.Title, d.DiscName, lastSeed)}
	if canon.Title != "" {
		seed.Results = []SearchMatch{{Provider: canon.Provider, ExtID: canon.MatchID(), Title: canon.Title, Year: canon.Year, Poster: canon.Poster}}
	}
	return seed
}

// ripSearchSeed seeds a rip row's search: the row's match, falling back to
// the parsed title, the disc name, and the library's last (TV) rip.
func ripSearchSeed(row rs.Snapshot, lastSeed string) *SearchSeed {
	title := ""
	if row.Match != nil {
		title = row.Match.Title
	}
	seed := &SearchSeed{Title: seedTitle(title, row.ParsedTitle, row.DiscName, lastSeed)}
	if row.Match != nil {
		m := *row.Match
		seed.Results = []SearchMatch{{Provider: m.Provider, ExtID: m.ExtID, Title: m.Title, Year: m.Year, Poster: m.Poster}}
	}
	return seed
}

// buildDiscInfo decides one drive card's title line (kind, display
// strings, action) from facts View already holds — one home per fact.
func buildDiscInfo(d drive.Drive, canon naming.Result, a *ActiveRip, acceptedName string) *DiscInfo {
	title, year, poster := canon.Title, canon.Year, canon.Poster
	if a != nil && title == "" {
		title, year, poster = a.Title, a.Year, a.Poster
	}
	raw := strings.TrimSpace(d.DiscName)
	kind := "plain"
	switch {
	case !d.HasDisc:
		kind = "empty"
	case d.State == drive.StateLoading:
		kind = "reading"
	case title != "":
		kind = "named"
	case raw != "":
		kind = "ask_name"
	}
	info := &DiscInfo{Kind: kind, Title: title, Year: year, Raw: raw}
	if kind == "named" {
		info.Poster = poster
		switch {
		case a != nil && a.State == string(rs.StateQueued):
			info.Action = "undo_rip"
		case acceptedName != "":
			info.Action = "undo_accept"
		default:
			info.Action = "accept"
		}
	}
	return info
}

// applySuggestion stamps the Suggestion disposition (marker > library
// continuation) when the Auto-Sequence gates allow it; no basis, no line.
func (c *Cycle) applySuggestion(ctx context.Context, snap Snapshot, resp *DriveRow, d drive.Drive, matchPtr *naming.Result, reservations []placement.Reservation) {
	if !snap.AutoSequence || !resp.AutoSequenceEnabled || !d.HasDisc {
		return
	}
	// A drive's own reservation never offsets its own suggestion.
	others := reservations[:0:0]
	for _, r := range reservations {
		if r.Source != d.Path {
			others = append(others, r)
		}
	}
	if sug, ok := placement.SuggestReserved(ctx, placement.LibraryFiller(c.lib), d.DiscName, matchPtr, others); ok {
		kind := "up_next"
		if sug.Basis == placement.BasisMarker {
			kind = "suggested"
		}
		resp.Suggestion = &SuggestionInfo{Kind: kind, Season: sug.Position.Season, Episode: sug.Position.Episode}
	}
}

// applyEstimate stamps the Episode estimate's kind authority: a cluster
// of 2+ (placement.IsTVCluster) reads tv whatever the match said; 0/1
// keeps the match's kind and serves no count.
func applyEstimate(resp *DriveRow, est int, ok bool, currentMediaType, drivePath string) {
	if !ok || !placement.IsTVCluster(est) {
		return
	}
	if currentMediaType != "tv" {
		logger.Info("Episode estimate decides the kind", "drive", drivePath, "count", est)
	}
	resp.MediaType = "tv"
	resp.EpisodeEstimate = est
}

// buildActiveRip projects one occupying session into its display facts.
func buildActiveRip(sess *rs.Session) *ActiveRip {
	snap := sess.Snapshot()
	st := sess.Status()
	a := &ActiveRip{ID: snap.ID, State: string(st)}
	if snap.Match != nil {
		a.Title = snap.Match.Title
		a.Year = snap.Match.Year
		a.Poster = snap.Match.Poster
		a.Provider = snap.Match.Provider
		a.ExtID = snap.Match.MatchID()
	}
	if st == rs.StateRipping {
		a.Progress = snap.Progress
	}
	return a
}

// View renders everything the UI draws from ripcycle-owned state. The whole
// enrichment the /api/drives handler does today lives here: canonical match
// fields, accepted name, media-type preview, the Suggestion disposition
// (one line, marker > library continuation), the DiscInfo disposition
// (kind, display strings, action) and the last-rip seed merge for
// auto-sequence.
func (c *Cycle) View(ctx context.Context) View {
	drives := c.scanner.All()

	// Merge naming matches into drive rows. Drive rows carry only physical
	// drive facts; the naming enrichment is ripcycle-owned and lands on the
	// DriveRow projection in the out loop below. Rows() snapshots the whole
	// naming-position store in one read, so the merge and the media-type
	// decision below run without holding any cycle lock.
	outMediaTypes := make([]string, len(drives))
	canon := make([]naming.Result, len(drives))      // per-drive naming match
	accepts := make([]naming.Result, len(drives))    // per-drive drive-level accept
	anchors := make(map[string]*Anchor, len(drives)) // per-drive stored anchor
	matches, storedAccepts, pendings, estimates := c.positions.Rows()
	for i := range drives {
		if nm, ok := matches[drives[i].Path]; ok {
			canon[i] = nm.result
			// Media-type preview: the one-question seam, not a full
			// Placement decision — the trust order is irrelevant for a
			// known match.
			outMediaTypes[i] = string(placement.KindFor(&nm.result))
			if nm.season != 0 || nm.episode != 0 || nm.count != 0 {
				anchors[drives[i].Path] = &Anchor{Season: nm.season, Episode: nm.episode, Count: nm.count}
			}
		}
		if acc, ok := storedAccepts[drives[i].Path]; ok {
			accepts[i] = acc.result
		}
	}

	snap := c.cfg()

	// The search seed's library fallback: the most recent TV entry — the
	// box-set workflow, where the next disc's label is unusable and the last
	// ripped episode is the hint. A movie last rip is never a hint, and
	// without AutoSequence or a library there is no suggestion from nothing.
	var lastSeed string
	if snap.AutoSequence && c.lib != nil {
		if lr, ok, err := c.lib.LastRip(ctx); err == nil && ok && lr.MediaType == "tv" {
			lastSeed = lr.Title
		}
	}

	// The MakeMKV activity seed (ADR-0026): one snapshot per View read, so
	// a reload rebuilds every card's line; the events patch it live. Nil
	// tracker — a MakeMKV-less server — leaves every line empty.
	activitySnap := map[string]rip.Activity{}
	if c.activity != nil {
		activitySnap = c.activity.Snapshot()
		// The availability probe publishes under the synthetic key
		// "makemkv": no drive is probed, so nothing may read it as one.
		delete(activitySnap, rip.ProbeActivityDrive)
	}

	// Active (rip) link per drive (GLOSSARY.md): the session occupying the
	// drive — ripping, queued, or complete-but-unaccepted — with the
	// display facts its row wants. Accepted sessions no longer occupy a
	// drive, so they are not active. The same loop collects the drive's
	// in-flight Transfers (GLOSSARY.md: Transfer): the record's Transfer
	// slot exists exactly while a copy runs, and the per-drive list is the
	// card's mirror — one read projection, no frontend join.
	active := make(map[string]*ActiveRip, len(drives))
	outbound := make(map[string][]*TransferLine, len(drives))
	c.mu.Lock()
	// The link itself is activeSession (one home): the drive's occupying
	// session, oldest when two compete — no inline predicate, no map-order
	// coin flip.
	for _, d := range drives {
		if sess, ok := c.activeSession(d.Path); ok {
			active[d.Path] = buildActiveRip(sess)
		}
	}
	// Transfers are collected separately: every in-flight copy shows on its
	// drive's card, even when a second session occupies the drive.
	for _, s := range c.rips {
		st := s.Status()
		if st != rs.StateRipping && st != rs.StateQueued && st != rs.StateComplete {
			continue
		}
		snap := s.Snapshot()
		if snap.Transfer == nil {
			continue
		}
		// The moving title's display name is stamped on the slot by the
		// accept; the session match is the fallback (an unnamed move
		// shows the bare line). The slot's own copy strips the name:
		// the mirror line carries it once, at the top level.
		facts := *snap.Transfer
		line := &TransferLine{ID: snap.ID}
		if facts.Name != "" {
			line.Title = facts.Name
		} else if snap.Match != nil {
			line.Title = snap.Match.Title
		}
		facts.Name = ""
		line.Progress = &facts
		outbound[s.DrivePath] = append(outbound[s.DrivePath], line)
	}
	// In-flight reservations (GLOSSARY.md: Suggestion disposition): every
	// TV rip's stored Plan and every other drive's stored Anchor claims a
	// position for its series, so a second disc inserted while the first
	// still rips suggests the first unclaimed episode, not S1E1. A rip
	// still running has no Plan yet (the decision lands at completion),
	// so it reserves provisionally: its match, its stored Anchor when
	// one was set, its Episode estimate, and the landed continuation
	// as its start — resolved after the lock below.
	type provisional struct {
		path, discName string
		match          naming.Result
		anchor         *Anchor
		estimate       int
	}
	var provisionals []provisional
	reservations := make([]placement.Reservation, 0, len(c.rips)+len(drives))
	for _, s := range c.rips {
		if st := s.Status(); st != rs.StateRipping && st != rs.StateQueued && st != rs.StateComplete {
			continue
		}
		if plan := s.Plan(); plan.Kind == placement.TV && plan.Episode > 0 {
			if m := s.Snapshot().Match; m != nil {
				reservations = append(reservations, placement.Reservation{
					Source: s.DrivePath, Provider: m.Provider, ExtID: m.MatchID(),
					Title: m.Title, Year: m.Year,
					Position: placement.Position{Season: plan.Season, Episode: plan.Episode}, Count: plan.Count,
				})
			}
			continue
		}
		if st := s.Status(); st == rs.StateRipping || st == rs.StateQueued {
			if m := s.Snapshot().Match; m != nil && (m.IsTV || estimates[s.DrivePath] >= 2) {
				provisionals = append(provisionals, provisional{path: s.DrivePath, discName: s.DiscName, match: *m, anchor: anchors[s.DrivePath], estimate: estimates[s.DrivePath]})
			}
		}
	}
	for path, a := range anchors {
		if m, ok := matches[path]; ok && (a.Season > 0 || a.Episode > 0) {
			reservations = append(reservations, placement.Reservation{
				Source: path, Provider: m.result.Provider, ExtID: m.result.MatchID(),
				Title: m.result.Title, Year: m.result.Year,
				Position: placement.Position{Season: a.Season, Episode: a.Episode}, Count: a.Count,
			})
		}
	}
	c.mu.Unlock()
	for _, p := range provisionals {
		start := placement.Position{Season: 1, Episode: 1}
		count := p.estimate
		if p.anchor != nil && p.anchor.Episode > 0 {
			start = placement.Position{Season: p.anchor.Season, Episode: p.anchor.Episode}
			if p.anchor.Count > 0 {
				count = p.anchor.Count
			}
		} else if sug, ok := placement.SuggestReserved(ctx, placement.LibraryFiller(c.lib), p.discName, &p.match, nil); ok {
			start = sug.Position
		}
		reservations = append(reservations, placement.Reservation{
			Source: p.path, Provider: p.match.Provider, ExtID: p.match.MatchID(),
			Title: p.match.Title, Year: p.match.Year, Position: start, Count: count,
		})
	}

	out := make([]DriveRow, len(drives))
	for i, d := range drives {
		// The slot-one primary action, stamped beside the other dispositions:
		// armed is the gate AND the drive's Autorip plan (the renderer's old
		// `autorip_armed && autorip_enabled`), the busy rip is the Active
		// (rip) link the row already carries.
		armed := c.armedFor(d.Path)

		resp := DriveRow{
			Drive:             d,
			ActiveRip:         active[d.Path],
			Transfers:         outbound[d.Path],
			CanonicalName:     canon[i].Title,
			CanonicalYear:     canon[i].Year,
			CanonicalProvider: canon[i].Provider,
			CanonicalExtID:    canon[i].MatchID(),
			Poster:            canon[i].Poster,
			AcceptedName:      accepts[i].Title,
			AcceptedYear:      accepts[i].Year,
			AutoripArmed:      armed,
			Primary:           driveAction(active[d.Path], armed && d.AutoRipEnabled, d.State),
		}

		resp.DiscInfo = buildDiscInfo(d, canon[i], active[d.Path], resp.AcceptedName)
		if outMediaTypes[i] != "" {
			resp.MediaType = outMediaTypes[i]
		}
		resp.Anchor = anchors[d.Path]
		nm, haveMatch := matches[d.Path]
		var matchPtr *naming.Result
		if haveMatch {
			r := nm.result
			matchPtr = &r
		}
		c.applySuggestion(ctx, snap, &resp, d, matchPtr, reservations)
		// The Episode estimate (cluster) is the KIND's authority when it
		// measured 2 or more (GLOSSARY.md trust order: the layout outranks
		// the naming match for kind — a movie-named Firefly disc reads tv
		// here), while the naming match stays the IDENTITY's authority
		// (title/year/poster above are untouched). A cluster of 0/1 keeps
		// the naming match's kind — indistinguishable from a movie — and
		// serves no count. The gate is the count alone: a movie-named disc
		// with 3 episodes must show the estimate so the user can see the
		// contradiction.
		est, hasEst := estimates[d.Path]
		applyEstimate(&resp, est, hasEst, outMediaTypes[i], d.Path)
		// Needs your input: the naming position was attempted and landed
		// without a match (pending cleared, state ready), Riply could
		// produce neither a match-derived suggestion nor next-up, and the
		// card offers no input affordance either (ask_name already asks).
		// A drive still resolving its name or mid-search never asks.
		resp.ShowNeedsInput = d.HasDisc && d.State == drive.StateReady &&
			!pendings[d.Path] && resp.DiscInfo.Kind != "ask_name" &&
			resp.MediaType == "" && resp.Suggestion == nil
		// The search seed: what the search box says for this card, decided
		// once with the same facts the projection already holds.
		resp.SearchSeed = driveSearchSeed(active[d.Path], canon[i], d, lastSeed)
		// The MakeMKV activity line, seeded from the same one-snapshot read.
		// The availability probe publishes under its synthetic key
		// ("makemkv") — no drive is probed — and never prints on a card.
		if a, ok := activitySnap[d.Path]; ok {
			resp.Activity = activityWire(a)
		}
		out[i] = resp
	}

	// Rip rows, newest first, accepted rows hidden from the list; each row
	// carries its search seed, computed from the same snapshot. The Episode
	// estimate walks the rip dir on disk, so it is collected under the
	// lock and computed after Unlock: no filesystem read holds c.mu.
	type pendingEstimate struct {
		rowIdx    int
		plan      placement.Decision
		state     rs.State
		outputDir string
	}
	var pending []pendingEstimate
	c.mu.Lock()
	rips := make([]RipRow, 0, len(c.rips))
	for _, rip := range c.rips {
		row := rip.Snapshot()
		if row.State == rs.StateAccepted {
			continue
		}
		// Per-title dispositions ride the same snapshot: every title row
		// carries its own stamped action (and the accept button's
		// accepting disable), so the renderer prints and never re-derives.
		accepting := titlesAccepting(row.Titles)
		for _, t := range row.Titles {
			t.Action = titleAction(row, t)
			t.Accepting = accepting
		}
		ripRow := RipRow{Snapshot: row, Action: ripAction(row), SearchSeed: ripSearchSeed(row, lastSeed)}
		// The Anchor projection: the session's stored TV decision carries
		// it; a movie decision or no decision yet shows none. The Episode
		// estimate pre-fills the accept form only on a completed,
		// not-yet-accepted TV row — the rip dir holds the clustered MKVs
		// exactly then.
		if plan := rip.Plan(); plan.Kind == placement.TV {
			ripRow.Anchor = &Anchor{Season: plan.Season, Episode: plan.Episode, Count: plan.Count}
			if ripRow.State == rs.StateComplete {
				pending = append(pending, pendingEstimate{rowIdx: len(rips), plan: plan, state: ripRow.State, outputDir: rip.OutputDir})
			}
		}
		rips = append(rips, ripRow)
	}
	c.mu.Unlock()
	for _, p := range pending {
		rips[p.rowIdx].EpisodeEstimate = ripEpisodeEstimate(p.plan, p.state, p.outputDir)
	}
	sort.Slice(rips, func(i, j int) bool { return rips[i].ID > rips[j].ID })

	return View{Drives: out, Rips: rips}
}
