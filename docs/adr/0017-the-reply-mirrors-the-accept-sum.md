# ADR-0017: The reply mirrors the accept sum

- **Status:** Accepted
- **Date:** 2026-12-14

## Context

`ripcycle.Reply` carried the accept outcomes one level above ADR-0013's
sum, and flattened it back into the shape both recent ADRs diagnosed:

- `Moved` had two optional fields — `Result *move.MoveResult` filled by a
  whole-rip accept, `Dest string` filled by a per-title accept — so which
  field meant anything depended on which command produced the reply;
- a declined collision override was encoded as `Moved{Result: nil}`, and
  `respondReply` recovered the meaning with a runtime nil check.

ADR-0013's sum exists precisely so no consumer weighs fields against each
other; the seam above it undid that. ADR-0013 also decided that
`Queued.Updated` is "not a kind of its own" — that flag stays, governed.

## Decision

The reply mirrors the accept sum, one arm per meaning, no optional
fields:

- `Moved{Result}` — an executed whole-rip accept (Accept, or
  ResolveCollision with override);
- `MovedTitle{Dest}` — a per-title accept;
- `Declined{}` — a ResolveCollision override declined; nothing moved.

`Cycle.resolveCollision` maps accept's nil-for-declined into
`Declined{}`; `accept.ResolveCollision`'s nil contract is untouched (the
conversion lives at the one mapping home). Every HTTP body is
byte-identical to before — this changes the reply sum's shape, not the
wire.

## Consequences

- No consumer of a reply performs a nil check or a "which field is set"
  branch; the compiler sees the arms.
- A declined override is a value a test can construct and pin, not a
  convention to remember.
