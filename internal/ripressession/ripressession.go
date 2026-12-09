// Package ripressession holds the rip session record: the in-memory state
// of one rip from start through accept. The record guards itself — every
// mutation goes through a method that takes the record's own lock, so
// callers never need to know the locking rules (previously one shared
// server-level mutex guarded ~50 scattered field writes).
//
// Concurrency contract:
//
//   - Fields that are immutable after New (ID, DrivePath, DiscName,
//     DiscHash, OutputDir, DiscSizeBytes, Cancel, Done) may be read
//     directly once the record is published.
//   - Everything else is read through Snapshot/Status/Match or mutated
//     through the methods below. When the caller already holds a lock that
//     orders before the record's own lock (e.g. the api Server's map lock),
//     taking the record's lock inside it is safe: the lock order is
//     server-mu → acceptMu → session-mu, never the reverse.
package ripressession

import (
	"context"
	"errors"
	"sync"
	"time"

	"riply/internal/naming"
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

// PendingAccept stores a queued accept request to execute when rip completes.
type PendingAccept struct {
	Match *naming.Result `json:"match"`
	// Season/Episode are explicit overrides from the accept request (N1).
	// 0 means "not specified" — the value from autofillTV is used.
	Season  int `json:"season,omitempty"`
	Episode int `json:"episode,omitempty"`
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
}

// Title lookup errors. The HTTP layer maps both to 404 with the error
// message as the body.
var (
	// ErrTitleIndex is returned when an explicit index is out of range.
	ErrTitleIndex = errors.New("title index out of range")
	// ErrTitleNotFound is returned when no pending title matches the index
	// or source-file name.
	ErrTitleNotFound = errors.New("title not found or already accepted")
)

// Session tracks an active or completed rip.
type Session struct {
	mu sync.Mutex

	ID             int                `json:"id"`
	DrivePath      string             `json:"drive_path"`
	DiscName       string             `json:"disc_name"`
	DiscHash       string             `json:"-"`     // disc fingerprint; empty when unknown
	State          State              `json:"state"` // "ripping", "queued", "complete", "accepted", "error"
	OutputDir      string             `json:"-"`     // internal: path to rip output directory
	OutputPath     string             `json:"output_path,omitempty"`
	Match          *naming.Result     `json:"match,omitempty"`
	Progress       *sse.Progress      `json:"progress,omitempty"`
	DiscSizeBytes  int64              `json:"-"` // media capacity in bytes; drives progress total estimate
	Error          string             `json:"error,omitempty"`
	MediaType      string             `json:"media_type,omitempty"`     // "movie", "tv", or "unknown"; effective type after SetPlan
	Classification string             `json:"-"`                        // the Placement guess from the file-size heuristic; never overwritten
	ParsedTitle    string             `json:"parsed_title,omitempty"`   // from ParseTitle()
	Collision      []string           `json:"collision,omitempty"`      // destination files a Transfer refused to overwrite
	SeasonNumber   int                `json:"season_number,omitempty"`  // for TV shows
	EpisodeNumber  int                `json:"episode_number,omitempty"` // for TV shows
	PendingAccept  *PendingAccept     `json:"pending_accept,omitempty"` // queued accept data
	Cancel         context.CancelFunc `json:"-"`
	Done           chan struct{}      `json:"-"`
	CompletedAt    time.Time          `json:"completed_at,omitempty"` // timestamp when rip reached terminal state
	Titles         []*Title           `json:"titles,omitempty"`       // per-title tracking for multi-title rips

	// acceptMu serialises accepts for this session so two concurrent accepts
	// (drive-level auto-accept racing a manual one) cannot pick the same
	// destination folder or race over the rip output directory. Pointer so
	// snapshot copies share the same lock and never copy it.
	acceptMu *sync.Mutex
}

// New creates a session in the Ripping state. Cancel/Done must be non-nil
// for a real rip; tests may close a hand-made done channel to signal
// completion without a goroutine.
func New(id int, drivePath, discName, discHash, outputDir string, discSize int64, cancel context.CancelFunc, done chan struct{}) *Session {
	return &Session{
		ID:            id,
		DrivePath:     drivePath,
		DiscName:      discName,
		DiscHash:      discHash,
		State:         StateRipping,
		OutputDir:     outputDir,
		DiscSizeBytes: discSize,
		Cancel:        cancel,
		Done:          done,
		acceptMu:      &sync.Mutex{},
	}
}

// AcceptMu returns the session's accept mutex, allocating one if the
// session was created without it (tests seed sessions directly). Callers
// hold a lock ordering before it or are otherwise sole owners at that point.
func (s *Session) AcceptMu() *sync.Mutex {
	if s.acceptMu == nil {
		s.acceptMu = &sync.Mutex{}
	}
	return s.acceptMu
}

// Snapshot is a point-in-time copy of a Session, safe to read and to
// serialise outside the record's lock. The JSON fields match Session's so
// a snapshot marshals identically to the live record.
type Snapshot struct {
	ID             int            `json:"id"`
	DrivePath      string         `json:"drive_path"`
	DiscName       string         `json:"disc_name"`
	DiscHash       string         `json:"-"`
	State          State          `json:"state"`
	OutputDir      string         `json:"-"`
	OutputPath     string         `json:"output_path,omitempty"`
	Match          *naming.Result `json:"match,omitempty"`
	Progress       *sse.Progress  `json:"progress,omitempty"`
	DiscSizeBytes  int64          `json:"-"`
	Error          string         `json:"error,omitempty"`
	MediaType      string         `json:"media_type,omitempty"` // "movie", "tv", or "unknown"; effective type after SetPlan
	Classification string         `json:"-"`                    // the Placement guess from the file-size heuristic; never overwritten
	ParsedTitle    string         `json:"parsed_title,omitempty"`
	Collision      []string       `json:"collision,omitempty"` // destination files a Transfer refused to overwrite
	SeasonNumber   int            `json:"season_number,omitempty"`
	EpisodeNumber  int            `json:"episode_number,omitempty"`
	PendingAccept  *PendingAccept `json:"pending_accept,omitempty"`
	CompletedAt    time.Time      `json:"completed_at,omitempty"`
	Titles         []*Title       `json:"titles,omitempty"`
}

// Snapshot returns a deep copy of the record safe to read or serialise
// outside the record's lock. The lock itself and the channel/cancel
// plumbing are never part of a snapshot.
func (s *Session) Snapshot() Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	snap := Snapshot{
		ID:             s.ID,
		DrivePath:      s.DrivePath,
		DiscName:       s.DiscName,
		DiscHash:       s.DiscHash,
		State:          s.State,
		OutputDir:      s.OutputDir,
		OutputPath:     s.OutputPath,
		Match:          s.Match,
		DiscSizeBytes:  s.DiscSizeBytes,
		Error:          s.Error,
		MediaType:      s.MediaType,
		Classification: s.Classification,
		ParsedTitle:    s.ParsedTitle,
		Collision:      s.Collision,
		SeasonNumber:   s.SeasonNumber,
		EpisodeNumber:  s.EpisodeNumber,
		CompletedAt:    s.CompletedAt,
	}
	if s.Progress != nil {
		p := *s.Progress
		snap.Progress = &p
	}
	if s.PendingAccept != nil {
		pa := *s.PendingAccept
		snap.PendingAccept = &pa
	}
	if s.Titles != nil {
		titles := make([]*Title, len(s.Titles))
		for i, t := range s.Titles {
			tc := *t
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
	return s.State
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
	s.Progress = p
}

// MarkError records a rip error unless the rip was already cancelled, in
// which case the cancellation wins. Reports whether the error was applied.
func (s *Session) MarkError(msg string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.State == StateCancelled {
		return false
	}
	s.State = StateError
	s.Error = msg
	s.CompletedAt = time.Now()
	return true
}

// Fail marks the session errored unconditionally, without touching
// CompletedAt. Used when a queued accept cannot execute: the rip itself
// completed, so the completion timestamp is already set.
func (s *Session) Fail(msg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.State = StateError
	s.Error = msg
}

// MarkComplete transitions Ripping/Queued → Complete and reports whether
// the rip had already failed or been cancelled (checked and applied under
// one lock so a concurrent cancel cannot slip between the read and the
// write).
func (s *Session) MarkComplete() (failed, cancelled bool, errMsg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	failed = s.State == StateError
	cancelled = s.State == StateCancelled
	if !failed && !cancelled {
		s.State = StateComplete
		s.Progress = &sse.Progress{Percent: 100}
		s.CompletedAt = time.Now()
	}
	return failed, cancelled, s.Error
}

// MarkCancelled cancels the rip terminal state and drops any queued accept.
func (s *Session) MarkCancelled() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.State = StateCancelled
	s.PendingAccept = nil
	s.CompletedAt = time.Now()
}

// SetMatch overwrites the naming match unconditionally.
func (s *Session) SetMatch(m *naming.Result) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Match = m
}

