# The Ripper seam splits: disc resolution is its own module

`internal/rip` was one `makeMKV` struct behind one 6-method `Ripper` interface, but the implementation carried four concerns: the availability probe (TTL + retry), the single-instance info serialization (ADR-0018), disc resolution (drive enumeration, index mapping, fast name, slow hash — ADR-0019), and the rip process pump + eject. Three of the last ten commits (`4314b9a` cross-drive disc-name reads, `be516c0` info-timeout-after-lock, `1e82a42` fast-name/slow-hash) all re-touched this one 885-line file — fixes cluster where the seam is wrong. The interface also made every consumer and every test fake restate disc-resolution methods nothing outside the resolution path varies on: `internal/ripcycle`'s three test fakes each carried identical `GetDiscName`/`GetDiscHash` stubs.

The seam now splits by the halves' own variance (ADR-0020):

- `Ripper` (unchanged name, shrunk interface): `Rip`, `Eject`, `Version`, `IsAvailable` — the process-starting half.
- `DiscResolver` (new interface): `GetDiscName`, `GetDiscHash` — the info-class reads that answer "what is in this drive".

Both stay in `internal/rip` and share one capture-decorated process runner; `NewMakeMKV(path)` now returns the pair. The ADR-0018 single-instance rule (`infoMu`) moved with the resolution half — it is the only code whose invariant it is (the probe deliberately bypasses it, ADR-0018's own comment). The rip pump reaches the resolver for index mapping through a construction-paired reference. The optional `MinLengthSetter` interface is unchanged.

Consumers: `internal/drive`'s EventLoop takes `ripper` + `resolver` (each nil-guarded — a MakeMKV-less server still runs); `internal/ripcycle` keeps only `Deps.Ripper`, which no longer drags disc reads into its test fakes. The process seam inside `internal/rip` also folded its `(<-chan string, func() error)` pair into one close-means-done channel: `run` now returns a channel of `procEvent` (line events plus exactly one terminal `procDone` carrying the exit status), so the "drain, then wait" ordering rule lives in the exec runner instead of every consumer.

## Considered Options

- Two interfaces, same package, shared runner (chosen) — the resolver owns the one invariant that mattered; test fakes shrink to the methods that vary.
- One wide `Ripper`, split implementation only — rejected: the wide interface is the thing restated three times in test fakes; it is also what forced the availability/rip halves onto every resolver-only consumer.
- Separate packages with an exported lock coordinator — rejected: the lock would become an exported seam to defend; the invariant belongs behind one module.

## Consequences

`cmd/server/main` wires both values out of `NewMakeMKV` and passes each to its consumer; `maybeInstallMakeMKV` returns the pair. Rip cycle code is untouched except that its `Ripper` type silently shrinks. Test fakes in `internal/ripcycle`/`internal/api` drop two stub methods each; the `internal/rip` runner fakes emit `procDone` and close. Future disc-resolution fixes (the cluster of the last three) land in `discResolver` with `infoMu` — one file, one lock, no probe or pump code in the diff.
