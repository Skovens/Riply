// The Store (frontend) — GLOSSARY.md: the one synchronous state machine every
// UI fact flows through. The server is the state authority: state changes only
// via snapshot fetches, SSE events and command replies; no renderer or handler
// ever writes state.
//
// Inputs (all synchronous, no awaits):
//   event(evt)            decoded SSE event, or a synthetic one (heartbeat)
//   status(s)             connection lifecycle from the transport adapter
//   view(name, data, seq) resolved fetch; a stale seq is dropped — state never
//                         moves backward (bug: pre-completion snapshot overwriting
//                         post-completion truth)
//   dispatch(name, args)  user intent → send effect + in-flight entry; a second
//                         dispatch of the same command while in flight is
//                         swallowed (bug: duplicate accept on reconnect)
//   commandResult(key, ok, resultOrErr)
//   fetchFailed(name, seq, query)   a view fetch failed (e.g. dir unreachable)
// Outputs: subscribe(fn) → fn(state, effects); state().
import { POLICY, OVERLAYS, SYNTHETIC, REFRESH_ON_OPEN, fetchEffectOf } from './policy.js';
import { COMMANDS, INTENTS, commandKey } from './commands.js';

export function createStore() {
  const listeners = [];
  const pending = new Map(); // in-flight key → { name, args, resolve, reject }

  const s = {
    connection: 'connecting', banner: null, makemkv: null,
    // GLOSSARY: Liveness (page) — the asset hash the page booted with and
    // whether a later heartbeat showed the server runs different code.
    codeVersion: null, codeStale: false,
    drives: [], rips: [],
    library: { entries: [], series: [], movies: 0, episodes: 0, scanned_at: '' },
    config: null, paths: [],
    progress: {},  // drivePath → live rip progress overlay
    activity: {},  // drivePath → MakeMKV activity overlay (ADR-0026); null clears the line
    transfers: {}, // ripId → live copy-phase facts (the server's shape) while an Accept copies into the library
    inFlight: {},  // command key → args
    scanBusy: false, resetConfirm: false,
    search: { open: false, mode: null, ripId: null, driveIndex: null, title: '', mediaType: 'movie', picked: null, results: [], busy: false, adjusting: false, draft: null },
    dir: { targetId: null, dir: '', listing: null },
    rev: { main: 0, progress: 0, activity: 0, transfers: 0, library: 0, config: 0, search: 0, dir: 0 },
    seq: { main: 0, library: 0, config: 0, status: 0, search: 0, paths: 0, browse: 0 },
  };

  // commit applies one mutation step and notifies with (state, effects);
  // the mutator's return value is passed through (an async intent hands
  // its continuation promise back to dispatchIntent — see there).
  function commit(mutate) {
    const effects = [];
    const out = mutate(effects);
    for (const fn of listeners) fn(s, effects);
    return out;
  }

  function toast(effects, message, level = 'info') {
    effects.push({ kind: 'toast', message, level });
  }

  function refetch(effects, names) {
    for (const v of names || []) effects.push(fetchEffectOf(s, v));
  }

  function applyStatusData(effects, data) {
    const was = s.makemkv?.makemkv_available;
    s.makemkv = data || null;
    if (data && was === false && data.makemkv_available === true) {
      toast(effects, 'MakeMKV detected — ripping enabled', 'success');
    }
    // Liveness (page): the first status fixes the code the page booted
    // with; a heartbeat carrying a different asset hash means the server
    // now runs newer code. The drift decision is state-only (store stays
    // DOM-free); the DOM shell decides whether a reload is safe right now.
    if (data && data.assets_hash) {
      if (s.codeVersion === null) {
        s.codeVersion = data.assets_hash;
      } else if (s.codeVersion !== data.assets_hash && !s.codeStale) {
        s.codeStale = true;
        effects.push({ kind: 'custom', name: 'staleCode', hash: data.assets_hash });
      }
    }
  }

  // The view vocabulary the Store can apply — applyView handles each one.
  // ADR-0022: events carry the views they invalidate; an event naming
  // anything else is a bug, surfaced like an unknown command.
  const KNOWN_VIEWS = new Set(['main', 'library', 'config', 'paths', 'status', 'search', 'browse']);

  function applyView(effects, name, data) {
    switch (name) {
      case 'main': {
        s.drives = data.drives || [];
        s.rips = data.rips || [];
        // Snapshot-carried progress (ADR-0023): the View seeds the live
        // progress state from each ripping drive's active rip, so a page
        // reload rebuilds every bar; rip_progress events patch it from
        // here, and terminal events / a state flip drop it again.
        const seeded = {};
        for (const d of s.drives) {
          const ap = d.active_rip && d.active_rip.progress;
          if (d.state === 'ripping' && ap) seeded[d.path] = ap;
        }
        s.progress = seeded;
        // Snapshot-carried MakeMKV activity (ADR-0026): the View seeds each
        // drive card's activity line from its row; makemkv_activity events
        // patch it from here, and a run's end drops it again.
        s.activity = {};
        for (const d of s.drives) {
          if (d.activity) s.activity[d.path] = d.activity;
        }
        // Snapshot-carried transfer progress (ADR-0023's pattern): the View
        // seeds each transferring rip's bar from its row, so a reload
        // mid-transfer rebuilds it; transfer_progress events patch it, and
        // the next snapshot / terminal events drop it again.
        const seededTransfers = {};
        for (const r of s.rips) {
          if (r.transfer) seededTransfers[r.id] = r.transfer;
        }
        s.transfers = seededTransfers;
        s.rev.transfers++;

        applyStatusData(effects, data.status);
        s.rev.main++;
        break;
      }
      case 'library':
        s.library = data || s.library;
        s.rev.library++;
        break;
      case 'config':
        s.config = data || null;
        s.rev.config++;
        break;
      case 'paths':
        s.paths = (data && data.paths) || [];
        s.rev.config++;
        break;
      case 'status':
        applyStatusData(effects, data);
        break;
      case 'search':
        s.search.results = data || [];
        s.search.busy = false;
        s.rev.search++;
        break;
      case 'browse':
        if (data) { s.dir.listing = data; s.dir.dir = data.dir ?? ''; }
        s.rev.dir++;
        break;
    }
  }

  return {
    state: () => s,
    subscribe(fn) { listeners.push(fn); },

    start() {
      commit((effects) => { refetch(effects, ['main', 'library', 'config', 'paths']); });
    },

    event(evt) {
      commit((effects) => {
        // synthetic events
        if (SYNTHETIC[evt.type]) {
          effects.push(...SYNTHETIC[evt.type](s, evt));
          return;
        }
        // Overlay events: patch overlay state, no toast. An overlay event may
        // still name views it invalidated — the makemkv_activity line renders
        // from the View's row (ADR-0026), so its transitions (a run ending,
        // a waiter acquiring) refetch main like a regular event. Without
        // this, the line renders once and freezes into a lie the next
        // snapshot would disown.
        if (OVERLAYS[evt.type]) {
          OVERLAYS[evt.type](s, evt);
          if (evt.type === 'rip_progress') s.rev.progress++;
          else if (evt.type === 'makemkv_activity') s.rev.activity++;
          else s.rev.transfers++;
          for (const v of evt.views || []) {
            if (!KNOWN_VIEWS.has(v)) { toast(effects, `Unknown view: ${v}`, 'error'); continue; }
            effects.push(fetchEffectOf(s, v));
          }
          return;
        }
        // regular events: the display policy table
        const spec = POLICY[evt.type];
        if (!spec) return; // unknown type: safe no-op
        if (spec.clearProgress) { delete s.progress[evt.drive]; s.rev.progress++; }
        if (spec.transferDelete) { delete s.transfers[evt.rip_id]; s.rev.transfers++; }
        if (spec.librarySettle) {
          s.scanBusy = false;
          if (evt.type === 'library_reset') s.resetConfirm = false;
        }
        if (spec.toast) toast(effects, evt.message, spec.toast);
        // ADR-0022: the event carries the views it invalidated; the Store
        // just obeys. An unknown view name is a bug — toast, never silence.
        for (const v of evt.views || []) {
          if (!KNOWN_VIEWS.has(v)) { toast(effects, `Unknown view: ${v}`, 'error'); continue; }
          effects.push(fetchEffectOf(s, v));
        }
      });
    },

    status(next) {
      commit((effects) => {
        const was = s.connection;
        s.connection = next.phase;
        if (next.phase === 'stopped') {
          s.banner = { message: next.message || 'Server stopped' };
          return;
        }
        if (next.phase === 'open') {
          if (was === 'stopped') toast(effects, 'Server back online', 'success');
          s.banner = null;
          refetch(effects, REFRESH_ON_OPEN); // first connect and reconnect are the same rule
        }
      });
    },

    view(name, data, seq) {
      if (seq !== s.seq[name]) return; // stale: dropped, never applied
      commit((effects) => applyView(effects, name, data));
    },

    fetchFailed(name, seq, query) {
      if (seq !== s.seq[name]) return;
      commit((effects) => {
        if (name === 'browse' && query?.dir && query.dir !== '/') {
          toast(effects, 'Directory not reachable, starting from /', 'error');
          effects.push(fetchEffectOf(s, 'browse', { dir: '/' }));
        } else if (name === 'search') {
          s.search.busy = false;
          s.rev.search++;
        }
      });
    },

    dispatch(name, args = {}) {
      // The Command catalog (commands.js) is the single routing home: every
      // user intent is either an INTENTS row (pure UI) or a COMMANDS row
      // (wire). A name in neither home is a programming error — throw, so
      // tests catch it and the UI's dispatch catch toasts instead of a
      // silent no-op (the bug class that made search.select dead).
      if (INTENTS[name]) return this.dispatchIntent(name, args);

      const spec = COMMANDS[name];
      if (!spec) throw new Error(`unknown command: ${name}`);

      const key = commandKey(name, args);
      const existing = pending.get(key);
      if (existing) return existing.promise; // swallow the duplicate

      let result;
      commit((effects) => {
        const errMsg = spec.validate?.(args, s);
        if (errMsg) { toast(effects, errMsg, 'error'); return; }

        const body = spec.body ? spec.body(s, args) : undefined;
        if (spec.body && body === null) return; // referenced object gone; silent no-op

        s.inFlight[key] = args;
        if (spec.busyField) s[spec.busyField] = true;
        s.rev.main++;
        effects.push({
          kind: 'send', key, name, args,
          method: typeof spec.method === 'function' ? spec.method(s, args) : spec.method,
          url: spec.url(s, args), body,
        });

        result = createDeferred();
        pending.set(key, { name, args, ...result });
      });
      return result ? result.promise : Promise.resolve(null);
    },

    // intents: the catalog (INTENTS rows) owns which names exist and what
    // they mutate; the store supplies the commit and the effects pump.
    // Pure-UI rows run synchronously through one commit. A row that only
    // re-dispatches wire commands (rip.acceptAllTitles) awaits those
    // dispatches — each one commits its own effects — so it returns a
    // promise instead of using the caller's effects list after its first
    // await; the store passes its own dispatch as a 4th argument and
    // resolves the dispatch once the loop is done.
    async dispatchIntent(name, args = {}) {
      const intent = INTENTS[name];
      if (!intent) throw new Error(`unknown command: ${name}`);
      const done = commit((effects) => intent(s, args, effects, (n, a) => this.dispatch(n, a)));
      if (done) return await done;
      return null;
    },

    commandResult(key, ok, resultOrErr) {
      const entry = pending.get(key);
      if (!entry) return; // unknown or already settled
      pending.delete(key);
      commit((effects) => {
        const spec = COMMANDS[entry.name];
        if (spec.busyField) s[spec.busyField] = false;
        delete s.inFlight[key];
        s.rev.main++;
        if (ok) {
          const text = spec.success?.(resultOrErr, s, entry.args);
          if (text) toast(effects, text, 'success');
          spec.after?.(s, resultOrErr, entry.args, effects);
          refetch(effects, spec.refetch);
          entry.resolve(resultOrErr);
        } else {
          const err = resultOrErr || {};
          if (Array.isArray(err.body?.collision)) {
            toast(effects, spec.collisionToast || 'File already exists — decide below', 'info');
            refetch(effects, ['main']); // nothing moved; the hold parks server-side
          } else {
            toast(effects, err.message || 'Request failed', 'error');
          }
          entry.reject(err);
        }
      });
    },
  };
}

function createDeferred() {
  let resolve, reject;
  const promise = new Promise((res, rej) => { resolve = res; reject = rej; });
  return { promise, resolve, reject };
}
