package accept

import (
	"riply/internal/move"
)

// Result is the one answer a coordinator verb returns: a sealed sum over
// everything Handle, ExecuteTitle and ExecuteQueued can decide (ADR-0013,
// completing ADR-0005 — the interface carries the whole taxonomy, so no
// caller ever weighs a result against an error; there is no error return).
// Every failure variant carries the underlying error unwrapped-chain intact
// (errors.Is/As still reaches the sentinels and the typed CollisionError /
// FillLimitError payloads), so classify (internal/ripcycle, ADR-0007) and
// the one collision body (ADR-0009) work unchanged.
//
// Callers type-switch once:
//   - ripcycle's acceptOutcome maps the success-shaped variants to Replies
//     and hands every failure variant's Err to the classifier;
//   - the completion side (pipeline) reads Blocked as "skip the
//     completion bookkeeping" — a rule the compiler now sees, not a
//     comment it memorizes.
type Result interface{ isAcceptResult() }

// Queued: the rip is still running; the request was queued (202). Updated
// marks the replacement of an already-queued request — a distinction the
// reply's message reads, not a kind of its own.
type Queued struct{ Updated bool }

// Moved: the whole-rip accept ran; the files are in the library.
type Moved struct{ Result *move.MoveResult }

// MovedTitles: the per-title accept ran; the title file is in the library.
type MovedTitles struct{ Result *move.MoveTitlesResult }

// Held: the destination already exists; the Collision hold parked on the
// session with the Override question (409-class at the seam). Err is the
// move.CollisionError (or the record's ErrQuestionPending when the park
// was refused — the hold invariant is the record's, ADR-0010).
type Held struct{ Err error }

// Blocked: the fill-limit check refused the move and the session errored
// inside ExecuteQueued (the queue never stalls on it); the completion-side
// caller skips its bookkeeping. Err is the FillLimitError.
type Blocked struct{ Err error }

// Failed: the move failed with no state change — canceled transfer, a
// fill-limited title move (the row stays retriable), or a plain move
// error. The queued request was dropped and completion bookkeeping
// proceeds as if no accept had existed.
type Failed struct{ Err error }

// Refused: the command itself could not run — no naming suggestion, the
// rip already accepted or failed, a parked question owns the session, or
// the title was not found. Err is the sentinel (or typed record error).
type Refused struct{ Err error }

// NotQueued: ExecuteQueued only — nothing was queued (or a parked Override
// question outranked auto-execution); completion bookkeeping proceeds as
// if no accept was asked. Never crosses the reply seam.
type NotQueued struct{}

func (Queued) isAcceptResult()      {}
func (Moved) isAcceptResult()       {}
func (MovedTitles) isAcceptResult() {}
func (Held) isAcceptResult()        {}
func (Blocked) isAcceptResult()     {}
func (Failed) isAcceptResult()      {}
func (Refused) isAcceptResult()     {}
func (NotQueued) isAcceptResult()   {}

// ErrOf returns the error a failure-shaped result carries; ok is false for
// the success-shaped variants. The reply seam uses it to hand every
// failure to the classifier in one place instead of a per-variant switch.
func ErrOf(r Result) (err error, ok bool) {
	switch v := r.(type) {
	case Held:
		return v.Err, true
	case Blocked:
		return v.Err, true
	case Failed:
		return v.Err, true
	case Refused:
		return v.Err, true
	}
	return nil, false
}
