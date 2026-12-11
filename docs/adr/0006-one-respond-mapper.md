# ADR-0006: One mapper owns the (Command, Reply, error) → HTTP response mapping

- **Status:** Accepted
- **Date:** 2026-12-10

> **Amended 2026-12-11 by ADR-0009:** the `Collided` Reply variant and the
> success-side collision body died — a refused move crosses `classify` to
> `respondError`'s one `KindCollision` body for both accept verbs. Command
> validation moved behind `Apply` (the `Command` interface's `Validate`),
> whose refusals arrive pre-classified as `KindBadRequest`; handlers no
> longer run `req.Validate`.

## Context

ADR-0002 gave every HTTP verb one command face (`cycle.Apply`) and a closed
`Reply` union, and ADR-0005 moved the accept coordinator's error taxonomy
into typed outcomes. The last leg of the taxonomy still lived in the
handlers: eleven `Apply` call sites each re-derived the error→status
mapping as its own `errors.Is`/`errors.As` chain, and each rendered its
own success body. The knowledge was fourfold-diffused:

- ripcycle's sentinel comments named status codes ("ErrNoDiscReady → 409"),
  so the taxonomy lived as documentation next to the sentinels;
- `internal/api`'s handlers re-encoded it in code, eight sites
  independently knowing `move.CollisionError` → 409+paths,
  `accept.FillLimitError` → 507, `move.ErrCanceled` → 409, …;
- the mapping had already drifted: `handleUndoAccept`'s `default:` answered
  409 for *any* error (including real internal failures), and
  `handleStartRip` mapped *any* `Apply` error to 409 — an internal
  failure was reported as a state conflict;
- `mapAcceptError` was a partial attempt at one home, but only for
  `handleAccept`, with the shape knowledge of the *success* replies still
  in every handler (the `rep.(ripcycle.Moved).Dest`-style asserts).

An architecture review (2026-12-10, candidate 1) surfaced this as the
strongest remaining deepening candidate.

## Decision

`internal/api`'s `respond` mapper owns the whole
`(Command, Reply, error) → HTTP response` mapping for every `cycle.Apply`
endpoint. A handler's job is decode → `Apply` → `respond(w, cmd, rep, err)`
plus the pre-Apply request-shape work (path parsing, body decoding,
`req.Validate`, `resolveDrive`, the MakeMKV 503 precheck).

- The **error side is command-independent**: one switch over the sentinels
  the ripcycle/accept/move/ripressession seams return, defaulting to
  **500 for anything unmapped**. `ripcycle.ErrShuttingDown` (409) joins the
  switch; the two blanket-409 defaults become real 500s.
- The **success side is per command**: `Reply` variants are shared across
  commands (`Moved` by Accept/AcceptTitle/ResolveCollision, `Done` by
  cancel/undo/eject/cancel-transfer), so the body is keyed on the
  command. Bodies are byte-compatible with the pre-mapper handlers;
  `web/static/app.js` is unchanged (it branches only on
  409-with-`{collision: paths[]}`, the `isCollisionErr` contract, and
  reads the same success shapes).
- `mapAcceptError` is deleted; the sentinel status comments in
  `internal/ripcycle/cycle.go` and `internal/accept/request.go` are
  re-pointed at the mapper (they no longer name status codes, so the
  taxonomy cannot drift between comment and code).
- Scope: the eleven `Apply` endpoints (start, eject, cancel, set-name,
  accept, accept-title, undo-accept, drive-accept, drive-undo-accept,
  resolve-collision, cancel-transfer). `handleSearch`, the
  library/config/paths handlers keep their shapes — no shared taxonomy
  crosses their seams; unifying the success-body shapes is explicitly out
  of scope (it would change the frontend contract).

A table-driven test on `respond` in `internal/api` pins the taxonomy:
each sentinel → status (wrapped and unwrapped), the collision body shape,
the 500-for-unmapped drift regressions, and one row per command's success
body.

## Consequences

- A new failure mode changes one file (`internal/api/mapper.go`); a new
  command adds one `respondReply` case — zero mapping code at the call
  site.
- The error switch must stay command-independent: a per-command status
  table would re-grow eight copies of the taxonomy. Adding a sentinel
  that deserves different statuses per command means reopening this
  decision first.
- Unmapped errors now answer 500 where two handlers answered 409; the
  frontend toasts the error text either way, and the
  409-with-collision contract is untouched.
- HTTP knowledge stays in `internal/api`: ripcycle/accept/move/ripressession
  still know nothing of status codes — they return sentinels and typed
  payloads, completing ADR-0005's "the outcome decides; the error only
  carries detail" on the last leg.
