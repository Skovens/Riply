// Anchor (first episode) tests — inline fixtures matching the pinned wire
// contract (drives gain `anchor`, rips gain `anchor` + `episode_estimate`).
// The committed test/wire.json is NOT regenerated here; these tests carry
// their own fixtures.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { createStore } from '../store.js';
import { renderDrives, renderRips, renderSearchResults } from '../render.js';

// helpers -------------------------------------------------------------------

function setup() {
  const store = createStore();
  const effects = [];
  store.subscribe((state, effs) => effects.push(...effs));
  return { store, effects, state: () => store.state() };
}

function lastSend(effects, name) {
  for (let i = effects.length - 1; i >= 0; i--) {
    const e = effects[i];
    if (e.kind === 'send' && (!name || e.name === name)) return e;
  }
  return null;
}

function lastFetch(effects, view) {
  for (let i = effects.length - 1; i >= 0; i--) {
    if (effects[i].kind === 'fetch' && effects[i].view === view) return effects[i];
  }
  return null;
}

function seedMain(store, effects, main) {
  store.start();
  const fetch = lastFetch(effects, 'main');
  store.view('main', main, fetch.seq);
}

const base = { progress: {}, transfers: {}, inFlight: {} };
const tvResult = {
  provider: 'tmdb', ext_id: '7', title: 'Show', year: 2020,
  poster: 'http://p/1.jpg', is_tv: true,
};
const drive = (over = {}) => ({
  path: '/dev/sr0', name: 'BD-RE', state: 'ready', has_disc: true,
  disc_name: 'SHOW', auto_naming_enabled: true, auto_sequence_enabled: true,
  autorip_enabled: false, primary: 'none', ...over,
});

// --- drive card rendering ----------------------------------------------------

test('drive card renders the stored anchor as a display-only line', () => {
  const html = renderDrives({
    ...base,
    drives: [drive({
      media_type: 'tv',
      canonical_name: 'Show', canonical_year: 2020, canonical_provider: 'tmdb',
      canonical_ext_id: '7',
      disc_info: { kind: 'named', title: 'Show', year: 2020, raw: 'SHOW', action: 'accept', poster: 'http://p/1.jpg' },
      anchor: { season: 3, episode: 9, count: 4 },
    })],
  });
  assert.ok(!html.includes('drive.setName'), 'the card no longer edits anchors');
  assert.ok(!html.includes('drive-anchor-'), 'no anchor inputs on the card');
  assert.ok(html.includes('Anchored: S03E09 · 4 episodes'), 'position plus count prints');
});

test('a TV card without a stored anchor carries no anchor line; movies stay clean', () => {
  const fresh = renderDrives({
    ...base,
    drives: [drive({
      media_type: 'tv',
      canonical_name: 'Firefly', canonical_year: 2002, canonical_provider: 'tmdb', canonical_ext_id: '7',
      disc_info: { kind: 'named', title: 'Firefly', year: 2002, raw: 'FIREFLYUS_D1', action: 'accept' },
    })],
  });
  assert.ok(!fresh.includes('Anchored:'), 'no anchor line before one is stored');

  const countZero = renderDrives({
    ...base,
    drives: [drive({
      media_type: 'tv',
      disc_info: { kind: 'named', title: 'Show', action: 'accept' },
      anchor: { season: 2, episode: 1, count: 0 },
    })],
  });
  assert.ok(countZero.includes('Anchored: S02E01'), 'position prints without an estimate');
  assert.ok(!countZero.includes('episodes'), 'a zero estimate prints no count');
});