// Match returns the current naming match.
func (s *Session) CurrentMatch() *naming.Result {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Match
}

// AdoptMatchIfUnnamed sets the match only when none is stored; reports
// whether it adopted. Used by auto-naming and the post-rip fallback: a
// manual name set or drive accept that arrived while a search was in
// flight wins over the automatic suggestion.
func (s *Session) AdoptMatchIfUnnamed(m naming.Result) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Match != nil {
		return false
	}
	s.Match = &m
	return true
}

// QueueAccept records a queued accept and marks the session Queued. Used
// when an accept arrives while the rip is still running (and when a rip
// starts with a drive-level pre-accept already recorded).
func (s *Session) QueueAccept(pa *PendingAccept) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.PendingAccept = pa
	s.State = StateQueued
}

// UpdateQueuedAccept replaces the queued accept request without touching
// the state: a second accept while the rip is queued updates the request,
// it does not move files out from under the ripper.
func (s *Session) UpdateQueuedAccept(pa *PendingAccept) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.PendingAccept = pa
}

// TakeQueuedAccept pops the queued accept for auto-execution. It reports
// false when nothing is queued, or when the stored match is missing (the
// queued accept could not run; it is dropped so the session does not
// advertise a queued accept it will never execute). When a request is
// returned the session's match is set from it, as the queued request is
// authoritative at execution time.
func (s *Session) TakeQueuedAccept() (*PendingAccept, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.PendingAccept == nil {
		return nil, false
	}
	pa := s.PendingAccept
	s.PendingAccept = nil
	if s.Match == nil {
		return nil, false
	}
	s.Match = pa.Match
	return pa, true
}

