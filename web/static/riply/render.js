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
  const activeRip = d.active_rip || null;
  const act = d.activity || null; // MakeMKV activity (ADR-0026), server-declared

  // The card's title line: the server decided (View's DiscInfo disposition —
  // kind, display strings, action). This renderer prints the decision and
  // owns only the copy for the placeholder kinds.
  const info = d.disc_info || { kind: 'empty' };
  const rawPart = info.raw
    ? `<span class="raw-name">${esc(info.raw)}</span> <span class="arrow">→</span> `
    : '';
  const nameAction =
    info.action === 'undo_rip' && activeRip
      ? `<button class="btn btn-warning btn-small" data-cmd="rip.undo" data-rip="${activeRip.id}" ${busy(st, 'rip.undo', { rip: activeRip.id }) ? 'disabled' : ''}>Undo</button>`
      : info.action === 'undo_accept'
      ? `<button class="btn btn-warning btn-small" data-cmd="drive.undoAccept" data-drive-index="${index}" ${busy(st, 'drive.undoAccept', { driveIndex: index }) ? 'disabled' : ''}>Undo</button>`
      : info.action === 'accept'
      ? `<button class="btn btn-success btn-small" data-cmd="drive.accept" data-drive-index="${index}" ${busy(st, 'drive.accept', { driveIndex: index }) ? 'disabled' : ''}>Accept</button>`
      : '';
  let discInfoHtml = '';
  switch (info.kind) {
    case 'named':
      discInfoHtml = `<div class="disc-info">${rawPart}<span class="canonical-name">${esc(info.title)}</span>${info.year ? `<span class="year"> (${esc(String(info.year))})</span>` : ''}${nameAction}</div>`;
      break;
    case 'ask_name':
      discInfoHtml = `
        <div class="disc-info">
          ${rawPart}
          <button class="btn btn-primary" data-cmd="search.open" data-mode="drive" data-drive-index="${index}">Search</button>
        </div>`;
      break;
    case 'reading':
      // A live MakeMKV activity line (ADR-0026) takes the placeholder's
      // place: it names the same wait, with the elapsed time ticking.
      discInfoHtml = act ? activityLine(st, act) : `<div class="disc-info">Reading disc...</div>`;
      break;
    case 'plain':
      discInfoHtml = `<div class="disc-info">Disc present</div>`;
      break;
    default:
      discInfoHtml = `<div class="disc-info">No disc</div>`;
  }

  // The stored anchor (GLOSSARY.md: Anchor (first episode)) is display-only
  // on the card: the position plus the episode count when the estimate
  // measured one. Editing happens inside the search modal now; the card
  // carries no anchor inputs.
  let anchorHtml = '';
  if (d.anchor) {
    const pos = `S${String(d.anchor.season).padStart(2, '0')}E${String(d.anchor.episode).padStart(2, '0')}`;
    const countPart = d.anchor.count > 0 ? ` · ${d.anchor.count} episodes` : '';
    anchorHtml = `<div class="next-up anchor-line">Anchored: ${esc(pos)}${esc(countPart)}</div>`;
  }
  // A live activity line for the other card kinds: the placeholder copy
  // above covers the reading card; everywhere else the line joins the
  // thumbnail overlay (e.g. a ripping drive queued behind another disc's
  // info run).
  const activityHtml = act && info.kind !== 'reading' ? activityLine(st, act) : '';
  // One suggestion line, decided server-side (Suggestion disposition): the
  // renderer prints copy per kind and never re-derives a position.
  let suggestionHtml = '';
  if (d.suggestion) {
    const pos = `S${String(d.suggestion.season).padStart(2, '0')}E${String(d.suggestion.episode).padStart(2, '0')}`;
    const label = d.suggestion.kind === 'suggested' ? 'Suggested for this disc' : 'Up next';
    suggestionHtml = `<div class="next-up">${esc(label)}: ${pos}</div>`;
  }

  // Needs your input: the server decided (View's ShowNeedsInput — naming was
  // tried on a ready drive and produced nothing, and the card has no input
  // affordance). This template only prints the cue.
  let needsInputHtml = '';
  if (d.show_needs_input) {
    needsInputHtml = `<div class="needs-input" role="status">⚠ Needs your input — no title match, nothing to suggest</div>`;
  }

  // The card's transfer mirror lines (server-declared, GLOSSARY.md:
  // Transfer): one per in-flight transfer from this drive's sessions.
  // The percent/speed patch live from the transfer overlay, keyed by rip
  // id (ADR-0015's slot-patch pattern); the row list itself is the View's
  // fact, so a new disc ripping mid-transfer coexists with the old line.
  const outboundHtml = (d.transfers || [])
    .map(t => `<div class="disc-info transfer-mirror" data-transfer-mirror="${t.id}" data-transfer-title="${esc(t.title || '')}">${t.title ? `${esc(t.title)} — ` : ''}Transferring to library…</div>`)
    .join('');

  let progressHtml = '';
  if (isRipping) {
    const p = st.progress[d.path];
    // Preparing and Analyzing have no honest percent (nothing is written
    // yet): the bar stays indeterminate and the stage line names the phase
    // with its elapsed time (ADR-0023).
    const isTimed = p && (p.rip_phase === 'preparing' || p.rip_phase === 'analyzing');
    const bar = isTimed
      ? `<div class="progress-bar indeterminate"><div class="fill" id="progress-${esc(d.path)}"></div></div>`
      : `<div class="progress-bar"><div class="fill" style="width: ${p ? p.percent : 0}%" id="progress-${esc(d.path)}"></div></div>`;
    progressHtml = `
      ${bar}
      <div class="speed-info" id="speed-${esc(d.path)}">${esc(formatProgress(p, d.path))}</div>`;
  }

  // The thumbnail overlay: every transient row (activity, suggestion,
  // needs-input, rip progress) floats over the poster's bottom edge, so a
  // state change never adds layout height — the card's row set is identical
  // in no_disc / ready / ripping / complete and the height is constant.
  const overlayRows = [
    activityHtml,
    suggestionHtml,
    anchorHtml,
    needsInputHtml,
    progressHtml,
    outboundHtml,
  ].join('');
  const thumbOverlay = overlayRows
    ? `<div class="thumb-overlay">${overlayRows}</div>`
    : '';

  // The card's fixed action slots: the state's primary action in slot one,
  // eject/retract always in slot two — the buttons never move when the
  // state changes (both slots are always present; an N/A slot is empty
  // reserved space, the placeholders keep their state-communicating copy).
  // Slot one prints the View's stamped verb (the driveAction disposition,
  // the same read projection as the Disc-info line): cancel_rip aborts the
  // busy rip, disarm aborts the armed idle drive, start offers Rip, and
  // none keeps the disabled placeholder whose copy is this renderer's
  // (Loading... while the disc reads, the grey Rip everywhere else —
  // Armed (auto-rip) took the Abort branch server-side).
  let primaryAction;
  switch (d.primary) {
    case 'cancel_rip':
      primaryAction = `<button class="btn btn-warning" data-cmd="rip.cancel" data-rip="${activeRip.id}" ${busy(st, 'rip.cancel', { rip: activeRip.id }) ? 'disabled' : ''}>Abort</button>`;
      break;
    case 'disarm':
      primaryAction = `<button class="btn btn-warning" data-cmd="drive.disarm" data-drive-index="${index}" ${busy(st, 'drive.disarm', { driveIndex: index }) ? 'disabled' : ''}>Abort</button>`;
      break;
    case 'start':
      primaryAction = `<button class="btn btn-primary" data-cmd="drive.start" data-drive-index="${index}" ${busy(st, 'drive.start', { driveIndex: index }) ? 'disabled' : ''}>Rip</button>`;
      break;
    case 'complete':
      primaryAction = `<button class="btn btn-secondary" disabled>Complete</button>`;
      break;
    default:
      primaryAction = `<button class="btn btn-secondary" disabled>${isLoading ? 'Loading...' : 'Rip'}</button>`;
  }
  // The armed hue is the card-state the stamped verb already encodes: an
  // armed card's slot-one is always cancel-or-disarm.
  const armed = d.primary === 'cancel_rip' || d.primary === 'disarm';
  // Slot two: the eject toggle. After one of our ejects the tray is out and
  // the same button retracts it; the flip back to Eject rides the command
  // refetch or the disc's return (GLOSSARY.md: Retract (a tray)).
  const ejectAction = d.retractable
    ? `<button class="btn btn-secondary" data-cmd="drive.retract" data-drive-index="${index}" ${busy(st, 'drive.retract', { driveIndex: index }) ? 'disabled' : ''}>Retract</button>`
    : `<button class="btn btn-danger" data-cmd="drive.eject" data-drive-index="${index}" ${busy(st, 'drive.eject', { driveIndex: index }) ? 'disabled' : ''}>Eject</button>`;

  const mediaBadge = d.media_type === 'tv'
    ? '<span class="media-badge media-tv">TV</span>'
    : d.media_type === 'movie' ? '<span class="media-badge media-movie">Movie</span>' : '';

  return `
    <div class="drive-card${armed ? ' armed' : ''}" data-drive="${esc(d.path)}">
      <div class="drive-thumbnail clickable" role="button" aria-label="Search metadata" data-cmd="search.open" data-mode="drive" data-drive-index="${index}">
        ${info.poster ? `<img src="${esc(info.poster)}" class="poster" alt="">` : '<div class="poster placeholder"></div>'}
        ${thumbOverlay}
      </div>
      <div class="header">
        <span class="name">${esc(d.name)}</span>
        ${mediaBadge}
        <span class="state-badge ${stateClass}">${stateLabel}</span>
      </div>
      ${discInfoHtml}
      ${anchorHtml}
      <div class="card-footer">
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
      <div class="card-actions">
        <div class="action-slot">${primaryAction}</div>
        <div class="action-slot">${ejectAction}</div>
      </div>
      </div>
    </div>
  `;
}