test('rip row shows the estimate line and resolved start; movie rows stay clean', () => {
  const html = renderRips({
    ...base,
    rips: [{
      id: 12, disc_name: 'SHOW', state: 'complete', media_type: 'tv',
      episode_estimate: 6, anchor: { season: 2, episode: 7 },
      action: 'accept', match: { title: 'Show', year: 2020 },
    }],
  });
  assert.ok(html.includes('This disc looks like it holds 6 episodes'), 'estimate line prints');
  assert.ok(html.includes('starting S02E07'), 'resolved start from the anchor');
  assert.ok(html.includes('id="rip-anchor-season-12" value="2"'), 'inline season input');
  assert.ok(html.includes('id="rip-anchor-episode-12" value="7"'), 'inline first-episode input');
  assert.ok(html.includes('data-season-field="rip-anchor-season-12"'), 'Accept names the season input');
  assert.ok(html.includes('data-episode-field="rip-anchor-episode-12"'), 'Accept names the episode input');

  // Existing season fields still resolve the start without an anchor.
  const legacy = renderRips({
    ...base,
    rips: [{
      id: 13, disc_name: 'SHOW', state: 'complete', media_type: 'tv',
      season_number: 4, episode_number: 2, action: 'accept',
    }],
  });
  assert.ok(legacy.includes('starting S04E02'));
  assert.ok(legacy.includes('id="rip-anchor-season-13" value="4"'), 'inline inputs pre-fill from the season fields');
  assert.ok(!legacy.includes('holds '), 'no estimate line without a measured estimate');

  const movie = renderRips({
    ...base,
    rips: [{ id: 14, disc_name: 'MOVIE', state: 'complete', media_type: 'movie', action: 'accept' }],
  });
  assert.ok(!movie.includes('anchor-row'), 'movie rows carry no anchor edit row');
  assert.ok(!movie.includes('holds '), 'movie rows carry no estimate line');
});

// --- store / command catalog -------------------------------------------------

// The modal's Confirm: the second step of the TV two-step. The drive PUT
// carries the picked match (or the manual body) plus the anchor fields
// read at dispatch time (ui.js's data-*-field read).
test('search.confirm PUTs the picked match plus the anchor fields on the drive', () => {
  const { store, effects } = setup();
  seedMain(store, effects, {
    drives: [drive({
      media_type: 'tv',
      canonical_name: 'Show', canonical_year: 2020, canonical_provider: 'tmdb', canonical_ext_id: '7',
      disc_info: { kind: 'named', title: 'Show', year: 2020, action: 'accept', poster: 'http://p/1.jpg' },
      anchor: { season: 2, episode: 1 },
      search_seed: { title: 'Show', results: [tvResult] },
    })],
    rips: [],
    status: { makemkv_available: true },
  });

  store.dispatch('search.open', { mode: 'drive', driveIndex: 0 });
  store.dispatch('search.pick', { idx: 0 });
  assert.ok(store.state().search.open, 'a TV pick reveals instead of sending');
  assert.ok(!lastSend(effects, 'search.sendPick'), 'TV pick sends nothing');
  assert.equal(store.state().search.picked, 0);

  store.dispatch('search.confirm', { season: 3, episode: 9, count: 4 });
  const send = lastSend(effects, 'search.confirm');
  assert.ok(send, 'search.confirm sends');
  assert.equal(send.method, 'PUT');
  assert.ok(send.url.includes('/api/drives/0/name'), send.url);
  assert.deepEqual(send.body, {
    provider: 'tmdb', ext_id: '7', title: 'Show', year: 2020,
    poster: 'http://p/1.jpg', is_tv: true,
    tv_season: 3, tv_episode: 9, tv_count: 4,
  });
  // success closes the modal
  store.commandResult(send.key, true, {});
  assert.ok(!store.state().search.open, 'modal closed on success');
});

test('search.back returns to results preserving the edited draft; Adjust reveals fields', () => {
  const { store, effects } = setup();
  seedMain(store, effects, {
    drives: [drive({ media_type: 'tv', search_seed: { title: 'Show', results: [tvResult] } })],
    rips: [], status: { makemkv_available: true },
  });
  store.dispatch('search.open', { mode: 'drive', driveIndex: 0 });
  store.dispatch('search.pick', { idx: 0 });
  assert.equal(store.state().search.adjusting, false);
  store.dispatch('search.adjust', {});
  assert.equal(store.state().search.adjusting, true);
  store.dispatch('search.back', { season: 3, episode: 9, count: 4 });
  assert.equal(store.state().search.picked, null, 'back clears the pick');
  assert.deepEqual(store.state().search.draft, { season: 3, episode: 9, count: 4 }, 'edited fields survive as the draft');
  store.dispatch('search.pick', { idx: 0 });
  assert.equal(store.state().search.picked, 0, 're-pick returns to the anchor screen');
});