// PeekPendingAccept returns the queued accept without popping it, so a
// blocked Transfer can keep the request held on the session. Reports false
// when nothing is queued, or when the stored match is missing — that
// request is dropped, exactly as TakeQueuedAccept would.
func (s *Session) PeekPendingAccept() (*PendingAccept, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.PendingAccept == nil {
		return nil, false
	}
	pa := s.PendingAccept
	if s.Match == nil {
		s.PendingAccept = nil
		return nil, false
	}
	return pa, true
}

// SetPending records a pending accept without touching state: a collision
// holds the request on a complete session until the Override question is
// resolved. (QueueAccept additionally flips the state to Queued for rips
// still running.)
func (s *Session) SetPending(pa *PendingAccept) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.PendingAccept = pa
}

// SetCollision records the destination files a Transfer refused to
// overwrite; the rip row shows the Override question until resolved.
func (s *Session) SetCollision(paths []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Collision = paths
}

// ClearCollision drops the Override question, e.g. once the held Transfer
// ran or the user chose not to accept.
func (s *Session) ClearCollision() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Collision = nil
}

// ClearPendingAccept drops any queued accept without touching the state;
// used when an explicit accept supersedes the queued request.
func (s *Session) ClearPendingAccept() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.PendingAccept = nil
}

// UndoQueuedAccept reverts a queued accept on a session that is still
// queued: the pending request is dropped and the session returns to
// Ripping. Reports whether anything was undone.
func (s *Session) UndoQueuedAccept() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.State != StateQueued || s.PendingAccept == nil {
		return false
	}
	s.PendingAccept = nil
	s.State = StateRipping
	return true
}