// --- MakeMKV activity copy (ADR-0026): the card's answer to "what is
// makemkvcon doing". The server decides state/detail/holder/started_at;
// this is only the sentences for them, never a re-derivation.

// activityLine renders one MakeMKV activity line: transition-only copy —
// what the run is, never how long (a frozen number lies; ADR-0026). The
// holder drive's name is a display lookup on the drives the state holds.
function activityLine(st, act) {
  const holder = st.drives.find(x => x.path === act.holder);
  const holderName = holder ? holder.name : act.holder;
  let text;
  if (act.state === 'waiting' && act.detail === 'waiting_info') {
    text = holderName
      ? `Waiting for MakeMKV to free up — ${holderName}'s info run`
      : 'Waiting for MakeMKV to free up';
  } else {
    text = 'Reading disc — asking MakeMKV';
  }
  return `<div class="disc-info activity-line">${esc(text)}</div>`;
}

// --- progress formatting (client-side by decision; the port carries raw numbers)

// elapsedSuffix formats how long the current phase has run, from the
// server-declared phase_started (unix seconds); empty when the phase start
// is unknown (the line then carries no time and never lies).
function elapsedSuffix(p) {
  if (!p.phase_started) return '';
  return formatETA(Math.max(0, Date.now() / 1000 - p.phase_started));
}

