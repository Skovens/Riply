# ADR-0011: One scan engine owns the Library scan lifecycle

- **Status:** Accepted
- **Date:** 2026-12-11

## Context

"Library scan" was half an HTTP concern. `internal/api/library.go`'s
`handleScanLibrary` carried the scan-spec validation (movies_dir
configured, is a directory), the `Server`-held `scanMu` serialisation,
the async goroutine, the `scanCtx`/`cancelScan` context pair (cancelled
in `Server.Shutdown`), and both `library_scanned`/`library_scan_failed`
event strings; `handleResetLibrary` borrowed the same lock by accident
and published `library_reset` itself. Meanwhile `library.Store.Scan`
mixed three jobs under one store lock: the walk+parse (the slow part —
the README's "a scan briefly delays the drive and library views"
limitation), and the apply transaction. A scan's rule had three homes
and a second lifecycle context sat beside ripcycle's base context.

## Decision

`internal/scan` is the one module owning the Library scan lifecycle
(see GLOSSARY.md, **Library scan**):

- **Start** validates the scan spec (the rule lives in the engine, one
  home), refuses to overlap a running scan or a reset (`ErrBusy`), and
  schedules the scan on its own goroutine under the engine's
  shutdown-cancelled context; completion or failure publishes
  `library_scanned` / `library_scan_failed` (nil-safe, like accept's
  publisher). **Reset** refuses to overlap a running scan by name,
  clears the index, and publishes `library_reset` — the events are the
  engine's, not the shell's.
- **`Store` stays pure storage**: `Scan` splits into `Collect`
  (walk+parse, no store lock) and `ApplyScan` (the transaction, store
  lock held only for it), so the walk runs outside the lock and the
  "scan delays views" limitation shrinks to the tx window. `Store.Scan`
  remains as the Collect+Apply convenience for direct callers (the
  ripcycle test fixtures); its contract is unchanged.
- **The HTTP shell shrinks to decode → engine → respond**: it maps the
  engine's sentinels 1:1 (`ErrNoMoviesDir`/`ErrNotDirectory` → 400,
  `ErrBusy` → 409) with byte-identical bodies, and keeps the
  library-unavailable 503 precheck.
- **The engine is constructed in `cmd/server/main`** — the pure-wiring
  home — with its own shutdown-cancelled context, cancelled right after
  `server.Shutdown` returns; api receives it as a dependency. This
  reverses nothing in ADR-0002 (the rip cycle's construction inside
  `api.New` is a separate, still-open question).
- **One injected seam, two adapters** (the ADR-0004 `DirProbe` and
  accept `fillLimit` pattern): `scan.New`'s `run ScanFn` — nil selects
  the store adapter (`Collect`+`ApplyScan` on the engine context);
  tests inject a stub to hold a scan in flight deterministically.

Not part of the command seam (ADR-0006's scope note stands): the scan
and reset handlers are not `cycle.Apply` verbs and gain no `Reply` —
the engine carries its own small sentinel vocabulary instead.

## Consequences

- A scan's lifecycle rule lands in one place: the engine. A new async
  index operation joins the same mutex; reset refuses overlap by name,
  not by accident.
- The `Server`'s `scanMu`/`scanCtx`/`cancelScan` fields are gone; the
  api package no longer imports `sync`.
- The walk's store-lock hold disappears: readers (drive and library
  views) are delayed only by the apply transaction.
- Behavior is unchanged at the HTTP surface: status codes, bodies, and
  events are byte-identical; `TestLibraryConflictsWithRunningScan`
  re-points from holding `scanMu` to the injected run stub.
