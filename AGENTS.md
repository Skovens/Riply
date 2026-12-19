# Riply — Agentic Coding Guidelines

> Read `README.md` for project overview, architecture, API reference, and limitations.

## Tech Stack

- **Go 1.26+** with `net/http` standard library only
- `github.com/BurntSushi/toml` v1.6.0 — TOML config
- Vanilla HTML + CSS + JS — no frontend framework, no build step; native ES modules embedded into the binary with `embed`
- MakeMKV external binary (`makemkvcon`) via `os/exec`
- Drive state is in-memory; completed rips (disc name, TMDb match, season/episode) persist alongside scanned files in the SQLite library index (`modernc.org/sqlite`, pure Go) at `$XDG_CONFIG_HOME/riply/library.db` and drive Auto-Sequence across restarts

## Debugging

**Preferred agent workflow:** drive Delve through the DAP debugger at `xd://debug` (Oh My Pi's single-tool DAP surface). This presents program state directly in Go — breakpoints, stepped execution, variable inspection, expression evaluation — without relying on log tailing first.

Project adapter config lives in `.omp/dap.json`; it pins the `dlv` adapter and sets Riply-friendly launch/attach defaults.

- Install Delve: `go install github.com/go-delve/delve/cmd/dlv@latest`
- Only one DAP root session can exist at a time. Start a new one only after terminating the old (`{ "action": "terminate" }`) or killing the process.
- Launch `riply` under the debugger (`./cmd/server` is a package directory, so Delve uses `mode: "debug"`):
  ```json
  { "action": "launch", "adapter": "dlv", "program": "./cmd/server", "timeout": 120 }
  ```
  (The first launch builds the binary; use `timeout: 120` or longer so the request doesn't time out.)
- Attach to an already-running `riply` process:
  ```json
  { "action": "attach", "adapter": "dlv", "pid": <PID> }
  ```
- Typical inspection flow once stopped:
  1. `set_breakpoint` — `file` + `line` (or `function`)
  2. `continue`
  3. `stack_trace` / `threads`
  4. `scopes` for a frame, then `variables` for a scope
  5. `evaluate` arbitrary Go expressions in the stopped context
- Other useful actions: `step_over`, `step_in`, `step_out`, `pause`, `remove_breakpoint`, `output` (cached stdout/stderr), `terminate`.

When logs are still useful, use `RIPLY_DEBUG=1` for per-line DEBUG output.

**Bare `[build failed]` / `FAIL ... [build failed]` with no error text:** parts of the home directory are deliberately mounted read-only (the OMP jail — this is intentional, not a bug), so the Go build cache (`~/.cache/go-build`) can be unwritable and cache-miss builds die silently. Workaround, standing as long as the jail exists: run with `GOCACHE=/tmp/gocache` (or another writable path). If a build failure shows real text, this is not the cause.

Two more jail hazards, both silent:

- **In-place edits (`sed -i`, `perl -pi`) can fail to apply** while reporting success. Reach for full-file rewrites (`cat > file`) or the file-edit tool, and audit with `git diff` before committing.
- **When tool observations self-contradict** (a grep disagrees with a byte count, a build disagrees with file contents that read fine), suspect the environment first: verify with count-based primitives (`wc -c`, `od`, `cmp`) instead of a single grep, time-box the diagnosis to a handful of probes, and prefer a verified workaround (an explicit import alias, a rewritten file) over a completed diagnosis. Example: freshly created files may fail to bind a bare package name — an explicit alias (`rs "riply/internal/ripressession"`) sidesteps it; see the note in `internal/ripcycle/taxonomy.go` and PR #151.

Manual Delve fallback (for humans or non-DAP shells):
- Launch: `dlv debug ./cmd/server`
- Attach: `dlv attach <PID>`
- Headless DAP server: `dlv dap --listen=127.0.0.1:40000` (then attach remotely)
- Helper script: `scripts/debug.sh {launch|attach|headless}`

## Module Layout

See `README.md` for the full architecture diagram. Key modules:

| Module | Purpose |
|--------|---------|
| `internal/config` | TOML loading, defaults |
| `internal/drive` | Drive scanning, state machine |
| `internal/rip` | MakeMKV implementation |
| `internal/naming` | TMDb HTTP client (rate-limited) |
| `internal/placement` | The Placement decision: kind (movie/TV) + season/episode, one trust order |
| `internal/move` | File organization |
| `internal/sse` | Event broadcast |
| `internal/metrics` | Atomic counters |
| `internal/library` | SQLite library history, scan, next-up |
| `web/static/riply` | The frontend module: Store (frontend), Display policy, command catalog, pure renderers, transport adapters — see the Frontend section |

## Coding Conventions

### Error Handling
- Always check errors from `os/exec`, `os.ReadFile`, and HTTP calls
- Return descriptive errors: `fmt.Errorf("failed to eject drive %d: %w", idx, err)`
- Never use `panic` — the server should stay running even if one drive fails

### HTTP Handlers (`internal/api/`)
- Use `http.NewServeMux()` with Go 1.22+ pattern matching
- **Never** introduce chi, gorilla, or any HTTP framework beyond stdlib
- Check `ripper == nil || !ripper.IsAvailable()` before any MakeMKV operation
- Return 503 when MakeMKV is unavailable, 400 for bad input, 404 for missing resources
- Parse request bodies with `json.NewDecoder(r.Body).Decode(&body)`
- Write responses with `writeJSON(w, data)` helper

### SSE Events (`internal/sse/`)
- Always publish via `sseMgr.Publish(Event{...})` — never write directly to channels
- Event types: `drive_loading`, `drive_ready`, `drive_ejected`, `rip_progress`, `rip_complete`, `rip_failed`, `rip_cancelled`, `rip_accepted`, `rip_duplicate`, `naming_started`, `naming_match`, `naming_failed`, `drive_accepted`, `library_scanned`, `library_scan_failed`, `library_reset`, `shutdown`, `transfer_progress`, `transfer_canceled`, `accept_collision`
- The `transfer_*` and `accept_collision` events are emitted by the accept coordinator (`internal/accept`); they key on `rip_id`, not drive
- The `naming_*` events and `rip_duplicate` are emitted by `internal/ripcycle` (`disc.go`)
- `drive_ejected` has two publish homes — the drive event loop's physical-eject leg and the ripcycle eject mutation (`ejectDrive`) — both via `sse.DriveEjected(path)`; a Riply eject publishes once at the mutation site and the scanner's ejected-by-us fact (`MarkEjected`/`TakeEjectedByUs`) keeps the poller's echo silent
- Include `Progress` struct with `Title`, `Percent`, `SpeedMBPS` for progress events

### Drive State Machine (`internal/drive/`)
- Only use defined states: `NoDisc`, `Loading`, `Ready`, `Ripping`, `Complete`, `Error`
- State transitions must be strict — no skipping states
- Drive detection polls every 2s, probing `CDROM_DRIVE_STATUS` via ioctl with a sysfs fallback (`internal/drive/poller.go`)

### MakeMKV Integration (`internal/rip/`)
- Always check `IsAvailable()` before any MakeMKV operation
- Use `makemkvcon -r` (robot mode) for structured output parsing
- Parse `PRGV:` for progress, `MSG:5017` for title completion, `MSG:5011` for rip complete
- Ripping runs in a background goroutine with progress streamed via SSE
- Handle `makemkvcon` exit codes gracefully — don't crash the server
- Diagnostics switches: `RIPLY_DEBUG=1` (per-line DEBUG logs with `file:line`) and `RIPLY_MAKEMKV_LOG=<path>` (raw robot-mode capture appended to a file)

### Config (`internal/config/`)
- Config lives at `$XDG_CONFIG_HOME/riply/config.toml` (default `~/.config/riply/config.toml`), auto-created on first run
- Use `config.Load()` which falls back to defaults — never panic on missing config
- Config is saved to disk via `config.Save()` — changes persist across restarts; `http_host`, `http_port` and `makemkv_path` only take effect on restart
- `tmdb_api_key` is optional — auto-naming is disabled if empty

### Frontend (`web/`)
- Vanilla HTML + CSS + JS only — no framework, no runtime dependency, no build step; native ES modules are the module system (`web/static/package.json` sets `type: module` so `node --test` runs the suite untranspiled)
- The module is deep on purpose: `store.js` (the Store (frontend) — the one synchronous state machine; state changes only via snapshot fetches, SSE events, command replies), `policy.js` (the Display policy table — one row per SSE event type; `sse.AllTypes()` pins the vocabulary), `commands.js` (the one home for intent → HTTP request; no renderer knows a URL), `render.js` (pure state → HTML strings), `ui.js` (the DOM shell: rendering, one delegated `[data-cmd]` click/change listener, toasts, banners), `adapters/sse.js` (the only file naming `fetch`/`EventSource`), `adapters/fixture.js` (the test adapter)
- **Never write `innerHTML` outside `render.js`/`ui.js`, never re-derive a server decision in a renderer, never add a `window.*` handler** — buttons carry `data-cmd` attributes and the store dispatches
- Wire contract: `internal/api/wire_contract_test.go` renders `web/static/riply/test/wire.json` (committed golden); the JS test `test/wire.test.mjs` asserts both sides parse exactly those keys — regenerate with `RIPLY_UPDATE_WIRE_GOLDEN=1 go test ./internal/api -run TestWireContract` and update the JS tests in the same PR
- Tests: `node --test web/static/riply/test/*.test.mjs` (part of `scripts/check.sh`); store tests are fully synchronous — no DOM, no timers, no browser
- `GET /api/view` is the composite read (drives + rips + status) — the frontend's atomic snapshot; don't reintroduce per-section racing fetches for the main surfaces
- Dark theme using CSS custom properties; SSE connection via `EventSource` to `/events` with reconnect backoff and shutdown recovery poll (lives in `adapters/sse.js`)

## Git Workflow

- **One branch + one PR per feature or fix.** Before starting work, create a branch: `git switch -c feat/<topic>` or `fix/<topic>` (never commit directly to `main`).
- The PR is the review surface: CI (build + vet + `go test -race`) gates the change before it reaches `main`, and the PR serves as permanent history for what changed and why.
- **CI must pass before a task is done.** Before pushing, run locally exactly what CI runs: `scripts/check.sh` — the single home for the green-check recipe (build, vet, coverage-floor test, `go test -race`, coverage floor); CI and the release pipeline both run it. After pushing, watch the run (`gh pr checks <N> --watch`) and fix any failure before reporting completion — a red run means the task is not finished. Never merge on a failing check.
- Do not switch branches with uncommitted changes in the tree — commit or ask first; a switch would yank files out from under an in-progress session.
- Push and open the PR with `gh pr create` once the change is verified; merge via PR, never by pushing to `main` directly.
- **Branch hygiene: a merged branch is a dead branch.** After a PR merges (whether merged locally or via the API), delete both sides — `git branch -d <branch>` locally and `git push origin --delete <branch>` remotely (or merge with `gh pr merge --delete-branch`). Before deleting, confirm the branch is fully merged (`git branch -r --merged origin/main`); never delete unmerged work. A repo cluttered with merged `feat/*`/`fix/*` branches hides which work is actually in flight.

## Verification Philosophy

This is a 1-person team — verify on real hardware with real discs. `.github/workflows/ci.yml` runs build + vet + `go test -race` on every push/PR; there are no Dockerfiles.

- **`go test ./...` must pass** before considering a change done (`internal/api`, `internal/naming`, `internal/rip`)
- **Verify correctness by reading log output** — use `logger.Info` at key decision points
- **For complex state machines** (drive states, rip lifecycle), add log statements at each state transition
- **If a bug is found**, the fix should include a new log statement that would have caught it
- When adding new features, include `logger.Info` calls that demonstrate the feature working
## When Unsure, Log First
- **Never guess** — if you're uncertain about a code path, state, or data value, add a log statement to verify it before writing code
- Add `logger.Debug`/`logger.Info` at decision points, function entry/exit, and state transitions to gather evidence (`RIPLY_DEBUG=1` enables the DEBUG lines)
- If you find yourself making assumptions about what the code does, instrument it first, then act on the logs
- This prevents circular guessing loops and saves time

## Testing Hygiene

- **Always kill old riply instances before starting new ones** — check with `ps aux | grep riply`, then `kill <PID>`
- **Use a consistent startup pattern**: `pkill -f "./riply" 2>/dev/null; ./riply > /tmp/riply.log 2>&1 &`
- **Never leave riply running in the background** after testing — it holds the port and can cause stale state
- **Check for lingering processes** if the server won't start or responds with old behavior

Example:
```go
logger.Info("Drive discovered", "path", event.Path)
logger.Debug("classifyRip", "type", mediaType, "median_mb", medianMB)
```

## Anti-Patterns to Avoid

- **Don't add new CI configs or Dockerfiles** — the existing GitHub Actions workflow (build + vet + `go test -race`) covers CI; Docker is out of scope
- **TV handling already exists** (`IsTV`, `SeasonNumber`/`EpisodeNumber`, `Season N/` paths) and must keep working; new TV-specific features are out of scope
- **Don't introduce dependencies beyond `BurntSushi/toml` and `modernc.org/sqlite`**
- **Don't add databases beyond the library history** — drive state stays in memory, completed rips persist as `library` rows via `internal/library`, and no second history table is introduced
- **Don't use `fmt.Printf` or the stdlib `log` package** — use `riply/internal/logger` (`logger.Info`/`Debug`/`Warn`/`Error`) for timestamped, structured logs
- **Don't block the HTTP handler goroutine** — use `go` for long-running operations

## Versioning

- The version is tag-driven: `internal/version/version.go` declares `var Version = "0.0.1-dev"`, overridden at release build time by GoReleaser ldflags (`-X riply/internal/version.Version={{.Version}}`) with the git tag. A plain `go build` reports the dev default.
- **Do not change the default in `internal/version/version.go`** (or add a `version` subcommand/CI-driven bump) unless explicitly asked to by the user.
- Tags follow Semantic Versioning (semver.org): MAJOR.MINOR.PATCH — MINOR for features, PATCH for fixes, MAJOR only for breaking changes; `0.x` makes no stability promise; `-rc.N` for release candidates.
- Tags are release events: merging PRs to `main` does not bump the version.

## Cross-References

- **Known limitations**: See `README.md` — do not re-list here
- **API endpoints**: See `README.md` — do not duplicate tables here
- **Configuration fields**: See `README.md` — do not re-document here
- **Architecture**: See `README.md` — do not duplicate diagrams here

## Agent skills

### Issue tracker

Issues live in GitHub Issues for `Skovens/Riply`, driven by the `gh` CLI. See `docs/agents/issue-tracker.md`.

### Triage labels

Five canonical triage roles, default label strings (`needs-triage`, `needs-info`, `ready-for-agent`, `ready-for-human`, `wontfix`). See `docs/agents/triage-labels.md`.

### Domain docs

Single-context: `GLOSSARY.md` at repo root, ADRs in `docs/adr/`. See `docs/agents/domain.md`.

### Asking the user

- **Every clarifying question goes through the platform's interactive question tool — never a plain-text question in chat.** In omp this is the `ask` tool; in other harnesses use their equivalent structured/form prompt. If a question exists, it gets a form, not prose.
- If you catch yourself typing a question as prose in chat, stop and convert it to the question tool instead.
- Do not ask questions a tool call (file read, grep, `gh`) can answer; look it up first.
