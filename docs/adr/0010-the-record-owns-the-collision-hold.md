# ADR-0010: The record owns the Collision hold

- **Status:** Accepted
- **Date:** 2026-12-11

## Context

ADR-0003 named the queued-accept intents on the rip session record, but
the Collision hold still lived half in the coordinator:

- `PendingAccept` did two jobs — queued request and parked hold — told
  apart only by a non-empty `TitleName`; `ResolveCollision` branched on
  exactly that.
- "At most one Override question per session" was enforced in the accept
  module (`holdCollision`'s snapshot-then-write under the accept lock),
  while the question itself rendered from the record's `Snapshot`.
- `ResolveCollision` popped the request (`TakeHeldRequest` /
  `TakeQueuedRequest`) before re-running the verb and cleared the question
  only on success or cancel — a re-run that failed any other way left the
  Override question rendered with no request behind it, and answering it
  later answered `ErrNoCollision` (409).
- `ExecuteQueued` peeked, executed, and committed in three record calls
  (`PeekQueuedRequest` — which silently deleted a matchless request, a
  side effect its name hid; `CommitQueued`; `DropQueuedRequest` on
  failure), and `Execute`'s success path cleared a collision that could
  not exist (Execute never runs with a hold parked).

## Decision

The record owns the queue/hold state machine; the accept coordinator
sequences verbs, never hold invariants:

- **Two slots, two types.** `pendingAccept`/`collision` split into
  `queued *QueuedRequest` (match + TV position captured at queue time) and
  `hold *Hold` (the parked request + title reference + the colliding
  `Paths` that are the question). A hold's kind is its type, not an
  inferred `TitleName`.
- **The one-question invariant is a record invariant.** `Hold(h) error`
  refuses with `ErrQuestionPending` (now a rippressession sentinel — the
  accept package's copy moved) while a question is parked, checked and
  written atomically under the record's own lock. `holdCollision` keeps
  only the SSE publish.
- **The question never outlives its request.** `TakeHold` pops the hold
  (request + question) atomically; `DeclineHold` drops both and returns
  the held title's row to pending in the same locked operation.
  `ResolveCollision` no longer threads pop-then-clear recovery paths — a
  failed override re-run leaves no question behind; a fresh accept
  re-asks cleanly.
- **Take-first queued execution.** `ExecuteQueued` pops the queued request
  up front (`TakeQueuedRequest` already adopts the match — the
  "authoritative at execution time" contract), so `PeekQueuedRequest` and
  `CommitQueued` die; success needs nothing more, and blocked/failed
  outcomes leave the request simply gone. A parked Override question still
  outranks auto-execution (the hold is in its own slot now, so the deferral
  check reads the hold, not an overloaded request slot).
- **Kill list:** `PeekQueuedRequest`, `CommitQueued`, `HoldCollision`,
  `TakeHeldRequest`, `ClearCollision`, `DropQueuedRequest` (renamed
  `ClearQueued`, one caller). Nine queue/hold verbs became six:
  `QueueRequest`, `TakeQueuedRequest`, `ClearQueued`, `CancelQueued`,
  `Hold`, `TakeHold`, `DeclineHold`.
- **Wire unchanged.** `Snapshot.pending_accept` keeps its shape (the
  queued request carries the same JSON fields) and is byte-compatible;
  `Snapshot.collision` is served from the hold slot. During a hold the
  `pending_accept` field is now empty where it previously mirrored the
  held request — the frontend reads nothing from that field, so nothing
  visible changes.

## Consequences

- The hold lifecycle (park → second hold refused → take → decline resets
  the title row) is testable at the record: one lifecycle test in
  rippressession replaces assertions that previously required the
  accept/transfer integration dance.
- A failed override re-run clears the question instead of lingering
  (the UX wart above); the user re-accepts and gets a fresh question if
  still colliding.
- The queued request's match is adopted at pop time, before the move —
  fixing a latent inconsistency where a rename between queue and execute
  moved files under the new match while the commit re-adopted the old one.
- ADR-0003's "named intents, not setter counts" is honored more strictly:
  the verbs that remain are the ones with invariants.
