# ADR-0014: The drive scanner owns its transitions

- **Status:** Accepted
- **Date:** 2026-12-13

## Context

The drive scanner's event-loop side was already disciplined: `BeginLoading`
refuses while ripping, `CommitReady` is a generation CAS, `SetDiscHash`
drops stale resolves — every write named after the invariant it enforces
(ADR-0002's M5/M6). But the rip side reached around all of it with one raw
mutator, `Scanner.UpdateState(path, state, discName)`:

- Five production call sites in `ripcycle` passed raw enum values
  (`pipeline.go` ×4: Ripping/Error/Ready/Complete; `eject.go`: NoDisc for
  the API eject). The eject-during-rip drop rule (M5) and the
  "NoDisc clears presence" rule lived inside `UpdateState` and were
  invisible to any caller reading the interface — one caller, one raw
  mutator is a hypothetical seam, not a real one.
- The rip-end mapping (failed → Error, canceled → Ready, complete →
  Complete) was re-encoded at each completion branch.
- Tests seeded "drive ready with a named disc" through the same raw
  setter, so the only honest seeding interface (`CommitReady`) went
  unexercised and the M5 rules were pinned only by tests that poked the
  store directly.

## Decision

The scanner owns the rip lifecycle's transitions; ripcycle never writes a
raw state.

- **Named intents, one write.** `MarkRipping(path, discName)`,
  `MarkRipEnded(path, outcome, discName)` with a closed
  `RipOutcome ∈ {Failed, Canceled, Complete}` (scanner maps Failed →
  Error, Canceled → Ready, Complete → Complete), and `MarkEjected(path)`
  (NoDisc, presence and name wiped) for the Eject command and the
  auto-eject path. `updateState` is their single unexported write and
  keeps the M5 guard: no Complete/Ready lands on a drive whose disc is
  gone.
- **`UpdateState` is deleted.** No caller — production or test — can set
  an arbitrary state. Tests that seeded a ready drive now call
  `CommitReady(path, discName, InsertGeneration(path))`, the interface
  the production resolve path already uses.
- **Wire unchanged.** Drive states and their JSON remain as before; only
  the write-side interface narrowed.

## Consequences

- The eject-during-rip drop rules are pinned on the named transitions
  (`TestMarkRipEndedCompleteDroppedWhenNoDisc`,
  `TestMarkEjectedThenLateRipEndedDropped`), not on a free-form setter —
  a reader of the interface now sees them.
- ripcycle's completion branches shrank to one call each; a future
  rip-side transition inherits the rules automatically.
- Re-introducing a raw setter requires an export decision visible in
  review — the discipline can no longer erode quietly.
- Honors ADR-0002's "drive states are strict transitions" more strictly,
  the same way ADR-0003 tightened named intents on the record.
