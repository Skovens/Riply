// Store tests — the deep module's interface is the test surface.
// Every test drives the store synchronously (no DOM, no timers, no browser):
// inputs are event()/status()/view()/dispatch()/commandResult(), outputs are
// (state, effects) observed through subscribe().
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { createStore } from '../store.js';
import { POLICY, REFRESH_ON_OPEN } from '../policy.js';
import { renderDrives, renderSearchResults } from '../render.js';

// helpers -------------------------------------------------------------------

// setup builds a store and records every (state, effects) notification.
function setup() {
  const store = createStore();
  const effects = [];
  store.subscribe((state, effs) => effects.push(...effs));
  return { store, effects, state: () => store.state() };
}

const driveRipping = {
  path: '/dev/sr0', name: 'BD-RE', state: 'ripping', has_disc: true,
  disc_name: 'MOVIE', auto_naming_enabled: true, auto_sequence_enabled: true,
  autorip_enabled: false,
};
const driveComplete = {
  path: '/dev/sr0', name: 'BD-RE', state: 'complete', has_disc: true,
  disc_name: 'MOVIE', auto_naming_enabled: true, auto_sequence_enabled: true,
  autorip_enabled: false,
};

function mainView(drives, rips = []) {
  return { drives, rips, status: { makemkv_available: true, version: '0.0.1-dev' } };
}

// last fetch effect of the given view, if any
function lastFetch(effects, view) {
  for (let i = effects.length - 1; i >= 0; i--) {
    const e = effects[i];
    if (e.kind === 'fetch' && e.view === view) return e;
  }
  return null;
}

// same, restricted to effects emitted after the given baseline index —
// used when asserting "no NEW fetch in this window" (start() fetched earlier)
function lastFetchSince(effects, view, since) {
  return lastFetch(effects.slice(since), view);
}

// bug: the modal's result pick (data-cmd="search.pick") was routed to the
// pure-UI intent switch, which has no search.pick case — the click was
// swallowed silently and nothing was ever sent. It is a real wire command:
// drive mode PUTs the match onto the naming position, rip mode POSTs accept.
const dune1984 = { provider: 'omdb', ext_id: 'tt0090998', title: 'Dune', year: 1984, poster: 'http://p/1.jpg' };

function lastSend(effects) {
  for (let i = effects.length - 1; i >= 0; i--) {
    if (effects[i].kind === 'send') return effects[i];
  }
  return null;
}

function openSearch(store, effects, viewSeed, openArgs) {
  store.start();
  let fetch = lastFetch(effects, 'main');
  store.view('main', viewSeed, fetch.seq);
  store.dispatch('search.open', openArgs);
  // the modal opened with a query fetch; resolve it with the results list
  let sFetch = null;
  for (let i = effects.length - 1; i >= 0; i--) {
    if (effects[i].kind === 'fetch' && effects[i].view === 'search') { sFetch = effects[i]; break; }
  }
  assert.ok(sFetch, 'search.open fetches results');
  store.view('search', [dune1984], sFetch.seq);
}

test('drive-mode search pick sends PUT to the drive name endpoint', () => {
  const { store, effects, state } = setup();
  openSearch(store, effects, mainView([{
    ...driveRipping, state: 'ready', disc_name: 'Unknown disc',
    search_seed: { title: 'Unknown disc', results: null },
  }]), { mode: 'drive', driveIndex: 0 });
  assert.equal(state().search.mode, 'drive');

  store.dispatch('search.pick', { idx: 0 });
  const send = lastSend(effects);
  assert.ok(send, 'search.pick produced a send');
  assert.equal(send.method, 'PUT', 'drive-mode pick PUTs the name');
  assert.ok(send.url.includes('/api/drives/0/name'), send.url);
  assert.deepEqual(send.body, {
    provider: 'omdb', ext_id: 'tt0090998', title: 'Dune', year: 1984,
    poster: 'http://p/1.jpg', is_tv: false,
  });
  // success closes the modal
  store.commandResult(send.key, true, { canonical_name: 'Dune' });
  assert.ok(!state().search.open, 'modal closed on success');
});

