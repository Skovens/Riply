# Invalidation travels on the event

The Display policy hand-maintained a `refresh` list per event type — client-side knowledge duplicating what only the publisher can know, and the split rotted: `rip_accepted` was published correctly but its row forgot the library view, leaving landed titles invisible until a manual refresh. We decided every refetching event carries `views` — the client's own view names the publisher invalidated — and the Store refetches exactly what an event names; the policy table keeps only display decisions (toast level, overlay clears, library settle). We chose the client's view names over a server-side resource vocabulary because Riply has exactly one client and the wire golden pins the shape either way; a resource-to-view indirection would buy layering we cannot cash.

## Considered options

- Per-event refresh tables in `policy.js` (the previous shape) — rejected: the client guessed what the publisher knew, and the guess rotted silently.
- Server-owned resource names ("drives", "rips", "library") mapped to views client-side — rejected for a one-client system: an indirection with no second consumer.
- Per-command client refetch exceptions — rejected with ADR-0021; all three were deleted.
- A slow client-side resync poll — rejected as the mechanism: it masks missing invalidation instead of making it declarable; overlays (`rip_progress`, `transfer_progress`) never carry views — they patch slots at byte pace and do not invalidate.
