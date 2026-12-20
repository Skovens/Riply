// Package ripressession holds the rip session record: the in-memory state
// of one rip from start through accept. The record guards itself — every
// mutation goes through a method that takes the record's own lock, so
// callers never need to know the locking rules (previously one shared
// server-level mutex guarded ~50 scattered field writes).
//
// Concurrency contract:
//
//   - Fields that are immutable after New (ID, DrivePath, DiscName,
//     DiscHash, OutputDir, DiscSizeBytes, Cancel, Done) are exported and
//     may be read directly once the record is published.
//   - Everything else is unexported: read it through Snapshot, Status,
//     Classification or Plan, and mutate it through the methods. When the
//     caller already holds a lock that orders before the record's own lock
//     (e.g. the api Server's map lock), taking the record's lock inside it
//     is safe — never the reverse.
package ripressession

import (
	"context"
	"errors"
	"sync"
	"time"

	"riply/internal/naming"
	"riply/internal/placement"
	"riply/internal/sse"
)

// State is the lifecycle state of a rip session. Mirrors drive.State:
// typed string constants so typos become compile errors, and the JSON wire
// format stays the same.
type State string

const (
	StateRipping   State = "ripping"
	StateQueued    State = "queued"
	StateComplete  State = "complete"
	StateAccepted  State = "accepted"
	StateError     State = "error"
	StateCancelled State = "cancelled"
)

// QueuedRequest is an accept recorded while the rip runs: the match and TV
// position captured at queue time, authoritative at execution time. It is
// also the wire shape of Snapshot's pending_accept field.
type QueuedRequest struct {
	Match *naming.Result `json:"match"`
	// Season/Episode are explicit overrides from the accept request (N1).
	// 0 means "not specified" — the value from autofillTV is used.
	Season  int `json:"season,omitempty"`
	Episode int `json:"episode,omitempty"`
	// Count is the Anchor episode estimate from the accept request
	// (0 = no cap).
	Count int `json:"count,omitempty"`
}

// PlannedFile is one file pair of a partially-held TV move: the rip dir's
// source base name, the exact library destination it was planned for, and
// the episode number it was planned under (0 for extras). Built by the
// accept module from a held move's report — the record stays
// dependency-free of move.
type PlannedFile struct {
	SourceBase string
	DestPath   string
	Episode    int
}

// Hold is a parked Collision hold (GLOSSARY.md): the refused request, the
// title reference for a per-title hold, and the colliding destination
// paths that are the Override question. For a whole-rip TV move the move
// may have landed every non-colliding file in the held pass; Planned lists
// exactly the colliding pairs that did NOT move — the files a targeted
// override continuation (MovePlanned) still has to place, and the ones a
// decline leaves in the rip dir while the held pass's landed files stay in
// the library. The hold
// lives in the record's own slot; the question never outlives its request
// — TakeHold pops both, DeclineHold drops both. Hold refuses while a
// question is already parked, so at most one Override question per session
// is a record invariant, enforced atomically under the record's own lock
// (ADR-0010).
type Hold struct {
	// Request is the parked request. For a whole-rip hold the match is the
	// session's (every queued request adopts it); a title hold re-runs
	// with its own match, which may be unset.
	Request QueuedRequest
	// TitleIndex/TitleName locate a per-title hold's row; both zero means
	// a whole-rip hold.
	TitleIndex int
	TitleName  string
	// Paths are the colliding destination paths — the Override question
	// Snapshot serves on the wire.
	Paths []string
	// Planned are the colliding file pairs of a partially-held whole-rip TV
	// move (nil for a plain collision hold and for title holds): the
	// override continuation moves exactly these; the held pass's landed
	// files stay in the library either way.
	Planned []PlannedFile
}

// Title represents a single title from a rip.
type Title struct {
	SourceFile          string         `json:"source_file"`
	SizeMB              float64        `json:"size_mb"`
	IsMainFile          bool           `json:"is_main_file"`
	AcceptedName        string         `json:"accepted_name"`
	Year                int            `json:"year"`
	Match               *naming.Result `json:"match,omitempty"`
	ProposedDestination string         `json:"proposed_destination"` // target path when accepted
	Destination         string         `json:"destination,omitempty"`
	TvSeason            int            `json:"tv_season,omitempty"`
	TvEpisode           int            `json:"tv_episode,omitempty"`
	State               string         `json:"state"`
	Error               string         `json:"error,omitempty"`
	Collision           bool           `json:"collision,omitempty"` // this title's row holds the Override question
	// Action is the title row's disposition and Accepting the disable
	// fact for its accept button — both stamped by the View's read
	// projection (ripcycle.titleAction), never by the record itself.
	Action    string `json:"action,omitempty"`
	Accepting bool   `json:"accepting,omitempty"`
}

