// Render tests — pure state → HTML string assertions.
// The Collision hold question, the DiscInfo disposition branches, the action
// buttons and transfer slots are printed here from state; these tests pin
// the kind → branch mapping.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { renderDrives, renderRips, renderLibrarySeries, renderSearchResults } from '../render.js';

const base = { progress: {}, transfers: {}, inFlight: {} };

const drive = (over = {}) => ({
  path: '/dev/sr0', name: 'BD-RE', state: 'ready', has_disc: true,
  disc_name: 'MOVIE', auto_naming_enabled: true, auto_sequence_enabled: true,
  autorip_enabled: false, ...over,
});

// The manual-name escape (ADR-0024's reserved one): the modal offers the
// typed query as the name whenever one is typed — empty state and under
// results alike — never as a card affordance.
test('search modal offers the typed name as the manual escape', () => {
  const empty = renderSearchResults({ search: { title: 'Yakari', mediaType: 'tv', results: [], busy: false } });
  assert.ok(empty.includes('No results found'), 'empty state copy');
  assert.ok(empty.includes('data-cmd="search.manual"'), 'empty state offers the escape');
  assert.ok(empty.includes('series'), 'TV toggle labels the escape series');

  const withResults = renderSearchResults({
    search: { title: 'Dune', mediaType: 'movie', results: [{ provider: 'omdb', title: 'Dune', year: 1984 }], busy: false },
  });
  assert.ok(withResults.includes('data-cmd="search.pick"'), 'results still pick');
  assert.ok(withResults.includes('data-cmd="search.manual"'), 'escape offered under results too');

  const busy = renderSearchResults({ search: { title: 'Dune', mediaType: 'movie', results: [], busy: true } });
  assert.ok(!busy.includes('search.manual'), 'no escape while searching');

  const noName = renderSearchResults({ search: { title: '', mediaType: 'movie', results: [], busy: false } });
  assert.ok(!noName.includes('search.manual'), 'no escape without a typed name');
});

// ADR-0023 stage lines: the renderer owns the copy per server-declared
// RipPhase. Preparing/Analyzing hold the bar indeterminate; the elapsed
// time derives from the server's phase_started.
test('stage lines: preparing, waiting, analyzing, saving', () => {
  const card = (p) => renderDrives({
    ...base,
    drives: [drive({ state: 'ripping' })],
    progress: { '/dev/sr0': p },
  });

  // Preparing with a phase start: named stage + elapsed, indeterminate bar.
  let html = card({ rip_phase: 'preparing', phase_started: Math.floor(Date.now() / 1000) - 12 });
  assert.ok(/Preparing… 1[23]s/.test(html), 'preparing stage line with elapsed seconds');
  assert.ok(html.includes('indeterminate'), 'preparing bar is indeterminate');

  // Preparing queued behind another drive's info run: the honest sentence.
  html = card({ rip_phase: 'preparing', detail: 'waiting_info', phase_started: Math.floor(Date.now() / 1000) - 60 });
  assert.ok(html.includes('Waiting for disc info — another disc is being read'), 'waiting sentence');
  assert.ok(html.includes('indeterminate'));

  // Analyzing: named stage + elapsed.
  html = card({ rip_phase: 'analyzing', phase_started: Math.floor(Date.now() / 1000) - 92 });
  assert.ok(html.includes('Analyzing disc…'), 'analyzing stage line');
  assert.ok(/1m 3[23]s/.test(html), 'elapsed minutes shown');
  assert.ok(html.includes('indeterminate'));

  // Saving: real percent bar, saving copy — no indeterminate.
  html = card({ rip_phase: 'saving', percent: 42.5, speed_mbps: 6.1, total_bytes: 1000, estimated_total: 2000, title_index: 3, title_total: 12 });
  assert.ok(html.includes('Saving title 3 of 12'));
  assert.ok(html.includes('43%'));
  assert.ok(html.includes('width: 42.5%'));
  assert.ok(!html.includes('indeterminate'), 'saving bar is determinate');
});

