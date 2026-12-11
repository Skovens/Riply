# ADR-0009: The accept outcome crosses the seam once

- **Status:** Accepted
- **Date:** 2026-12-11

## Context

ADR-0005 gave the accept coordinator typed outcomes, but the mapping from
outcome to command-seam Reply was still re-derived per verb: the five
accept relays in ripcycle (`acceptRip`, `acceptTitle`, `undoAccept`,
`resolveCollision`, `cancelTransfer`) each carried their own
session-lookup → coordinator-call → outcome-switch shape, and the collision
answer was rendered twice — `respondReply`'s Accept case (whole-rip, via a
`Collided` Reply variant) and `respondError`'s `KindCollision` case
(per-title, via `classify`). The same Override question had two bodies
whose messages differed by one character.

Request validation had the same shape: the accept request's
season/episode bounds were checked twice per request — once in the HTTP
handler, once as a "defensive position check" in each verb. Nothing broke
if either copy vanished, so both were ceremony; and a non-HTTP caller that
forgot the check would re-create the `Season -1/` bug class (#98's
sibling) rather than be caught structurally.

`Handle`'s interface was also odd: it returned `OutcomeExecuted` with a
non-nil error for early-state conflicts (no naming suggestion, already
accepted, rip failed, question pending) — outcome and error were
independently decodable, which is the least learnable part of an
interface.

## Decision

- **One outcome → Reply mapping.** `acceptOutcome(outcome, res, err)` in
  ripcycle is the one home where a Coordinator outcome becomes a Reply;
  both accept verbs map through it. The error decides first: any non-nil
  error crosses `classify` untouched.
- **The `Collided` Reply variant dies.** A refused move arrives as a
  `move.CollisionError` on the error side; `classify` folds it to
  `KindCollision` with the held paths and `respondError` renders the one
  `409 + {collision, message}` body for both accept verbs. The unified
  message is `respondError`'s existing one, "Destination file already
  exists — override?" (the frontend branches on the paths, not the
  message).
- **The coordinator's contract is "err decides".** An outcome is
  meaningful only when `err == nil`. `ExecuteQueued` remains the
  documented exception: its completion-side caller reads outcome and error
  together for bookkeeping (ADR-0005's `NotQueued`/`Blocked`/`Failed`).
- **Validation lives on the Command interface.** `Command` gains
  `Validate() error`; `apply` refuses an invalid command before any verb
  runs, pre-classified as the new `KindBadRequest` (400), added to the
  closed taxonomy through ADR-0007's documented path. The handler-side and
  verb-side copies die; the sealed set is validated by construction, and
  every future command must declare its rules (or their absence) to
  compile.

## Consequences

- A new accept outcome or a changed reply shape is read in one place;
  the relays are session lookup, call, shared mapping.
- The collision body is built once; the plural/singular message drift is
  structurally impossible.
- A validation rule change touches the command it belongs to; the mapper
  never learns a command's rules.
- Tests: one Apply-level validation table test replaces the per-endpoint
  HTTP validation tests (the 400 status itself is pinned at the mapper's
  taxonomy table); the collision body is pinned once, asserted from both
  accept verbs' error paths.
