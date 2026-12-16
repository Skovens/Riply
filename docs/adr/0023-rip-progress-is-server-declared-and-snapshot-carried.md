# Rip progress is server-declared and snapshot-carried

During a rip, the drive card's percent lived only in the live `rip_progress` SSE overlay: a page reload wiped every bar (the overlay is the only writer, no SSE replay exists), and whichever rip still emitted repopulated the cards — reported as "the 99% moved to the other drive". A failed or cancelled rip left a zombie RIPPING card because its terminal event carried no view invalidation, and the analysis phase showed a 0% bar with no stage narrative, indistinguishable from "stuck".

Progress is now server-owned state, declared in two directions at once. The View snapshot carries each active rip's latest progress, so a refresh rebuilds every bar; progress events update that state live, keyed on `rip_id` (the same keying domain as the transfer events). The rip phase vocabulary is server-declared — Preparing (drive-index resolution, including waiting behind another disc's info run), Analyzing (MakeMKV's title scan, indeterminate, can take minutes with no bytes written), Saving (real percent, speed, ETA) — and the first event publishes at rip start, so the stage line appears within seconds of the click. Terminal events (`rip_failed`, `rip_cancelled`) invalidate `main` like `rip_complete` does, so a dead rip's card flips immediately.

## Considered Options

- Overlay-only progress (the incumbent) — rejected: percent had no home in any snapshot, so reload wiped it and the surviving rip's events repopulated the wrong-looking card.
- Frontend-estimated stages — rejected: the server knows the phase; a renderer never re-derives a server decision.
- Snapshot-only, no live events — rejected: percent would update at refetch cadence, not at rip cadence.

## Consequences

The wire contract, its committed golden (`web/static/riply/test/wire.json`), and the phase strings change together (`scanning` → `analyzing`). Every consumer of drive-card progress reads the snapshot-carried field instead of assuming a progress event arrived. Concurrent `makemkvcon` rips stay concurrent (ADR-0018); the Preparing stage may honestly report "waiting for disc info" while another drive's info run holds the serialisation mutex.