// Title lookup errors. The HTTP layer maps both to 404 with the error
// message as the body.
var (
	// ErrTitleIndex is returned when an explicit index is out of range.
	ErrTitleIndex = errors.New("title index out of range")
	// ErrTitleNotFound is returned when no pending title matches the index
	// or source-file name.
	ErrTitleNotFound = errors.New("title not found or already accepted")
	// ErrQuestionPending: the session already advertises one Override
	// question, so another hold (whole-rip or title) is refused — answer
	// the parked one first (GLOSSARY.md, Collision hold).
	ErrQuestionPending = errors.New("an Override question is already pending — answer it first")
)

// Session tracks an active or completed rip.
//
// The fields that are immutable after New (ID, DrivePath, DiscName,
// OutputDir, DiscSizeBytes, Cancel, Done) are exported and may be
// read freely once the record is published. Everything else is unexported:
// read it through Snapshot/Status or the accessors, and mutate it only
// through the methods — the record guards itself.
type Session struct {
	mu sync.Mutex

	// acceptMu serialises accepts against this session (the accept
	// module's contract): two concurrent accepts must not race over the
	// rip directory or claim the same destination folder. Zero value is
	// ready to use; the record owns it so session identity has one home.
	acceptMu sync.Mutex

	ID            int                `json:"id"`
	DrivePath     string             `json:"drive_path"`
	DiscName      string             `json:"disc_name"`
	OutputDir     string             `json:"-"` // path to the rip output directory
	DiscSizeBytes int64              `json:"-"` // media capacity in bytes; drives progress total estimate
	Cancel        context.CancelFunc `json:"-"`
	Done          chan struct{}      `json:"-"`

	state            State          // "ripping", "queued", "complete", "accepted", "error"
	outputPath       string         // where the accept moved the files
	match            *naming.Result // the canonical naming match
	progress         *sse.Progress  // live rip progress
	errMsg           string         // error message once the rip failed
	classification   string         // the Placement guess from the file-size heuristic; never overwritten
	parsedTitle      string         // from ParseTitle()
	queued           *QueuedRequest // the accept recorded while the rip runs
	hold             *Hold          // a parked Collision hold: request + Override question
	transfer         TransferHandle // the running Transfer's cancel handle
	transferProgress *sse.Progress  // the Transfer slot: live copy-phase facts while an Accept copies
	// plan is the resolved Placement decision: stored at rip completion,
	// replaced when an accept re-resolves it. The wire fields (media_type,
	// season_number, episode_number) are projections in Snapshot.
	plan        placement.Decision
	completedAt time.Time // timestamp when rip reached terminal state
	titles      []*Title  // per-title tracking for multi-title rips
}

// New creates a session in the Ripping state. Cancel/Done must be non-nil
// for a real rip; tests may close a hand-made done channel to signal
// completion without a goroutine.
func New(id int, drivePath, discName, outputDir string, discSize int64, cancel context.CancelFunc, done chan struct{}) *Session {
	return &Session{
		ID:            id,
		DrivePath:     drivePath,
		DiscName:      discName,
		state:         StateRipping,
		OutputDir:     outputDir,
		DiscSizeBytes: discSize,
		Cancel:        cancel,
		Done:          done,
	}
}

// Snapshot is a point-in-time copy of a Session, safe to read and to
// serialise outside the record's lock. It is the wire shape: only the
// fields the JSON API serves. Session facts that are not on the wire are
// read off the record directly (immutable fields) or through its accessors.
type Snapshot struct {
	ID         int            `json:"id"`
	DrivePath  string         `json:"drive_path"`
	DiscName   string         `json:"disc_name"`
	State      State          `json:"state"`
	OutputPath string         `json:"output_path,omitempty"`
	Match      *naming.Result `json:"match,omitempty"`
	Progress   *sse.Progress  `json:"progress,omitempty"`
	// Transfer is the record's Transfer slot (GLOSSARY.md: Transfer): the
	// copy phase's live facts while an Accept copies into the library,
	// snapshot-carried like rip progress (ADR-0023's pattern) so a page
	// reload mid-transfer rebuilds the bar. Nil whenever the copy is not
	// in flight.
	Transfer *sse.Progress `json:"transfer,omitempty"`
	Error    string        `json:"error,omitempty"`
	// MediaType, SeasonNumber and EpisodeNumber are projections of plan
	// (until it exists, MediaType mirrors the classification guess); the
	// wire shape is unchanged.
	MediaType     string         `json:"media_type,omitempty"`
	ParsedTitle   string         `json:"parsed_title,omitempty"`
	Collision     []string       `json:"collision,omitempty"` // destination files a Transfer refused to overwrite
	SeasonNumber  int            `json:"season_number,omitempty"`
	EpisodeNumber int            `json:"episode_number,omitempty"`
	PendingAccept *QueuedRequest `json:"pending_accept,omitempty"`
	CompletedAt   time.Time      `json:"completed_at,omitempty"`
	Titles        []*Title       `json:"titles,omitempty"`
}

