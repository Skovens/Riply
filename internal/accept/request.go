package accept

import (
	"errors"
	"fmt"

	"riply/internal/naming"
)

// Request is the one accept request form. All three accept surfaces
// (drive-level accept, rip accept, and the season/episode part of
// accept-title) previously hand-copied structurally identical 7-field
// bodies; the season/episode bounds check lived at each copy — which is how
// issue #98 (dropped Year on a bodyless accept) could hide at call sites.
type Request struct {
	Provider  string `json:"provider"`
	ExtID     string `json:"ext_id"`
	Title     string `json:"title"`
	Year      int    `json:"year"`
	Poster    string `json:"poster"`
	IsTV      bool   `json:"is_tv"`
	TvSeason  int    `json:"tv_season"`
	TvEpisode int    `json:"tv_episode"`
	// Override answers the collision question: replace existing destination
	// files. A collision without it holds the request on the session.
	Override bool `json:"override"`
}

// MaxPosition bounds accepted season/episode values (M8); negative or
// absurd values used to reach the move layer verbatim, producing Season -1/
// paths and S-1E-3 names.
const MaxPosition = 10000

// Validate rejects positions outside [0, MaxPosition]. Called by the HTTP
// shells before any session lookup, matching the previous ordering.
func (r Request) Validate() error {
	if r.TvSeason < 0 || r.TvSeason > MaxPosition ||
		r.TvEpisode < 0 || r.TvEpisode > MaxPosition {
		return fmt.Errorf("tv_season and tv_episode must be between 0 and %d", MaxPosition)
	}
	return nil
}

// Result builds a naming.Result from the request fields verbatim (no
// adoption of a stored match).
func (r Request) Result() naming.Result {
	return naming.Result{
		Provider: r.Provider,
		ExtID:    r.ExtID,
		Title:    r.Title,
		Year:     r.Year,
		Poster:   r.Poster,
		IsTV:     r.IsTV,
	}
}

// MatchForDriveAccept resolves the drive-level accept name: the request
// title wins; on an empty title the stored match is adopted wholesale
// (provider, id, year, poster, TV flag) — the frontend's default Accept
// posts an empty body, and dropping Year made the move land in
// "The Mask/" instead of "The Mask (1994)/" (issue #98). Reports false when
// neither is available (the shell answers 400).
func (r Request) MatchForDriveAccept(stored *naming.Result) (naming.Result, bool) {
	if r.Title != "" {
		return r.Result(), true
	}
	if stored != nil && stored.Title != "" {
		res := *stored
		res.ExtID = stored.MatchID()
		return res, true
	}
	return naming.Result{}, false
}

// TitleRequest is the accept-title body: accept one title from a
// multi-title rip rather than the whole rip.
type TitleRequest struct {
	TitleName string         `json:"title_name"` // the title name (from TMDb or original)
	Index     *int           `json:"index,omitempty"`
	Year      int            `json:"year"`
	IsMain    bool           `json:"is_main"`
	TvSeason  int            `json:"tv_season,omitempty"`
	TvEpisode int            `json:"tv_episode,omitempty"`
	Match     *naming.Result `json:"match,omitempty"`
	// Override replaces an existing destination file; without it a
	// collision answers 409 with the colliding path.
	Override bool `json:"override"`
}

// Validate rejects positions outside [0, MaxPosition].
func (r TitleRequest) Validate() error {
	if r.TvSeason < 0 || r.TvSeason > MaxPosition ||
		r.TvEpisode < 0 || r.TvEpisode > MaxPosition {
		return fmt.Errorf("tv_season and tv_episode must be between 0 and %d", MaxPosition)
	}
	return nil
}

// Dirs carries the destination directories snapshotted by the caller at
// request time; a concurrent config PUT must not race the move.
type Dirs struct {
	MoviesDir string
	TVDir     string
}

// Signals carries what the request itself said: the explicit placement
// signals (what the user or the queued request asked for) and the
// move-level Override answer. Everything session-derived — the match, the
// classification, the stored decision, disc identity, the rip dir — is
// read off the record by Execute, never re-encoded here.
type Signals struct {
	IsTV    bool
	Season  int
	Episode int
	// Override replaces existing destination files (the collision
	// question's answer); false makes any collision a CollisionError.
	Override bool
}

// FillLimitError marks a blocked fill-limit check. The shells use it to
// pick their failure surface: the HTTP shell answers 507, the queued
// auto-execute marks the session errored and skips completion bookkeeping.
// Any other error from Execute is a failed move.
type FillLimitError struct{ Err error }

func (e FillLimitError) Error() string { return e.Err.Error() }
func (e FillLimitError) Unwrap() error { return e.Err }

// Outcome reports how a Handle/ExecuteTitle call resolved. It is
// meaningful only when err == nil: a non-nil error is the answer — the
// caller maps it through its own taxonomy (a CollisionError arrives as the
// closed KindCollision with the held paths) — and the outcome carries no
// information on that path. The one Outcome → Reply mapping is ripcycle's
// acceptOutcome (ADR-0009). ExecuteQueued is the exception: its
// completion-side caller reads outcome and error together for bookkeeping
// (ADR-0005).
type Outcome int

const (
	// OutcomeExecuted: the accept ran; result carries the move result when
	// err is nil.
	OutcomeExecuted Outcome = iota
	// OutcomeQueued: the rip is still running; the accept was queued (202).
	OutcomeQueued
	// OutcomeUpdated: the rip was already queued; the queued request was
	// replaced (202).
	OutcomeUpdated
	// OutcomeCollision: destination files already exist and nothing moved;
	// the request is held on the session with the colliding paths until
	// ResolveCollision answers the Override question (409 in the shell).
	OutcomeCollision
	// OutcomeNotQueued: nothing was queued on the session (ExecuteQueued
	// only) — completion bookkeeping proceeds as if no accept was asked.
	OutcomeNotQueued
	// OutcomeBlocked: the fill-limit check refused the move and the
	// session errored inside ExecuteQueued (the queue never stalls on it);
	// the caller skips its completion bookkeeping.
	OutcomeBlocked
	// OutcomeFailed: the move failed for another reason (canceled transfer,
	// move error) with no state change; the queued request was dropped and
	// completion bookkeeping proceeds as if no accept had existed.
	OutcomeFailed
)

// Error sentinels; the sentinel → HTTP status mapping lives in one place,
// respond in internal/api (ADR-0006).
var (
	// ErrNoNamingSuggestion: no naming match to accept with.
	ErrNoNamingSuggestion = errors.New("no naming suggestion available")
	// ErrAlreadyAccepted: this rip already reached the library.
	ErrAlreadyAccepted = errors.New("already accepted")
	// ErrRipFailed: the rip failed, nothing to accept.
	ErrRipFailed = errors.New("rip failed, cannot accept")
	// ErrNoQueuedAccept: nothing queued to undo.
	ErrNoQueuedAccept = errors.New("no queued accept to undo")
	// ErrNoCollision: nothing is held for the session.
	ErrNoCollision = errors.New("no collision to resolve")
	// ErrQuestionPending: the session already advertises one Override
	// question (a parked Collision hold); the colliding accept is refused
	// rather than silently replacing the parked question.
	ErrQuestionPending = errors.New("an Override question is already pending — answer it first")
)
