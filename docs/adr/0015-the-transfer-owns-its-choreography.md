# 0015 — The Transfer owns its choreography; the running Transfer is a record slot

Date: 2026-12-14 · Status: accepted

## Context

A **Transfer** (GLOSSARY) was one concept with no module: its byte mechanics
(staging, copy-vs-rename, rollback, collision staging) lived in
`internal/move`, while its runtime identity — the cancel handle, the
per-session registry, the speed computation between reports, the
`transfer_progress` publication — lived on the accept coordinator
(`Coordinator.transfers map[*rs.Session]*transferHandle`). Understanding or
testing "what the user sees and can cancel during a Transfer" required
bouncing across the two plus the `runTransfer` closure spine, and the test
surface was an accept verb rather than the Transfer.

## Decision

The Transfer becomes a module of its own, at `internal/move` (which already
owned the bytes):

- `move.StartTransfer(ctx, publisher) → *Transfer` — the cancel identity,
  byte bookkeeping, per-MiB cadence, and speed math live behind the
  interface; `move.Options` carries `Transfer *Transfer` instead of raw
  `Progress`/`Canceled` controls, and gains no `sse` dependency (the
  publisher is a plain func the accept coordinator adapts to SSE events).
- The running Transfer's handle is a typed slot on the rip session record
  (`ripressession.TransferHandle`, stamped by `SetTransfer`, cleared when
  the move returns), mirroring the Collision hold (ADR-0010). The
  coordinator's runtime registry is deleted; `POST /cancel-transfer`
  reaches the handle through the record.
- The accept verbs keep what is theirs: the fill-limit gate, the canceled
  triage, the hold parking, and the ADR-0013 outcome sum, unchanged.
  (The move-side half of that list — `*move.MoveResult |
  move.CollisionError | ErrCanceled` — is superseded by ADR-0016: the
  move module answers with its own typed sum.)
- Tests use real temp dirs; no fake-filesystem adapter exists (one adapter
  = a hypothetical seam).

## Consequences

- A Transfer bug (speed display, cancel mid-copy, rollback) is a
  `internal/move` bug; the accept coordinator holds no transfer
  bookkeeping.
- The record's slot is the one cancel path; a Transfer that already ended
  makes cancel a safe no-op, with no registry to go stale.
- The publisher conversion (`move.Progress` → `sse.Progress`) is the only
  wire-facing code left outside the module.
