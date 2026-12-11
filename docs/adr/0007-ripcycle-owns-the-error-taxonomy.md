# ADR-0007: ripcycle owns the error taxonomy at the command seam

- **Status:** Accepted
- **Date:** 2026-12-11

## Context

ADR-0006 gave every HTTP verb one mapper (`internal/api/respond`) and
closed the **Reply** side of the command seam, but the error side stayed
open: `respondError` matched sentinels from four packages (`ripcycle`,
`ripressession`, `accept`, `move`) plus two typed payload extractions
(`move.CollisionError` → 409 + collision body, `accept.FillLimitError`
→ 507). The vocabulary a caller of `Apply` had to know was therefore the
union of four packages' error exports, and adding an error mode in
`accept` or `move` meant editing the producer *and* the HTTP mapper — two
seams for one fact. The same collision payload was converted twice:
`acceptRip` `errors.As`-ed `move.CollisionError` to produce the
`Collided{Paths}` reply, and `respondError` did it again on the error
path (the title-accept collision path).

## Decision

`ripcycle` owns the taxonomy. One classification, at the one command
face: `Apply` wraps its verb dispatch and folds every error through
`classify` (`taxonomy.go`) into a closed error type:

- `Error{Kind, Err, Paths}` — `Kind` is a closed string set
  (`not_found` / `conflict` / `no_suggestion` / `collision` /
  `fill_limit` / `internal`); `Err` only carries detail (ADR-0005's
  rule carried across the seam); `Paths` is non-nil only for
  `KindCollision`. `Unwrap` keeps the chain, so `errors.Is` against an
  underlying sentinel still works; `Error()` returns the detail's
  message, so HTTP text stays byte-identical.
- `classify` is the **one home** for the sentinel vocabulary: the
  former respond-side list (order preserved — sentinel groups first,
  then typed payload checks, so no status drifts) moved into it.
  Adding an error mode means teaching this switch; the HTTP mapper
  never learns a new package's words.
- `respondError` maps `Kind → status` only and imports nothing but
  `ripcycle`. An unclassified error reaching the mapper answers 500
  (its only remaining default).

The double collision extraction collapses to one: `acceptRip` keeps its
single `errors.As` where the *reply* is produced (`Collided{Paths}` on
the success path); the error path carries `KindCollision` with `Paths`
already extracted by `classify`.

## Consequences

- A caller of `Apply` must know one vocabulary, not four packages'.
- Non-command callers (ripcycle's own pipeline, `accept`'s internals)
  are untouched: they still see raw sentinels from the coordinator.
- The classification order is behavior, not implementation: it is pinned
  by `TestClassifySentinelIsOrder`.
- Taxonomy pinned at both homes: sentinel→Kind folding in
  `internal/ripcycle/taxonomy_test.go`, Kind→status in
  `internal/api/mapper_test.go`.
