# ADR-0005: The accept coordinator's interface carries the error taxonomy

> **Amended 2026-12-11 by ADR-0009:** the Outcome → Reply mapping moved to
> one place (ripcycle's `acceptOutcome`), the `Collided` Reply variant died
> (a collision crosses `classify` to the one `KindCollision` body), and the
> contract tightened to "err decides": an outcome is meaningful only when
> `err == nil`. `ExecuteQueued`'s completion-side outcomes below are
> unchanged.

## Context

`ExecuteQueued` returned `(*move.MoveResult, error)` and the rip-completion
goroutine in `internal/ripcycle/pipeline.go` re-derived the coordinator's
error taxonomy with an `errors.As` ladder: `FillLimitError` → skip
completion bookkeeping, `move.CollisionError` → auto-eject + fall through,
everything else → a comment ("no state change") and a silent fall-through.
An unreachable `if !failed && !cancelled` wrapper sat on top (both flags
return earlier), reading as if a held collision could coexist with a
failure. The taxonomy lived in the caller; a move failure that was neither
collision nor fill limit left the session Complete with no diagnostic at
the completion point. `Handle` had the mirror-image shape: it returned a
closed `Outcome` union, but `acceptRip` still `errors.As`-ed the error for
collision before reading the outcome.

## Decision

The closed `Outcome` union extends and the callers switch once:

- `OutcomeNotQueued` — nothing was queued (ExecuteQueued only).
- `OutcomeBlocked` — the fill-limit check refused; the session errored
  inside ExecuteQueued; the caller skips its completion bookkeeping.
- `OutcomeFailed` — canceled transfer or a failed move with no state
  change; the queued request was dropped, completion proceeds.

The outcome decides; the error only carries detail (message, wrapped
cause). `acceptRip` maps `Handle`'s outcome first and keeps a single
`errors.As` only to extract the held paths' payload for the `Collided`
reply — the taxonomy decision keys on `OutcomeCollision`.

Deliberately not widened: `ExecuteTitle`'s per-title pending rows keep
their plain error return (ADR-0003 explicitly scoped them out — different
concept, different failure surface), as do `ResolveCollision` and
`CancelTransfer`.

## Consequences

- The silent fall-through gains a diagnostic: `OutcomeFailed` logs a Warn
  at the completion point ("Queued accept failed; keeping completion
  bookkeeping") — previously only `accept`'s internal logging carried it.
- A canceled Transfer during a queued auto-execute now drops the queued
  request (`OutcomeFailed`), matching ADR-0003's invariant that the
  session never advertises a queued accept it will never execute; it
  previously lingered on the record.
- Per-branch completion behavior is now testable at the `ExecuteQueued`
  seam instead of via whole-run fixtures, though current tests still
  exercise it through the full pipeline.