test('search.confirm PUTs the manual body when the reveal came from the TV toggle', () => {
  const { store, effects } = setup();
  seedMain(store, effects, {
    drives: [drive({
      media_type: 'tv',
      search_seed: { title: 'Yakari', results: null },
    })],
    rips: [],
    status: { makemkv_available: true },
  });

  store.dispatch('search.open', { mode: 'drive', driveIndex: 0 });
  store.dispatch('search.setType', { type: 'tv', query: 'Yakari' });
  store.dispatch('search.manual', {});
  assert.equal(store.state().search.picked, 'manual', 'TV toggle reveals');
  assert.ok(!lastSend(effects, 'search.sendManual'), 'the reveal sends nothing');

  store.dispatch('search.confirm', { season: 2, episode: 3, count: 0 });
  const send = lastSend(effects, 'search.confirm');
  assert.ok(send, 'search.confirm sends');
  assert.equal(send.method, 'PUT');
  assert.ok(send.url.includes('/api/drives/0/name'), send.url);
  assert.deepEqual(send.body, {
    manual: true, title: 'Yakari', is_tv: true, tv_season: 2, tv_episode: 3,
  });
});

test('search.confirm on a drive omits blank anchor halves', () => {
  const { store, effects } = setup();
  seedMain(store, effects, {
    drives: [drive({
      media_type: 'tv',
      search_seed: { title: 'Show', results: [tvResult] },
    })],
    rips: [],
    status: { makemkv_available: true },
  });

  store.dispatch('search.open', { mode: 'drive', driveIndex: 0 });
  store.dispatch('search.pick', { idx: 0 });
  store.dispatch('search.confirm', { season: 0, episode: 0, count: 0 });
  const send = lastSend(effects, 'search.confirm');
  assert.ok(send.body, 'send not cancelled');
  assert.equal(send.body.tv_season, 1, 'a zero season coerces to the season floor');
  assert.ok(!('tv_episode' in send.body), 'no tv_episode without a first episode');
  assert.ok(!('tv_count' in send.body), 'no tv_count without a count');
});

// The rip-mode confirm: the picked match POSTs the accept with the same
// anchor fields and override: false.
test('search.confirm POSTs the rip accept with override false and the anchor fields', () => {
  const { store, effects } = setup();
  seedMain(store, effects, {
    drives: [],
    rips: [{
      id: 12, disc_name: 'SHOW', state: 'complete', media_type: 'tv',
      episode_estimate: 6, anchor: { season: 2, episode: 7 },
      search_seed: { title: 'Show', results: [tvResult] },
    }],
    status: { makemkv_available: true },
  });

  store.dispatch('search.open', { mode: 'rip', ripId: 12 });
  store.dispatch('search.pick', { idx: 0 });
  assert.equal(store.state().search.picked, 0, 'TV pick reveals');
  assert.ok(!lastSend(effects, 'search.sendPick'), 'the reveal sends nothing');

  store.dispatch('search.confirm', { season: 3, episode: 9, count: 6 });
  const send = lastSend(effects, 'search.confirm');
  assert.ok(send, 'search.confirm sends');
  assert.equal(send.method, 'POST');
  assert.ok(send.url.includes('/api/rips/12/accept'), send.url);
  assert.deepEqual(send.body, {
    provider: 'tmdb', ext_id: '7', title: 'Show', year: 2020,
    poster: 'http://p/1.jpg', is_tv: true,
    tv_season: 3, tv_episode: 9, tv_count: 6, override: false,
  });
  store.commandResult(send.key, true, { status: 'queued' });
  assert.ok(!store.state().search.open, 'modal closed on success');
});

