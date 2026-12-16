> **Superseded by ADR-0025** — the disc hash (and with it the background title scan) was removed entirely; the duplicate check is name-based only.
# The disc name resolves fast; the disc hash settles late

The old disc resolution made the drive card wait on the disc fingerprint: `GetDiscInfo` ran up to five full `info disc:N` title scans (120 s cap each) hunting the TINFO triples the hash is computed from, serialised behind the single-instance info mutex (ADR-0018). Measured on real hardware, one `info` title scan takes ~2 minutes and never finished within that budget on a region-mismatched disc — so a freshly inserted disc sat on "Reading disc…" for minutes, and two discs inserted together serialised into double-digit minutes. The disc name itself, though, is available in seconds: the `info disc:9999` enumeration (which drive-index resolution already ran) prints every drive's DRV line — disc name included — without scanning any title, in ~1.6 s.

The name and the hash answer different questions at different costs, so they now have their own seams. `Ripper.GetDiscName` resolves the raw name from one enumeration run; `Ripper.GetDiscHash` runs one full title scan (no retry loop) and is scheduled by the drive event loop in the background, after `CommitReady` and `drive_ready`. The hash settles through `SetDiscHash` (generation-guarded, so an eject or hotswap during the scan drops it) and reaches the application as a new `NoticeHash` hook notice — the duplicate check's one home, replacing the old at-ready warning and running exactly once per resolved disc, still gated on the drive's Auto-Sequence toggle.

## Considered Options

- Fast enumeration name, background hash settle (chosen) — the card is ready in seconds; the scan's minutes are nobody's critical path.
- Early-exit the full `info` run once the DRV name is seen — rejected: the same run is still needed for the hash, so the scan happens anyway; splitting the seams is simpler than a streaming two-phase parse.
- Keep one `GetDiscInfo` and shorten its timeout — rejected: the hash is the point of the run; a shorter timeout just loses it.

## Consequences

The duplicate warning fires when the hash settles (up to ~a minute after the card is ready) rather than at ready, and falls back to the name-based check when a scan yields no TINFO. An autorip that starts before the hash settles checks duplicates by name, and the settled hash still lands for later rips. Info-class invocations remain serialised (ADR-0018): the enumeration's ~1.6 s hold is negligible, and the background scan holds the mutex for its full duration — a rip's own index resolution may wait behind it, logged as before.