// The eject/retract toggle (GLOSSARY.md: Retract (a tray)): after one of
// our ejects the same slot retracts the tray; the flip back rides state.
test('retractable drive retracts instead of ejecting, same slot', () => {
  const card = (over) => renderDrives({ ...base, drives: [drive({ state: 'no_disc', has_disc: false, ...over })] });

  let html = card({ retractable: true });
  assert.ok(html.includes('data-cmd="drive.retract"'), 'retract offered after our eject');
  assert.ok(!html.includes('data-cmd="drive.eject"'), 'no eject while the offer stands');

  html = card({});
  assert.ok(html.includes('data-cmd="drive.eject"'), 'plain eject without an outstanding eject of ours');
  assert.ok(!html.includes('data-cmd="drive.retract"'), 'no retract without the offer');
});

// Fixed action slots: both slots always render, the eject button lives in
// the second slot in every state, and the conditional rows keep their
// reserved containers even when empty.
test('drive card slots and rows stay in place across states', () => {
  const slots = (html) => {
    const m = html.match(/<div class="card-actions">([\s\S]*?)<\/div>\s*<\/div>/);
    return (m ? m[1] : '').match(/<div class="action-slot">/g) || [];
  };
  const secondSlot = (html) => {
    const m = html.match(/<div class="action-slot">.*<\/div>\s*<div class="action-slot">([\s\S]*?)<\/div>/);
    return m ? m[1] : '';
  };

  const empty = renderDrives({ ...base, drives: [drive({ state: 'no_disc', has_disc: false })] });
  const ripping = renderDrives({
    ...base,
    drives: [drive({ state: 'ripping', active_rip: { id: 7, state: 'ripping' }, autorip_armed: true, autorip_enabled: true })],
    progress: { '/dev/sr0': { rip_phase: 'saving', percent: 40, speed_mbps: 6, total_bytes: 1000, estimated_total: 2000, title_index: 1, title_total: 2, phase_started: 0 } },
  });

  for (const html of [empty, ripping]) {
    assert.equal(slots(html).length, 2, 'both action slots always render');
    assert.ok(secondSlot(html).includes('data-drive-index="0"'), 'eject/retract lives in the second slot');
  }

  // Transient rows live in the poster overlay: they add no layout height,
  // so the card's row set (and height) is identical in every state.
  assert.ok(!empty.includes('thumb-overlay'), 'no overlay without transient rows');
  assert.ok(ripping.includes('thumb-overlay'), 'ripping carries the overlay');
  assert.ok(ripping.includes('card-progress') || ripping.includes('progress-bar'), 'progress rides the overlay');
  assert.ok(secondSlot(empty).includes('>Eject</button>'), 'no-disc eject in slot two');
  assert.ok(ripping.includes('>Abort</button>'), 'ripping abort in slot one');
  // The grey Rip is always present when the drive is not armed (Armed
  // (auto-rip)): no-disc renders it disabled instead of an empty slot.
  assert.ok(empty.includes('<button class="btn btn-secondary" disabled>Rip</button>'), 'no-disc grey Rip in slot one');
  assert.ok(ripping.includes('drive-card armed'), 'armed ripping card carries the green-hue class');
});

// Abort is present whenever the drive is armed, running rip or idle; the
// running case cancels the rip, the idle case disarms.
test('armed card shows Abort in both idle and ripping states', () => {
  const idle = renderDrives({
    ...base,
    drives: [drive({ state: 'no_disc', has_disc: false, autorip_armed: true, autorip_enabled: true })],
  });
  const ripping = renderDrives({
    ...base,
    drives: [drive({ state: 'ripping', active_rip: { id: 7, state: 'ripping' }, autorip_armed: true, autorip_enabled: true })],
  });
  assert.ok(idle.includes('data-cmd="drive.disarm"'), 'idle armed → disarm Abort');
  assert.ok(idle.includes('>Abort</button>'), 'idle armed shows Abort, not grey Rip');
  assert.ok(!idle.includes('drive.start'), 'armed card never offers Rip');
  assert.ok(ripping.includes('data-cmd="rip.cancel"'), 'ripping armed → rip.cancel Abort');
});