// the rip-mode pick keeps its POST to the rip's accept
test('rip-mode search pick still sends POST to the rip accept endpoint', () => {
  const { store, effects, state } = setup();
  const rip = {
    id: 9, state: 'complete', path: '/dev/sr0',
    search_seed: { title: 'Dune', results: null },
  };
  openSearch(store, effects, mainView([driveRipping], [rip]), { mode: 'rip', ripId: 9 });
  assert.equal(state().search.mode, 'rip');

  store.dispatch('search.pick', { idx: 0 });
  const send = lastSend(effects);
  assert.ok(send, 'search.pick produced a send');
  assert.equal(send.method, 'POST');
  assert.ok(send.url.includes('/api/rips/9/accept'), send.url);
  store.commandResult(send.key, true, { status: 'queued' });
  assert.ok(!state().search.open, 'modal closed on success');
});

// The manual-name escape (ADR-0024's reserved one): drive mode PUTs
// manual: true + the modal's Movie/TV toggle; rip mode POSTs title + is_tv.
// The TV two-step: the manual escape with the TV toggle reveals the
// anchor fields instead of sending; the confirm PUT carries the manual
// body (manual: true + the typed query) plus the anchor fields.
test('drive-mode search.manual with the TV toggle reveals; confirm PUTs the manual body', () => {
  const { store, effects, state } = setup();
  openSearch(store, effects, mainView([{
    ...driveRipping, state: 'ready', disc_name: 'Unknown disc',
    search_seed: { title: 'Yakari', results: null },
  }]), { mode: 'drive', driveIndex: 0 });
  store.dispatch('search.setType', { type: 'tv', query: 'Yakari' });

  store.dispatch('search.manual', {});
  assert.ok(state().search.open, 'the reveal keeps the modal open');
  assert.equal(state().search.picked, 'manual', 'the reveal marks the manual pick');
  assert.ok(!lastSend(effects), 'the reveal sends nothing');
  const html = renderSearchResults(state());
  assert.ok(html.includes('data-cmd="search.confirm"'), 'the anchor fields render');

  store.dispatch('search.confirm', { season: 2, episode: 3, count: 0 });
  const send = lastSend(effects);
  assert.ok(send, 'search.confirm produced a send');
  assert.equal(send.method, 'PUT');
  assert.ok(send.url.includes('/api/drives/0/name'), send.url);
  assert.deepEqual(send.body, { manual: true, title: 'Yakari', is_tv: true, tv_season: 2, tv_episode: 3 });
  store.commandResult(send.key, true, {});
  assert.ok(!state().search.open, 'modal closed on success');
});

test('rip-mode search.manual sends POST accept with title only', () => {
  const { store, effects, state } = setup();
  const rip = {
    id: 9, state: 'complete', path: '/dev/sr0',
    search_seed: { title: 'Yakari', results: null },
  };
  openSearch(store, effects, mainView([driveRipping], [rip]), { mode: 'rip', ripId: 9 });

  store.dispatch('search.manual', {});
  const send = lastSend(effects);
  assert.ok(send, 'search.manual produced a send');
  assert.equal(send.method, 'POST');
  assert.ok(send.url.includes('/api/rips/9/accept'), send.url);
  assert.deepEqual(send.body, { title: 'Yakari', is_tv: false });
  store.commandResult(send.key, true, {});
  assert.ok(!state().search.open, 'modal closed on success');
});

