package sse

import (
	"sync"
	"sync/atomic"

	"riply/internal/logger"
)

// Event represents an SSE message.
type Event struct {
	Type       string    `json:"type"`
	Drive      string    `json:"drive,omitempty"`
	RipID      int       `json:"rip_id,omitempty"` // for transfer events, which key on a rip's row
	TitleIndex int       `json:"title_index,omitempty"`
	TitleName  string    `json:"title_name,omitempty"` // non-empty: a per-title Collision hold parked
	Message    string    `json:"message,omitempty"`
	Views      []string  `json:"views,omitempty"`    // ADR-0022: the views this event invalidates; the Store refetches what an event names
	Progress   *Progress `json:"progress,omitempty"` // for rip/transfer progress events
	Activity   *Activity `json:"activity,omitempty"` // MakeMKV activity (ADR-0026); nil patch clears the card's line
}

// Activity is the wire shape of MakeMKV activity (GLOSSARY.md): one
// info-class makemkvcon invocation's liveness, rendered on the drive card.
// Mirrors rip.Activity — the resolver stays out of the SSE vocabulary and
// the wiring translates, exactly as it does for rip.Progress. Snapshot-
// carried: the View seeds each drive row's activity, the event patches it.
type Activity struct {
	State  string `json:"state"`            // reading | waiting
	Detail string `json:"detail,omitempty"` // asking_makemkv | waiting_info
	Holder string `json:"holder,omitempty"` // waiting only: the holding drive's path
}

// DriveEjected is the one constructor for the drive_ejected event: the
// message text and the ADR-0022 view invalidation live here, so the two
// publish homes (the event loop's physical-eject leg, and the ripcycle
// eject mutation that publishes eagerly at the mutation site, ADR-0021)
// cannot drift apart.
func DriveEjected(path string) Event {
	return Event{
		Type:    "drive_ejected",
		Drive:   path,
		Message: "Disc ejected",
		Views:   []string{"main"},
	}
}

// EpisodeEstimate is the one constructor for the episode_estimate event:
// the pre-rip title-size scan landed (GLOSSARY.md: Episode estimate
// (cluster)) and the Store must refetch the drive's row to pick the
// estimate up.
func EpisodeEstimate(path string) Event {
	return Event{
		Type:  "episode_estimate",
		Drive: path,
		Views: []string{"main"},
	}
}

// AllTypes returns every event type Riply publishes. The frontend wire
// AllTypes returns every event type Riply publishes. The frontend wire
// contract pins this list: a new event type cannot ship without a frontend
// Display policy decision (see web/static/riply/policy.js). Update this list
// when adding an event type.
func AllTypes() []string {
	return []string{
		"drive_loading", "drive_ready", "drive_ejected", "rip_progress",
		"rip_started", "rip_complete", "rip_failed", "rip_cancelled", "rip_accepted",
		"rip_duplicate", "naming_started", "naming_match", "naming_failed",
		"drive_accepted", "library_scanned", "library_scan_failed",
		"library_reset", "shutdown", "transfer_progress", "transfer_canceled",
		"accept_collision", "accept_queued", "accept_undone",
		"makemkv_activity", "episode_estimate",
	}
}

// Progress represents rip progress information.
type Progress struct {
	Title          int     `json:"title"`
	Percent        float64 `json:"percent"`
	SpeedMBPS      float64 `json:"speed_mbps"`
	TotalBytes     int64   `json:"total_bytes,omitempty"`     // bytes written so far; lets the client estimate remaining time
	EstimatedTotal int64   `json:"estimated_total,omitempty"` // estimated total bytes to write; more accurate than total/pct
	Phase          string  `json:"phase,omitempty"`
	TitleIndex     int     `json:"title_index,omitempty"` // N3: MSG:5017 index of the last saved title
	TitleTotal     int     `json:"title_total,omitempty"` // N3: total titles in this rip
	RipPhase       string  `json:"rip_phase,omitempty"`   // "preparing" | "analyzing" | "saving"
	Detail         string  `json:"detail,omitempty"`      // preparing sub-state hint, e.g. "waiting_info"
	// Name is a transfer-only display fact: the name of what the copy
	// moves, stamped by the accept on the Transfer slot and every
	// transfer_progress event. Rip progress never sets it.
	Name         string `json:"name,omitempty"`
	PhaseStarted int64  `json:"phase_started,omitempty"` // unix seconds when the current rip phase began (ADR-0023)
}

// Subscriber represents an SSE client connection.
type Subscriber struct {
	ch     chan Event
	closed atomic.Bool
}

// Closed returns true if the subscriber has been closed.
func (s *Subscriber) Closed() bool {
	return s.closed.Load()
}

// Chan returns the event channel for reading.
func (s *Subscriber) Chan() <-chan Event {
	return s.ch
}

// Manager handles SSE event broadcasting.
type Manager struct {
	mu          sync.RWMutex
	subscribers map[*Subscriber]struct{}
}

// New creates a new Manager.
func New() *Manager {
	return &Manager{
		subscribers: make(map[*Subscriber]struct{}),
	}
}

// Subscribe adds a new subscriber and returns it.
func (m *Manager) Subscribe() *Subscriber {
	sub := &Subscriber{
		ch: make(chan Event, 64),
	}

	m.mu.Lock()
	m.subscribers[sub] = struct{}{}
	totalSubs := len(m.subscribers)
	m.mu.Unlock()

	logger.Debug("SSE subscriber connected", "total", totalSubs)
	return sub
}

// Unsubscribe removes a subscriber. Idempotent.
func (m *Manager) Unsubscribe(sub *Subscriber) {
	if !sub.closed.CompareAndSwap(false, true) {
		return
	}
	m.mu.Lock()
	delete(m.subscribers, sub)
	totalSubs := len(m.subscribers)
	m.mu.Unlock()
	close(sub.ch)

	logger.Debug("SSE subscriber disconnected", "total", totalSubs)
}

// CloseAll closes all subscribers and clears the subscriber map.
func (m *Manager) CloseAll() {
	m.mu.Lock()
	for sub := range m.subscribers {
		if sub.closed.CompareAndSwap(false, true) {
			close(sub.ch)
		}
	}
	m.subscribers = make(map[*Subscriber]struct{})
	m.mu.Unlock()
}

// Publish sends an event to all active subscribers.
func (m *Manager) Publish(event Event) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	for sub := range m.subscribers {
		if sub.Closed() {
			continue
		}
		select {
		case sub.ch <- event:
		default:
			logger.Debug("SSE drop: slow subscriber", "event", event.Type)
		}
	}
}
