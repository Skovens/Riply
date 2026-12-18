# The MakeMKV drive index is resolved or the operation fails — never guessed

The `/dev/srN` suffix was used as a fallback when MakeMKV's drive enumeration
(`info disc:9999`) failed or did not list the device (L4). The suffix is
MakeMKV's *enumeration order*, not a contract, and a guessed index opens
whatever physical drive happens to sit at that position.

Real-hardware evidence (2026-12-18): two concurrent rips — Dragon 2 on
`/dev/sr1`, Green Book on `/dev/sr0`. Green Book's index resolution ran while
the sr1 rip was already in flight; its enumeration did not yield a usable
listing, so the resolver fell back to the suffix (`sr0` → index 0) and both
`makemkvcon` processes launched with `disc:0`, both holding `/dev/sg1` open.
The sr0 disc was never read (2 MB of total device reads over 14 minutes), the
sr1 rip was slowed by the contention, and both drive cards showed RIPPING.
Disc condition was irrelevant — the fallback had simply picked the wrong
drive. Two fixes followed:

1. The enumeration propagates its invocation error (it previously returned a
   failed run's output as a successful, possibly empty listing).
2. `entryForDevice`/`resolveDriveIndex` return an error when the enumeration
   fails or does not list the device, and `Rip` fails the rip with a visible
   `Failed` event naming the device and the cause. No index is ever guessed.

Retrying the enumeration under contention was rejected: a rip in flight lasts
tens of minutes, so a transient-looking failure is not transient, and a wrong
index is far worse than a refused one. `GetDiscName` keeps its
unknown-name-on-failure behavior ("Unknown disc"): no physical action depends
on the name, so a failed enumeration there is not escalated.