// Liveness (page): the first status fixes the boot hash; a heartbeat
// carrying a different assets_hash emits one staleCode effect, and further
// heartbeats do not repeat it.
test('heartbeat with a different asset hash flags stale code once', () => {
  const { store, effects, state } = setup();
  store.start();
  let fetch = lastFetch(effects, 'main');
  store.view('main', mainView([driveRipping]), fetch.seq);

  // heartbeats are the status fetch source (one heartbeat, one status read
  // plus the config beat)
  store.event({ type: 'heartbeat' });
  store.view('status', { makemkv_available: true, version: 'v', assets_hash: 'aaa' }, lastFetch(effects, 'status').seq);
  assert.equal(state().codeStale, false, 'first status boots the page');

  store.event({ type: 'heartbeat' });
  store.view('status', { makemkv_available: true, version: 'v', assets_hash: 'bbb' }, lastFetch(effects, 'status').seq);
  assert.equal(state().codeStale, true, 'drift flags the page stale');
  assert.equal(effects.filter(e => e.kind === 'custom' && e.name === 'staleCode').length, 1, 'exactly one staleCode effect');

  // the server restarting again with yet another build does not re-fire
  store.event({ type: 'heartbeat' });
  store.view('status', { makemkv_available: true, version: 'v', assets_hash: 'ccc' }, lastFetch(effects, 'status').seq);
  assert.equal(effects.filter(e => e.kind === 'custom' && e.name === 'staleCode').length, 1, 'fired once');
});

// The heartbeat's config beat: no SSE event carries a config change, so the
// beat is the only same-connection channel that can surface one (another
// tab's save, a config.toml edit). The settings form refills only a
// not-dirty form on top of it — mid-typing is never clobbered.
test('heartbeat refetches config alongside status', () => {
  const { store, effects } = setup();
  store.start();
  const base = effects.length;
  store.event({ type: 'heartbeat' });
  assert.ok(lastFetchSince(effects, 'status', base), 'status beat unchanged');
  assert.ok(lastFetchSince(effects, 'config', base), 'config beat added');
});

// config.save: no SSE event carries a config change and the PUT reply is
// not applied to state, so the reply's refetch is the one channel that
// pulls server truth into state.config after a save — another tab's change
// included. Without it this tab's next Save silently reverted the other
// tab's edits.
test('config.save refetches the config view on success', () => {
  const { store, effects } = setup();
  store.start();
  const before = effects.filter(e => e.kind === 'fetch' && e.view === 'config').length;
  store.dispatch('config.save', { read: { movies_dir: '/m' } });
  const send = lastSend(effects);
  store.commandResult(send.key, true, {});
  const after = effects.filter(e => e.kind === 'fetch' && e.view === 'config').length;
  assert.ok(after > before, 'config refetched after the save');
});

// --- rip.acceptAllTitles: the intent layer's sequential accept loop -------

function titleRow(source, state, extra = {}) {
  return { source_file: source, state, year: 1984, is_main_file: false,
    tv_season: 0, tv_episode: 0, ...extra };
}

const titleRip = (titles) => ({ id: 12, state: 'complete', disc_name: 'MOVIE', titles });

function seedRip(store, effects, titles) {
  store.start();
  const f = lastFetch(effects, 'main');
  store.view('main', mainView([driveComplete], [titleRip(titles)]), f.seq);
}

const titleSends = (effects) => effects.filter(e => e.kind === 'send' && e.name === 'rip.acceptTitle');