// Opening the modal on a TV drive fires the pre-rip estimate; a movie
// drive (and a rip-mode open) does not.
test('search.open on a TV drive dispatches drive.estimate', () => {
  const { store, effects } = setup();
  seedMain(store, effects, {
    drives: [
      drive({ media_type: 'tv', search_seed: { title: 'Show', results: null } }),
      drive({ path: '/dev/sr1', search_seed: { title: 'Movie', results: null } }),
    ],
    rips: [],
    status: { makemkv_available: true },
  });

  store.dispatch('search.open', { mode: 'drive', driveIndex: 0 });
  let send = lastSend(effects, 'drive.estimate');
  assert.ok(send, 'TV drive open estimates');
  assert.equal(send.method, 'POST');
  assert.ok(send.url.includes('/api/drives/0/estimate'), send.url);
  assert.equal(send.body, undefined, 'the estimate POST carries no body');

  store.dispatch('search.close');
  store.dispatch('search.open', { mode: 'drive', driveIndex: 1 });
  assert.ok(!lastSendSince(effects, 'drive.estimate', afterFirstEstimate(effects)), 'movie drive open does not');
});

// The layout verdict at open: the server's media_type already carries
// the estimate's TV decision (cluster >= 2), so a movie-named disc with
// an estimate opens on the TV tab — the frontend reads media_type.
test('search.open pre-selects the TV tab on an estimated movie-matched drive', () => {
  const { store, effects } = setup();
  seedMain(store, effects, {
    drives: [drive({
      media_type: 'tv', canonical_name: 'Firefly', episode_estimate: 3,
      search_seed: { title: 'Firefly', results: null },
    })],
    rips: [],
    status: { makemkv_available: true },
  });
  store.dispatch('search.open', { mode: 'drive', driveIndex: 0 });
  assert.equal(store.state().search.mediaType, 'tv', 'the estimate opens the TV tab');
  // media_type 'tv' is the server's estimate decision, so the TV-drive
  // opener dispatches drive.estimate like any TV drive.
  assert.ok(lastSend(effects, 'drive.estimate'), 'tv media_type dispatches drive.estimate');
});

// The estimate the View serves on a movie-matched drive pre-fills the
// modal's Episodes-on-disc field once the anchor reveal is up.
test('the modal shows the estimate for a movie-named TV disc', () => {
  const state = () => ({
    ...base,
    search: { open: true, mode: 'drive', ripId: null, driveIndex: 0, title: 'Firefly', mediaType: 'tv', picked: 'manual', results: [], busy: false },
    drives: [drive({
      media_type: 'tv', canonical_name: 'Firefly', episode_estimate: 3,
      search_seed: { title: 'Firefly', results: null },
    })],
    rips: [],
    status: { makemkv_available: true },
  });
  const html = renderSearchResults(state());
  assert.ok(html.includes('data-cmd="search.confirm"'), 'the anchor screen renders on the manual reveal');
  assert.ok(html.includes('Episodes on this disc: 3'), 'the estimate pre-fills the summary count');
  assert.ok(html.includes('data-count="3"'), 'the summary Confirm carries the seeded count');
});

// baseline helper: index of the first drive.estimate send (the TV drive's)
function afterFirstEstimate(effects) {
  return effects.findIndex(e => e.kind === 'send' && e.name === 'drive.estimate') + 1;
}
function lastSendSince(effects, name, since) {
  return lastSend(effects.slice(since), name);
}

