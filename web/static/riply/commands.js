import { fetchEffectOf } from './policy.js';
import { formToUpdates } from './command-args.js';

// Command catalog — the one home for (intent → HTTP request). The Store
// (frontend) resolves a dispatch() through this table: it builds the URL and
// body from the CURRENT state (so the ?path= echo always matches the drive
// that holds that index right now), validates user input, and owns the
// success/collision toast text. No renderer and no DOM handler knows a URL.
//
// Entry shape (all optional except method/url; method may be a function of
// (state, args) when one command spans two verbs):
//   url(st, args)   → path (+ query) string
//   body(st, args)  → request body object; returning null cancels the send
//                     silently (e.g. the referenced title no longer exists)
//   validate(args)  → error message string, or null when fine
//   success(result, st, args) → toast text on success
//   collisionToast  → toast text when the failure body carries collision paths
//   refetch         → view names to refetch after a SUCCESS (default: none —
//                     the resulting SSE events own the refresh)
//   key(args)       → in-flight dedupe key parts (default: all args)
//   busyField       → state field set true while in flight (library.scan)
//   after(st, result, args, effects) → extra state mutations + effects

export const COMMANDS = {
  'drive.start': {
    method: 'POST', url: (st, a) => driveURL(st, a, 'start'),
    success: () => 'Rip started',
  },
  'drive.eject': {
    method: 'POST', url: (st, a) => driveURL(st, a, 'eject'),
    success: () => 'Disc ejected',
  },
  'drive.retract': {
    method: 'POST', url: (st, a) => driveURL(st, a, 'retract'),
    success: () => 'Tray closed',
    // No SSE event carries the flip back to Eject — the retractable flag
    // rides this refetch.
    refetch: ['main'],
  },
  // The drive-plan toggles: no SSE event carries a plan change, so the
  // checkbox's server truth arrives only via this refetch. Without it the
  // next unrelated re-render painted the STALE pre-toggle snapshot — the
  // checkmark snapped back and the following click sent the opposite of
  // what the user intended.
  'drive.autoNaming': {
    method: 'PUT', url: (st, a) => driveURL(st, a, 'auto-naming'),
    body: (st, a) => ({ enabled: a.enabled }),
    success: (r, st, a) => `Auto-naming ${a.enabled ? 'enabled' : 'disabled'}`,
    refetch: ['main'],
  },
  'drive.autoSequence': {
    method: 'PUT', url: (st, a) => driveURL(st, a, 'auto-sequence'),
    body: (st, a) => ({ enabled: a.enabled }),
    success: (r, st, a) => `Auto-Sequence ${a.enabled ? 'enabled' : 'disabled'}`,
    refetch: ['main'],
  },
  'drive.autoRip': {
    method: 'PUT', url: (st, a) => driveURL(st, a, 'autorip'),
    body: (st, a) => ({ enabled: a.enabled }),
    success: (r, st, a) => `Autorip ${a.enabled ? 'enabled' : 'disabled'}`,
    refetch: ['main'],
  },
  // Abort's idle arm: no active rip, just clear the drive's armed gate
  // (GLOSSARY.md: Armed (auto-rip)). While a rip runs, rip.cancel does
  // both — the server disarms on cancel.
  'drive.disarm': {
    method: 'POST', url: (st, a) => driveURL(st, a, 'disarm'),
    success: () => 'Auto-rip aborted',
    // No SSE event carries the disarm, so refetch the main view to drop
    // the armed card's green hue immediately (same as drive.autoRip).
    refetch: ['main'],
  },
  'drive.accept': {
    method: 'POST', url: (st, a) => driveURL(st, a, 'accept'),
    // The anchor rides the accept when the drive's naming position stores
    // one (GLOSSARY.md: Anchor (first episode)); no anchor → the empty
    // POST the command always was.
    body: (st, a) => {
      const an = st.drives[a.driveIndex]?.anchor;
      if (!an) return undefined;
      return {
        tv_season: an.season || 0, tv_episode: an.episode || 0,
        ...(an.count ? { tv_count: an.count } : {}),
      };
    },
    success: () => 'Name accepted - files will move after the rip',
  },
  // The drive card's anchor row submit: the same match fields the search
  // pick sent (the drive's stored canonical match), plus tv_season and —
  // when the count input holds one — tv_count. Same endpoint the pick
  // PUTs, so the naming position keeps one home.
  'drive.setName': {
    method: 'PUT', url: (st, a) => driveURL(st, a, 'name'),
    body: (st, a) => {
      const d = st.drives[a.driveIndex];
      if (!d || !d.canonical_name) return null;
      const body = matchBody({
        provider: d.canonical_provider || '', ext_id: d.canonical_ext_id || '',
        title: d.canonical_name, year: d.canonical_year,
        poster: d.disc_info?.poster || '', is_tv: d.media_type === 'tv',
      });
      // A manual-named disc stores Provider "manual" with no ext_id; the
      // PUT must ride the manual escape flag or the command seam's
      // full-match validation refuses the anchor save.
      if (d.canonical_provider === 'manual') body.manual = true;
      body.tv_season = Math.max(1, Math.round(a.season) || 1);
      const episode = Math.round(a.episode) || 0;
      if (episode > 0) body.tv_episode = episode; // first episode input; the anchor's episode half
      const count = Math.round(a.count) || 0;
      if (count > 0) body.tv_count = count;
      return body;
    },
    success: (r, st, a) => {
      const season = Math.max(1, Math.round(a.season) || 1);
      const episode = Math.max(1, Math.round(a.episode) || 1);
      return `Anchor set: starting S${String(season).padStart(2, '0')}E${String(episode).padStart(2, '0')}`;
    },
    refetch: ['main'],
  },
  'drive.undoAccept': {
    method: 'POST', url: (st, a) => driveURL(st, a, 'undo-accept'),
    success: () => 'Accept cancelled',
  },
  'rip.cancel': {
    method: 'POST', url: (st, a) => ripURL(a, 'cancel'),
    // Cancel also disarms the drive server-side (Abort = cancel + disarm).
    success: () => 'Rip cancelled — auto-rip aborted',
  },
  'rip.accept': {
    method: 'POST', url: (st, a) => ripURL(a, 'accept'),
    // A completed TV rip (anchor or episode estimate present) carries the
    // season/first-episode the row's inline inputs held at dispatch time —
    // the explicit request signal the placement re-resolves through — and
    // the episode count from the server's estimate. A movie rip keeps the
    // old body (empty POST when no match).
    body: (st, a) => {
      const r = st.rips.find(x => x.id === (a.ripId ?? a.rip));
      const base = a.match ? matchBody(a.match) : undefined;
      const estimate = r?.episode_estimate || 0;
      if (!r || !(r.anchor || estimate > 0)) return base;
      const tv = {
        tv_season: Math.max(0, Math.round(a.season) || (r.anchor?.season || r.season_number || 0)),
        tv_episode: Math.max(0, Math.round(a.episode) || (r.anchor?.episode || r.episode_number || 0)),
      };
      if (estimate > 0) tv.tv_count = estimate;
      return base ? { ...base, ...tv } : tv;
    },
    success: (result) => result && result.status === 'queued'
      ? 'Accept queued - will execute when rip completes'
      : 'Accepted - moving to library',
    collisionToast: 'File already exists — decide on the rip below',
  },
  'rip.acceptTitle': {
    method: 'POST', url: (st, a) => ripURL(a, 'accept-title'),
    body: (st, a) => {
      const t = st.rips.find(r => r.id === a.ripId)?.titles?.[a.titleIndex];
      if (!t) return null;
      return {
        title_name: t.source_file, index: a.titleIndex, year: t.year,
        is_main: t.is_main_file, tv_season: t.tv_season || 0,
        tv_episode: t.tv_episode || 0, override: false,
        ...(t.match ? { match: t.match } : {}),
      };
    },
    success: () => 'Title moved',
    collisionToast: 'File already exists — decide on the title below',
  },
  'rip.undo': {
    method: 'POST', url: (st, a) => ripURL(a, 'undo-accept'),
    success: () => 'Accept cancelled',
  },
  'rip.resolveCollision': {
    method: 'POST', url: (st, a) => ripURL(a, 'resolve-collision'),
    body: (st, a) => ({ override: a.override }),
    success: (result) => result && result.status === 'declined'
      ? 'Accept dropped, files untouched'
      : 'Accepted - moving to library',
  },
  'rip.cancelTransfer': {
    method: 'POST', url: (st, a) => ripURL(a, 'cancel-transfer'),
    success: () => 'Canceling transfer…',
  },
  'library.scan': {
    method: 'POST', url: () => '/api/library/scan',
    success: () => 'Scanning library…',
    busyField: 'scanBusy',
  },
  'library.reset': {
    method: 'POST', url: () => '/api/library/reset',
    success: () => 'Library database reset',
    after: (st) => { st.resetConfirm = false; },
  },
  'config.save': {
    method: 'PUT', url: () => '/api/config',
    // The catalog's body is built by the form mapping (command-args.js):
    // blank numeric fields omit their key, provider names come from the
    // config itself. The dispatch carries the form's field read.
    body: (st, a) => formToUpdates(a.read, st.config),
    success: () => 'Settings saved',
    // No SSE event carries a config change, so this refetch is the one
    // channel that pulls server truth back after a save — another tab's
    // change included. Without it state.config stayed at whatever start()
    // fetched and this tab's next Save silently reverted it.
    refetch: ['config'],
    after: (st, r, a, effects) => { effects.push({ kind: 'custom', name: 'clearProviderKeys' }); },
  },
  // The modal's result pick (render.js emits data-cmd="search.pick"
  // data-idx): one command, two modes, two verbs — a drive naming pick
  // PUTs the match onto the drive's naming position
  // (PUT /api/drives/{index}/name); a rip pick POSTs the accept.
  'search.pick': {
    method: (st) => (st.search.mode === 'drive' ? 'PUT' : 'POST'),
    url: searchSelectURL,
    body: (st, a) => {
      const r = (st.search.results || [])[a.idx];
      return r ? matchBody(r) : null; // result gone after a refetch → silent no-op
    },
    success: (r, st, a) => `Selected: ${(st.search.results || [])[a.idx]?.title ?? 'match'}`,
    after: closeSearchAfter,
  },
  // The modal's explicit manual-name escape (ADR-0024's reserved one): no
  // provider answered ("Yakari"), the user takes the typed query as the
  // name. A drive naming PUT stores it with manual: true (Provider
  // "manual") and the modal's Movie/TV toggle as is_tv; a rip accept POSTs
  // title + is_tv only — the accept layer already treats a title-only
  // request as the match.
  'search.manual': {
    method: (st) => (st.search.mode === 'drive' ? 'PUT' : 'POST'),
    url: searchSelectURL,
    body: (st) => {
      const name = (st.search.title || '').trim();
      if (!name) return null;
      const isTV = st.search.mediaType === 'tv';
      return st.search.mode === 'drive'
        ? { manual: true, canonical_name: name, is_tv: isTV }
        : { title: name, is_tv: isTV };
    },
    success: (r, st) => `Named: ${(st.search.title || '').trim()}`,
    after: closeSearchAfter,
  },
};