// Snapshot returns a deep copy of the record safe to read or serialise
// outside the record's lock. The lock itself and the channel/cancel
// plumbing are never part of a snapshot.
// WithAcceptLock runs fn while holding the mutex that serialises accepts
// against this session, so two accepts cannot race over the rip directory
// or the destination folder (queued or explicit). The lock spans the whole
// move, so it cannot be a per-method lock — but it never leaves the
// record: callers pass a callback, they never hold the mutex itself.
func (s *Session) WithAcceptLock(fn func()) {
	s.acceptMu.Lock()
	defer s.acceptMu.Unlock()
	fn()
}

// Snapshot returns a deep copy of the record safe to read or serialise
// outside the record's lock. A parked Collision hold's title reference
// marks the held title's row, so a snapshot already carries which title
// owns the Override question.

func (s *Session) Snapshot() Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	mediaType := s.classification
	season, episode := 0, 0
	if s.plan.Kind != "" {
		mediaType = string(s.plan.Kind)
		season, episode = s.plan.Season, s.plan.Episode
	}
	snap := Snapshot{
		ID:            s.ID,
		DrivePath:     s.DrivePath,
		DiscName:      s.DiscName,
		State:         s.state,
		OutputPath:    s.outputPath,
		Match:         s.match,
		Error:         s.errMsg,
		MediaType:     mediaType,
		ParsedTitle:   s.parsedTitle,
		SeasonNumber:  season,
		EpisodeNumber: episode,
		CompletedAt:   s.completedAt,
	}
	if s.hold != nil {
		snap.Collision = s.hold.Paths
	}
	if s.progress != nil {
		p := *s.progress
		snap.Progress = &p
	}
	if s.transferProgress != nil {
		p := *s.transferProgress
		snap.Transfer = &p
	}
	if s.queued != nil {
		q := *s.queued
		snap.PendingAccept = &q
	}
	if s.titles != nil {
		titles := make([]*Title, len(s.titles))
		for i, t := range s.titles {
			tc := *t
			if s.hold != nil && s.hold.TitleName == t.SourceFile {
				// The parked hold's request carries this title: the row
				// holds the Override question until ResolveCollision
				// answers it.
				tc.Collision = true
			}
			titles[i] = &tc
		}
		snap.Titles = titles
	}
	return snap
}

// Status returns the current lifecycle state.
func (s *Session) Status() State {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}

// Classification returns the Placement guess stored at classification
// time: the file-size heuristic's answer, before any match or request
// override ("movie", "tv", or "unknown").
func (s *Session) Classification() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.classification
}

// Plan returns the stored Placement decision: what the completion pipeline
// resolved, or what a later accept re-resolved it to.
func (s *Session) Plan() placement.Decision {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.plan
}

// Active reports whether a rip is currently running or queued on this
// session.
func (s *Session) Active() bool {
	st := s.Status()
	return st == StateRipping || st == StateQueued
}

// SetProgress stores a progress snapshot.
func (s *Session) SetProgress(p *sse.Progress) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.progress = p
}

// MarkError records a rip error unless the rip was already cancelled, in
// which case the cancellation wins. Reports whether the error was applied.
func (s *Session) MarkError(msg string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == StateCancelled {
		return false
	}
	s.state = StateError
	s.errMsg = msg
	s.completedAt = time.Now()
	return true
}

// Fail marks the session errored unconditionally, without touching
// CompletedAt. Used when a queued accept cannot execute: the rip itself
// completed, so the completion timestamp is already set.
func (s *Session) Fail(msg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state = StateError
	s.errMsg = msg
}