// The reveal render: the anchor fields seed from the row's anchor, then
// the suggestion, then S1E1; the count seeds from the estimate and names
// the wait while it is 0.
test('the modal reveal renders the seeded anchor fields and the confirm button', () => {
  const state = (over = {}) => ({
    ...base,
    search: { open: true, mode: 'drive', ripId: null, driveIndex: 0, title: 'Show', mediaType: 'movie', picked: 0, results: [tvResult], busy: false },
    drives: [drive({
      media_type: 'tv',
      disc_info: { kind: 'named', title: 'Show', action: 'accept' },
      ...(over.anchor ? { anchor: over.anchor } : {}),
      ...(over.suggestion ? { suggestion: over.suggestion } : {}),
      episode_estimate: over.estimate ?? 0,
    })],
    rips: [],
  });

  let html = renderSearchResults(state({ anchor: { season: 2, episode: 7 }, estimate: 6 }));
  assert.ok(html.includes('data-cmd="search.confirm"'), 'the confirm button renders');
  assert.ok(html.includes('Season 2 · starts at episode 7 · Episodes on this disc: 6'), 'the summary seeds from the anchor and estimate');
  assert.ok(!html.includes('id="search-anchor-season"'), 'fields stay hidden until Adjust');
  assert.ok(html.includes('data-cmd="search.adjust"'), 'Adjust reveals the fields');
  // Adjusting: the stacked fields seed the same values, Confirm reads inputs.
  const adjusting = state({ anchor: { season: 2, episode: 7 }, estimate: 6 });
  adjusting.search.adjusting = true;
  html = renderSearchResults(adjusting);
  assert.ok(html.includes('id="search-anchor-season" value="2"'), 'season seeds from the anchor');
  assert.ok(html.includes('id="search-anchor-episode" value="7"'), 'episode seeds from the anchor');
  assert.ok(html.includes('id="search-anchor-count" value="6"'), 'count seeds from the estimate');
  assert.ok(!html.includes('placeholder="Estimating…'), 'no placeholder with a measured count');
  assert.ok(html.includes('data-season-field="search-anchor-season"'), 'the button names the season input');
  assert.ok(html.includes('data-episode-field="search-anchor-episode"'), 'the button names the episode input');
  assert.ok(html.includes('data-count-field="search-anchor-count"'), 'the button names the count input');

  // No stored anchor: the suggestion names the position; no estimate yet
  // → summary names the wait and Confirm is disabled until a count exists.
  html = renderSearchResults(state({ suggestion: { kind: 'up_next', season: 4, episode: 2 } }));
  assert.ok(html.includes('Season 4 · starts at episode 2 · Episodes on this disc: estimating…'), 'suggestion seeds the summary');
  assert.ok(html.includes('data-cmd="search.confirm" data-season="4" data-episode="2" data-count="0" disabled'), 'Confirm disabled while estimating');
  const pendingAdjust = state({ suggestion: { kind: 'up_next', season: 4, episode: 2 } });
  pendingAdjust.search.adjusting = true;
  html = renderSearchResults(pendingAdjust);
  assert.ok(html.includes('id="search-anchor-season" value="4"'), 'suggestion seeds the season');
  assert.ok(html.includes('id="search-anchor-episode" value="2"'), 'suggestion seeds the episode');
  assert.ok(html.includes('id="search-anchor-count" value=""'), 'blank count while estimating');
  assert.ok(html.includes('placeholder="Estimating…'), 'the pending placeholder names the wait');

  // Neither anchor nor suggestion: season 1 / episode 1.
  html = renderSearchResults(state());
  assert.ok(html.includes('Season 1 · starts at episode 1 ·'), 'season/episode floor');

  // Nothing picked → no reveal.
  const closed = renderSearchResults({ ...state(), search: { ...state().search, picked: null } });
  assert.ok(!closed.includes('search-anchor-season'), 'no reveal without a pick');
});

test('drive.accept carries the anchor fields only when the drive stores one', () => {
  const { store, effects } = setup();
  seedMain(store, effects, {
    drives: [
      drive({
        state: 'complete', disc_info: { kind: 'named', title: 'Show', action: 'accept' },
        anchor: { season: 2, episode: 5, count: 4 },
      }),
      drive({ path: '/dev/sr1', state: 'complete', disc_info: { kind: 'named', title: 'Show', action: 'accept' } }),
    ],
    rips: [],
    status: { makemkv_available: true },
  });

  store.dispatch('drive.accept', { driveIndex: 0 });
  let send = lastSend(effects, 'drive.accept');
  assert.deepEqual(send.body, { tv_season: 2, tv_episode: 5, tv_count: 4 });

  store.dispatch('drive.accept', { driveIndex: 1 });
  send = lastSend(effects, 'drive.accept');
  assert.equal(send.body, undefined, 'no anchor → empty POST');
});