// 3 titles with 1 accepted: two ordered accept-title POSTs, one per pending
// title — the loop the DOM shell carried before it joined the Command catalog.
test('rip.acceptAllTitles sends one ordered rip.acceptTitle POST per pending title', async () => {
  const { store, effects } = setup();
  seedRip(store, effects, [
    titleRow('a.mkv', 'accepted', { is_main_file: true }),
    titleRow('b.mkv', 'pending'),
    titleRow('c.mkv', 'pending'),
  ]);

  const p = store.dispatch('rip.acceptAllTitles', { rip: 12 });
  const sends = titleSends(effects);
  assert.equal(sends.length, 1, 'the first POST goes out before any await');
  assert.equal(sends[0].url, '/api/rips/12/accept-title');
  assert.equal(sends[0].body.title_name, 'b.mkv', 'pending titles only, in order');
  assert.equal(sends[0].body.index, 1);

  store.commandResult(sends[0].key, true, {});
  await Promise.resolve(); // the loop's continuation is a microtask
  const afterFirst = titleSends(effects);
  assert.equal(afterFirst.length, 2, 'the second POST follows the first reply');
  assert.equal(afterFirst[1].body.title_name, 'c.mkv');
  assert.equal(afterFirst[1].body.index, 2);

  store.commandResult(afterFirst[1].key, true, {});
  await p; // the dispatch resolves once the whole loop is done
  assert.equal(titleSends(effects).length, 2, 'exactly one POST per pending title');
});

// a failing title stops the loop: the store already classified and toasted
// the failure (collision or not); the intent just breaks.
test('rip.acceptAllTitles stops at the first failure and toasts once', async () => {
  const { store, effects } = setup();
  seedRip(store, effects, [
    titleRow('a.mkv', 'pending'),
    titleRow('b.mkv', 'pending'),
    titleRow('c.mkv', 'pending'),
  ]);

  const p = store.dispatch('rip.acceptAllTitles', { rip: 12 });
  const send = titleSends(effects)[0];
  const base = effects.length;
  store.commandResult(send.key, false, { status: 409, body: { collision: ['/lib/a.mkv'] } });
  await p;

  assert.equal(titleSends(effects).length, 1, 'no POST after the failure');
  const toasts = effects.slice(base).filter(e => e.kind === 'toast');
  assert.equal(toasts.length, 1, 'one toast: the store already classified the failure');
  assert.ok(toasts[0].message.includes('already exists'), toasts[0].message);
});

// zero pending titles (or a missing rip) sends nothing at all
test('rip.acceptAllTitles with no pending titles sends nothing', async () => {
  const { store, effects } = setup();
  seedRip(store, effects, [
    titleRow('a.mkv', 'accepted'),
    titleRow('b.mkv', 'accepted', { is_main_file: true }),
  ]);

  const base = effects.length;
  const p = store.dispatch('rip.acceptAllTitles', { rip: 12 });
  assert.equal(titleSends(effects.slice(base)).length, 0, 'no POST for zero pending');
  await p;

  const base2 = effects.length;
  const p2 = store.dispatch('rip.acceptAllTitles', { rip: 99 });
  assert.equal(titleSends(effects.slice(base2)).length, 0, 'no POST for a missing rip');
  await p2;
});

// The Command catalog is the single routing home: a name in neither table
// throws instead of silently doing nothing (the search.select bug class).
test('dispatch throws on a name in neither catalog table', () => {
  const { store } = setup();
  store.start();
  assert.throws(() => store.dispatch('search.select'), /unknown command/);
  assert.throws(() => store.dispatch('nope.thing'), /unknown command/);
});

// Abort's idle disarm: no SSE event carries the disarm either, so the
// main view must refetch or the armed card keeps its green hue until a
// manual refresh.
test('drive.disarm refetches main so the armed hue clears', async () => {
  const { store, effects, state } = setup();
  store.start();
  const f = lastFetch(effects, 'main');
  store.view('main', mainView([{ ...driveRipping, autorip_armed: true, autorip_enabled: true }]), f.seq);

  const before = effects.filter(e => e.kind === 'fetch' && e.view === 'main').length;
  const p = store.dispatch('drive.disarm', { driveIndex: 0 });
  const send = lastSend(effects);
  assert.equal(send.url, '/api/drives/0/disarm?path=%2Fdev%2Fsr0');

  store.commandResult(send.key, true, {});
  await p;
  const after = effects.filter(e => e.kind === 'fetch' && e.view === 'main').length;
  assert.ok(after > before, 'main refetched after disarm');
});

