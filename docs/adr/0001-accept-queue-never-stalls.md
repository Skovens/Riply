# ADR-0001: The accept queue never stalls

- **Status:** Accepted
- **Date:** 2026-12-09

## Context

Autorip sessions run for hours: discs go in, rips complete, and a queue of
unnamed titles is accepted automatically with zero clicks. When Riply cannot
work out whether a disc is a movie or a TV show — no naming match, no disc
marker, no library history — the queue must still make a decision, because a
stuck queue defeats the entire workflow.

## Decision

The accept queue never waits for user input. The Placement decision
(`internal/placement`) floors every unresolved question: an unknown media
type lands in the Movies folder, an unresolved TV position floors at
season 1 / episode 1. A weak placement is always preferred over a stalled
queue.

The "needs your input" cue on drive cards is informational only — it never
blocks a rip or an accept.

## Consequences

- Content can occasionally land in the wrong folder; undo/accept-tooling and
  the library scan surface it, and the user can move it. This trade is
  deliberate.
- Any future change that makes the auto-accept path block on a missing
  decision contradicts this ADR and must revisit it first.

## Exception: destination collisions hold the Transfer, not the queue

An accept whose destination file already exists never overwrites silently
and never auto-suffixes. The Transfer is held: the Override question
(replace the existing file, or don't accept) stays on the rip's row in the
finished-rips list. The *ripping* queue is unaffected — the next disc rips
immediately — and with Autorip enabled the drive still ejects right after
the rip completes (the rip's files are safely on disk), with the usual
same-disc re-rip guard. Eject-on-completion in this path deliberately
replaces the normal eject-on-accept-success.
