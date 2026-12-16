# Every UI-visible state change publishes at the mutation site

Live pages went stale whenever a state mutation forgot to publish: the manual rip start, queue-time accept, the undo paths, and `rip_accepted` not refreshing the library each left the browser showing old state until a manual refresh, patched one by one with client-side refetch exceptions in `commands.js`. We decided the rule is part of the mutating module's interface: the module that performs the mutation publishes the event describing it (the Rip cycle publishes `rip_started`; the Accept coordinator publishes `accept_queued`/`accept_undone` at queue and undo), and the frontend Display policy adds exactly one row per event type. The Scanner still publishes nothing itself: its disc-fact events (`drive_loading`/`drive_ready`/`drive_ejected`) are published by the event loop, where publish timing is tied to name resolution (ADR-0019), not to the raw state write.

## Considered options

- Blanket-publish on the scanner's single state write — rejected: it would mistime `drive_ready` (the card must not announce before the disc name resolves) and double-publish with the event loop's existing disc-fact events.
- A client-side slow resync poll (heartbeat refetch of main/library) — rejected as the primary mechanism: it masks missing publishes instead of making them impossible; it remains a possible safety net, not the rule.
- Per-command client refetch exceptions — rejected: they scattered refresh knowledge across `commands.js` and silently expired as server state moved on (all three were deleted with this decision).
