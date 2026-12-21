# Glossary

## Retract (a tray)

Closing a tray that an Eject opened. The offer exists only while the tray Riply's own eject left open is still out — it is planted by an eject of Riply's (manual or the auto-eject after an accept) and ends when the disc returns or a successful Retract closes the tray again. A hardware eject the user performed themselves offers no Retract, and a Retract is refused where no eject of ours is outstanding. The same card control is the toggle's two halves: Eject opens, Retract closes. A disc that comes back with the retracted tray is a fresh disc to the cycle: its naming position stays cleared and the re-analyze runs. Contrast **Eject** (the opening half, which also cancels a rip and clears the drive) and the **Naming position** (what the disc's return drops).

## Armed (auto-rip)

A drive whose **Rip cycle** will start automatically on the next inserted disc: the Autorip plan is on for that drive and a manual Rip was pressed on it. Arming is per drive, in-memory, set by a manual rip and cleared by **Abort** — the same button that cancels the active rip — or by turning the Autorip plan off.

## Rip cycle

Everything that happens between "a disc is ready in a drive" and "the rip's files are in the library or the user answered the last question on its row": naming the disc, ripping with live progress, the classification and placement decisions, the drive being freed the moment the rip finishes writing (including auto-eject), and the queued accept, which runs in the background after the drive is freed. One module owns the whole cycle; the drive event loop reports disc facts to it and the HTTP handlers send it user decisions, but neither re-implements any of its rules. Contrast with **Accept (a rip)** (the move-into-library state machine it calls, not part of the cycle module) and **Rip session (record)** (the per-rip record it owns many of).

## Existing (title)

A media file found on disk (in `movies_dir` / `tv_shows_dir`) by a library scan that Riply never ripped itself. Stored as a library entry with source "scan". Contrast with **Ripped (title)**.

## Ripped (title)

A title that entered the library because Riply ripped the disc and moved the output file. Stored as a library entry with source "rip". Contrast with **Existing (title)**.

## Missing (entry)

A library entry whose `output_path` file no longer exists on disk at scan time. The entry is kept, flagged missing.

## Accept (a rip)

Moving a completed rip's files into the library under a chosen naming match. The moved files are recorded as Ripped (title) entries. A drive-level accept happens before or without a rip and only fixes the naming position; the Accept itself always happens on a rip that has finished writing.

## Transfer