// The drive-plan toggles: no SSE event carries a plan change, so the
// checkbox's server truth arrives only via the command's own refetch.
// Without it the next unrelated re-render painted the stale pre-toggle
// snapshot — the checkmark snapped back and the next click sent the
// opposite of what the user intended.
for (const [name, route] of [
  ['drive.autoNaming', 'auto-naming'],
  ['drive.autoSequence', 'auto-sequence'],
  ['drive.autoRip', 'autorip'],
]) {
  test(`${name} refetches main so the checkbox shows server truth`, async () => {
    const { store, effects, state } = setup();
    store.start();
    const f = lastFetch(effects, 'main');
    store.view('main', mainView([{ ...driveRipping, autorip_enabled: false }]), f.seq);

    const before = effects.filter(e => e.kind === 'fetch' && e.view === 'main').length;
    const p = store.dispatch(name, { driveIndex: 0, enabled: false });
    const send = lastSend(effects);
    assert.equal(send.url, `/api/drives/0/${route}?path=%2Fdev%2Fsr0`);
    assert.deepEqual(send.body, { enabled: false });

    store.commandResult(send.key, true, {});
    await p;
    const after = effects.filter(e => e.kind === 'fetch' && e.view === 'main').length;
    assert.ok(after > before, 'main refetched after the toggle');
  });
}

// a pick whose result vanished after a refetch is a silent no-op
test('search pick with a stale index sends nothing', () => {
  const { store, effects, state } = setup();
  openSearch(store, effects, mainView([{
    ...driveRipping, state: 'ready', disc_name: 'Unknown disc',
    search_seed: { title: 'Unknown disc', results: null },
  }]), { mode: 'drive', driveIndex: 0 });
  const before = effects.length;
  store.dispatch('search.pick', { idx: 7 });
  assert.equal(lastSend(effects.slice(before)), null, 'no send for a missing result');
  assert.ok(state().search.open, 'modal stays open on the no-op');
});

// bug 1: a snapshot fetch issued before rip_complete but resolving after it
// must never move state backward, and the completed rip's progress bar stays
// cleared.
test('stale main fetch is dropped after rip_complete (state never moves backward)', () => {
  const { store, effects, state } = setup();
  store.start();

  // initial load
  let fetch = lastFetch(effects, 'main');
  store.view('main', mainView([driveRipping]), fetch.seq);

  // a main refetch is issued (naming match), still in flight
  store.event({ type: 'naming_match', drive: '/dev/sr0', message: 'Matched: Movie (2019)', views: ['main'] });
  const stale = lastFetch(effects, 'main');

  // live progress, then the rip completes while the refetch is in flight
  store.event({ type: 'rip_progress', drive: '/dev/sr0',
    progress: { percent: 50, speed_mbps: 6, title_index: 3, title_total: 12 } });
  store.event({ type: 'rip_complete', drive: '/dev/sr0', message: 'Rip complete', views: ['main'] });

  // the rip_complete refresh resolves with post-completion truth
  const fresh = lastFetch(effects, 'main');
  assert.notEqual(fresh.seq, stale.seq, 'rip_complete issues its own refresh');
  store.view('main', mainView([driveComplete], [{ id: 12, state: 'complete', disc_name: 'MOVIE' }]), fresh.seq);
  assert.equal(state().drives[0].state, 'complete');

  // NOW the stale pre-completion snapshot resolves — it must be a no-op
  store.view('main', mainView([driveRipping], []), stale.seq);
  assert.equal(state().drives[0].state, 'complete', 'stale fetch did not overwrite');

  // and the progress bar stays cleared
  assert.equal(state().progress['/dev/sr0'], undefined, 'rip_complete cleared progress');
});

