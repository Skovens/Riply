# ADR-0016: The Move module answers with one typed sum

- **Status:** Accepted
- **Date:** 2026-12-14
- **Supersedes:** the frozen outcome list in ADR-0015 ("the accept verbs
  keep … `*move.MoveResult | move.CollisionError | ErrCanceled`") — that
  list described the seam as it stood, not as an argument for it.

## Context

`move.Move` returned `(*MoveResult, error)` with a dual-channel partial
failure: a partial move returned `result ≠ nil` **and** a non-nil error,
`MoveResult.Success` duplicated the error's existence, and
`FailedExtras`/`Error` were only readable beside the error. The caller
(accept's `executeLocked`) had to read both channels and know the
exception ("result is non-nil despite the error, but only for partial
failures"). Three error modes crossed the same return —
`CollisionError`, `ErrCanceled`, and a plain string error for partial —
while the interface advertised two.

ADR-0013 diagnosed and killed exactly this shape one layer up ("the
union's meaning was conditional on a second return value — an interface
as complex as its implementation"); move was the same pattern surviving
below the seam the ADR fixed. The H2/N1 partial-failure rule (failed
files stay in the kept rip dir) was real behavior worth keeping — it was
the channel shape that was shallow.

## Decision

- **One sealed sum, no error return.** `move.Outcome` is the whole answer
  `Move` (movie and TV arms alike) returns. Callers type-switch once; no
  caller weighs a result against an error.
- **Arms:** `Moved{Landing}` (everything landed, rip dir removed) ·
  `Partial{Landing, Files, Err}` (H2 — failed basenames listed, rip dir
  kept) · `Canceled{}` (transfer canceled, state rolled back) ·
  `Collision{Err CollisionError}` (refused untouched, paths listed) ·
  `Failed{Err}` (nothing moved, no state change). `errors.Is/As` reaches
  the sentinels and the typed `CollisionError` through the arms' `Err`
  payloads, so the classifier (ADR-0007) and the hold parking (ADR-0009)
  work unchanged.
- **`MoveResult` is the landing payload**, not a decision: `Source`,
  `Destination`, `MainFile`, `Episodes`. `Success`, `FailedExtras`, and
  `Error` are gone — the arm decides, the partial's `Files` list replaces
  the count.
- **Scope is move-only.** The accept coordinator keeps its
  `(result, err)` contract (ADR-0013's sum sits above it): `executeLocked`
  adapts the arms back across the seam in one switch — `Partial` carries
  its error to `runTransfer`'s triage, `Canceled` maps to
  `move.ErrCanceled` — so the classify paths, the `Failed{Err}` arm of
  `ExecuteQueued`, and every HTTP reply are observably unchanged.
  `MoveTitleFile` and `PreviewTitles` are untouched: a single-file move
  has no partial arm to model.

## Consequences

- Partial-failure tests assert one value; the "read the result despite
  the error" rule is gone from the interface.
- A move-outcome change is a move-module change; accept's adapter switch
  is the only place that maps arms to the older contract.
- `ResolveCollision`'s synthetic reply loses its `Success: true` — the
  field no longer exists to set.