The copy phase of an Accept: when the rip's working folder and the library live on different disks, each file's bytes are copied across (slow, shows live progress on the rip's row); when they share a disk, the Transfer is an instant rename and no progress is shown.

## Override (a Transfer)

The answer to the collision question: a Transfer whose destination file already exists never overwrites silently. A manual accept asks (Override — replace the existing file, or Don't accept — nothing moves, the question stays on the rip's row); a Queued accept holds the question there while the ripping queue moves on. Canceling a Transfer removes everything it placed in the library so a re-accept starts from zero.

## Active (rip)

The rip occupying a drive: state ripping, queued, or complete-but-unaccepted. An accepted rip no longer occupies the drive, so it is never active; neither is an errored or cancelled one. One policy, one home: `ripcycle.activeSession` owns the drive→session link (oldest when two sessions compete), `View` stamps it into the read projection (id, state, and the match's title/year/poster/provider), and every command routes through it — nothing downstream re-derives it. Consumers: drive-card rendering, the accept shortcut, search seeding, and the abort/undo buttons. Contrast **Rip cycle** (the whole lifecycle the active rip sits inside) and **Rip session (record)** (the record the link reads).

## Collision hold

The state where an Accept request is stored on the rip session together with the colliding destination paths, awaiting the Override answer, which stays on the rip's row. The ripping queue moves on; nothing moves and nothing is recorded. Answered Decline (nothing moves, the request is dropped) or Override (the held request executes with replace). Contrast **Override (a Transfer)** (the answer) and **Queued accept** (the request a hold may carry).

Every accept path holds the same way — the whole-rip accept and the per-title accept alike (a per-title hold carries the title reference, and its Decline returns the title row to pending). The session advertises at most one Override question: while a hold is parked, a further colliding accept — full-rip or per-title — is refused, never silently replaced. The hold lives in the record as its own typed slot (`ripressession.Hold`, ADR-0010): the one-question invariant and the "question never outlives its request" rule are record invariants, so a failed Override re-run leaves no question behind.

## Queued accept

An Accept recorded while the rip is still running. It is held on the rip session and executed automatically once the rip completes, using the match and TV position recorded at queue time.

## Rip session (record)

The in-memory record of one rip, from start through accept: what is ripping, its progress, its naming match, its per-title list, and any Queued accept. Lives in `internal/ripressession`; the record guards itself — every mutation goes through a method that takes the record's own lock. The Accept state machine around it lives in `internal/accept`.

## Placement decision

The one answer to "is this a movie or a TV show, and at which season/episode does it land?" — movie or TV, season, episode. Resolved once per rip at rip completion and stored on the rip session record; an explicit request signal from a later accept re-resolves it through the same trust order and the stored answer is replaced. Lives in `internal/placement`. One trust order, applied everywhere: an explicit request signal wins over the naming match, the naming match is authoritative over the episode estimate, the estimate over the raw file-size guess, the library history fills in what is missing, and everything floors at season 1 / episode 1. A guess of "unknown" is honest (unidentifiable content) and floors to the movie layout; the accept queue never stalls on it. Contrast the raw **file-size guess** (`placement.Classify`): a single-episode disc fools it into "movie", which is why the guess is an input, never the answer.

## Episode estimate (cluster)

The disc's own answer to "how many episodes are on me, and which are extras?": the titles' sizes are clustered — the byte-dominant group of similar-sized titles (each within ±25% of the group's reference) counts as the episodes, everything else is an extra. Byte-dominance, not relative-to-largest, because MakeMKV lists a whole-disc "everything" title larger than any single episode: measured on Firefly disc 1, the episode group (3×8.4 GB) outweighs the joined title (18.2 GB) while a movie feature still outweighs its small extras. A cluster of 2 or more means TV; a cluster of 1 falls back to the other signals (naming match, request, library history) because a single-episode disc is indistinguishable from a movie by size. One rule, two sources: the disc's title sizes from the pre-rip title scan (the Search modal's count pre-fill — requested on opening the modal for a TV disc, minutes-class, dies with the disc) and the ripped output's file sizes (the accept queue's estimate). It replaces the old file-size guess as the size signal in the Placement decision's trust order, sits below the naming match, and is only ever a pre-fill: the count stays editable, the user owns the answer. One rule, one home: every consumer — the count, the move's episode/extras split — goes through the same partition; nothing re-derives the cluster (the move once consumed a stale relative-to-largest copy and would have filed the joined title as an episode). Contrast the old **file-size guess** (median-based, one-or-two-similar look like a movie) and the **Anchor (first episode)** (the position the estimate's sequence starts from).

## Anchor (first episode)

The season and first episode number the user gives a TV disc, from which the whole sequence follows: ascending title index (t00, t01, …) maps to first episode, first+1, …. Set in the Search modal at the pick — the modal is the one anchor intake, TV-only, for a provider pick or the manual escape alike, drive or rip mode — and confirmed after the rip in the accept queue, where the resolved sequence is shown and editable. The drive card never edits an anchor: it prints the stored one as a display-only line, and re-opening Search re-seeds the stored anchor for editing (the modal-only discipline ADR-0024 fixed for the manual name). One anchor per rip, in-memory on the rip session record — a server restart loses it and the accept queue re-asks from the Episode estimate. Mid-sequence collisions hold per episode: episodes before a colliding one move, the colliding one raises the existing Override question, the rest continue after it. Contrast the **Suggestion disposition** (where the library thinks the disc continues — only the anchor's pre-fill) and the **Placement decision** (the final per-rip answer the anchor re-resolves).

## Media-type preview

The drive card's movie/TV label for the disc's current naming match: `placement.KindFor` answers it directly from the match — the one-question seam. The full **Placement decision** (request signal, library history, floors) is not invoked for a preview; a preview asks "what does the match imply", the decision asks "where does the rip land". Contrast the **Placement decision** (per rip, stored on the session) and the **Naming position** (where the match lives).

## Search seed

The search modal's initial state for one row: the display title and, when a match backs it, the pre-selected result. Decided once in the `View`'s read projection — active rip's match → canonical match → disc name → last rip (TV entries only — the box-set workflow; a movie last rip is never a hint) → "Movie" — and served as `search_seed` on both drive cards and rip rows; the frontend reads the seed and never re-derives the canonical-or-active-rip fallback. What the frontend still owns is only the command routing (which row was clicked). Contrast the **Disc-info disposition** (the card's title line, the other display decision the View owns).

## Suggestion disposition

The drive card's one suggestion line, decided once in the View's read projection beside the Disc-info disposition: an explicit episode marker on the disc wins, otherwise library continuation for the disc's series offset by in-flight reservations — other drives' Anchors and in-flight TV rip Plans already claim their episodes, so the first unclaimed position is suggested, never one an in-flight rip already holds — and nothing prints when neither basis exists. The whole block belongs to Auto-Sequence: with the toggles off, no suggestion line prints. The last rip seeds the search modal for the next unnamed disc but never prints a line — the card shows where the disc's series continues, not where the library's pointer happens to stand. Contrast the **Search seed** (what the modal pre-fills — where the last rip lives on) and the **Placement decision** (where a rip lands, per rip).

## Disc-info disposition

The drive card's title line, decided once in the View's read projection: a **kind** (`named` / `ask_name` / `reading` / `plain` / `empty`), the display strings (title, year, raw disc name, poster), and the offered **action** (`accept` / `undo_accept` / `undo_rip`) — everything the card prints about the disc's name, and nothing derived downstream. The renderer owns only copy for the placeholder kinds ("Reading disc…", "Disc present", "No disc"); it never re-derives the canonical-or-active-rip fallback or re-branches on raw state. The card's slot-one primary action belongs to the same read projection (`driveAction`): the verb — `cancel_rip` while the armed drive's rip runs, `disarm` on an armed idle drive, `start` on a ready one, `complete` for the disabled Complete placeholder, `none` for the state-appropriate grey placeholder — is stamped on the drive row as `primary` beside the Disc-info action, and the renderer prints it, armed-hue included. Contrast the **Naming position** (the server-side state the disposition reads), the **Media-type preview** (the badge beside it), and the **Rip-row disposition** (the rip list's sibling seam).

## Rip-row disposition

The rip list's one row-level affordance, decided once in the View's read projection (`ripcycle.ripAction`) and stamped on each `RipRow` as `action`: `cancel_transfer` while a Transfer copies, `resolve_collision` for a whole-rip Collision hold, `accept` for a complete no-titles rip with a naming match, `accept_all` for complete titles that all carry a provider match with one still pending, `search` for a matchless complete rip or a failed one, and `none` (nothing prints) otherwise. The renderer prints the stamped action and never re-derives it — the old frontend branch chain (and its `allHaveTMDB` misnomer: the rule is *every title has a provider match*, not a TMDB fact) is deleted. A per-title Collision hold keeps its own row in the titles panel; the drive card's auto-rip armed gate stays a drive-card concern. Per-title rows carry their own stamped action from the same read projection (`ripcycle.titleAction`): `accept` only on a pending uncollided title while any pending remains and not all are accepted (its button disables on the stamped `accepting` fact), `collision` — the Override-hold question — on the held title's row, and `none` (nothing prints) otherwise.

## Naming position

A drive's answer to "what is the disc in this drive called, and has its name been accepted?" — the best naming match (from auto-naming, a pick in the search modal, or the modal's Manual name (escape); ADR-0024, as amended) and any pre-rip drive-level accept. Lives in `internal/ripcycle`'s `positions` store; one lock, one clearing rule (every disc notice — discovered/inserted/gone — drops the whole position), and the `View` reads it in one snapshot. A drive-level accept only fixes the naming position; the Accept itself happens on a finished rip (see Accept (a rip)). When the rip starts, the session adopts the position's match and consumes any pre-rip accept (it wins over the auto-match). The position and every active rip on the drive move in step: every adoption — a manual rename overwriting, auto-naming filling what is unnamed, a rip start or completion adopting the position, a pick recording back — happens through one rule, and no surface syncs the position and the rips by hand. Contrast the **Placement decision** (movie/TV + season/episode, per rip) and the **Rip session (record)** (per-rip state).

## Liveness (page)

The page's answer to two questions at once: "am I connected to the server?" and "am I running the code the server is running now?" The second half is what reconnect alone cannot answer: the server can restart with new code and the page keeps executing the module graph it booted with. The server publishes a content hash of its embedded frontend assets with every status read (the release version is tag-driven and cannot reflect a dev rebuild); the Store compares it against the hash it booted with and the DOM shell decides whether a reload is safe right now (no modal, no focused input) or must be offered as a banner. Contrast the **Store (frontend)** (whose three inputs never include "the code changed underneath you") and **Recovery poll**-style connection mechanics (transport-adapter facts, not display policy).

## Command catalog

The one home that declares every user intent the frontend can dispatch: whether it is a pure-UI intent or a wire command, and — for a wire command — its verb, URL and argument names. `web/static/riply/commands.js` holds both tables (COMMANDS, INTENTS); the Store routes through them, the renderer emits `data-cmd` attributes the catalog's rows answer to, and the server's route table is the Go-side mirror of the same vocabulary. A name in neither table is a bug, surfaced by throwing in tests and toasting in the UI — never a silent click. Contrast **Display policy** (what SSE events do to the screen — the server→client direction; the catalog covers client→server).

## Form mapping

The one mapping between the settings form and the config document, held in `web/static/riply/command-args.js` and pure in both directions: `configToForm` derives the form's display values from the config, `formToUpdates` derives the PUT /api/config body from a form read, `formEquals` decides whether a form read still matches the config. Three rules are load-bearing. A **blank numeric field omits its key** — the config store applies only present keys, so blank means "keep the current value": clearing a fill-limit field never silently disables the check ("0 disables" is reserved for a genuinely typed 0), and a blank port keeps the configured one for the same reason. The **provider-name list comes from the config itself** — GET /api/config names every configured provider even when its API key is scrubbed, so the form never hardcodes a copy of the server's registry. The DOM shell **refills the form only when it is not dirty** (a read that `formEquals` still matches against the fresh config), so another tab's save or a config.toml edit — surfaced by the heartbeat's config beat, the save's own refetch, or a reconnect — resyncs an idle form but never clobbers one mid-typing. Contrast the **Command catalog** (which owns the intent→HTTP wiring and builds `config.save`'s body through this mapping) and the `makemkv_backend_preset` select (display-only, DOM-side, never part of the wire body).

## Store (frontend)

The one synchronous state machine every UI fact flows through: `web/static/riply/store.js`. The server is the state authority — the Store only ever changes through three inputs (snapshot fetches, SSE events, command replies) and one output: a `(state, effects)` notification the DOM shell renders. Snapshot reads are seq-guarded, so a fetch issued before an event can never move state backward; commands are in-flight-deduped, so a double dispatch never hits the wire twice. Contrast the old `app.js` IIFE it replaced, where the same facts lived in closure variables and were re-derived in render functions.

## Display policy

The table of what each SSE event does to the screen — toast level, whether a progress overlay clears, whether the library busy flag settles — as data: `web/static/riply/policy.js`, consulted by the Store (frontend). One row per event type the server publishes (`sse.AllTypes()` pins the vocabulary via the wire contract); a new event type cannot ship without a row here, and an empty row is a declared decision (silent, refetch-only). Since ADR-0022 the table holds display decisions only: which views to refetch travels on the event itself (`Event.Views` — the publisher declares what it invalidated, the Store obeys). Progress state is snapshot-carried (the View seeds it, ADR-0023); progress events patch it live and the connection lifecycle is the store's own handling, not table rows, and no renderer or connection closure owns a display rule.

## Rip phase

The server-declared stage a running rip is in: **Preparing** (resolving the drive's index for MakeMKV, including waiting behind another disc's info run), **Analyzing** (MakeMKV reading the disc's structure — indeterminate, can take minutes with no bytes written), **Saving** (writing files; percent, speed and ETA become real). Declared on the wire from the first progress event, published at rip start; the frontend never guesses a stage or re-derives one from timing. Contrast the **Rip progress (event)** channel that carries it and the drive's **Disc-info disposition** kind `reading` (the pre-rip disc read on the drive card).

## MakeMKV backend

The configured argv that launches makemkvcon — `makemkvcon` on PATH by default, a flatpak wrapper (`flatpak run --command=makemkvcon com.makemkv.MakeMKV`), a snap wrapper, or any other launch form, held as `makemkv_command` in settings. It names where makemkvcon comes from (a distribution), never a version: every channel ships the same robot-mode CLI, so Riply treats them as one process seam and only the backend's wrapper details differ (the flatpak backend gets a per-run filesystem grant for the rip's output directory; the snap backend can only rip into a `temp_dir` under `$HOME`). Set by the user, applied on restart; Riply detects an installed packaged MakeMKV and hints at the snippet, but never switches the backend on its own. Contrast the **MakeMKV activity** (what one invocation through the backend is doing right now).

## MakeMKV activity

The liveness state of one makemkvcon invocation — what the run is and, when it waits, which drive it waits behind — published while it runs and rendered on the drive card. Covers the info-class runs (the drive-index enumeration, the wait behind another drive's info run); the availability probe is never shown, and raw makemkvcon text stays out (that lives in the raw capture). Transition-only: the line appears when the run's state changes and vanishes the moment the run ends — it never shows a duration, because a duration that only updates on re-renders freezes into a lie. Contrast the **Rip phase** (the running rip's own richer stage vocabulary, which the activity stream deliberately does not re-cover) and the **Disc-info disposition** (the card's title line that renders it).

## Rip progress (event)

The closed vocabulary a running rip publishes on its progress channel: `rip.Event ∈ {Progress, Failed}` (`internal/rip`). A Progress carries the nine fields the rip row renders (title count, percent, speed, bytes written/estimated, phase label, per-title index/total, and the typed **Rip phase** — Preparing/Analyzing/Saving); Failed carries one error message (MakeMKV's own reason when the output tail yields one). A Progress keys on `rip_id` and the progress it carries is snapshot-carried too: the View exposes the session's latest progress, so a page reload rebuilds every bar (ADR-0023) and the event patches server-owned state rather than being its only home. A channel close without a Failed event means the rip process ended; the session's completion bookkeeping decides the outcome. MakeMKV's robot-mode wire vocabulary (`PRGV`, `MSG:5017`, status strings) stays inside `internal/rip` — parsing produces the internal `robotEvent`, and only this union leaves the module (ADR-0008). Contrast the **Rip session (record)** (the state the progress feeds) and the **Active (rip)** link (the View's projection of it).

## Library scan

The asynchronous walk of `movies_dir` / `tv_shows_dir` that records every parseable media file as an Existing (title) entry and flags entries whose file vanished as Missing (entry); `POST /api/library/scan` starts one, `POST /api/library/reset` clears the index. One engine owns the lifecycle — the scan-spec validation, scan/reset serialisation (neither overlaps the other), shutdown cancellation, and the `library_scanned`/`library_scan_failed`/`library_reset` events (ADR-0011); the store stays pure storage, applying the found-files diff in one transaction while the walk runs outside its lock. Lives in `internal/scan`. Contrast the scan's **Collect** (walk+parse, unlocked) with its **ApplyScan** (the tx under the store lock).

## Query ladder

The ranked candidate queries one naming search derives from a disc label — the raw disc name, no pre-cleaning: the ladder owns the whole label translation. The label as it was read first (episode markers already stripped as label furniture), then progressively cleaned variants (studio prefixes, disc numbers, language and format markers, glued region codes and trailing tokens dropped). On the unclassified auto path, a label carrying a TV signal — an episode or season marker, or a disc-number token, the shape season boxes are labelled with — runs the TV pass first, the movie pass otherwise; the other pass answers on shortfall either way. The search walks the ladder per provider in the provider's try-order and stops at the first variant a provider answers with results, and that winning variant crosses back with its results: adoption scores against it, not the raw label, whose noise tokens share nothing with a real title. A manual search sends the user's own query and never walks the ladder. Contrast the **Search seed** (the modal's initial state — a frontend concern) and the **Naming position** (the match the ladder's outcome adopts).

## Manual name (escape)

The search modal's explicit escape for a disc no provider answers ("Yakari"): the typed query itself becomes the naming match, with the modal's Movie/TV toggle as its media type. Identity-light — stored as Provider "manual" with no provider ID, so provider-ID cross-reference (next-up, dedup) cannot use it; name+year dedup still does. Eligible for Accept like any match: unverified but user-owned (ADR-0024, amended 2026-12-18). Lives nowhere but inside the modal — never a second card affordance. Contrast the verified match (a provider hit with an ext_id).