// ADR-0023: progress is snapshot-carried — a main view seeds the live
// progress state from each ripping drive's active rip, so a reload rebuilds
// every bar; a snapshot without it (rip gone) drops the seed again.
test('main view seeds progress from active_rip; a later view drops it', () => {
  const { store, effects, state } = setup();
  store.start();
  const f = lastFetch(effects, 'main');
  const rippingWithProgress = {
    ...driveRipping,
    active_rip: { id: 12, state: 'ripping', progress: { percent: 42.5, rip_phase: 'saving', phase_started: 100 } },
  };
  store.view('main', mainView([rippingWithProgress]), f.seq);
  assert.equal(state().progress['/dev/sr0'].percent, 42.5, 'seeded from the snapshot');
  assert.equal(state().progress['/dev/sr0'].phase_started, 100);

  // the next snapshot (rip no longer ripping) drops the seed again — mint a
  // real fetch through an event that invalidates main (ADR-0022)
  store.event({ type: 'naming_match', drive: '/dev/sr0', message: 'Matched: Movie (2019)', views: ['main'] });
  const fresh = lastFetch(effects, 'main');
  assert.notEqual(fresh.seq, f.seq, 'a fresh main fetch was minted');
  store.view('main', mainView([driveComplete]), fresh.seq);
  assert.equal(state().progress['/dev/sr0'], undefined, 'seed dropped when the rip is gone');
});

// bug 2: a second accept while the first is in flight must not hit the wire —
// the store swallows it (this was the duplicate-accept-on-reconnect bug).
test('duplicate accept while in flight produces no second send', async () => {
  const { store, effects, state } = setup();
  store.start();
  const fetch = lastFetch(effects, 'main');
  store.view('main', mainView([{ ...driveComplete, active_rip: { id: 12, state: 'complete' } }]), fetch.seq);

  const before = effects.length;
  const first = store.dispatch('rip.accept', { id: 12 });
  const sendEffect = effects[effects.length - 1];
  assert.ok(effects.length > before, 'dispatch emitted effects');
  assert.equal(sendEffect.kind, 'send');
  assert.equal(sendEffect.name, 'rip.accept');
  assert.ok(state().inFlight[sendEffect.key], 'in-flight entry recorded');

  const mid = effects.length;
  const second = store.dispatch('rip.accept', { id: 12 });
  assert.equal(effects.length, mid, 'duplicate dispatch emits nothing');

  store.commandResult(sendEffect.key, true, { status: 'moved' });
  assert.ok(!state().inFlight[sendEffect.key], 'in-flight cleared on result');
  // both dispatches observe the same single command
  assert.deepEqual(await first, { status: 'moved' });
  assert.deepEqual(await second, { status: 'moved' });
});

// the needs-input cue is a server decision (View's ShowNeedsInput): the
// renderer prints it when the flag says so and never otherwise
test('needs-input cue prints exactly when the server says show it', () => {
  const quiet = renderDrives({
    drives: [{ ...driveRipping }],
    progress: {}, transfers: {}, inFlight: {},
  });
  // The reserved row container always renders; the cue copy does not.
  assert.ok(!quiet.includes('Needs your input'), 'no cue without the flag');
  const asking = renderDrives({
    drives: [{ ...driveRipping, show_needs_input: true }],
    progress: {}, transfers: {}, inFlight: {},
  });
  assert.ok(asking.includes('needs-input'), 'cue prints when the server decided');
  assert.ok(asking.includes('data-drive="/dev/sr0"'));
});

// --- core display policy (as data) -------------------------------------------

test('rip_complete policy: toast + main refresh + progress clear', () => {
  const { store, effects, state } = setup();
  store.start();
  const f = lastFetch(effects, 'main');
  store.view('main', mainView([driveRipping]), f.seq);
  store.event({ type: 'rip_progress', drive: '/dev/sr0', progress: { percent: 10 } });
  store.event({ type: 'rip_complete', drive: '/dev/sr0', message: 'Rip complete', views: ['main'] });

  const toasts = effects.filter(e => e.kind === 'toast');
  assert.ok(toasts.some(e => e.message === 'Rip complete' && e.level === 'success'));
  assert.ok(lastFetch(effects, 'main'), 'main refetched');
  assert.equal(state().progress['/dev/sr0'], undefined);
});

