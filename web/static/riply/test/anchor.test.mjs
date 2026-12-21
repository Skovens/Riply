// Anchor (first episode) tests — inline fixtures matching the pinned wire
// contract (drives gain `anchor`, rips gain `anchor` + `episode_estimate`).
// The committed test/wire.json is NOT regenerated here; these tests carry
// their own fixtures.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { createStore } from '../store.js';
import { renderDrives, renderRips } from '../render.js';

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
const drive = (over = {}) => ({
  path: '/dev/sr0', name: 'BD-RE', state: 'ready', has_disc: true,
  disc_name: 'SHOW', auto_naming_enabled: true, auto_sequence_enabled: true,
  autorip_enabled: false, primary: 'none', ...over,
});

// --- drive card rendering ----------------------------------------------------

test('drive card with an anchor renders the editable anchor row', () => {
  const html = renderDrives({
    ...base,
    drives: [drive({
      media_type: 'tv', media_type_was_tv: true,
      canonical_name: 'Show', canonical_year: 2020, canonical_provider: 'tmdb',
      canonical_ext_id: '7',
      disc_info: { kind: 'named', title: 'Show', year: 2020, raw: 'SHOW', action: 'accept', poster: 'http://p/1.jpg' },
      anchor: { season: 3, episode: 9, count: 4 },
    })],
  });
  assert.ok(html.includes('drive.setName'), 'anchor row submits through drive.setName');
  assert.ok(html.includes('id="drive-anchor-season-0" value="3"'), 'season pre-filled from the anchor');
  assert.ok(html.includes('id="drive-anchor-episode-0" value="9"'), 'first episode pre-filled from the anchor');
  assert.ok(html.includes('id="drive-anchor-count-0" value="4"'), 'count pre-filled from the anchor');
  assert.ok(html.includes('data-season-field="drive-anchor-season-0"'), 'button names the season input');
  assert.ok(html.includes('data-count-field="drive-anchor-count-0"'), 'button names the count input');
  assert.ok(html.includes('data-episode-field="drive-anchor-episode-0"'), 'button names the episode input');
});

test('a TV match without a stored anchor still offers the anchor row', () => {
  // The moment the question must appear: the pick landed, no anchor stored
  // yet (the View omits the field). The Media-type preview's TV fact gates.
  const html = renderDrives({
    ...base,
    drives: [drive({
      media_type: 'tv',
      canonical_name: 'Firefly', canonical_year: 2002, canonical_provider: 'tmdb', canonical_ext_id: '7',
      disc_info: { kind: 'named', title: 'Firefly', year: 2002, raw: 'FIREFLYUS_D1', action: 'accept' },
    })],
  });
  assert.ok(html.includes('drive.setName'), 'fresh TV pick shows the anchor row');
  assert.ok(html.includes('id="drive-anchor-season-0" value="1"'), 'no suggestion yet → season 1');
  assert.ok(html.includes('id="drive-anchor-episode-0" value="1"'), 'no suggestion yet → episode 1');

  // A movie/unnamed card carries none.
  const none = renderDrives({ ...base, drives: [drive()] });
  assert.ok(!none.includes('drive.setName'), 'no anchor row without a TV match');
});

test('anchor pre-fill falls back to the suggestion, then to season 1 / episode 1', () => {
  const card = (anchor, suggestion) => renderDrives({
    ...base,
    drives: [drive({
      media_type: 'tv',
      canonical_name: 'Show',
      disc_info: { kind: 'named', title: 'Show', action: 'accept' },
      ...(anchor ? { anchor } : {}), ...(suggestion ? { suggestion } : {}),
    })],
  });

  // A stored anchor without a season yet falls back to the card's
  // Suggestion disposition (the pre-fill the spec names).
  let html = card({ season: 0, episode: 0 }, { kind: 'up_next', season: 2, episode: 1 });
  assert.ok(html.includes('id="drive-anchor-season-0" value="2"'));
  assert.ok(html.includes('id="drive-anchor-episode-0" value="1"'));
  assert.ok(html.includes('id="drive-anchor-count-0" value=""'));

  // Neither the anchor nor the suggestion names a position: season 1 / episode 1.
  html = card({ season: 0, episode: 0 }, null);
  assert.ok(html.includes('id="drive-anchor-season-0" value="1"'));
  assert.ok(html.includes('id="drive-anchor-episode-0" value="1"'));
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

test('drive.setName PUTs the drive match plus tv_season and tv_count', () => {
  const { store, effects } = setup();
  seedMain(store, effects, {
    drives: [drive({
      media_type: 'tv',
      canonical_name: 'Show', canonical_year: 2020, canonical_provider: 'tmdb', canonical_ext_id: '7',
      disc_info: { kind: 'named', title: 'Show', year: 2020, action: 'accept', poster: 'http://p/1.jpg' },
      anchor: { season: 2, episode: 1 },
    })],
    rips: [],
    status: { makemkv_available: true },
  });

  store.dispatch('drive.setName', { driveIndex: 0, season: 3, episode: 9, count: 4 });
  let send = lastSend(effects, 'drive.setName');
  assert.ok(send, 'drive.setName sends');
  assert.equal(send.method, 'PUT');
  assert.ok(send.url.includes('/api/drives/0/name'), send.url);
  assert.deepEqual(send.body, {
    provider: 'tmdb', ext_id: '7', title: 'Show', year: 2020,
    poster: 'http://p/1.jpg', is_tv: true,
    tv_season: 3, tv_episode: 9, tv_count: 4,
  });

  // The first-episode input is the anchor's episode half: blank/0 omits it.
  store.dispatch('drive.setName', { driveIndex: 0, season: 1, episode: 0 });
  send = lastSend(effects, 'drive.setName');
  assert.ok(!('tv_episode' in send.body), 'no tv_episode without a first episode');
});

test('drive.setName rides the manual escape for a manual-named disc', () => {
  const { store, effects } = setup();
  seedMain(store, effects, {
    drives: [drive({
      media_type: 'tv',
      canonical_name: 'Yakari', canonical_provider: 'manual',
      disc_info: { kind: 'named', title: 'Yakari', action: 'accept' },
      anchor: { season: 1, episode: 1 },
    })],
    rips: [],
    status: { makemkv_available: true },
  });

  store.dispatch('drive.setName', { driveIndex: 0, season: 2, episode: 3, count: 1 });
  const send = lastSend(effects, 'drive.setName');
  assert.ok(send, 'drive.setName sends');
  assert.equal(send.body.manual, true, 'manual flag present so the seam accepts it');
  assert.equal(send.body.provider, 'manual');
  assert.equal(send.body.tv_season, 2);
});

test('drive.setName omits tv_count when the count is unknown', () => {
  const { store, effects } = setup();
  seedMain(store, effects, {
    drives: [drive({
      media_type: 'tv',
      canonical_name: 'Show', canonical_year: 2020, canonical_provider: 'tmdb', canonical_ext_id: '7',
      disc_info: { kind: 'named', title: 'Show', action: 'accept' },
      anchor: { season: 1, episode: 1 },
    })],
    rips: [],
    status: { makemkv_available: true },
  });

  store.dispatch('drive.setName', { driveIndex: 0, season: 1, episode: 1, count: 0 });
  const send = lastSend(effects, 'drive.setName');
  assert.ok(send.body, 'send not cancelled');
  assert.ok(!('tv_count' in send.body), 'no tv_count without a count');
  assert.equal(send.body.tv_season, 1);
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
