package ripcycle

import (
	"sync"

	"riply/internal/naming"
)

// positions is the naming-position store for drives (GLOSSARY.md: Naming
// position): per drive, the best naming match (auto-naming or manual
// rename) and any pre-rip drive-level accept. The two live in one module
// because they share one clearing rule — every disc notice
// (discovered/inserted/gone) drops the whole position — and one render: the
// View reads both per drive row. The store locks itself; callers never hold
// the cycle mutex to touch it, and it never calls back into the cycle.
type positions struct {
	mu       sync.Mutex
	match    map[string]namedMatch  // drivePath → best naming match
	accept   map[string]driveAccept // drivePath → pre-rip accept
	pending  map[string]bool        // drivePath → naming search in flight
	estimate map[string]int         // drivePath → Episode estimate (cluster) count
}

// namedMatch is one stored naming match with its optional Anchor
// (GLOSSARY.md: Anchor): the first-episode position a TV pick carries.
// A plain auto-naming or record-back match stores no anchor (all zero).
type namedMatch struct {
	result  naming.Result
	season  int
	episode int
	count   int
}

func newPositions() positions {
	return positions{
		match:    make(map[string]namedMatch),
		accept:   make(map[string]driveAccept),
		pending:  make(map[string]bool),
		estimate: make(map[string]int),
	}
}

// SetPending marks the drive's auto-naming search as in flight; ClearPending
// records its landing (match or failure). The View uses the pair to keep the
// needs-input cue quiet while a search is running — the cue only ever means
// "naming was tried and produced nothing".
func (p *positions) SetPending(drivePath string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pending[drivePath] = true
}

func (p *positions) ClearPending(drivePath string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.pending, drivePath)
}

// SetMatch stores the drive's naming match without an anchor, overwriting
// any previous one (manual rename wins over auto-naming by overwriting).
func (p *positions) SetMatch(drivePath string, m naming.Result) {
	p.SetMatchWithAnchor(drivePath, m, 0, 0, 0)
}

// SetMatchWithAnchor stores the drive's naming match with the anchor a TV
// pick carried; zero values mean unset (a movie pick leaves none).
func (p *positions) SetMatchWithAnchor(drivePath string, m naming.Result, season, episode, count int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.match[drivePath] = namedMatch{result: m, season: season, episode: episode, count: count}
}

// Anchor returns the naming match's stored anchor; all-zero means unset.
func (p *positions) Anchor(drivePath string) (season, episode, count int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	m, ok := p.match[drivePath]
	if !ok {
		return 0, 0, 0
	}
	return m.season, m.episode, m.count
}

// Match returns the drive's stored naming match, if any.
func (p *positions) Match(drivePath string) (naming.Result, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	m, ok := p.match[drivePath]
	return m.result, ok
}

// Accept records a pre-rip drive-level accept (with its explicit TV
// position; season/episode 0 mean unset).
func (p *positions) Accept(drivePath string, a driveAccept) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.accept[drivePath] = a
}

// PeekAccept reads the drive's stored pre-rip accept without consuming it
// (the anchor-adoption source; TakeAccept stays the one-time consume).
func (p *positions) PeekAccept(drivePath string) (driveAccept, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	a, ok := p.accept[drivePath]
	return a, ok
}

// TakeAccept consumes the drive's pre-rip accept: it is returned once and
// never again — the rip session has adopted it (wins over the auto-match).
func (p *positions) TakeAccept(drivePath string) (driveAccept, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	a, ok := p.accept[drivePath]
	if ok {
		delete(p.accept, drivePath)
	}
	return a, ok
}

// ClearAccept drops only the drive's pre-rip accept, keeping the naming
// match: eject (the disc may still be in the tray if the eject fails), a
// manual rename that displaces a pending accept, and undo-accept land here.
func (p *positions) ClearAccept(drivePath string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.accept, drivePath)
}

// SetEstimate stores the drive's Episode estimate (cluster) count. It is a
// DISC fact, not a match fact — the count dies with the disc, never with a
// rename — but it lives beside the position so the store's one-clearing
// rule covers it: every disc notice clears the estimate too, so a new disc
// never sees the old count.
func (p *positions) SetEstimate(drivePath string, count int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.estimate[drivePath] = count
}

// Estimate returns the drive's stored estimate count; ok=false when none
// is stored (no scan yet, or the disc changed since).
func (p *positions) Estimate(drivePath string) (int, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	n, ok := p.estimate[drivePath]
	return n, ok
}

// Clear drops the drive's whole naming position — match and accept — plus
// the disc-bound estimate. One clearing rule: disc notices
// (discovered/inserted/gone) land here.
func (p *positions) Clear(drivePath string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.match, drivePath)
	delete(p.accept, drivePath)
	delete(p.pending, drivePath)
	delete(p.estimate, drivePath)
}

// Rows snapshots the store as fresh copies (matches, accepts, pendings,
// estimates), so the View renders the whole
// naming-position state from one read without holding the store's lock.
func (p *positions) Rows() (matches map[string]namedMatch, accepts map[string]driveAccept, pendings map[string]bool, estimates map[string]int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	matches = make(map[string]namedMatch, len(p.match))
	for path, m := range p.match {
		matches[path] = m
	}
	accepts = make(map[string]driveAccept, len(p.accept))
	for path, a := range p.accept {
		accepts[path] = a
	}
	pendings = make(map[string]bool, len(p.pending))
	for path := range p.pending {
		pendings[path] = true
	}
	estimates = make(map[string]int, len(p.estimate))
	for path, n := range p.estimate {
		estimates[path] = n
	}
	return matches, accepts, pendings, estimates
}