// --- intents -----------------------------------------------------------------
//
// One table, same file as the wire commands — the Command catalog
// (GLOSSARY.md) is the single home that declares which user intents exist
// and whether they touch the wire. Each row owns its state mutation; the
// store supplies the commit and the effects list. A row that only
// re-dispatches existing wire commands (rip.acceptAllTitles loops
// rip.acceptTitle over the pending titles) receives the store's own
// dispatch as a 4th argument — the loop lives in the store's intent layer,
// DOM-free and tested. An intent here and a command there: a name in
// neither home is a bug the store surfaces by throwing (tests) or toasting
// (UI).
export const INTENTS = {
  'search.open': (s, args, effects) => {
    const seed = seedSearch(s, args);
    if (!seed) return;
    s.search = { open: true, mode: seed.mode, ripId: seed.ripId ?? null, driveIndex: seed.driveIndex ?? null, title: seed.title, mediaType: 'movie', results: seed.results || [], busy: false };
    s.rev.search++;
    if (!seed.results && seed.title && seed.title.length >= 2) {
      effects.push(fetchEffectOf(s, 'search', { q: seed.title, type: 'movie' }));
    }
  },
  'search.close': (s, _args, effects) => {
    s.search = { open: false, mode: null, ripId: null, driveIndex: null, title: '', mediaType: s.search.mediaType, results: [], busy: false };
    s.rev.search++;
    void effects;
  },
  'search.setType': (s, args, effects) => {
    if (s.search.mediaType !== args.type) {
      s.search.mediaType = args.type;
      s.rev.search++;
      const q = (args.query ?? s.search.title).trim();
      if (q.length >= 2) effects.push(fetchEffectOf(s, 'search', { q, type: args.type }));
    }
  },
  'search.query': (s, args, effects) => {
    const q = (args.q ?? '').trim();
    s.search.title = q;
    s.rev.search++;
    if (q.length < 2) { s.search.results = []; return; }
    s.search.busy = true;
    effects.push(fetchEffectOf(s, 'search', { q, type: s.search.mediaType }));
  },
  'dir.open': (s, args, effects) => {
    s.dir = { targetId: args.targetId, dir: args.dir ?? '', listing: null };
    s.rev.dir++;
    effects.push(fetchEffectOf(s, 'browse', { dir: args.dir ?? '' }));
  },
  'dir.browse': (s, args, effects) => {
    s.dir.listing = null;
    s.rev.dir++;
    effects.push(fetchEffectOf(s, 'browse', { dir: args.path }));
  },
  'dir.close': (s, _args, effects) => {
    s.dir = { targetId: null, dir: '', listing: null };
    s.rev.dir++;
    void effects;
  },
  // The whole-rip accept-all: no new wire shape — the row re-dispatches the
  // existing rip.acceptTitle command for each pending title, sequentially,
  // stopping at the first failure (the store already classified and toasted
  // it — collision or not). State is read once up front, as the DOM shell
  // did before this row existed.
  'rip.acceptAllTitles': async (s, args, effects, dispatch) => {
    void effects;
    const ripId = args.rip ?? args.ripId;
    const rip = s.rips.find(r => r.id === ripId);
    if (!rip?.titles) return;
    for (let i = 0; i < rip.titles.length; i++) {
      if (rip.titles[i].state !== 'pending') continue;
      try {
        await dispatch('rip.acceptTitle', { ripId, titleIndex: i });
      } catch (_) {
        // the store already classified and toasted the failure
        // (collision or not); the loop just stops
        break;
      }
    }
  },
  'reset.show': (s, _args, effects) => { s.resetConfirm = true; void effects; },
  'reset.hide': (s, _args, effects) => { s.resetConfirm = false; void effects; },
};

