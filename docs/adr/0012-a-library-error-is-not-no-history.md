# ADR-0012: A library error is not "no history"

- **Status:** Accepted
- **Date:** 2026-12-12

## Context

`Store.NextUp` and `Store.LastRip` swallowed every query error into
`ok=false`. At the placement seam that made a broken database
indistinguishable from an empty history, so the never-stall floor
(ADR-0001) turned an infrastructure failure into a wrong Season-1
answer — silently, on every `/api/view` poll. `NextUp` also loaded the
whole non-missing TV table and filtered in Go, paying a full-table scan
per drive card per poll; `LastRip` swallowed its scan error the same
way.

## Decision

The seam reports the failure; the floor never changes:

- `NextUp` returns `(season, episode, ok, err)` and `LastRip` returns
  `(LastRip, ok, err)`. **A non-nil err is an infrastructure failure,
  not "no history"** — ADR-0005's "err decides" carried to the read
  seam. Every consumer treats `err` exactly as `ok=false`: fill floors,
  Suggest/NextUp report not-ok. ADR-0001 holds; the queue never stalls.
  The difference is observability: the store logs the fault (`Warn` at
  the failed query — one home, the module that knows why), and callers
  stay silent.
- `placement.Filler` carries the same contract (`…, ok bool, err
  error`); its doc comment states the rule, and `errFiller` pins it:
  fill floors at S1E1, the suggestion shapes report not-ok.
- **The SQL is a prefilter only**: by provider-id equality (provider
  compatible) or by title as an escaped `LIKE` substring — never a
  full-table load. The exact match decision stays in Go (`EqualFold`),
  so Unicode title matching is preserved bit for bit; a row without a
  provider id still matches by title even when the caller carries one,
  and `LIKE` wildcards in titles match literally. `seriesNext` and the
  per-series derivations are untouched.

## Consequences

- A broken database is visible in the logs at the failed query instead
  of surfacing as silently wrong placements. The per-poll `Warn` while
  the database is down is accepted — it is the fault's signal, and the
  poll interval is the frontend's, not the store's.
- `/api/view` stops paying a full TV-table load per drive card; the
  README's scan-related view delay limitation is unaffected.
- Tests: `TestLibraryErrorFloorsNeverStalls` (placement), the
  prefilter edges in `internal/library` (wildcards literal,
  provider-id precedence, title fallback for rows without ids), and
  the existing `TestNextUp*`/`TestLastRip` assertions re-pointed to the
  four/three-value returns.
- This refines, not reopens, ADR-0001: the never-stall decision is
  unchanged; only its silence is.
