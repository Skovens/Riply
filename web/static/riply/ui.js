// ui.js — the DOM shell. The only browser-coupled production code besides the
// transport adapter: it renders sections from Store state (rev-counted), keeps
// one delegated click/change listener that turns [data-cmd] buttons into
// dispatch() calls, renders toasts and banners, and binds the few static DOM
// islands (nav, settings form, dir modal frame, modals' close buttons).
import { renderDrives, renderRips, renderLibrarySummary, renderLibrarySeries, renderLibraryMovies, renderSearchResults, renderDirListing, formatProgress, esc } from './render.js';
import { splitCommand, joinCommand, presetFor, BACKEND_PRESETS } from './command-args.js';

export function mountUI(root, store) {
  const $ = id => document.getElementById(id);

  const sections = [
    { el: $('drive-list'), render: renderDrives, rev: 'main' },
    { el: $('rip-list'), render: renderRips, rev: 'main' },
    { el: $('library-summary'), render: renderLibrarySummary, rev: 'library' },
    { el: $('library-series'), render: renderLibrarySeries, rev: 'library' },
    { el: $('library-movies'), render: renderLibraryMovies, rev: 'library' },
    { el: $('search-results'), render: renderSearchResults, rev: 'search' },
    { el: $('dir-list'), render: renderDirListing, rev: 'dir' },
  ].filter(x => x.el);

  const lastRev = Object.fromEntries(sections.map(x => [x.rev, -1]));
  let lastSearchOpen = null, lastDirOpen = null, lastResetConfirm = null, lastScanBusy = null, lastConfigRev = -1;

  // Preserve a text input the user is typing in across re-renders (a naming
  // match refresh must not drop typed text).
  function captureFocused() {
    const a = document.activeElement;
    if (a && (a.tagName === 'INPUT' || a.tagName === 'TEXTAREA') && a.id) {
      return { id: a.id, value: a.value, sel: a.selectionStart, end: a.selectionEnd };
    }
    return null;
  }
  function restoreFocused(saved) {
    if (!saved) return;
    const el = document.getElementById(saved.id);
    if (!el || document.activeElement === el) return;
    el.value = saved.value;
    try { el.setSelectionRange(saved.sel, saved.end); } catch (_) { /* number inputs */ }
    el.focus();
  }

  function render(state) {
    // banners (shutdown + MakeMKV + connection) — cheap, checked every notify
    renderBanner(state);
    renderMakemkv(state);
    renderConnection(state);
    if ($('dir-breadcrumb')) $('dir-breadcrumb').textContent = state.dir.listing?.dir ?? state.dir.dir ?? '';

    // modal visibility
    if (lastSearchOpen !== state.search.open) {
      lastSearchOpen = state.search.open;
      const modal = $('modal');
      if (modal) {
        modal.classList.toggle('active', state.search.open);
        if (state.search.open) {
          $('modal-title').textContent = state.search.title ? `Search for ${state.search.title}` : 'Search metadata';
          $('search-type-movie').className = 'btn btn-small ' + (state.search.mediaType === 'movie' ? 'btn-primary' : 'btn-secondary');
          $('search-type-tv').className = 'btn btn-small ' + (state.search.mediaType === 'tv' ? 'btn-primary' : 'btn-secondary');
          $('search-input').value = state.search.title;
          $('search-input').focus();
        }
      }
    }
    if (lastDirOpen !== !!state.dir.targetId) {
      lastDirOpen = !!state.dir.targetId;
      $('dir-modal')?.classList.toggle('active', lastDirOpen);
    }

    // media-type toggle styling
    if (state.search.open && $('search-type-movie')) {
      $('search-type-movie').className = 'btn btn-small ' + (state.search.mediaType === 'movie' ? 'btn-primary' : 'btn-secondary');
      $('search-type-tv').className = 'btn btn-small ' + (state.search.mediaType === 'tv' ? 'btn-primary' : 'btn-secondary');
    }

    // static-flag surfaces
    if ($('reset-confirm') && lastResetConfirm !== state.resetConfirm) {
      lastResetConfirm = state.resetConfirm;
      $('reset-confirm').classList.toggle('hidden', !state.resetConfirm);
    }
    if ($('scan-library') && lastScanBusy !== state.scanBusy) {
      lastScanBusy = state.scanBusy;
      $('scan-library').disabled = state.scanBusy;
    }

    // settings form population: only the FIRST config resolution fills the
    // form (today's parity — a reconnect refetch must not clobber typing)
    if (state.config && lastConfigRev === -1) {
      fillSettings(state.config);
      lastConfigRev = state.rev.config;
    }
    fillPaths(state);

    // sections: re-render on rev change; slot-patch overlay-only changes.
    // The overlay check MUST come first: an overlay event bumps only
    // rev.progress/rev.transfers, so rev.main is unchanged and the rev
    // check below would skip the section before the patch could run —
    // stage lines froze until the next full re-render (the F5 bug).
    for (const sec of sections) {
      const overlayOnly = sec.rev === 'main'
        && state.rev.main === lastRev.main
        && (state.rev.progress !== lastRev.progress || state.rev.transfers !== lastRev.transfers);
      if (overlayOnly && sec.el === sections[0].el) {
        patchProgressSlots(state);
        lastRev.progress = state.rev.progress;
        continue;
      }
      if (overlayOnly && sec.el === sections[1].el) {
        patchTransferSlots(state);
        lastRev.transfers = state.rev.transfers;
        continue;
      }
      if (state.rev[sec.rev] === lastRev[sec.rev]) continue;
      const saved = captureFocused();
      sec.el.innerHTML = sec.render(state);
      if (saved) restoreFocused(saved);
      lastRev[sec.rev] = state.rev[sec.rev];
      if (sec.rev === 'main') { lastRev.progress = state.rev.progress; lastRev.transfers = state.rev.transfers; }
    }
  }

  function renderBanner(state) {
    let el = document.querySelector('.shutdown-banner');
    if (state.banner) {
      if (!el) {
        el = document.createElement('div');
        el.className = 'shutdown-banner';
        document.body.prepend(el);
      }
      el.textContent = `${state.banner.message} — reloading when the server is back…`;
    } else if (el) {
      el.remove();
    }
  }

  // The page never hides a dead connection: while the transport is
  // reconnecting, everything on screen may be stale, so the state is
  // announced instead of left for the user to discover by pressing F5.
  function renderConnection(state) {
    let el = document.querySelector('.connection-banner');
    if (state.connection === 'reconnecting') {
      if (!el) {
        el = document.createElement('div');
        el.className = 'connection-banner';
        el.setAttribute('role', 'status');
        document.body.prepend(el);
      }
      el.textContent = 'Connection lost — updating paused, reconnecting…';
    } else if (el) {
      el.remove();
    }
  }

  function renderMakemkv(state) {
    let el = document.querySelector('.makemkv-banner');
    const available = state.makemkv?.makemkv_available;
    if (available === false) {
      if (!el) {
        el = document.createElement('div');
        el.className = 'makemkv-banner';
        const backend = state.makemkv?.makemkv_backend;
        el.innerHTML = backend
          ? 'The configured MakeMKV backend failed — check Settings → MakeMKV Command. ' +
            'Currently: <code>' + esc(backend) + '</code>. Flatpak needs the app id: ' +
            '<code>flatpak run --command=makemkvcon com.makemkv.MakeMKV</code>. ' +
            'This page updates automatically when it works.'
          : 'MakeMKV is not installed — Riply cannot rip. Install it in the ' +
            'terminal: <code>bash scripts/install-makemkv.sh</code> ' +
            '(or run <code>./riply</code> and answer yes to the install prompt). ' +
            'It asks for sudo once; this page updates automatically when it is done.';
        document.body.prepend(el);
      }
    } else if (el) {
      el.remove();
    }
  }

  function fillSettings(cfg) {
    const set = (id, fn) => { const el = $(id); if (el) fn(el); };
    set('movies_dir', el => el.value = cfg.movies_dir || '');
    set('tv_shows_dir', el => el.value = cfg.tv_shows_dir || '');
    set('temp_dir', el => el.value = cfg.temp_dir || '');
    set('http_port', el => el.value = cfg.http_port || 3000);
    set('makemkv_command', el => el.value = joinCommand(cfg.makemkv_command || []));
    set('makemkv_backend_preset', el => el.value = presetFor(joinCommand(cfg.makemkv_command || [])));
    set('auto_sequence', el => el.checked = cfg.auto_sequence !== false);
    set('temp_fill_limit_percent', el => el.value = cfg.temp_fill_limit_percent ?? 80);
    set('move_fill_limit_percent', el => el.value = cfg.move_fill_limit_percent ?? 95);
    const movieOrder = (cfg.metadata?.movies?.length) ? cfg.metadata.movies : ['tmdb'];
    const tvOrder = (cfg.metadata?.tv?.length) ? cfg.metadata.tv : ['tmdb'];
    set('metadata_primary_movies', el => el.value = movieOrder[0]);
    set('metadata_primary_tv', el => el.value = tvOrder[0]);
    set('metadata_fallback_movies', el => el.checked = movieOrder.length > 1);
    set('metadata_fallback_tv', el => el.checked = tvOrder.length > 1);
  }

  function fillPaths(state) {
    const dl = $('path-options');
    if (!dl) return;
    dl.innerHTML = '';
    for (const p of state.paths || []) {
      const opt = document.createElement('option');
      opt.value = p;
      dl.appendChild(opt);
    }
  }

  function patchProgressSlots(state) {
    for (const [path, p] of Object.entries(state.progress)) {
      const fill = document.getElementById(`progress-${path}`);
      const speed = document.getElementById(`speed-${path}`);
      if (fill && p.rip_phase !== 'preparing' && p.rip_phase !== 'analyzing') fill.style.width = `${p.percent}%`;
      if (speed) speed.textContent = formatProgress(p);
    }
  }

  function patchTransferSlots(state) {
    for (const [id, t] of Object.entries(state.transfers)) {
      const el = document.querySelector(`[data-transfer-slot="${id}"]`);
      if (!el) continue;
      const pct = Math.max(0, Math.min(100, Math.round(t.percent || 0)));
      const speed = t.speed_mbps ? ` · ${Math.round(t.speed_mbps)} MB/s` : '';
      const name = t.name ? `${esc(t.name)} — ` : '';
      el.innerHTML = `<div class="transfer-live">${name}Transferring to library… ${pct}%${speed}</div>`;
      const mirror = document.querySelector(`[data-transfer-mirror="${id}"]`);
      if (mirror) {
        const title = mirror.dataset.transferTitle ? `${mirror.dataset.transferTitle} — ` : '';
        mirror.textContent = `${title}Transferring to library… ${pct}%${speed}`;
      }
    }
  }

  // --- toasts ----------------------------------------------------------------

  function toast(message, level = 'info') {
    let container = document.querySelector('.toast-container');
    if (!container) {
      container = document.createElement('div');
      container.className = 'toast-container';
      document.body.appendChild(container);
    }
    const t = document.createElement('div');
    t.className = `toast ${level}`;
    t.textContent = message;
    container.appendChild(t);
    setTimeout(() => t.remove(), 4000);
  }

  // --- delegated commands ----------------------------------------------------

  const NUMERIC = new Set(['driveIndex', 'ripId', 'rip', 'titleIndex', 'index']);
  const BOOL = new Set(['override', 'enabled']);

  function extractArgs(el) {
    const args = {};
    for (const [k, v] of Object.entries(el.dataset)) {
      if (k === 'cmd') continue;
      args[k] = NUMERIC.has(k) ? Number(v) : BOOL.has(k) ? v === 'true' : v;
    }
    return args;
  }

  async function runCommand(el, args, name) {
    if (name === 'rip.acceptAllTitles') {
      // Sequential per-title accept: the whole-rip accept-all is a loop over
      // the rip's pending titles; stop at the first failure (as today).
      const st = store.state();
      const ripId = args.rip ?? args.ripId;
      const rip = st.rips.find(r => r.id === ripId);
      if (!rip?.titles) return;
      for (let i = 0; i < rip.titles.length; i++) {
        if (rip.titles[i].state !== 'pending') continue;
        try {
          await store.dispatch('rip.acceptTitle', { ripId, titleIndex: i });
        } catch (_) {
          // the store already classified and toasted the failure
          // (collision or not); the loop just stops
          break;
        }
      }
      return;
    }
    try {
      await store.dispatch(name, args);
    } catch (_) {
      // the store already toasted and refetched; nothing else to do here
    }
  }

  root.addEventListener('click', e => {
    const el = e.target.closest('[data-cmd]');
    if (!el || el.disabled) return;
    // Checkboxes are the change listener's alone: their dispatch needs
    // el.checked, which the click (which precedes change) doesn't have — a
    // click dispatch here sent an empty body (every toggle read as
    // "disable"), preventDefault() stopped the native toggle, and the
    // dispatch's re-render destroyed the node before change could fire.
    if (el.matches('input[type="checkbox"][data-cmd]')) return;
    e.preventDefault();
    runCommand(el, extractArgs(el), el.dataset.cmd);
  });

  root.addEventListener('change', e => {
    const el = e.target;
    if (!el.matches('input[type="checkbox"][data-cmd]') || el.closest('form')) return;
    store.dispatch(el.dataset.cmd, { ...extractArgs(el), enabled: el.checked });
  });

  // search input: debounced live query
  let searchTimeout = null;
  $('search-input')?.addEventListener('input', () => {
    clearTimeout(searchTimeout);
    const q = $('search-input').value;
    searchTimeout = setTimeout(() => store.dispatch('search.query', { q }), 500);
  });

  // static islands ------------------------------------------------------------
  document.querySelectorAll('nav a').forEach(link => {
    link.addEventListener('click', e => {
      e.preventDefault();
      const target = link.getAttribute('href').replace('#', '');
      document.querySelectorAll('nav a').forEach(l => l.classList.remove('active'));
      document.querySelectorAll('.section').forEach(s => s.classList.remove('active'));
      link.classList.add('active');
      document.getElementById(target)?.classList.add('active');
    });
  });

  document.querySelector('.modal-close')?.addEventListener('click', () => store.dispatch('search.close'));
  $('modal')?.addEventListener('click', e => { if (e.target === $('modal')) store.dispatch('search.close'); });
  $('search-type-movie')?.addEventListener('click', () => store.dispatch('search.setType', { type: 'movie', query: $('search-input').value }));
  $('search-type-tv')?.addEventListener('click', () => store.dispatch('search.setType', { type: 'tv', query: $('search-input').value }));
  $('dir-modal-close')?.addEventListener('click', () => store.dispatch('dir.close'));
  $('dir-cancel')?.addEventListener('click', () => store.dispatch('dir.close'));
  $('dir-modal')?.addEventListener('click', e => { if (e.target === $('dir-modal')) store.dispatch('dir.close'); });
  $('dir-use')?.addEventListener('click', () => {
    const st = store.state();
    if (st.dir.targetId) {
      const field = document.getElementById(st.dir.targetId);
      if (field) field.value = st.dir.dir;
    }
    store.dispatch('dir.close');
  });
  document.querySelectorAll('.dir-browse').forEach(btn => {
    btn.addEventListener('click', () => {
      const field = document.getElementById(btn.dataset.target);
      store.dispatch('dir.open', { targetId: btn.dataset.target, dir: field.value.trim() || '' });
    });
  });
  $('reset-library')?.addEventListener('click', () => store.dispatch('reset.show'));
  $('reset-cancel')?.addEventListener('click', () => store.dispatch('reset.hide'));
  $('reset-confirm-yes')?.addEventListener('click', () => { store.dispatch('library.reset').catch(() => {}); });

  // The backend-selection dropdown prefills the command input; the input
  // stays the one source of truth. Editing the input flips the dropdown to
  // the matching preset (or Custom); picking a preset never saves by
  // itself — the settings form's Save does.
  $('makemkv_command')?.addEventListener('input', () => {
    const el = $('makemkv_backend_preset');
    if (el) el.value = presetFor($('makemkv_command').value);
  });
  $('makemkv_backend_preset')?.addEventListener('change', () => {
    const el = $('makemkv_command');
    if (el && BACKEND_PRESETS[$('makemkv_backend_preset').value] !== undefined) {
      el.value = BACKEND_PRESETS[$('makemkv_backend_preset').value];
    }
  });
  $('settings-form')?.addEventListener('submit', async e => {
    e.preventDefault();
    const updates = {
      movies_dir: $('movies_dir').value,
      tv_shows_dir: $('tv_shows_dir').value,
      temp_dir: $('temp_dir').value,
      http_port: parseInt($('http_port').value) || 3000,
      auto_sequence: $('auto_sequence').checked,
      temp_fill_limit_percent: parseInt($('temp_fill_limit_percent').value) || 0,
      move_fill_limit_percent: parseInt($('move_fill_limit_percent').value) || 0,
      makemkv_command: splitCommand($('makemkv_command').value),
    };
    const providers = {};
    const tmdbKey = $('tmdb_api_key').value;
    const omdbKey = $('omdb_api_key').value;
    if (tmdbKey) providers.tmdb = { api_key: tmdbKey };
    if (omdbKey) providers.omdb = { api_key: omdbKey };
    if (Object.keys(providers).length) updates.providers = providers;

    // Providers that hold a key: typed this session, or configured earlier
    // (GET /api/config redacts values but names the providers).
    const known = ['tmdb', 'omdb'].filter(name => providers[name] || (store.state().config?.providers && store.state().config.providers[name]?.api_key !== undefined));
    const moviePrimary = $('metadata_primary_movies').value;
    const tvPrimary = $('metadata_primary_tv').value;
    const movieFallback = $('metadata_fallback_movies').checked;
    const tvFallback = $('metadata_fallback_tv').checked;
    updates.metadata = {
      movies: [moviePrimary, ...(movieFallback ? known.filter(n => n !== moviePrimary) : [])],
      tv: [tvPrimary, ...(tvFallback ? known.filter(n => n !== tvPrimary) : [])],
    };
    await store.dispatch('config.save', { updates }).catch(() => {});
  });

  // Liveness (page): the server runs newer code than this page and a
  // reload could not happen safely (modal open, input focused). A
  // persistent banner the user clicks to reload; never auto-dismissed.
  function staleBanner() {
    if (document.getElementById('stale-banner')) return;
    const el = document.createElement('div');
    el.id = 'stale-banner';
    el.style.cssText = 'position:fixed;top:0;left:0;right:0;z-index:200;display:flex;gap:12px;align-items:center;justify-content:center;padding:10px;background:var(--warning,#b45309);color:#fff;font-size:14px;';
    el.innerHTML = '<span>The server updated — this page runs older code.</span>' +
      '<button style="padding:4px 12px;border:none;border-radius:6px;cursor:pointer;font-weight:600">Reload</button>';
    el.querySelector('button').addEventListener('click', () => location.reload());
    document.body.appendChild(el);
  }

  return { render, toast, staleBanner };
}