// MarkComplete transitions Ripping/Queued → Complete and reports whether
// the rip had already failed or been cancelled (checked and applied under
// one lock so a concurrent cancel cannot slip between the read and the
// write).
func (s *Session) MarkComplete() (failed, cancelled bool, errMsg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	failed = s.state == StateError
	cancelled = s.state == StateCancelled
	if !failed && !cancelled {
		s.state = StateComplete
		s.progress = &sse.Progress{Percent: 100}
		s.completedAt = time.Now()
	}
	return failed, cancelled, s.errMsg
}

// MarkCancelled cancels the rip terminal state and drops any queued accept.
func (s *Session) MarkCancelled() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state = StateCancelled
	s.queued = nil
	s.completedAt = time.Now()
}

// SetMatch overwrites the naming match unconditionally.
func (s *Session) SetMatch(m *naming.Result) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.match = m
}

// Match returns the current naming match.
func (s *Session) CurrentMatch() *naming.Result {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.match
}

// AdoptMatchIfUnnamed sets the match only when none is stored; reports
// whether it adopted. Used by auto-naming and the post-rip fallback: a
// manual name set or drive accept that arrived while a search was in
// flight wins over the automatic suggestion.
func (s *Session) AdoptMatchIfUnnamed(m naming.Result) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.match != nil {
		return false
	}
	s.match = &m
	return true
}

// QueueRequest records a queued accept and marks the session Queued; when
// the session is already Queued it replaces the request (a second accept
// while the rip is queued updates the request, it does not move files out
// from under the ripper). Used when an accept arrives while the rip is
// still running, and when a rip starts with a drive-level pre-accept
// already recorded.
func (s *Session) QueueRequest(q *QueuedRequest) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queued = q
	s.state = StateQueued
}

// TakeQueuedRequest pops the queued accept for execution. It reports ok
// with the request when one is queued, and its match is adopted by the
// session, as the queued request is authoritative at execution time. When
// nothing is queued ok is false with dropped false; when the stored match
// is missing the request is dropped — the session must not advertise a
// queued accept it will never execute — and dropped reports it explicitly.
func (s *Session) TakeQueuedRequest() (q *QueuedRequest, ok bool, dropped bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.queued == nil {
		return nil, false, false
	}
	q = s.queued
	s.queued = nil
	if s.match == nil {
		return nil, false, true
	}
	s.match = q.Match
	return q, true, false
}

// ClearQueued drops the queued accept without touching the state: an
// explicit accept supersedes it.
func (s *Session) ClearQueued() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queued = nil
}

// TransferHandle is the record's handle on its running Transfer: the one
// fact the cancel path needs. Satisfied by *move.Transfer; the small
// interface keeps the record dependency-free of move.
type TransferHandle interface{ Cancel() }

// SetTransfer stamps the session's running Transfer. The accept
// serialisation (WithAcceptLock) guarantees at most one in flight.
func (s *Session) SetTransfer(h TransferHandle) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.transfer = h
}

// Transfer returns the running Transfer's handle, or nil.
func (s *Session) Transfer() TransferHandle {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.transfer
}

// SetTransferProgress stamps the record's Transfer slot while an Accept's
// copy phase is in flight. The accept adapter mutates through this method
// and publishes the same facts at the same call site (ADR-0021); the slot
// exists exactly while the copy is in flight — ClearTransferProgress drops
// it at the transfer spine's exit, whatever the outcome.
func (s *Session) SetTransferProgress(p *sse.Progress) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.transferProgress = p
}

// ClearTransferProgress unstamps the Transfer slot: the copy phase ended
// (accepted, held, canceled, or failed), so no snapshot ever advertises a
// Transfer that is not running.
func (s *Session) ClearTransferProgress() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.transferProgress = nil
}

// ClearTransfer unstamps the slot: the Transfer ended (whatever the
// outcome), so cancel requests after this are a safe no-op.
func (s *Session) ClearTransfer() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.transfer = nil
}

// Hold parks a Collision hold: the request stays in the hold slot together
// with the destination paths the Transfer refused to overwrite, and the
// Override question shows on the rip row until resolved. Nothing moved,
// nothing recorded. Refuses with ErrQuestionPending when a question is
// already parked — at most one Override question per session. The hold is
// written atomically under the record's own lock.
func (s *Session) Hold(h Hold) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.hold != nil {
		return ErrQuestionPending
	}
	s.hold = &h
	return nil
}

// TakeHold pops the parked Collision hold for execution with replace: the
// request and the question go together, so a failed re-run can never leave
// a question behind — a fresh accept re-asks cleanly (ADR-0010). Unlike
// the queued slot the hold's request was coherent when it parked, so no
// re-validation and no match requirement: a title hold moves with the
// title's own match (which may be unset).
func (s *Session) TakeHold() (Hold, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.hold == nil {
		return Hold{}, false
	}
	h := *s.hold
	s.hold = nil
	return h, true
}