test('rip.accept carries the inline anchor inputs plus the estimate count', () => {
  const { store, effects } = setup();
  seedMain(store, effects, {
    drives: [],
    rips: [{
      id: 12, disc_name: 'SHOW', state: 'complete', media_type: 'tv',
      episode_estimate: 6, anchor: { season: 2, episode: 7 },
      action: 'accept',
    }],
    status: { makemkv_available: true },
  });

  // ui.js reads the inputs at dispatch time; the store receives the values.
  store.dispatch('rip.accept', { rip: 12, season: 3, episode: 9 });
  const send = lastSend(effects, 'rip.accept');
  assert.ok(send.url.includes('/api/rips/12/accept'), send.url);
  assert.deepEqual(send.body, { tv_season: 3, tv_episode: 9, tv_count: 6 });
});

test('rip.accept falls back to the stored anchor when the inputs are absent', () => {
  const { store, effects } = setup();
  seedMain(store, effects, {
    drives: [],
    rips: [{
      id: 12, disc_name: 'SHOW', state: 'complete', media_type: 'tv',
      episode_estimate: 6, anchor: { season: 2, episode: 7 }, action: 'accept',
    }],
    status: { makemkv_available: true },
  });

  store.dispatch('rip.accept', { rip: 12 });
  const send = lastSend(effects, 'rip.accept');
  assert.deepEqual(send.body, { tv_season: 2, tv_episode: 7, tv_count: 6 });
});

test('rip.accept keeps the movie body untouched', () => {
  const { store, effects } = setup();
  seedMain(store, effects, {
    drives: [],
    rips: [{ id: 14, disc_name: 'MOVIE', state: 'complete', media_type: 'movie', action: 'accept' }],
    status: { makemkv_available: true },
  });

  store.dispatch('rip.accept', { rip: 14 });
  const send = lastSend(effects, 'rip.accept');
  assert.equal(send.body, undefined, 'movie with no match stays an empty POST');
});

test('rip.accept merges the match with the anchor fields when a match is given', () => {
  const { store, effects } = setup();
  seedMain(store, effects, {
    drives: [],
    rips: [{
      id: 15, disc_name: 'SHOW', state: 'complete', media_type: 'tv',
      episode_estimate: 3, anchor: { season: 1, episode: 1 }, action: 'accept',
    }],
    status: { makemkv_available: true },
  });

  store.dispatch('rip.accept', {
    rip: 15,
    match: { provider: 'tmdb', ext_id: '7', title: 'Show', year: 2020, poster: '', is_tv: true },
  });
  const send = lastSend(effects, 'rip.accept');
  assert.deepEqual(send.body, {
    provider: 'tmdb', ext_id: '7', title: 'Show', year: 2020,
    poster: '', is_tv: true,
    tv_season: 1, tv_episode: 1, tv_count: 3,
  });
});

test('a name in neither catalog home still throws (Command catalog rule)', () => {
  const { store } = setup();
  assert.throws(() => store.dispatch('drive.setAnchor', { driveIndex: 0 }), /unknown command/);
});

test('modal anchor offsets past another drive\u2019s stored anchor for the picked series', () => {
  const state = {
    ...base,
    search: { open: true, mode: 'drive', ripId: null, driveIndex: 1, title: 'Firefly', mediaType: 'movie', picked: 0, results: [{ provider: 'tmdb', ext_id: '1435', title: 'Firefly', year: 2002, is_tv: true }], busy: false },
    drives: [
      drive({ canonical_name: 'Firefly', canonical_year: 2002, canonical_provider: 'tmdb', canonical_ext_id: '1435', anchor: { season: 1, episode: 1, count: 3 } }),
      drive({ path: '/dev/sr1', disc_name: 'FIREFLY_D2' }),
    ],
    rips: [],
  };
  const html = renderSearchResults(state);
  assert.ok(html.includes('Season 1 · starts at episode 4'), 'disc 2 starts past disc 1\u2019s 3 episodes');
});
