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
  'drive.autoNaming': {
    method: 'PUT', url: (st, a) => driveURL(st, a, 'auto-naming'),
    body: (st, a) => ({ enabled: a.enabled }),
    success: (r, st, a) => `Auto-naming ${a.enabled ? 'enabled' : 'disabled'}`,
  },
  'drive.autoSequence': {
    method: 'PUT', url: (st, a) => driveURL(st, a, 'auto-sequence'),
    body: (st, a) => ({ enabled: a.enabled }),
    success: (r, st, a) => `Auto-Sequence ${a.enabled ? 'enabled' : 'disabled'}`,
  },
  'drive.autoRip': {
    method: 'PUT', url: (st, a) => driveURL(st, a, 'autorip'),
    body: (st, a) => ({ enabled: a.enabled }),
    success: (r, st, a) => `Autorip ${a.enabled ? 'enabled' : 'disabled'}`,
  },
  'drive.setName': {
    method: 'PUT', url: (st, a) => driveURL(st, a, 'name'),
    body: (st, a) => ({ canonical_name: a.name }),
    validate: (a) => (a.name && a.name.trim() ? null : 'Please enter a name'),
    success: () => 'Name saved',
  },
  'drive.accept': {
    method: 'POST', url: (st, a) => driveURL(st, a, 'accept'),
    success: () => 'Name accepted - files will move after the rip',
  },
  'drive.undoAccept': {
    method: 'POST', url: (st, a) => driveURL(st, a, 'undo-accept'),
    success: () => 'Accept cancelled',
    refetch: ['main'], // the server publishes no SSE event on undo; the card must return to Accept
  },
  'rip.cancel': {
    method: 'POST', url: (st, a) => ripURL(a, 'cancel'),
    success: () => 'Rip cancelled',
  },
  'rip.accept': {
    method: 'POST', url: (st, a) => ripURL(a, 'accept'),
    body: (st, a) => (a.match ? matchBody(a.match) : undefined),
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
    refetch: ['main'], // the server publishes no SSE event on undo; the row must return to pending
  },
  'rip.resolveCollision': {
    method: 'POST', url: (st, a) => ripURL(a, 'resolve-collision'),
    body: (st, a) => ({ override: a.override }),
    success: (result) => result && result.status === 'declined'
      ? 'Accept dropped, files untouched'
      : 'Accepted - moving to library',
    refetch: ['main'], // a declined hold publishes no event; the row must return to pending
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
    body: (st, a) => a.updates,
    success: () => 'Settings saved',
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
};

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

// search.select routes on the modal's mode: a drive naming pick PUTs the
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