test('transfer overlay: progress writes the slot, accepted/canceled delete it', () => {
  const { store, effects, state } = setup();
  store.start();
  const f = lastFetch(effects, 'main');
  store.view('main', mainView([driveRipping]), f.seq);

  const base = effects.length;
  store.event({ type: 'transfer_progress', rip_id: 12, progress: { percent: 40, speed_mbps: 11 } });
  assert.deepEqual(state().transfers[12], { percent: 40, speed_mbps: 11 });
  assert.ok(!effects.slice(base).some(e => e.kind === 'toast'), 'no toast for progress');
  assert.ok(!lastFetchSince(effects, 'main', base), 'no refetch for overlay');

  store.event({ type: 'rip_accepted', rip_id: 12, message: 'ok' });
  assert.equal(state().transfers[12], undefined, 'rip_accepted removes the transfer');
});

test('transfer progress carries the moving title: the patch names what moves', () => {
  const { store, effects, state } = setup();
  store.start();
  const f = lastFetch(effects, 'main');
  store.view('main', mainView([driveRipping]), f.seq);

  store.event({ type: 'transfer_progress', rip_id: 12, progress: { percent: 40, speed_mbps: 11, name: 'Inception' } });
  assert.equal(state().transfers[12].name, 'Inception', 'the patch event carries the name');
});

test('transfers seed from the snapshot: a reload mid-transfer rebuilds the bar', () => {
  const { store, effects, state } = setup();
  store.start();
  const f = lastFetch(effects, 'main');
  const transferring = { id: 12, disc_name: 'MOVIE', state: 'complete', transfer: { percent: 64, speed_mbps: 11.2, phase: 'transfer' } };
  store.view('main', mainView([driveComplete], [transferring]), f.seq);
  assert.deepEqual(state().transfers[12], transferring.transfer, 'seeded from the row');

  // the next snapshot without the slot drops it: terminal state wins
  store.start();
  const f2 = lastFetch(effects, 'main');
  store.view('main', mainView([driveComplete], [{ id: 12, disc_name: 'MOVIE', state: 'complete' }]), f2.seq);
  assert.equal(state().transfers[12], undefined, 'cleared when the snapshot no longer carries it');
});

test('activity transitions refetch main: the line renders from the row (ADR-0026)', () => {

  const { store, effects, state } = setup();
  store.start();
  const f = lastFetch(effects, 'main');
  store.view('main', mainView([driveRipping]), f.seq);

  const base = effects.length;
  // a run ending: the clear patch carries the views the server declared
  store.event({ type: 'makemkv_activity', drive: '/dev/sr0', activity: null, views: ['main'] });
  assert.equal(state().activity['/dev/sr0'], null, 'slot cleared');
  assert.ok(lastFetchSince(effects, 'main', base), 'declared view refetched — the stale row dies');

  // the 1Hz progress stream stays patch-only: no refetch per tick
  const base2 = effects.length;
  store.event({ type: 'rip_progress', drive: '/dev/sr0', progress: { percent: 10, speed_mbps: 5 } });
  assert.ok(!lastFetchSince(effects, 'main', base2), 'no refetch for progress');
});

test('shutdown stops the connection; recovery to open resyncs everything', () => {
  const { store, effects, state } = setup();
  store.start();
  const f = lastFetch(effects, 'main');
  store.view('main', mainView([driveRipping]), f.seq);

  const down = effects.length;
  store.status({ phase: 'stopped', message: 'Server stopped' });
  assert.equal(state().connection, 'stopped');
  assert.deepEqual(state().banner, { message: 'Server stopped' });
  assert.ok(!lastFetchSince(effects, 'main', down), 'no fetch while down');

  store.status({ phase: 'open' });
  for (const v of REFRESH_ON_OPEN) {
    assert.ok(lastFetchSince(effects, v, down), `${v} refetched on open`);
  }
  assert.equal(state().connection, 'open');
  assert.equal(state().banner, null);
  assert.ok(effects.some(e => e.kind === 'toast' && e.message === 'Server back online'));
});