function formatETA(sec) {
  if (sec < 60) return `${Math.round(sec)}s`;
  const min = Math.floor(sec / 60);
  const s = Math.round(sec % 60);
  return s > 0 ? `${min}m ${s}s` : `${min}m`;
}

export function formatProgress(p) {
  if (!p) return '';
  if (p.rip_phase === 'preparing') {
    if (p.detail === 'waiting_info') {
      return 'Waiting for disc info — another disc is being read';
    }
    return `Preparing… ${elapsedSuffix(p)}`;
  }
  if (p.rip_phase === 'analyzing') {
    return `Analyzing disc… ${elapsedSuffix(p)}`;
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
    titlesHtml = r.titles.map((t, ti) => titleRow(st, r, t, ti)).join('');
  }

  // The row's one affordance is the server's disposition (the View's
  // ripAction): the renderer prints it and never re-branches on state.
  let actions = '';
  switch (r.action) {
    case 'cancel_transfer':
      // The button changes role with the phase: while a Transfer copies, this
      // same button cancels it — the row never grows extra buttons.
      actions = `<button class="btn btn-warning" data-cmd="rip.cancelTransfer" data-rip="${r.id}">Cancel transfer</button>`;
      break;
    case 'resolve_collision': {
      const list = (r.collision || []).map(p => esc(p.split('/').pop() || p)).join(', ');
      actions = `
        <div class="collision-question">
          <div class="collision-q">Already in the library: ${list} — override?</div>
          <button class="btn btn-warning btn-small" data-cmd="rip.resolveCollision" data-rip="${r.id}" data-override="true">Override & accept</button>
          <button class="btn btn-small" data-cmd="rip.resolveCollision" data-rip="${r.id}" data-override="false">Don't accept</button>
        </div>`;
      break;
    }
    case 'accept':
      // The Accept submit carries the season/first-episode the inline
      // anchor inputs hold (read at dispatch time by ui.js): the post-rip
      // answer re-resolves the placement (GLOSSARY.md: Anchor).
      actions = `<button class="btn btn-success" data-cmd="rip.accept" data-rip="${r.id}" data-season-field="rip-anchor-season-${r.id}" data-episode-field="rip-anchor-episode-${r.id}" ${busy(st, 'rip.accept', { rip: r.id }) ? 'disabled' : ''}>Accept & Move</button>`;
      break;
    case 'accept_all':
      actions = `<button class="btn btn-success" data-cmd="rip.acceptAllTitles" data-rip="${r.id}">Accept All & Move</button>`;
      break;
    case 'search':
      actions = `<button class="btn btn-primary" data-cmd="search.open" data-mode="rip" data-rip="${r.id}">Search</button>`;
      break;
  }

  // The resolved starting position: the Anchor (first episode) when the
  // server stored one, else the rip's existing season fields; nothing
  // prints when neither names a position.
  const startSeason = (r.anchor && r.anchor.season) || r.season_number || 0;
  const startEpisode = (r.anchor && r.anchor.episode) || r.episode_number || 1;
  const autofillHtml = (r.media_type === 'tv' && startSeason > 0)
    ? `<div class="next-up">Autofilled from library: starting S${String(startSeason).padStart(2, '0')}E${String(startEpisode).padStart(2, '0')}</div>`
    : '';

  // The accept-queue confirmation (the Episode estimate cluster + Anchor):
  // the estimate line names the count only when the server measured one,
  // and a completed TV rip edits its season + first episode right on the
  // row — the Accept submit reads those inputs at dispatch time.
  const estimate = r.episode_estimate || 0;
  let estimateHtml = '';
  let ripAnchorHtml = '';
  if (r.media_type === 'tv' && (r.anchor || estimate > 0 || r.season_number > 0)) {
    if (estimate > 0) {
      estimateHtml = `<div class="estimate-line">This disc looks like it holds ${esc(String(estimate))} episodes</div>`;
    }
    const season = (r.anchor && r.anchor.season) || r.season_number || 1;
    const episode = (r.anchor && r.anchor.episode) || r.episode_number || 1;
    ripAnchorHtml = `
      <div class="anchor-row">
        <label class="anchor-field">Season <input type="number" min="1" id="rip-anchor-season-${r.id}" value="${esc(String(season))}"></label>
        <label class="anchor-field">First episode <input type="number" min="1" id="rip-anchor-episode-${r.id}" value="${esc(String(episode))}"></label>
      </div>`;
  }

  const mediaBadge = r.media_type === 'tv'
    ? '<span class="media-badge media-tv">TV</span>'
    : r.media_type === 'movie' ? '<span class="media-badge media-movie">Movie</span>' : '';

  // A parked transfer failure (FailTransfer): the row stays complete and
  // re-acceptable — the Accept & Move button above is the Retry.
  const parkedErrorHtml = (r.state === 'complete' && r.error)
    ? `<div class="accept-error" role="status">${esc(r.error)}</div>`
    : '';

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
      ${parkedErrorHtml}
      ${ripAnchorHtml}
      ${estimateHtml}
      ${autofillHtml}
      <div class="transfer-slot" data-transfer-slot="${r.id}">${transferSlotHtml(st.transfers[r.id])}</div>
      ${hasTitles ? `<div class="titles-panel">${titlesHtml}</div>` : ''}
    </div>
  `;
}

// The title row's one affordance is the server's stamped action (the
// View's titleAction): the renderer prints it and never re-derives it —
// the old branch chain (allAccepted/anyPending/anyAccepting) is deleted.
function titleRow(st, r, t, ti) {
  const isAccepted = t.state === 'accepted';
  const isAccepting = t.state === 'accepting';
  const isError = t.state === 'error';

  const statusIcon = isAccepted ? '✓' : isAccepting ? '⏳' : isError ? '✗' : '○';
  const statusColor = isAccepted ? 'var(--success)' : isAccepting ? 'var(--warning)' : isError ? 'var(--error)' : 'var(--muted)';
  const statusText = isAccepted ? 'Moved' : isAccepting ? 'Moving...' : isError ? t.error || 'Error' : 'Pending';

  const acceptedName = t.match ? `${esc(t.match.title)} (${esc(t.match.year)})` : esc(t.accepted_name || t.source_file);
  const pathDisplay = t.proposed_destination ? `<div class="title-path">→ ${esc(t.proposed_destination)}</div>` : '';
  const pathAfter = t.destination ? `<div class="title-path">✓ ${esc(t.destination)}</div>` : '';

  // The accept button's disable is the server-stamped accepting fact: a
  // title accept in flight holds every other pending title's button.
  let affordance = '';
  switch (t.action) {
    case 'accept':
      affordance = `<button class="btn btn-success btn-small" data-cmd="rip.acceptTitle" data-rip="${r.id}" data-title-index="${ti}" ${t.accepting ? 'disabled' : ''}>Accept</button>`;
      break;
    case 'collision':
      // A parked Collision hold renders its Override question on the
      // colliding title's row; resolveCollision answers it for the rip.
      affordance = `
    <div class="collision-question">
      <div class="collision-q">Already in the library — override?</div>
      <button class="btn btn-warning btn-small" data-cmd="rip.resolveCollision" data-rip="${r.id}" data-override="true">Override &amp; accept</button>
      <button class="btn btn-small" data-cmd="rip.resolveCollision" data-rip="${r.id}" data-override="false">Don't accept</button>
    </div>`;
      break;
  }

  return `
    <div class="title-item ${isError ? 'title-error' : ''}">
      <span class="title-status" style="color: ${statusColor};" title="${esc(statusText)}">${statusIcon}</span>
      <span class="title-name">${acceptedName}</span>
      ${pathDisplay}
      ${pathAfter}
      ${isError ? `<span class="title-error-msg">${esc(t.error)}</span>` : ''}
      ${affordance}
    </div>
  `;
}

// transferSlotHtml renders the live Transfer bar for a rip's row; empty while
// nothing copies. The markup's one home: the Transfer overlay's patch path
// (ui.js) calls the same renderer, so the transfer-live markup never forks.
// The sentence itself is transferText's — shared with the drive card's
// transfer-mirror line, which patches via textContent (no escaping there).
export function transferSlotHtml(t) {
  if (!t) return '';
  const name = t.name ? `${esc(t.name)} — ` : '';
  return `<div class="transfer-live">${name}${transferText(t)}</div>`;
}

// transferText composes the live Transfer sentence. The raw name is left to
// the callers: the slot markup pre-escapes it, the mirror's textContent
// needs no escaping.
export function transferText(t) {
  const pct = Math.max(0, Math.min(100, Math.round(t.percent || 0)));
  const speed = t.speed_mbps ? ` · ${Math.round(t.speed_mbps)} MB/s` : '';
  return `Transferring to library… ${pct}%${speed}`;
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

// nextFromOtherAnchors returns the first unclaimed position past the
// furthest stored anchor on another drive for the picked series, or null
// when no anchor matches (identity: provider+ext_id, else title+year;
// manual picks never match).
function nextFromOtherAnchors(st, picked) {
  if (!picked || picked.provider === 'manual' || !picked.title) return null;
  let best = null;
  for (const [idx, d] of (st.drives || []).entries()) {
    if (idx === st.search.driveIndex || !d?.anchor || d.anchor.episode <= 0 || d.anchor.season <= 0) continue;
    const same = (picked.ext_id && d.canonical_ext_id && picked.ext_id === d.canonical_ext_id
      && (!picked.provider || !d.canonical_provider || picked.provider === d.canonical_provider))
      || (!picked.ext_id && d.canonical_name && picked.title.toLowerCase() === d.canonical_name.toLowerCase()
        && (!picked.year || !d.canonical_year || picked.year === d.canonical_year));
    if (!same) continue;
    const end = d.anchor.episode + Math.max(d.anchor.count || 0, 1) - 1;
    if (!best || end + 1 > best.episode) best = { season: d.anchor.season, episode: end + 1 };
  }
  return best;
}

// --- search modal + dir browser -----------------------------------------------

// Step two of the TV two-step: a dedicated anchor screen for the picked
// title (provider pick or manual name). Pure from state — seeding order
// is a preserved draft, then the row's stored anchor, then the Suggestion
// disposition, then S1E1; the count comes from the row's episode_estimate
// (0 while pending, named as such rather than claimed). The summary is
// the default view; Adjust reveals the three stacked fields.
function searchAnchorHtml(st) {
  if (st.search.picked == null) return '';
  const row = st.search.mode === 'drive'
    ? st.drives[st.search.driveIndex]
    : (st.rips || []).find(r => r.id === st.search.ripId);
  const draft = st.search.draft;
  const picked = (st.search.results || [])[st.search.picked];
  // Pre-pick the server cannot know this disc's identity, so its
  // suggestion cannot offset by in-flight rips. Other drives' stored
  // anchors (the same reservations the View offsets by) are the one
  // identity-bearing fact the modal has: take the first unclaimed
  // episode past the furthest same-series anchor, same season.
  const other = st.search.mode === 'drive' ? nextFromOtherAnchors(st, picked) : null;
  const season = draft?.season || row?.anchor?.season || row?.suggestion?.season || other?.season || 1;
  const episode = draft?.episode || row?.anchor?.episode || row?.suggestion?.episode || other?.episode || 1;
  const count = draft?.count || row?.episode_estimate || 0;
  const name = st.search.picked === 'manual'
    ? (st.search.title || '').trim()
    : picked?.title || '';
  const heading = st.search.picked === 'manual'
    ? `“${name}” (your manual name)`
    : (name || 'Set the anchor');
  const meta = st.search.picked === 'manual' ? '' : (picked?.year ? `<div class="anchor-meta">${esc(String(picked.year))} · TV</div>` : '<div class="anchor-meta">TV</div>');
  const countText = count > 0 ? String(count) : 'estimating…';
  const confirm = st.search.adjusting
    ? `<button type="button" class="btn btn-success" data-cmd="search.confirm" data-season-field="search-anchor-season" data-episode-field="search-anchor-episode" data-count-field="search-anchor-count">Confirm</button>`
    : `<button type="button" class="btn btn-success" data-cmd="search.confirm" data-season="${season}" data-episode="${episode}" data-count="${count}"${count > 0 ? '' : ' disabled'}>Confirm</button>`;
  const fields = st.search.adjusting ? `
    <div class="anchor-fields">
      <label class="anchor-field"><span>Season</span><input type="number" min="1" id="search-anchor-season" value="${esc(String(season))}"></label>
      <label class="anchor-field"><span>First episode</span><input type="number" min="1" id="search-anchor-episode" value="${esc(String(episode))}"></label>
      <label class="anchor-field"><span>Episodes on this disc</span><input type="number" min="0" id="search-anchor-count" value="${count > 0 ? esc(String(count)) : ''}"${count > 0 ? '' : ' placeholder="Estimating…"'}></label>
    </div>` : '';
  return `
    <div class="anchor-screen">
      <h4 class="anchor-heading">${esc(heading)}</h4>
      ${meta}
      <p class="anchor-summary">Season ${season} · starts at episode ${episode} · Episodes on this disc: ${countText}</p>
      ${fields}
      <div class="anchor-actions">
        <button type="button" class="btn btn-secondary" data-cmd="search.back"${st.search.adjusting ? ' data-season-field="search-anchor-season" data-episode-field="search-anchor-episode" data-count-field="search-anchor-count"' : ''}>← Change title</button>
        ${st.search.adjusting ? '' : `<button type="button" class="btn btn-secondary" data-cmd="search.adjust">Adjust</button>`}
        ${confirm}
      </div>
    </div>`;
}

export function renderSearchResults(st) {
  // Step two replaces the results entirely; the search chrome is hidden
  // by ui.js while picked is set.
  if (st.search.picked != null) return searchAnchorHtml(st);
  if (st.search.busy) return `<p style="color: var(--text-secondary); text-align: center;">Searching…</p>`;
  const results = st.search.results || [];
  // The manual-name escape (ADR-0024's reserved one, re-added inside the
  // modal): when no provider answered, the typed query itself can become
  // the name, with the modal's Movie/TV toggle as its media type. Always
  // offered while a name is typed — never a second card affordance.
  const name = (st.search.title || '').trim();
  const manual = name
    ? `<button type="button" class="btn btn-secondary" data-cmd="search.manual" style="margin: 8px auto 0; display: block;">Use “${esc(name)}” as the ${st.search.mediaType === 'tv' ? 'series' : 'movie'} name</button>`
    : '';
  if (!results.length) {
    const hint = st.search.mode === 'drive' ? ' — set the name below, or leave the disc as-is' : '';
    return `<p style="color: var(--text-secondary); text-align: center;">No results found${hint}</p>${manual}`;
  }
  return results.map((r, i) => `
    <div class="search-result" data-idx="${i}" data-cmd="search.pick" role="button">
      ${r.poster ? `<img src="${esc(r.poster)}" class="poster" alt="">` : '<div class="poster"></div>'}
      <div class="info">
        <div class="title">${esc(r.title)} ${r.is_tv ? '<span class="media-badge media-tv">TV</span>' : '<span class="media-badge media-movie">Movie</span>'}</div>
        <div class="year">${esc(r.year || '')}</div>
      </div>
    </div>
  `).join('') + manual;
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
