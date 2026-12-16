# The disc hash is removed; duplicate detection is name-based only

The disc fingerprint (SHA-256 over the disc's TINFO title metadata, ADR-0019) is removed. Its background title scan held the single-instance info mutex (ADR-0018) for up to 120 s after every `drive_ready`, and a rip pressed during that window queued its own drive-index enumeration behind the scan — minutes of dead "Preparing" time. Scheduling the scan off the card's critical path had moved the cost onto the rip's; cancellation would have fixed the symptom, but the underlying trade was worse: the scan cost minutes of the one resource (makemkvcon) every other feature competes for, to power a warning-only toast.

What is deleted: `Ripper`'s `GetDiscHash`, the TINFO hash parser, the drive event loop's background scan (`settleDiscHash`, `NoticeHash`), the scanner's `DiscHash` state and wire field, the hash branch of the duplicate warning, and `library.HashMatches`. The duplicate warning survives on its name-based path only (`RipMatches`), which was already the fallback for discs the scan never reached. The SQLite `disc_hash` column and its v2 migration remain (history is never destructively migrated); new entries simply leave it empty. Identically-named sibling discs — the box-set case the hash existed to discriminate — can no longer be told apart; the name check warns on every sibling or none, and that is accepted.

## Considered Options

- Remove the hash (chosen) — the rip is never behind a scan; the module tree shrinks by one fingerprint mechanism; duplicate detection degrades to name-based.
- Rips preempt hash scans — rejected: keeps a minutes-long scan alive for a warning-only toast, and reintroduces the wait whenever scans restart.
- A cheap partial fingerprint (raw bytes, head/tail) — rejected: MakeMKV emits TINFO only after its own full title scan, so "partial" yields nothing; byte-level fingerprints on optical media are slow and non-deterministic under drive read-ahead, and would replace a stored fingerprint the library index already holds.

## Consequences

Pressing Rip shows the Preparing stage for ~one enumeration (~1.6 s) instead of up to two minutes behind a scan. `rip_duplicate` warnings fire on the name-based check only; generic disc names ("DVD_VIDEO") are skipped by design (`naming.Searchable`). Existing library rows keep their `disc_hash` values but nothing reads them. ADR-0019 is superseded: the "name fast, hash late" split has no second half anymore.
