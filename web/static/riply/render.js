// Pure projection: state → HTML strings. No DOM access, no event wiring, no
// display rule that lives anywhere else — everything the drive card, rip row
// and library draw is derived right here from the Store's state (which is
// itself only server truth). Buttons declare intent as data attributes; the
// one delegated listener in ui.js turns them into dispatch() calls.
import { commandKey } from './commands.js';

export function esc(s) {
  return String(s).replace(/[&<>"']/g, c => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]));
}

// busy(state, name, args) — true when that exact command is in flight.
function busy(st, name, args) {
  return !!st.inFlight[commandKey(name, args)];
}

// --- drives ------------------------------------------------------------------

export function renderDrives(st) {
  if (!st.drives.length) {
    return '<div class="empty-state"><div class="icon">📀</div><p>No drives found</p></div>';
  }
  return st.drives.map(d => driveCard(st, d, st.drives.indexOf(d))).join('');
}

function driveCard(st, d, index) {
  const stateClass = `state-${esc(d.state)}`;
  const isLoading = d.state === 'loading';
  const stateLabel = esc(isLoading ? 'loading disc' : d.state.replace('_', ' '));
  const isRipping = d.state === 'ripping';
  const isReady = d.state === 'ready';
  const isComplete = d.state === 'complete';
  const activeRip = d.active_rip || null;
  const displayTitle = esc(d.canonical_name || activeRip?.title || '');
  const displayYear = esc(d.canonical_year || (activeRip?.year || ''));
  const poster = d.poster || activeRip?.poster || '';
  const hasName = !!(d.disc_name && displayTitle);
  const showNamingInput = d.disc_name && !d.canonical_name && isReady;

  let discInfoHtml = '';
  if (hasName) {
    const nameAction =
      activeRip && activeRip.state === 'queued'
        ? `<button class="btn btn-warning btn-small" data-cmd="rip.undo" data-rip="${activeRip.id}" ${busy(st, 'rip.undo', { rip: activeRip.id }) ? 'disabled' : ''}>Undo</button>`
        : d.accepted_name
        ? `<button class="btn btn-warning btn-small" data-cmd="drive.undoAccept" data-drive-index="${index}" ${busy(st, 'drive.undoAccept', { driveIndex: index }) ? 'disabled' : ''}>Undo</button>`
        : `<button class="btn btn-success btn-small" data-cmd="drive.accept" data-drive-index="${index}" ${busy(st, 'drive.accept', { driveIndex: index }) ? 'disabled' : ''}>Accept</button>`;
    discInfoHtml = `<div class="disc-info"><span class="raw-name">${esc(d.disc_name)}</span> <span class="arrow">→</span> <span class="canonical-name">${displayTitle}</span><span class="year"> (${displayYear})</span>${nameAction}</div>`;
  } else if (showNamingInput) {
    discInfoHtml = `
      <div class="disc-info">
        <span class="raw-name">${esc(d.disc_name)}</span>
        <span class="arrow">→</span>
        <input type="text" class="name-input" id="name-input-${index}" placeholder="Enter name..." value="">
        <button class="btn btn-small" data-cmd="drive.setName" data-drive-index="${index}" data-name-input="name-input-${index}" ${busy(st, 'drive.setName', { driveIndex: index }) ? 'disabled' : ''}>Save</button>
      </div>`;
  } else {
    discInfoHtml = `<div class="disc-info">${!d.has_disc ? 'No disc' : (esc(d.disc_name) || (isLoading ? 'Reading disc...' : 'Disc present'))}</div>`;
  }

  let nextUpHtml = '';
  if (d.next_up) {
    nextUpHtml = `<div class="next-up">Up next: S${String(d.next_up.season).padStart(2, '0')}E${String(d.next_up.episode).padStart(2, '0')}</div>`;
  }

  let lastRipHtml = '';
  if (d.last_rip) {
    const lr = d.last_rip;
    const lrLabel = lr.media_type === 'tv' && lr.season > 0
      ? `S${String(lr.season).padStart(2, '0')}E${String(lr.episode || 1).padStart(2, '0')}`
      : '';
    lastRipHtml = `<div class="next-up">Last rip: ${esc(lr.title)}${lr.year ? ` (${esc(String(lr.year))})` : ''}${lrLabel ? ` ${lrLabel}` : ''}</div>`;
  }

  let suggestHtml = '';
  if (d.suggest) {
    suggestHtml = `<div class="next-up">Suggested for this disc: S${String(d.suggest.season).padStart(2, '0')}E${String(d.suggest.episode).padStart(2, '0')}</div>`;
  }

  // Needs your input: a disc sits in the drive and Riply could match neither
  // a title nor any suggestion for it. Hidden mid-rip — the card already has
  // a job there. (One rule, one home: this template.)
  let needsInputHtml = '';
  if (d.needs_input && d.state !== 'ripping') {
    needsInputHtml = `<div class="needs-input" role="status">⚠ Needs your input — no title match, nothing to suggest</div>`;
  }

  let progressHtml = '';
  if (isRipping) {
    const p = st.progress[d.path];
    const isScanning = p && p.rip_phase === 'scanning';
    const bar = isScanning
      ? `<div class="progress-bar indeterminate"><div class="fill" id="progress-${esc(d.path)}"></div></div>`
      : `<div class="progress-bar"><div class="fill" style="width: ${p ? p.percent : 0}%" id="progress-${esc(d.path)}"></div></div>`;
    progressHtml = `
      ${bar}
      <div class="speed-info" id="speed-${esc(d.path)}">${esc(formatProgress(p, d.path))}</div>`;
  }

  const mediaBadge = d.media_type === 'tv'
    ? '<span class="media-badge media-tv">TV</span>'
    : d.media_type === 'movie' ? '<span class="media-badge media-movie">Movie</span>' : '';

  return `
    <div class="drive-card" data-drive="${esc(d.path)}">
      <div class="drive-thumbnail clickable" role="button" aria-label="Search metadata" data-cmd="search.open" data-mode="drive" data-drive-index="${index}">
        ${poster ? `<img src="${esc(poster)}" class="poster" alt="">` : '<div class="poster placeholder"></div>'}
      </div>
      <div class="header">
        <span class="name">${esc(d.name)}</span>
        ${mediaBadge}
        <span class="state-badge ${stateClass}">${stateLabel}</span>
      </div>
      ${discInfoHtml}
      ${nextUpHtml}
      ${lastRipHtml}
      ${suggestHtml}
      ${needsInputHtml}
      <label class="auto-naming-toggle">
        <input type="checkbox" ${d.auto_naming_enabled ? 'checked' : ''} data-cmd="drive.autoNaming" data-drive-index="${index}">
        <span>Auto-Naming</span>
      </label>
      <label class="auto-naming-toggle">
        <input type="checkbox" ${d.auto_sequence_enabled ? 'checked' : ''} data-cmd="drive.autoSequence" data-drive-index="${index}">
        <span>Auto-Sequence</span>
      </label>
      <label class="auto-naming-toggle">
        <input type="checkbox" ${d.autorip_enabled ? 'checked' : ''} data-cmd="drive.autoRip" data-drive-index="${index}">
        <span>Autorip</span>
      </label>
      ${progressHtml}
      <div class="card-actions">
        ${isReady ? `<button class="btn btn-primary" data-cmd="drive.start" data-drive-index="${index}" ${busy(st, 'drive.start', { driveIndex: index }) ? 'disabled' : ''}>Rip</button>` : ''}
        ${isLoading ? `<button class="btn btn-secondary" disabled>Loading...</button>` : ''}
        ${activeRip && (activeRip.state === 'ripping' || activeRip.state === 'queued') ? `<button class="btn btn-warning" data-cmd="rip.cancel" data-rip="${activeRip.id}" ${busy(st, 'rip.cancel', { rip: activeRip.id }) ? 'disabled' : ''}>Abort</button>` : ''}
        ${isComplete ? `<button class="btn btn-secondary" disabled>Complete</button>` : ''}
        <button class="btn btn-danger" data-cmd="drive.eject" data-drive-index="${index}" ${busy(st, 'drive.eject', { driveIndex: index }) ? 'disabled' : ''}>Eject</button>
      </div>
    </div>
  `;
}

// --- progress formatting (client-side by decision; the port carries raw numbers)

function formatETA(sec) {
  if (sec < 60) return `${Math.round(sec)}s`;
  const min = Math.floor(sec / 60);
  const s = Math.round(sec % 60);
  return s > 0 ? `${min}m ${s}s` : `${min}m`;
}

export function formatProgress(p) {
  if (!p) return '';
  if (p.rip_phase === 'scanning') {
    return p.phase || 'Scanning disc...';
  }
  const parts = [];
  if (p.title_total > 0) parts.push(`Saving title ${p.title_index} of ${p.title_total}`);
  parts.push(`${Math.round(p.percent)}%`);
  if (p.speed_mbps > 0) {
    parts.push(`${p.speed_mbps.toFixed(1)} MB/s`);
    // Remaining time from bytes written so far and the smoothed speed: use
    // the server's estimated total when available, else derive from pct.
    const pct = p.percent / 100;
    if (pct > 0) {
      const totalBytes = p.estimated_total || (p.total_bytes / pct);
      const remainingSec = Math.round((totalBytes - p.total_bytes) / (p.speed_mbps * 1024 * 1024));
      if (remainingSec > 5) parts.push(`~${formatETA(remainingSec)} left`);
    }
  }
  return parts.join(' · ');
}

// --- rips --------------------------------------------------------------------

export function renderRips(st) {
  const finished = st.rips.filter(r => r.state === 'complete' || r.state === 'error');
  if (finished.length === 0) {
    return '<div class="empty-state"><div class="icon">🎬</div><p>No finished rips</p></div>';
  }
  return finished.map(r => ripRow(st, r)).join('');
}

function ripRow(st, r) {
  const poster = r.match?.poster
    ? `<img src="${esc(r.match.poster)}" class="poster clickable" role="button" aria-label="Search metadata" data-cmd="search.open" data-mode="rip" data-rip="${r.id}" alt="">`
    : `<div class="poster placeholder clickable" role="button" aria-label="Search metadata" data-cmd="search.open" data-mode="rip" data-rip="${r.id}"></div>`;
  const stateLabel = esc(r.state.replace('_', ' ').toUpperCase());
  const stateClass = `state-${esc(r.state)}`;
  const hasTitles = r.titles && r.titles.length > 0;

  let titlesHtml = '';
  if (hasTitles) {
    const allAccepted = r.titles.every(t => t.state === 'accepted');
    const anyPending = r.titles.some(t => t.state === 'pending');
    const anyAccepting = r.titles.some(t => t.state === 'accepting');

    titlesHtml = r.titles.map((t, ti) => titleRow(st, r, t, ti, { allAccepted, anyPending, anyAccepting })).join('');
  }

  let actions = '';
  if (st.transfers[r.id]) {
    // The button changes role with the phase: while a Transfer copies, this
    // same button cancels it — the row never grows extra buttons.
    actions = `<button class="btn btn-warning" data-cmd="rip.cancelTransfer" data-rip="${r.id}">Cancel transfer</button>`;
  } else if (r.state === 'complete' && r.collision && !r.titles?.some(t => t.collision)) {
    const list = (r.collision || []).map(p => esc(p.split('/').pop() || p)).join(', ');
    actions = `
      <div class="collision-question">
        <div class="collision-q">Already in the library: ${list} — override?</div>
        <button class="btn btn-warning btn-small" data-cmd="rip.resolveCollision" data-rip="${r.id}" data-override="true">Override & accept</button>
        <button class="btn btn-small" data-cmd="rip.resolveCollision" data-rip="${r.id}" data-override="false">Don't accept</button>
      </div>`;
  } else if (r.state === 'complete' && !hasTitles && r.match) {
    actions = `<button class="btn btn-success" data-cmd="rip.accept" data-rip="${r.id}" ${busy(st, 'rip.accept', { rip: r.id }) ? 'disabled' : ''}>Accept & Move</button>`;
  } else if (r.state === 'complete' && hasTitles && allHaveTMDB(r.titles)) {
    const anyPending = r.titles.some(t => t.state === 'pending');
    if (anyPending) {
      actions = `<button class="btn btn-success" data-cmd="rip.acceptAllTitles" data-rip="${r.id}">Accept All & Move</button>`;
    }
  } else if (r.state === 'complete' && !hasTitles && !r.match) {
    actions = `<button class="btn btn-primary" data-cmd="search.open" data-mode="rip" data-rip="${r.id}">Search</button>`;
  } else if (r.state === 'error') {
    actions = `<button class="btn btn-primary" data-cmd="search.open" data-mode="rip" data-rip="${r.id}">Search</button>`;
  }

  const autofillHtml = (r.media_type === 'tv' && r.season_number > 0)
    ? `<div class="next-up">Autofilled from library: starting S${String(r.season_number).padStart(2, '0')}E${String(r.episode_number || 1).padStart(2, '0')}</div>`
    : '';

  const mediaBadge = r.media_type === 'tv'
    ? '<span class="media-badge media-tv">TV</span>'
    : r.media_type === 'movie' ? '<span class="media-badge media-movie">Movie</span>' : '';

  return `
    <div class="rip-item ${r.state === 'error' ? 'state-error' : ''}" data-rip-id="${r.id}">
      ${poster}
      <div class="info">
        <div class="title">${esc(r.disc_name)}${r.match ? ` → ${esc(r.match.title)} (${esc(r.match.year)})` : ''}</div>
        <div class="meta">
          <span class="state-badge ${stateClass}">${stateLabel}</span>
          ${mediaBadge}
          ${hasTitles ? `<span class="title-count">${r.titles.length} title(s)</span>` : ''}
        </div>
      </div>
      <div class="actions">${actions}</div>
      ${autofillHtml}
      <div class="transfer-slot" data-transfer-slot="${r.id}">${transferSlotHtml(st.transfers[r.id])}</div>
      ${hasTitles ? `<div class="titles-panel">${titlesHtml}</div>` : ''}
    </div>
  `;
}

function titleRow(st, r, t, ti, { allAccepted, anyPending, anyAccepting }) {
  const isAccepted = t.state === 'accepted';
  const isPending = t.state === 'pending';
  const isAccepting = t.state === 'accepting';
  const isError = t.state === 'error';

  const statusIcon = isAccepted ? '✓' : isAccepting ? '⏳' : isError ? '✗' : '○';
  const statusColor = isAccepted ? 'var(--success)' : isAccepting ? 'var(--warning)' : isError ? 'var(--error)' : 'var(--muted)';
  const statusText = isAccepted ? 'Moved' : isAccepting ? 'Moving...' : isError ? t.error || 'Error' : 'Pending';

  const acceptedName = t.match ? `${esc(t.match.title)} (${esc(t.match.year)})` : esc(t.accepted_name || t.source_file);
  const pathDisplay = t.proposed_destination ? `<div class="title-path">→ ${esc(t.proposed_destination)}</div>` : '';
  const pathAfter = t.destination ? `<div class="title-path">✓ ${esc(t.destination)}</div>` : '';

  const isCollision = !!t.collision;
  let acceptBtn = '';
  if (isPending && !isCollision && anyPending && !allAccepted) {
    acceptBtn = `<button class="btn btn-success btn-small" data-cmd="rip.acceptTitle" data-rip="${r.id}" data-title-index="${ti}" ${anyAccepting ? 'disabled' : ''}>Accept</button>`;
  }
  // A parked Collision hold renders its Override question on the colliding
  // title's row; resolveCollision answers it for the rip.
  const collisionHtml = isCollision ? `
    <div class="collision-question">
      <div class="collision-q">Already in the library — override?</div>
      <button class="btn btn-warning btn-small" data-cmd="rip.resolveCollision" data-rip="${r.id}" data-override="true">Override &amp; accept</button>
      <button class="btn btn-small" data-cmd="rip.resolveCollision" data-rip="${r.id}" data-override="false">Don't accept</button>
    </div>` : '';

  return `
    <div class="title-item ${isError ? 'title-error' : ''}">
      <span class="title-status" style="color: ${statusColor};" title="${esc(statusText)}">${statusIcon}</span>
      <span class="title-name">${acceptedName}</span>
      ${pathDisplay}
      ${pathAfter}
      ${isError ? `<span class="title-error-msg">${esc(t.error)}</span>` : ''}
      ${collisionHtml}
      ${acceptBtn}
    </div>
  `;
}

function allHaveTMDB(titles) {
  return titles.every(t => t.match);
}

// transferSlotHtml renders the live Transfer bar for a rip's row; empty while
// nothing copies. Patched in place by the Transfer overlay.
function transferSlotHtml(t) {
  if (!t) return '';
  const pct = Math.max(0, Math.min(100, Math.round(t.pct || 0)));
  const speed = t.speed ? ` · ${Math.round(t.speed)} MB/s` : '';
  return `<div class="transfer-live">Transferring to library… ${pct}%${speed}</div>`;
}

// --- library -----------------------------------------------------------------

export function renderLibrarySummary(st) {
  const lib = st.library || {};
  const scanned = lib.scanned_at || 'never';
  return `<p>${esc(String(lib.movies || 0))} movies · ${esc(String(lib.episodes || 0))} episodes across ${esc(String((lib.series || []).length))} series · last scan ${esc(scanned)}</p>`;
}

export function renderLibrarySeries(st) {
  const series = (st.library || {}).series || [];
  if (series.length === 0) return '<div class="empty-state"><p>No TV series tracked</p></div>';
  return series.map(s => {
    const titleHtml = s.year ? `${esc(s.title)} (${esc(String(s.year))})` : esc(s.title);
    const seasonsHtml = (s.seasons || []).map(ss =>
      `<div class="season-line">Season ${esc(String(ss.season))}: ${esc(formatEpisodes(ss.episodes || []))}</div>`
    ).join('');
    const nextHtml = s.next_season > 0
      ? `<div class="next-up">Up next: S${String(s.next_season).padStart(2, '0')}E${String(s.next_episode).padStart(2, '0')}</div>`
      : '';
    return `<div class="series-item"><div class="series-title">${titleHtml}</div>${seasonsHtml}${nextHtml}</div>`;
  }).join('');
}

export function renderLibraryMovies(st) {
  const movies = ((st.library || {}).entries || []).filter(e => e.media_type === 'movie');
  if (movies.length === 0) return '<div class="empty-state"><p>No movies tracked</p></div>';
  return movies.map(m => {
    const label = m.year ? `${esc(m.title)} (${esc(String(m.year))})` : esc(m.title);
    const missingTag = m.missing ? '<span class="missing-tag">missing</span>' : '';
    return `<div class="library-item">${label}${missingTag}</div>`;
  }).join('');
}

export function formatEpisodes(eps) {
  // Join episode numbers; use an en-dash for runs of 3 or more.
  const sorted = [...eps].sort((a, b) => a - b);
  const parts = [];
  let i = 0;
  while (i < sorted.length) {
    let j = i;
    while (j + 1 < sorted.length && sorted[j + 1] === sorted[j] + 1) j++;
    if (j - i >= 2) {
      parts.push(`${sorted[i]}–${sorted[j]}`);
    } else {
      for (let k = i; k <= j; k++) parts.push(String(sorted[k]));
    }
    i = j + 1;
  }
  return parts.join(', ');
}

// --- search modal + dir browser -----------------------------------------------

export function renderSearchResults(st) {
  const results = st.search.results || [];
  if (st.search.busy) return '<p style="color: var(--text-secondary); text-align: center;">Searching…</p>';
  if (!results.length) return '<p style="color: var(--text-secondary); text-align: center;">No results found</p>';
  return results.map((r, i) => `
    <div class="search-result" data-idx="${i}" data-cmd="search.pick" role="button">
      ${r.poster ? `<img src="${esc(r.poster)}" class="poster" alt="">` : '<div class="poster"></div>'}
      <div class="info">
        <div class="title">${esc(r.title)} ${r.is_tv ? '<span class="media-badge media-tv">TV</span>' : '<span class="media-badge media-movie">Movie</span>'}</div>
        <div class="year">${esc(r.year || '')}</div>
      </div>
    </div>
  `).join('');
}

export function renderDirListing(st) {
  const data = st.dir.listing;
  if (!data) return '<p style="color: var(--text-secondary);">Loading…</p>';
  let html = '';
  if (data.parent !== '') {
    html += `<div class="dir-result dir-up" data-cmd="dir.browse" data-path="${esc(data.parent)}" role="button">.. ${esc(data.parent)}</div>`;
  }
  for (const d of data.dirs || []) {
    html += `<div class="dir-result" data-cmd="dir.browse" data-path="${esc(d.path)}" role="button">${esc(d.name)}</div>`;
  }
  if (data.parent === '' && !(data.dirs || []).length) {
    html = '<p style="color: var(--text-secondary);">No subdirectories</p>';
  }
  return html;
}