// seedSearch reads the search modal's initial state from the server's
// SearchSeed — the View decides the fallback order (match → canonical →
// disc name → last rip → "Movie"); this only routes the command to the
// row the user clicked.
function seedSearch(s, args) {
  if (args.mode === 'drive') {
    const d = s.drives[args.driveIndex];
    if (!d || !d.search_seed) return null;
    const active = d.active_rip;
    if (active) {
      return { mode: 'rip', ripId: active.id, title: d.search_seed.title, results: d.search_seed.results || null };
    }
    return { mode: 'drive', driveIndex: args.driveIndex, title: d.search_seed.title, results: d.search_seed.results || null };
  }
  const rip = s.rips.find(r => r.id === args.ripId);
  if (!rip || !rip.search_seed) return null;
  return { mode: 'rip', ripId: rip.id, title: rip.search_seed.title, results: rip.search_seed.results || null };
}

// --- helpers -----------------------------------------------------------------

function driveURL(st, a, action) {
  const p = st.drives[a.driveIndex]?.path ?? '';
  const q = p ? `?path=${encodeURIComponent(p)}` : '';
  return `/api/drives/${a.driveIndex}/${action}${q}`;
}

function ripURL(a, action) {
  return `/api/rips/${a.ripId ?? a.rip}/${action}`;
}

function matchBody(r) {
  return {
    provider: r.provider || '', ext_id: r.ext_id || (r.id ? String(r.id) : ''),
    title: r.title, year: r.year, poster: r.poster || '', is_tv: !!r.is_tv,
  };
}

// The dispatch-time input read lives in ui.js (data-*-field → args.season /
// args.episode / args.count); the catalog only turns those args into the
// wire body, never re-reading a DOM value.
// searchSelectURL routes on the modal's mode: a drive naming pick PUTs the
// match onto the drive; a rip pick POSTs it onto the rip's accept.
function searchSelectURL(st, a) {
  if (st.search.mode === 'drive') return driveURL(st, { driveIndex: st.search.driveIndex }, 'name');
  return `/api/rips/${st.search.ripId}/accept`;
}

function closeSearchAfter(st) {
  st.search = { open: false, mode: null, ripId: null, driveIndex: null, title: '', mediaType: st.search.mediaType, results: [], busy: false };
  st.rev.search++;
}

// default in-flight key: the command name plus its full args
export function commandKey(name, args) {
  return `${name}:${JSON.stringify(args ?? null)}`;
}
