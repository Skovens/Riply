# ADR-0002: One ripcycle module owns the Rip cycle

## Context

`internal/api`'s `Server` grew into a ~2,000-line god module: the rip
lifecycle (session registry, a 250-line completion goroutine), the drive
naming-position store (three bare maps with hand-rolled locks), autorip
gating, eject choreography and shutdown bookkeeping all lived inside the
HTTP server, reachable only by reaching under its interface — 14 test
files did exactly that. An architecture review surfaced three interface
designs for a dedicated module; they converged on three entry points and
were merged into one hybrid.

## Decision

`internal/ripcycle` is the one deep module owning the whole **Rip cycle**
(see GLOSSARY.md): disc-ready → name → rip → classify → place → queued
accept → drive freed. Its interface:

- **One drive seam**: `drive.DiscHooks` collapses to a single
  `Disc(DiscNotice) DiscPlan` method. `internal/drive` owns the
  `DiscNotice`/`DiscPlan` types and reports facts only; ripcycle decides
  what happens next (naming position store, auto-naming search, duplicate
  warning, autorip gating).
- **One command seam**: `Apply(ctx, Command) (Reply, error)` with a sealed
  command set and a closed `Reply` union (`Started`/`Queued`/`Moved`/
  `Collided`/`Done`). HTTP handlers decode, call, and map outcomes — they
  hold no rip state.
- **One read seam**: `View(ctx)` returns the enriched drive-card and
  rip-row projections (canonical match, accepted name, media type,
  next-up/suggest, needs-input; rip rows newest-first minus accepted).
- **One shutdown**: `Shutdown(ctx)` does the whole graceful stop (refuse
  new rips → cancel base context → shutdown SSE → close SSE connections →
  bounded wait → remove empty partial-rip dirs).

Config is read through an injected snapshot accessor at every decision
point, so a concurrent config PUT never races a move. `internal/accept`
stays a separate module ripcycle calls — it was deliberately built as its
own module (ADR-0001's exception lives there) and is not absorbed.

## Consequences

- No handler or hook may touch the session registry or the naming
  position store directly; tests seed state through ripcycle's own
  package, not by reaching under its interface.
- Deleting ripcycle would regrow ~12 handler backends, six drive hooks
  and the completion pipeline at their call sites — the module earns its
  keep (deletion test).
- Auto-eject after accept is internal to ripcycle; the accept
  coordinator's `afterAccept` seam disappears.
- Typed rip progress variants (replacing `rip.RipProgress`'s stringly
  `Status`) were considered and deferred: that change touches the same
  completion goroutine and deserves its own pass.
