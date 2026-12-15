# MakeMKV is a single-instance resource; info invocations are serialised

Two concurrent `makemkvcon info` runs can cross-read each other's disc: with discs in both drives resolving at once (the startup burst), one drive's card showed the other drive's disc name — MakeMKV does not support concurrent instances (shared memory / message-app slot). We therefore serialise every info-class invocation (availability probe, drive enumeration, disc-info, including a rip's own index resolution) behind one mutex in `internal/rip`, while rip (`mkv`) invocations stay concurrent: serialising those would hold the lock for a whole rip (tens of minutes) and destroy the two-drive pipeline's throughput, which is the product's core requirement. The availability probe stays outside the mutex too: it only greps the version banner, and serialising it would let API handlers block behind a 120s disc-info scan (observed: `/api/view` hung while both drives resolved).

## Considered Options

- One mutex on every invocation (including rips) — rejected: it fully serialises simultaneous rips.
- Serialising only disc-name resolution in the drive event loop — rejected: leaves rip-vs-probe collisions open.

## Consequences

An info probe may wait for another drive's probe to finish (logged at Info when the wait exceeds 500 ms); a probe running while another drive's rip is in flight is still concurrent and was not observed to misbehave.
