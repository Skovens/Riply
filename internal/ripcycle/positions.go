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
	mu      sync.Mutex
	match   map[string]naming.Result // drivePath → best naming match
	accept  map[string]driveAccept   // drivePath → pre-rip accept
	pending map[string]bool          // drivePath → naming search in flight
}

func newPositions() positions {
	return positions{
		match:   make(map[string]naming.Result),
		accept:  make(map[string]driveAccept),
		pending: make(map[string]bool),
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

// SetMatch stores the drive's naming match, overwriting any previous one
// (manual rename wins over auto-naming by overwriting).
func (p *positions) SetMatch(drivePath string, m naming.Result) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.match[drivePath] = m
}

// Match returns the drive's stored naming match, if any.
func (p *positions) Match(drivePath string) (naming.Result, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	m, ok := p.match[drivePath]
	return m, ok
}

// Accept records a pre-rip drive-level accept (with its explicit TV
// position; season/episode 0 mean unset).
func (p *positions) Accept(drivePath string, a driveAccept) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.accept[drivePath] = a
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

// Clear drops the drive's whole naming position — match and accept. One
// clearing rule: disc notices (discovered/inserted/gone) land here.
func (p *positions) Clear(drivePath string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.match, drivePath)
	delete(p.accept, drivePath)
	delete(p.pending, drivePath)
}

// Rows snapshots the store as fresh copies (matches, accepts, pendings), so
// the View renders the whole
// naming-position state from one read without holding the store's lock.
func (p *positions) Rows() (matches map[string]naming.Result, accepts map[string]driveAccept, pendings map[string]bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	matches = make(map[string]naming.Result, len(p.match))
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
	return matches, accepts, pendings
}
