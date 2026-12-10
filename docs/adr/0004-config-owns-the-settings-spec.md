# ADR-0004: config owns the settings spec

## Context

After the ripcycle extraction (ADR-0002) the settings surface was the most
diffused concept left in the repo. `internal/config` was a shallow data
holder — a bare struct plus `Load`/`Save` — while `internal/api`'s
`handlePutConfig` (~230 lines) carried the whole settings spec: inline
validation of a `map[string]interface{}` (port range, dir writability,
provider shapes, metadata orders), the legacy `tmdb_api_key` →
`[providers.tmdb]` mapping, key-scrubbing for responses, persistence, and
propagation to the live `naming.Chain` and ripper (`MinLengthSetter`). The
GET handler re-derived the key-scrubbing, and the server mutex +
`ripcycle` snapshot accessor re-derived config's locking. A new config
field's rule had three homes and had to be found in a handler.

## Decision

`internal/config` deepens into a `config.Store` module — one interface,
the whole settings spec behind it:

- `Config()` — coherent copy under the store lock (replaces the server
  mutex for every config read).
- `Scrubbed()` — the wire shape: provider API keys blanked (GET response
  and PUT response share it).
- `Apply(updates map[string]any) (Propagations, error)` — validates every
  key up front (all-or-nothing), expands `~` and probes directories, then
  mutates under the store lock. Returns a closed `Propagations` struct
  (`ProviderKeysChanged []string`, `OrdersChanged bool`,
  `MinTitleLengthChanged bool`).
- `Save()` — the store owns the config file path.

The handler becomes: decode → `Apply` → propagate → `Save` → respond.
It applies `Propagations` to the live `naming.Chain` (`SetAPIKey` per
changed provider name, `SetOrders` with the store's current orders) and
the ripper's `MinLengthSetter`, then maps `Save` failure to the existing
500 ("saved in memory but not to disk").

Deliberately **not** moved into config: knowledge of the consumers.
`config` stays ignorant of `naming` and `rip` — one adapter at a seam is a
hypothetical seam, and a `Propagator` interface would re-encode two
one-method consumers' flow control inside config. The directory
writability probe is injected at construction (`DirProbe`): config owns
the *rule* ("dirs must be usable"), api supplies the *mechanism*
(`realCheckDirWritable`, still the tests' seam).

`ripcycle.Snapshot` is untouched: api's accessor becomes a thin adapter
over `store.Config()`. The rip decision-input struct stays narrower than
config's schema, per ADR-0002's drive/command/read seams.

## Consequences

- Tests re-point: the HTTP validation scenarios in
  `internal/api/config_validate_test.go` move to table tests on
  `Store.Apply` in `internal/config`; a handful of handler smoke tests
  (decode, persist, propagation) stay in `internal/api`.
- A metadata PUT that sends only one of `movies`/`tv` now propagates the
  store's *current* order for both (the handler previously passed a nil
  list for the absent side to `SetOrders`).
- Tests that seeded state by writing `s.cfg` fields now seed through the
  store or through the PUT interface itself.
- A future config field's rule lands in one place: `Apply`.
