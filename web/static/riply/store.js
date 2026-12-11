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
import { COMMANDS, commandKey } from './commands.js';

export function createStore() {
  const listeners = [];
  const pending = new Map(); // in-flight key → { name, args, resolve, reject }

  const s = {
    connection: 'connecting', banner: null, makemkv: null,
    drives: [], rips: [],
    library: { entries: [], series: [], movies: 0, episodes: 0, scanned_at: '' },
    config: null, paths: [],
    progress: {},  // drivePath → live rip progress overlay
    transfers: {}, // ripId → {pct, speed} while an Accept copies into the library
    inFlight: {},  // command key → args
    scanBusy: false, resetConfirm: false,
    search: { open: false, mode: null, ripId: null, driveIndex: null, title: '', mediaType: 'movie', results: [], busy: false },
    dir: { targetId: null, dir: '', listing: null },
    rev: { main: 0, progress: 0, transfers: 0, library: 0, config: 0, search: 0, dir: 0 },
    seq: { main: 0, library: 0, config: 0, status: 0, search: 0, paths: 0, browse: 0 },
  };

  // commit applies one mutation step and notifies with (state, effects)
  function commit(mutate) {
    const effects = [];
    mutate(effects);
    for (const fn of listeners) fn(s, effects);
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
  }

  function applyView(effects, name, data) {
    switch (name) {
      case 'main':
        s.drives = data.drives || [];
        s.rips = data.rips || [];
        applyStatusData(effects, data.status);
        s.rev.main++;
        break;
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
        // overlay events: patch overlay state, no toast, no refresh
        if (OVERLAYS[evt.type]) {
          OVERLAYS[evt.type](s, evt);
          if (evt.type === 'rip_progress') s.rev.progress++;
          else s.rev.transfers++;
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
        refetch(effects, spec.refresh);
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
      // pure UI intents (no HTTP) — handled right here
      if (name.startsWith('search.') || name.startsWith('dir.') || name.startsWith('reset.')) {
        return this.dispatchIntent(name, args);
      }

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
          method: spec.method, url: spec.url(s, args), body,
        });

        result = createDeferred();
        pending.set(key, { name, args, ...result });
      });
      return result ? result.promise : Promise.resolve(null);
    },

    // intents that mutate pure UI state without touching the wire
    dispatchIntent(name, args) {
      let result;
      commit((effects) => {
        switch (name) {
          case 'search.open': {
            const seed = seedSearch(s, args);
            if (!seed) return;
            s.search = { open: true, mode: seed.mode, ripId: seed.ripId ?? null, driveIndex: seed.driveIndex ?? null, title: seed.title, mediaType: 'movie', results: seed.results || [], busy: false };
            s.rev.search++;
            if (!seed.results && seed.title && seed.title.length >= 2) {
              effects.push(fetchEffectOf(s, 'search', { q: seed.title, type: 'movie' }));
            }
            break;
          }
          case 'search.close':
            s.search = { open: false, mode: null, ripId: null, driveIndex: null, title: '', mediaType: s.search.mediaType, results: [], busy: false };
            s.rev.search++;
            break;
          case 'search.setType':
            if (s.search.mediaType !== args.type) {
              s.search.mediaType = args.type;
              s.rev.search++;
              const q = (args.query ?? s.search.title).trim();
              if (q.length >= 2) effects.push(fetchEffectOf(s, 'search', { q, type: args.type }));
            }
            break;
          case 'search.query': {
            const q = (args.q ?? '').trim();
            s.search.title = q;
            s.rev.search++;
            if (q.length < 2) { s.search.results = []; return; }
            s.search.busy = true;
            effects.push(fetchEffectOf(s, 'search', { q, type: s.search.mediaType }));
            break;
          }
          case 'dir.open': {
            s.dir = { targetId: args.targetId, dir: args.dir ?? '', listing: null };
            s.rev.dir++;
            effects.push(fetchEffectOf(s, 'browse', { dir: args.dir ?? '' }));
            break;
          }
          case 'dir.browse': {
            s.dir.listing = null;
            s.rev.dir++;
            effects.push(fetchEffectOf(s, 'browse', { dir: args.path }));
            break;
          }
          case 'dir.close':
            s.dir = { targetId: null, dir: '', listing: null };
            s.rev.dir++;
            break;
          case 'reset.show': s.resetConfirm = true; break;
          case 'reset.hide': s.resetConfirm = false; break;
        }
      });
      return Promise.resolve(result ?? null);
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

// seedSearch computes the search modal's initial state from current server
// state — the same seeding openDriveSearch/openSearch did, now as data.
function seedSearch(s, args) {
  if (args.mode === 'drive') {
    const d = s.drives[args.driveIndex];
    if (!d) return null;
    const active = d.active_rip;
    if (active) {
      const title = active.title || d.canonical_name || d.disc_name || 'Movie';
      const results = active.title ? [{ provider: active.provider || '', ext_id: active.ext_id || '', title: active.title, year: active.year || 0, poster: active.poster || '' }] : null;
      return { mode: 'rip', ripId: active.id, title, results };
    }
    const last = d.last_rip;
    const title = d.canonical_name || d.disc_name || (last && last.title) || 'Movie';
    const results = d.canonical_name
      ? [{ provider: d.canonical_provider || '', ext_id: d.canonical_ext_id || '', title: d.canonical_name, year: d.canonical_year || 0, poster: d.poster || '' }]
      : null;
    return { mode: 'drive', driveIndex: args.driveIndex, title, results };
  }
  const rip = s.rips.find(r => r.id === args.ripId);
  if (!rip) return null;
  const last = s.drives.find(x => x.path === rip.drive_path)?.last_rip;
  const title = rip.match?.title || rip.parsed_title || rip.disc_name || (last && last.title) || 'Movie';
  return { mode: 'rip', ripId: rip.id, title, results: rip.match ? [rip.match] : null };
}

function createDeferred() {
  let resolve, reject;
  const promise = new Promise((res, rej) => { resolve = res; reject = rej; });
  return { promise, resolve, reject };
}