// Armed needs both the gate and the Autorip plan; neither alone shows it.
test('armed hue requires gate and plan', () => {
  const gateOnly = renderDrives({
    ...base,
    drives: [drive({ state: 'no_disc', has_disc: false, autorip_armed: true })],
  });
  const planOnly = renderDrives({
    ...base,
    drives: [drive({ state: 'no_disc', has_disc: false, autorip_enabled: true })],
  });
  assert.ok(!gateOnly.includes('drive-card armed'), 'gate without plan is not armed');
  assert.ok(!planOnly.includes('drive-card armed'), 'plan without gate is not armed');
  assert.ok(!gateOnly.includes('drive.disarm'), 'gate without plan offers no Abort');
});

test('queued accept renders the rip-level Undo on the drive card', () => {
  const html = renderDrives({
    ...base,
    drives: [drive({
      state: 'complete',
      disc_info: { kind: 'named', title: 'Movie', year: 2019, raw: 'MOVIE', action: 'undo_rip', poster: 'http://p/1.jpg' },
      active_rip: { id: 7, state: 'queued', title: 'Movie' },
    })],
  });
  assert.ok(html.includes('data-cmd="rip.undo"'), 'queued accept → rip undo');
  assert.ok(html.includes('data-rip="7"'));
  assert.ok(html.includes('data-cmd="drive.accept"') === false, 'no plain accept alongside the undo');
});

test('drive-level accepted name renders the drive undo', () => {
  const html = renderDrives({
    ...base,
    drives: [drive({
      state: 'complete',
      disc_info: { kind: 'named', title: 'Movie', year: 2019, raw: 'MOVIE', action: 'undo_accept' },
    })],
  });
  assert.ok(html.includes('data-cmd="drive.undoAccept"'));
  assert.ok(html.includes('Movie'));
  assert.ok(html.includes('(2019)'));
});

test('the five disposition kinds print their branch', () => {
  const named = renderDrives({
    ...base,
    drives: [drive({ disc_info: { kind: 'named', title: 'Movie', year: 2019, raw: 'MOVIE', action: 'accept' } })],
  });
  assert.ok(named.includes('raw-name') && named.includes('canonical-name'));
  assert.ok(named.includes('data-cmd="drive.accept"'));

  const ask = renderDrives({
    ...base,
    drives: [drive({ disc_info: { kind: 'ask_name', raw: 'MOVIE' } })],
  });
  assert.ok(!ask.includes('name-input'), 'ask_name renders no inline input (ADR-0024: one naming affordance)');
  assert.ok(ask.includes('data-cmd="search.open"'), 'ask_name renders the search button');

  const reading = renderDrives({
    ...base,
    drives: [drive({ state: 'loading', disc_info: { kind: 'reading' } })],
  });
  assert.ok(reading.includes('Reading disc...'));

  const plain = renderDrives({
    ...base,
    drives: [drive({ disc_info: { kind: 'plain' } })],
  });
  assert.ok(plain.includes('Disc present'));

  const empty = renderDrives({
    ...base,
    drives: [drive({ state: 'no_disc', has_disc: false, disc_info: { kind: 'empty' } })],
  });
  assert.ok(empty.includes('No disc'));
});

test('collision hold renders the Override question on the stamped title row', () => {
  const html = renderRips({
    ...base,
    rips: [{
      id: 42, disc_name: 'SHOW', state: 'complete', media_type: 'tv',
      action: 'none',
      titles: [{
        source_file: 'SHOW_t00.mkv', state: 'pending', is_main_file: true,
        accepted_name: 'Show', action: 'collision',
      }],
    }],
  });
  assert.ok(html.includes('collision-question'));
  assert.ok(html.includes('data-cmd="rip.resolveCollision"'));
  assert.ok(html.includes('data-override="true"'));
  assert.ok(html.includes('data-override="false"'));
  assert.ok(!html.includes('data-cmd="rip.acceptTitle"'), 'colliding title has no plain accept button');
});