// EffectivePosition resolves the TV position for an accept (N1): when the
// accept is TV, an explicit request position wins over the values
// classified/autofilled during the rip, and positions floor at 1 because a
// single-episode disc can fool the Placement size heuristic into "movie"
// and season/episode 0 never names a real file. The resolved position is
// stored back on the record. Returns 0,0 for a movie accept.
func (s *Session) EffectivePosition(overrideSeason, overrideEpisode int, isTV bool) (season, episode int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !isTV {
		return 0, 0
	}
	season = overrideSeason
	if season <= 0 {
		season = s.SeasonNumber
	}
	if season <= 0 {
		season = 1
	}
	episode = overrideEpisode
	if episode <= 0 {
		episode = s.EpisodeNumber
	}
	if episode <= 0 {
		episode = 1
	}
	s.SeasonNumber = season
	s.EpisodeNumber = episode
	return season, episode
}

// MarkAccepted records a successful full-rip accept. Season/Episode are
// stored only when positive (a movie accept passes 0,0 and leaves any
// stored position untouched).
func (s *Session) MarkAccepted(outputPath string, season, episode int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.State = StateAccepted
	s.OutputPath = outputPath
	s.CompletedAt = time.Now()
	if season > 0 {
		s.SeasonNumber = season
		s.EpisodeNumber = episode
	}
}

// SetClassification stores the Placement guess from the file-size heuristic
// and the parsed display title. Classification holds the guess for the rest
// of the session (it is the decision input accept reads); MediaType mirrors
// it for the wire until SetPlan resolves the effective type.
func (s *Session) SetClassification(classification, parsedTitle string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Classification = classification
	s.MediaType = classification
	s.ParsedTitle = parsedTitle
}

// SetPlan stores the resolved post-rip plan: the effective media type (the
// Placement decision), TV position and per-title list, atomically.
func (s *Session) SetPlan(mediaType string, season, episode int, titles []*Title) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.MediaType = mediaType
	s.SeasonNumber = season
	s.EpisodeNumber = episode
	s.Titles = titles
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
		if i < 0 || i >= len(s.Titles) {
			return 0, nil, ErrTitleIndex
		}
		if s.Titles[i].State != "pending" {
			return 0, nil, ErrTitleNotFound
		}
		return i, s.Titles[i], nil
	}
	for i, t := range s.Titles {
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
	s.Titles[idx].State = "accepting"
}

// TitleFailed records a failed title move.
func (s *Session) TitleFailed(idx int, errMsg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Titles[idx].State = "error"
	s.Titles[idx].Error = errMsg
}

// TitleAccepted records a moved title and reports whether every title on
// the session is now accepted; when they are, the session itself is marked
// accepted.
func (s *Session) TitleAccepted(idx int, dest string) (allAccepted bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Titles[idx].State = "accepted"
	s.Titles[idx].Destination = dest
	for _, t := range s.Titles {
		if t.State != "accepted" {
			return false
		}
	}
	s.State = StateAccepted
	return true
}

// AdoptTitleMatch stores a request-provided match on both the title row and
// the session (accept-title may carry a full naming result).
func (s *Session) AdoptTitleMatch(idx int, m *naming.Result) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Titles[idx].Match = m
	s.Match = m
}