test('command failure with a collision body toasts info and refetches main', () => {
  const { store, effects } = setup();
  store.start();
  const f = lastFetch(effects, 'main');
  store.view('main', mainView([driveComplete]), f.seq);

  store.dispatch('rip.accept', { id: 12 }).catch(() => {}); // rejection is the failure path
  const send = effects[effects.length - 1];
  const base = effects.length;
  store.commandResult(send.key, false, { status: 409, body: { collision: ['/lib/a.mkv'] } });
  const toasts = effects.slice(base).filter(e => e.kind === 'toast');
  assert.ok(toasts.some(e => e.level === 'info' && /already exists/.test(e.message)));
  assert.ok(lastFetch(effects, 'main'), 'collision refetches main');
});

// ADR-0021: the server owns refresh. The undo reply carries no refetch —
// the accept_undone event drives it, as do rip_started and accept_queued.
test('undo reply no longer refetches; the new event rows do', () => {
  const { store, effects } = setup();
  store.start();
  const f = lastFetch(effects, 'main');
  store.view('main', mainView([{ ...driveComplete, accepted_name: 'Movie (2019)' }]), f.seq);

  store.dispatch('drive.undoAccept', { driveIndex: 0 });
  const send = effects[effects.length - 1];
  const base = effects.length;
  store.commandResult(send.key, true, {});
  assert.ok(!lastFetchSince(effects, 'main', base), 'undo reply no longer refetches');

  const evBase = effects.length;
  store.event({ type: 'accept_undone', drive: '/dev/sr0', views: ['main'] });
  assert.ok(lastFetchSince(effects, 'main', base), 'accept_undone refetches main');
  assert.ok(!effects.slice(evBase).some(e => e.kind === 'toast'), 'accept_undone is a silent row');

  store.event({ type: 'rip_started', drive: '/dev/sr0', rip_id: 12, views: ['main'] });
  assert.ok(lastFetchSince(effects, 'main', base), 'rip_started refetches main');

  store.event({ type: 'accept_queued', rip_id: 12, drive: '/dev/sr0', views: ['main'] });
  assert.ok(lastFetchSince(effects, 'main', base), 'accept_queued refetches main');
});

test('heartbeat refreshes the status view; makemkv flip toasts once', () => {
  const { store, effects, state } = setup();
  store.start();
  store.event({ type: 'heartbeat' });
  const s = lastFetch(effects, 'status');
  assert.ok(s, 'heartbeat fetches status');
  store.view('status', { makemkv_available: false, version: 'v' }, s.seq);
  assert.equal(state().makemkv.makemkv_available, false);

  store.event({ type: 'heartbeat' });
  const s2 = lastFetch(effects, 'status');
  store.view('status', { makemkv_available: true, version: 'v', makemkv_version: '17' }, s2.seq);
  assert.ok(effects.some(e => e.kind === 'toast' && /MakeMKV detected/.test(e.message)));
});

test('policy rows carry only display decisions (invalidation rides on the event)', () => {
  const allowed = new Set(['toast', 'clearProgress', 'transferDelete', 'librarySettle']);
  const levels = new Set(['info', 'success', 'warning', 'error']);
  for (const [type, spec] of Object.entries(POLICY)) {
    for (const k of Object.keys(spec)) {
      assert.ok(allowed.has(k), `${type}: field '${k}' is not a display decision — invalidation travels on the event (ADR-0022)`);
    }
    if (spec.toast !== undefined) assert.ok(levels.has(spec.toast), `${type}: bad toast level`);
  }
});
