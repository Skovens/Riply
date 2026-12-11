# ADR-0003: The rip session record exposes named queued-accept intents, not setter counts

> **Amended 2026-12-11 by ADR-0010:** the Collision hold moved into the
> record as its own slot and type (`Hold`), the one-question invariant is
> a record invariant (`Hold` refuses `ErrQuestionPending`), and the
> question never outlives its request (`TakeHold`/`DeclineHold` pop both
> atomically). The queued-accept intents below are unchanged in intent;
> the verb set shrank to the ones with invariants.

## Context

The Queued accept / Override choreography was encoded procedurally across
`internal/accept` and `internal/ripcycle`: nine 1:1 mutators on the rip
session record (`QueueAccept`, `UpdateQueuedAccept`, `TakeQueuedAccept`,
`PeekPendingAccept`, `SetPending`, `SetCollision`, `ClearCollision`,
`ClearPendingAccept`, `UndoQueuedAccept`) composed differently on four
entry paths (`Handle`, `ExecuteQueued`, `ExecuteTitle`,
`ResolveCollision`), each composition carrying part of the invariant *"the
session never advertises a queued accept it will never execute"* — the
silent drop lived as a side effect of the pop methods, known only through
caller discipline. Candidate 2 of the architecture review set out to
collapse these mutators, with a sketched target of "2–3 record methods"
(e.g. a `HoldCollision` / `SettleHold(outcome)` shape). Candidate 3
(ADR-candidate: the sealed record) had deliberately frozen the 1:1 method
surface until candidate 2 decided.

## Decision

The record exposes **named intent methods**, and the acceptance bar is
"no caller composes field setters" — not method count:

- `QueueAccept(pa)` — one upsert: store + flip to Queued, or replace the
  request when already Queued (absorbs `UpdateQueuedAccept`; its two
  callers were the Ripping-state queue and the Queued-state update).
- `HoldCollision(pa, paths)` — the Collision hold (see GLOSSARY.md), the
  sole writer of the `pendingAccept` + `collision` pair, used by both the
  explicit accept on a complete session (fresh request) and the queued
  auto-execute (the already-stored peeked request; re-storing is a no-op).
- `CommitQueued(pa)` — the success outcome: adopt the queued request's
  match, drop the request, clear the hold.
- `DropQueuedRequest` — the non-state-changing drop (supersede / failed
  move / declined Override).
- `TakeQueuedRequest` / `PeekQueuedRequest` — pop and peek with an
  explicit `dropped` report; the silent-drop behavior is unchanged, only
  no longer silent in the API, and logged at both drop sites.
- `CancelQueued` — the state-reverting cancel (was `UndoQueuedAccept`).
- `ClearCollision` stays public: a one-field op fired at four distinct
  Override outcomes; it is not part of the composed-invariant problem.

Held state stays derivable (no new session state, nothing observable
changes): the pair is written only by `HoldCollision` and cleared only by
named outcomes, so the three-place derivability can no longer diverge.
Error mappings (`FillLimitError` → `sess.Fail`, `move.CollisionError` →
hold) stay in `internal/accept` — the record never learns `move`/`accept`
error types; the shared bookkeeping mapping is expressed as "each outcome
calls its one intent method". `ExecuteTitle`'s per-title pending rows are
a different concept with a different failure surface and are explicitly
out of scope.

## Consequences

- The record carries ~8 intents rather than the sketched 2–3. Forcing the
  count would need a `SettleHold(outcome)` enum or callback that
  re-encodes `accept`'s flow control inside the record — a mini state
  machine in the wrong module; rejected after walking all four entry
  paths against their verified call sites.
- The invariant is enforced by construction instead of discipline: a
  future caller cannot compose `SetPending`-style setters into a variant
  choreography, because they no longer exist.
- Behavior is unchanged: `TestAcceptTVOverrideMatrix`,
  `TestEntryPathsAreAbsolute`, `TestAcceptMoveFailureRecordsNothing` and
  the record's pinned pop/cancel tests pass untouched except for the
  renamed names and the new `dropped` flag assertions.
- Sealing the record (candidate 3) and this change complete together: the
  sealed field set is closed, and this ADR fixes the method surface that
  operates on it. A future change to either revisits this decision.
