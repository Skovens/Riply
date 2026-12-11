# ADR-0008: internal/rip owns the MakeMKV process seam

- **Status:** Accepted
- **Date:** 2026-12-11

## Context

`internal/rip` exposed MakeMKV's wire format as its interface: `RipProgress`
was a 15-field struct carrying the raw robot-mode vocabulary — a `Status`
string with the literal values `"ripping"`/`"phase"`/`"subphase"`/`"prgv"`/
`"saving"`/`"title_saved"`/… plus `Current`/`Max`/`Saved`/`Failed` fields
that existed only so the tracker could read its own parse back. That
vocabulary flowed verbatim into `ripcycle`'s pipeline (a string switch on
`p.Status`) and the `sse.Progress` projection. Meanwhile every makemkvcon
invocation — availability probe, drive enumeration, disc info, rip — called
`exec.CommandContext` directly, so the process-lifecycle half (start
failures, exit codes, output tails) was testable only through fake shell
scripts posing as the binary.

An architecture review (2026-12-11) surfaced this as the strongest
deepening candidate: the module with the most hidden behaviour behind the
widest interface.

## Decision

Two changes in one branch:

1. **A one-method process seam inside `internal/rip`**
   (`internal/rip/exec.go`): `runner.run(ctx, args) (lines <-chan string,
   wait func() error, error)`. Every makemkvcon invocation goes through it;
   the adapter owns stdout/stderr merging and line splitting
   (`scanRobotLines`, the 1 MiB oversized-line guard). Eject is a separate
   one-shot binary (`eject`) and stays plain exec.

2. **A narrowed public vocabulary** (`internal/rip/makemkv.go`): `Rip`
   returns a channel of the closed `Event` union — `Progress` (the nine
   fields the rip row renders, with `RipPhase` as a typed
   Scanning/Saving value) and `Failed{Message}`. A channel close with no
   `Failed` means the rip process ended; ripcycle's session completion
   bookkeeping decides the outcome, as before. The `Status` string switch,
   the dead `Complete` event (its only real consumer ignored it), and the
   `Saved`/`Failed`/`Current`/`Max` fields are gone; parsing now produces
   the internal `robotEvent`, which never leaves the package.

Test doubles: a Go `fakeRunner` scripts lines, exit codes and start
failures (argv asserted directly); a small set of fake-shell-script tests
remains as the real-exec-adapter coverage. The `Ripper` interface itself is
unchanged — that is the ripper-swap seam and already has two adapters
(production `makeMKV`, the `ripcycle`/`api` test fakes).

## Consequences

- MakeMKV's wire format stops being public: a consumer of `Rip` needs the
  nine Progress fields and the two event kinds, not the robot protocol.
- Process failure modes (start errors, non-zero exits, output tails) are
  test data, not shell scripts; the argv contract is asserted in Go.
- One behaviour moved: the `RipPhase` value "complete" no longer appears on
  the wire (it rode only on the dropped `Complete` event); the frontend
  keys on "scanning" only, and the wire golden carries "saving".
- `sse.Progress` and the wire contract are untouched.