// DeclineHold answers the parked Override question with "don't accept":
// the hold and the question drop together, and a per-title hold's row
// returns to pending — retriable. For a partially-held whole-rip TV move
// the files the held pass already moved stay in the library (only the
// colliding pairs were held back). Reports whether a hold was parked.
func (s *Session) DeclineHold() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.hold == nil {
		return false
	}
	h := *s.hold
	s.hold = nil
	if h.TitleName != "" && h.TitleIndex >= 0 && h.TitleIndex < len(s.titles) {
		s.titles[h.TitleIndex].State = "pending"
		s.titles[h.TitleIndex].Error = ""
	}
	return true
}

// CancelQueued reverts a queued accept on a session that is still queued:
// the queued request is dropped and the session returns to Ripping.
// Reports whether anything was cancelled.
func (s *Session) CancelQueued() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state != StateQueued || s.queued == nil {
		return false
	}
	s.queued = nil
	s.state = StateRipping
	return true
}

// MarkAccepted records a successful full-rip accept. The position lives on
// the stored Placement decision (the accept re-resolve stores it). A parked
// transfer failure (FailTransfer) clears: the Retry landed.
func (s *Session) MarkAccepted(outputPath string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state = StateAccepted
	s.outputPath = outputPath
	s.errMsg = ""
	s.completedAt = time.Now()
}

// FailTransfer parks a failed copy phase on the record without touching the
// state: the rip itself completed, so the session stays complete and
// re-acceptable — the failed transfer's Retry is the row's Accept & Move,
// re-entering the same accept state machine from the temp staging dir
// (ADR-0028). The message shows on the row until a later accept lands
// (MarkAccepted clears it).
func (s *Session) FailTransfer(msg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.errMsg = msg
}

// SetClassification stores the Placement guess from the file-size heuristic

// and the parsed display title. Classification holds the guess for the rest
// of the session (it is a decision input); until SetDecision resolves the
// decision, the wire's media_type mirrors it.
func (s *Session) SetClassification(classification, parsedTitle string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.classification = classification
	s.parsedTitle = parsedTitle
}

// SetDecision stores the resolved Placement decision. The completion
// pipeline resolves it and passes the per-title list in the same call
// (atomically); an accept re-resolve passes nil titles to keep the stored
// list.
func (s *Session) SetDecision(d placement.Decision, titles []*Title) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.plan = d
	if titles != nil {
		s.titles = titles
	}
}

// FindPendingTitle locates a pending title for accept-title. Prefer the
// clicked row's index: matching by name alone can pick the wrong title when
// two titles share a base file name. The name match is kept as a fallback
// for old cached frontends that omit the index.
func (s *Session) FindPendingTitle(index *int, name string) (int, *Title, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if index != nil {
		i := *index
		if i < 0 || i >= len(s.titles) {
			return 0, nil, ErrTitleIndex
		}
		if s.titles[i].State != "pending" {
			return 0, nil, ErrTitleNotFound
		}
		return i, s.titles[i], nil
	}
	for i, t := range s.titles {
		if t.SourceFile == name && t.State == "pending" {
			return i, t, nil
		}
	}
	return 0, nil, ErrTitleNotFound
}

// BeginTitle marks a title as being accepted.
func (s *Session) BeginTitle(idx int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.titles[idx].State = "accepting"
}

// TitleFailed records a failed title move.
func (s *Session) TitleFailed(idx int, errMsg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.titles[idx].State = "error"
	s.titles[idx].Error = errMsg
}

// ResetTitle returns a title row to pending: the move refused (a Collision
// hold parked or a Transfer canceled) and nothing landed — the row stays
// retriable.
func (s *Session) ResetTitle(idx int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.titles[idx].State = "pending"
	s.titles[idx].Error = ""
}

// TitleAccepted records a moved title and reports whether every title on
// the session is now accepted; when they are, the session itself is marked
// accepted.
func (s *Session) TitleAccepted(idx int, dest string) (allAccepted bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.titles[idx].State = "accepted"
	s.titles[idx].Destination = dest
	for _, t := range s.titles {
		if t.State != "accepted" {
			return false
		}
	}
	s.state = StateAccepted
	return true
}

// AdoptTitleMatch stores a request-provided match on both the title row and
// the session (accept-title may carry a full naming result).
func (s *Session) AdoptTitleMatch(idx int, m *naming.Result) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.titles[idx].Match = m
	s.match = m
}