// The per-title accept affordance is the server's stamped action: the
// renderer prints it and disables on the stamped accepting fact — it
// never re-derives the old allAccepted/anyPending/anyAccepting chain.
test('per-title actions print their branch from the stamp', () => {
  const rips = [
    {
      id: 46, disc_name: 'SHOW', state: 'complete', media_type: 'tv', action: 'accept_all',
      titles: [
        { source_file: 't00.mkv', state: 'accepted', is_main_file: true, accepted_name: 'Ep 0', action: 'none' },
        { source_file: 't01.mkv', state: 'pending', accepted_name: 'Ep 1', action: 'accept', accepting: true },
        { source_file: 't02.mkv', state: 'error', error: 'no match', accepted_name: 'Ep 2', action: 'none' },
      ],
    },
  ];
  const html = renderRips({ ...base, rips });
  const acceptButtons = html.match(/data-cmd="rip.acceptTitle"/g) || [];
  assert.equal(acceptButtons.length, 1, 'only the pending uncollided title offers accept');
  assert.ok(/data-title-index="1"[^>]*disabled/.test(html), 'the accepting fact disables the button');
  assert.ok(!html.includes('collision-question'), 'no collision question without the stamped action');
});

test('whole-rip collision question lists the colliding files', () => {
  const html = renderRips({
    ...base,
    rips: [{ id: 43, disc_name: 'MOVIE', state: 'complete', action: 'resolve_collision', collision: ['/lib/Movie (2019)/a.mkv'] }],
  });
  assert.ok(html.includes('a.mkv'));
  assert.ok(html.includes('data-cmd="rip.resolveCollision"'));
});

test('transfer slot renders the live bar for a transferring rip', () => {
  const html = renderRips({
    ...base,
    transfers: { 42: { percent: 33, speed_mbps: 12 } },

    rips: [{ id: 42, disc_name: 'MOVIE', state: 'complete', action: 'cancel_transfer' }],
  });
  assert.ok(html.includes('transfer-live'));
  assert.ok(html.includes('33%'));
  assert.ok(html.includes('data-cmd="rip.cancelTransfer"'));
});

// The slot names what moves: the server stamps the moving title's name on
// the transfer slot; without one the bare line prints.
test('transfer slot names the moving title', () => {
  const html = renderRips({
    ...base,
    transfers: { 42: { percent: 33, speed_mbps: 12, name: 'Toy Story' } },
    rips: [{ id: 42, disc_name: 'MOVIE', state: 'complete', action: 'cancel_transfer' }],
  });
  assert.ok(html.includes('Toy Story — Transferring to library… 33%'), `got: ${html.match(/transfer-live">([^<]*)</)?.[1]}`);
});

// The drive card's mirror line carries the name from the first render —
// not only after the first live patch.
test('transfer mirror names the moving title from the snapshot', () => {
  const html = renderDrives({
    ...base,
    drives: [drive({ transfers: [{ id: 7, title: 'Toy Story' }] })],
  });
  assert.ok(html.includes('Toy Story — Transferring to library…'), `got: ${html.match(/transfer-mirror[^>]*>([^<]*)</)?.[1]}`);
});

test('episode runs collapse with an en-dash', () => {
  const html = renderLibrarySeries({
    ...base,
    library: {
      movies: 1, episodes: 6, scanned_at: '2026-12-10T10:00:00Z',
      series: [{ title: 'Show', year: 2020, seasons: [{ season: 1, episodes: [1, 2, 3, 5, 6, 9] }], next_season: 2, next_episode: 1 }],
      entries: [{ media_type: 'movie', title: 'Film', year: 1999 }],
    },
  });
  assert.ok(html.includes('1–3'), 'run of 3 collapses to an en-dash');
  assert.ok(html.includes('5, 6'), 'run of 2 stays individual');
  assert.ok(html.includes('Up next: S02E01'));
});

test('accept-title and whole-rip accept buttons carry stable command data', () => {
  const html = renderRips({
    ...base,
    rips: [
      { id: 44, disc_name: 'MOVIE', state: 'complete', action: 'accept', match: { title: 'Movie', year: 2019 } },
      {
        id: 45, disc_name: 'SHOW', state: 'complete', media_type: 'tv', season_number: 1, action: 'none',
        titles: [{ source_file: 't00.mkv', state: 'pending', is_main_file: true, accepted_name: 'Ep 1', action: 'accept' }],
      },
    ],
  });
  assert.ok(html.includes('data-cmd="rip.accept"'));
  assert.ok(html.includes('data-cmd="rip.acceptTitle"'));
  assert.ok(html.includes('data-title-index="0"'));
});
