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
  `Partial{Landing, Err}` (H2 — rip dir kept; Err names the failed count)
  · `Canceled{}` (transfer canceled, state rolled back) ·
  `Collision{Err CollisionError}` (refused untouched, paths listed) ·
  `Failed{Err}` (nothing moved, no state change) · `MovedTitle{Result}`
  (the per-title move landed exactly the selected file). `errors.Is/As`
  reaches the sentinels and the typed `CollisionError` through the arms'
  `Err` payloads, so the classifier (ADR-0007) and the hold parking
  (ADR-0009) work unchanged.
- **`MoveResult` is the landing payload**, not a decision: `Source`,
  `Destination`, `MainFile`, `Episodes`. `Success`, `FailedExtras`, and
  `Error` are gone — the arm decides.
- **The arm survives to the verbs** (widened 2026-12-14, same day): the
  move call inside accept's `runTransfer` spine returns the `Outcome`
  itself, and the spine triages the arms — `Canceled` publishes the
  cancel event, `Collision` parks the hold, `Failed`/`Partial` become a
  `moveFailed`. No caller re-derives `Canceled` or `Collision` by probing
  the error; the verbs' closures return the outcome they called for and
  switch on it for their success path. `MoveTitleFile` joins the sum with
  its `MovedTitle` arm (naming mirrors ADR-0017's reply), and
  `MoveTitlesResult` shrinks to the landing payload the same way
  `MoveResult` did. The verbs' `(result, err)` contract above the spine
  (Execute, and the accept Result sum, ADR-0013) is unchanged, as is
  `classify` — probing the sentinels is the classifier's job (ADR-0007).
  `PreviewTitles` is untouched: it reports, it does not decide.
- `Partial.Files` was dropped: no consumer read the list beyond a
  `len()` in one log line, and the count lives in `Partial.Err`'s
  summary. The arm's payload is the landing, not the failure list.

## Consequences

- Partial-failure tests assert one value; the "read the result despite
  the error" rule is gone from the interface.
- A move-outcome change is a move-module change; the Transfer spine is
  the only triage home, and each verb's success switch is the only
  landing decode.
- `ResolveCollision`'s synthetic reply loses its `Success: true` — the
  field no longer exists to set.
