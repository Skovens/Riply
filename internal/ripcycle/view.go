package ripcycle

import (
	"context"
	"sort"
	"strconv"
	"strings"

	"riply/internal/drive"
	"riply/internal/library"
	"riply/internal/naming"
	"riply/internal/placement"
	rs "riply/internal/ripressession"
)

// RipRow is one /api/rips entry: the session snapshot inlines unchanged,
// plus the row's SearchSeed — a computed display field the record itself
// does not carry (the last-rip fallback is a View fact). The rs alias is
// deliberate: under the local dev jail the bare package name fails to
// bind in rewritten files (PR #151 notes).
type RipRow struct {
	rs.Snapshot
	SearchSeed *SearchSeed `json:"search_seed,omitempty"`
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
// match → disc name → last rip → "Movie" — so the frontend reads the seed
// instead of re-deriving the canonical-or-active-rip fallback.
type SearchSeed struct {
	Title   string        `json:"title"`
	Results []SearchMatch `json:"results,omitempty"`
}

// NextUpInfo is the inline next-up suggestion on a drive card.
type NextUpInfo struct {
	Series  string `json:"series"`
	Season  int    `json:"season"`
	Episode int    `json:"episode"`
}

// LastRipInfo is the global last-rip suggestion for the search modal.
type LastRipInfo struct {
	Title     string `json:"title"`
	Year      int    `json:"year"`
	MediaType string `json:"media_type"`
	Season    int    `json:"season"`
	Episode   int    `json:"episode"`
	Provider  string `json:"provider,omitempty"`
	MatchID   string `json:"match_id,omitempty"`
}

// SuggestInfo is the per-disc episode suggestion on a drive card.
type SuggestInfo struct {
	Season  int `json:"season"`
	Episode int `json:"episode"`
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
}

// DriveRow decorates a drive with its naming match and library positions —
// the same wire shape the /api/drives handler has always served.
type DriveRow struct {
	drive.Drive
	CanonicalName     string       `json:"canonical_name,omitempty"`     // provider/manual canonical name
	CanonicalYear     int          `json:"canonical_year,omitempty"`     // canonical-match year
	CanonicalProvider string       `json:"canonical_provider,omitempty"` // provider of the canonical match ("tmdb", "omdb", …)
	CanonicalExtID    string       `json:"canonical_ext_id,omitempty"`   // provider-native id of the canonical match
	AcceptedName      string       `json:"accepted_name,omitempty"`      // name accepted before rip
	AcceptedYear      int          `json:"accepted_year,omitempty"`      // year of accepted year
	Poster            string       `json:"poster,omitempty"`             // TMDb poster URL from the naming match
	NextUp            *NextUpInfo  `json:"next_up,omitempty"`
	LastRip           *LastRipInfo `json:"last_rip,omitempty"`
	Suggest           *SuggestInfo `json:"suggest,omitempty"`
	ActiveRip         *ActiveRip   `json:"active_rip,omitempty"`       // the rip occupying this drive, if any
	SearchSeed        *SearchSeed  `json:"search_seed,omitempty"`      // what the search box says for this card
	MediaType         string       `json:"media_type,omitempty"`       // "movie" or "tv" from the naming match
	DiscInfo          *DiscInfo    `json:"disc_info,omitempty"`        // the card's title line, decided here
	ShowNeedsInput    bool         `json:"show_needs_input,omitempty"` // naming tried, nothing derivable, no input affordance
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

// driveSearchSeed seeds a drive card's search. With an active rip the
// card's match is the active rip's match; otherwise the canonical naming
// match — and only a match produces a pre-selected result, mirroring the
// fallback the frontend used to re-derive.
func driveSearchSeed(a *ActiveRip, canon naming.Result, d drive.Drive, last *LastRipInfo) *SearchSeed {
	if a != nil {
		seed := &SearchSeed{Title: seedTitle(a.Title, canon.Title, d.DiscName)}
		if a.Title != "" {
			seed.Results = []SearchMatch{{Provider: a.Provider, ExtID: a.ExtID, Title: a.Title, Year: a.Year, Poster: a.Poster}}
		}
		return seed
	}
	seed := &SearchSeed{Title: seedTitle(canon.Title, d.DiscName, lastTitle(last))}
	if canon.Title != "" {
		seed.Results = []SearchMatch{{Provider: canon.Provider, ExtID: canon.MatchID(), Title: canon.Title, Year: canon.Year, Poster: canon.Poster}}
	}
	return seed
}

// ripSearchSeed seeds a rip row's search: the row's match, falling back to
// the parsed title, the disc name, and the library's last rip.
func ripSearchSeed(row rs.Snapshot, last *LastRipInfo) *SearchSeed {
	title := ""
	if row.Match != nil {
		title = row.Match.Title
	}
	seed := &SearchSeed{Title: seedTitle(title, row.ParsedTitle, row.DiscName, lastTitle(last))}
	if row.Match != nil {
		m := *row.Match
		seed.Results = []SearchMatch{{Provider: m.Provider, ExtID: m.ExtID, Title: m.Title, Year: m.Year, Poster: m.Poster}}
	}
	return seed
}

// lastTitle is the seed's library fallback: empty without AutoSequence or
// a library — no suggestion from nothing.
func lastTitle(last *LastRipInfo) string {
	if last == nil {
		return ""
	}
	return last.Title
}

// matchIDOrLegacy returns lr.ProviderID, falling back to the legacy numeric
// tmdb_id for entries stored before the provider columns existed.
func matchIDOrLegacy(lr library.LastRip) string {
	if lr.ProviderID != "" {
		return lr.ProviderID
	}
	if lr.TMDBID > 0 {
		return strconv.Itoa(lr.TMDBID)
	}
	return ""
}

// View renders everything the UI draws from ripcycle-owned state. The whole
// enrichment the /api/drives handler does today lives here: canonical match
// fields, accepted name, media-type preview, NextUp, Suggest, the DiscInfo
// disposition (kind, display strings, action) and the LastRip merge for
// auto-sequence.
func (c *Cycle) View(ctx context.Context) View {
	drives := c.scanner.All()

	// Merge naming matches into drive rows. Drive rows carry only physical
	// drive facts; the naming enrichment is ripcycle-owned and lands on the
	// DriveRow projection in the out loop below. Rows() snapshots the whole
	// naming-position store in one read, so the merge and the media-type
	// decision below run without holding any cycle lock.
	outMediaTypes := make([]string, len(drives))
	canon := make([]naming.Result, len(drives))   // per-drive naming match
	accepts := make([]naming.Result, len(drives)) // per-drive drive-level accept
	matches, storedAccepts, pendings := c.positions.Rows()
	for i := range drives {
		if match, ok := matches[drives[i].Path]; ok {
			canon[i] = match
			// Media-type preview: the one-question seam, not a full
			// Placement decision — the trust order is irrelevant for a
			// known match.
			outMediaTypes[i] = string(placement.KindFor(&match))
		}
		if acc, ok := storedAccepts[drives[i].Path]; ok {
			accepts[i] = acc.result
		}
	}

	snap := c.cfg()

	var lastRip *LastRipInfo
	if snap.AutoSequence && c.lib != nil {
		if lr, ok, err := c.lib.LastRip(ctx); err == nil && ok {
			lastRip = &LastRipInfo{Title: lr.Title, Year: lr.Year, MediaType: lr.MediaType, Season: lr.Season, Episode: lr.Episode, Provider: lr.Provider, MatchID: matchIDOrLegacy(lr)}
		}
	}

	// Active (rip) link per drive (GLOSSARY.md): the session occupying the
	// drive — ripping, queued, or complete-but-unaccepted — with the
	// display facts its row wants. Accepted sessions no longer occupy a
	// drive, so they are not active.
	active := make(map[string]*ActiveRip, len(drives))
	c.mu.Lock()
	for _, s := range c.rips {
		st := s.Status()
		if st != rs.StateRipping && st != rs.StateQueued && st != rs.StateComplete {
			continue
		}
		snap := s.Snapshot()
		a := &ActiveRip{ID: snap.ID, State: string(st)}
		if snap.Match != nil {
			a.Title = snap.Match.Title
			a.Year = snap.Match.Year
			a.Poster = snap.Match.Poster
			a.Provider = snap.Match.Provider
			a.ExtID = snap.Match.MatchID()
		}
		active[s.DrivePath] = a
	}
	c.mu.Unlock()

	out := make([]DriveRow, len(drives))
	for i, d := range drives {
		resp := DriveRow{
			Drive:             d,
			ActiveRip:         active[d.Path],
			CanonicalName:     canon[i].Title,
			CanonicalYear:     canon[i].Year,
			CanonicalProvider: canon[i].Provider,
			CanonicalExtID:    canon[i].MatchID(),
			Poster:            canon[i].Poster,
			AcceptedName:      accepts[i].Title,
			AcceptedYear:      accepts[i].Year,
		}

		// The card's title line, decided once: kind, display strings, action.
		// The display title prefers the naming match and falls back to the
		// Active (rip)'s match — the fallback the renderer used to re-derive.
		title, year, poster := canon[i].Title, canon[i].Year, canon[i].Poster
		if a := active[d.Path]; a != nil && title == "" {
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
			case active[d.Path] != nil && active[d.Path].State == string(rs.StateQueued):
				info.Action = "undo_rip"
			case resp.AcceptedName != "":
				info.Action = "undo_accept"
			default:
				info.Action = "accept"
			}
		}
		resp.DiscInfo = info
		if outMediaTypes[i] != "" {
			resp.MediaType = outMediaTypes[i]
		}
		match, haveMatch := matches[d.Path]
		var matchPtr *naming.Result
		if haveMatch {
			m := match
			matchPtr = &m
		}
		if c.lib != nil {
			// Up next: pure library continuation for the series on this disc.
			if pos, ok := placement.NextUp(ctx, c.lib, d.DiscName, matchPtr); ok {
				resp.NextUp = &NextUpInfo{
					Series:  placement.SeriesName(d.DiscName, matchPtr),
					Season:  pos.Season,
					Episode: pos.Episode,
				}
			}
		}
		if lastRip != nil && resp.AutoSequenceEnabled {
			resp.LastRip = lastRip
			if d.HasDisc {
				// Suggested for this disc: episode marker or library next-up,
				// never floored — no basis means no suggestion.
				if pos, ok := placement.Suggest(ctx, c.lib, d.DiscName, matchPtr); ok {
					resp.Suggest = &SuggestInfo{Season: pos.Season, Episode: pos.Episode}
				}
			}
		}
		// Needs your input: the naming position was attempted and landed
		// without a match (pending cleared, state ready), Riply could
		// produce neither a match-derived suggestion nor next-up, and the
		// card offers no input affordance either (ask_name already asks).
		// A drive still resolving its name or mid-search never asks.
		resp.ShowNeedsInput = d.HasDisc && d.State == drive.StateReady &&
			!pendings[d.Path] && kind != "ask_name" &&
			resp.MediaType == "" && resp.Suggest == nil && resp.NextUp == nil
		// The search seed: what the search box says for this card, decided
		// once with the same facts the projection already holds.
		resp.SearchSeed = driveSearchSeed(active[d.Path], canon[i], d, lastRip)
		out[i] = resp
	}

	// Rip rows, newest first, accepted rows hidden from the list; each row
	// carries its search seed, computed from the same snapshot.
	c.mu.Lock()
	rips := make([]RipRow, 0, len(c.rips))
	for _, rip := range c.rips {
		row := rip.Snapshot()
		if row.State == rs.StateAccepted {
			continue
		}
		rips = append(rips, RipRow{Snapshot: row, SearchSeed: ripSearchSeed(row, lastRip)})
	}
	c.mu.Unlock()
	sort.Slice(rips, func(i, j int) bool { return rips[i].ID > rips[j].ID })

	return View{Drives: out, Rips: rips}
}
