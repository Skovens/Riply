package ripcycle

import (
	"errors"

	"riply/internal/accept"
	"riply/internal/move"
	rs "riply/internal/ripressession"
)

// ErrorKind is the closed set of outcomes the command seam can report.
// It is the vocabulary a caller of Apply must know — one set of words for
// the whole Rip cycle, not one per underlying package (ADR-0007).
type ErrorKind string

const (
	KindNotFound     ErrorKind = "not_found"     // unknown rip or title
	KindConflict     ErrorKind = "conflict"      // state conflict (409-class)
	KindNoSuggestion ErrorKind = "no_suggestion" // nothing nameable to accept
	KindBadRequest   ErrorKind = "bad_request"   // the command's own validation refused the request (ADR-0009)
	KindCollision    ErrorKind = "collision"     // destination file(s) exist; Paths carries them
	KindFillLimit    ErrorKind = "fill_limit"    // a fill-limit check refused the move
	KindUnavailable  ErrorKind = "unavailable"   // no MakeMKV backend, or its probe failed
	KindInternal     ErrorKind = "internal"      // anything else
)

// Error is the closed error the command seam returns (ADR-0007). Kind
// decides; Err only carries detail (ADR-0005's rule, carried across the
// seam). Unwrap keeps the chain, so errors.Is against an underlying
// sentinel still works for callers that want the detail.
type Error struct {
	Kind  ErrorKind
	Err   error    // detail; nil message falls back to the kind name
	Paths []string // collision payload; non-nil only for KindCollision
}

func (e *Error) Error() string {
	if e.Err != nil {
		return e.Err.Error()
	}
	return string(e.Kind)
}

func (e *Error) Unwrap() error { return e.Err }

// rs aliases riply/internal/ripressession deliberately: under the local
// dev jail the bare package name fails to bind in newly created files
// (go1.26.0 and go1.27.4 alike — see PR #151 notes); an explicit short
// alias is semantically identical and compiles everywhere.
//
// classify folds the underlying seams' sentinels into the closed taxonomy.
// It is the one home for the error vocabulary (ADR-0007): adding an error
// mode means teaching this switch — the HTTP mapper never learns a new
// package's words. The order mirrors the former respond-side mapping
// (sentinel groups first, then typed payload checks) so no status drifts.
func classify(err error) error {
	if err == nil {
		return nil
	}
	// A pre-classified error crosses unchanged: the seam's own construction
	// sites (apply's command validation, ADR-0009) build closed Error
	// values, and the taxonomy is already closed on them. classify folds
	// the underlying seams' words only.
	var te *Error
	if errors.As(err, &te) {
		return te
	}
	switch {
	case errors.Is(err, ErrNotFound),
		errors.Is(err, rs.ErrTitleIndex),
		errors.Is(err, rs.ErrTitleNotFound):
		return &Error{Kind: KindNotFound, Err: err}

	case errors.Is(err, ErrNoDiscReady),
		errors.Is(err, ErrNotRetractable),
		errors.Is(err, ErrRipNotActive),
		errors.Is(err, ErrShuttingDown),
		errors.Is(err, accept.ErrAlreadyAccepted),
		errors.Is(err, accept.ErrRipFailed),
		errors.Is(err, accept.ErrNoCollision),
		errors.Is(err, accept.ErrNoQueuedAccept),
		errors.Is(err, rs.ErrQuestionPending),
		errors.Is(err, move.ErrCanceled):
		return &Error{Kind: KindConflict, Err: err}

	case errors.Is(err, ErrNoSuggestion),
		errors.Is(err, accept.ErrNoNamingSuggestion):
		return &Error{Kind: KindNoSuggestion, Err: err}

	case errors.Is(err, ErrRipperUnavailable):
		return &Error{Kind: KindUnavailable, Err: err}
	}

	var ce move.CollisionError
	if errors.As(err, &ce) {
		return &Error{Kind: KindCollision, Err: err, Paths: ce.Paths}
	}
	var fle accept.FillLimitError
	if errors.As(err, &fle) {
		return &Error{Kind: KindFillLimit, Err: err}
	}
	return &Error{Kind: KindInternal, Err: err}
}
