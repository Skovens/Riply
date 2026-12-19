// Go↔JS wire contract (the JS half). internal/api/wire_contract_test.go
// renders web/static/riply/test/wire.json; this test asserts the frontend
// Store (frontend) consumes exactly those keys — drift fails CI in either
// language.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import { createStore } from '../store.js';
import { POLICY, OVERLAYS, SYNTHETIC } from '../policy.js';
import { renderDrives, renderRips } from '../render.js';

const wire = JSON.parse(await readFile(new URL('./wire.json', import.meta.url), 'utf8'));

function lastFetch(effects, view) {
  for (let i = effects.length - 1; i >= 0; i--) {
    if (effects[i].kind === 'fetch' && effects[i].view === view) return effects[i];
  }
  return null;
}

test('every published event type has a frontend decision', () => {
  const decided = new Set([...Object.keys(POLICY), ...Object.keys(OVERLAYS), ...Object.keys(SYNTHETIC), 'shutdown']);
  for (const type of wire.event_types) {
    assert.ok(decided.has(type), `event type '${type}' has no Display policy row (see policy.js)`);
  }
});

test('the wire event shape feeds the store without loss', () => {
  const store = createStore();
  const effects = [];
  store.subscribe((s, e) => effects.push(...e));
  const state = () => store.state();

  store.start();
  const f = lastFetch(effects, 'main');
  store.view('main', wire.view, f.seq);
  assert.equal(state().drives[0].path, wire.view.drives[0].path);
  assert.equal(state().makemkv.makemkv_available, wire.view.status.makemkv_available);
  assert.equal(state().makemkv.makemkv_backend, wire.view.status.makemkv_backend);

  // pump the golden event; the overlay path must read the wire progress keys
  store.event(wire.event);
  const p = state().progress[wire.event.drive];
  assert.ok(p, 'progress overlay recorded from the wire event');
  assert.equal(Math.round(p.percent), Math.round(wire.event.progress.percent));
  assert.equal(p.rip_phase, wire.event.progress.rip_phase);
  assert.equal(p.title_total, wire.event.progress.title_total);
});

test('the activity event patches the drive card, and a nil patch clears it', () => {
  const store = createStore();
  const effects = [];
  store.subscribe((s, e) => effects.push(...e));
  const state = () => store.state();

  store.start();
  const f = lastFetch(effects, 'main');
  store.view('main', wire.view, f.seq);
  // seeded: the view row carries the activity shape (ADR-0026)
  const seeded = state().activity[wire.view.drives[0].path];
  assert.equal(seeded.state, wire.view.drives[0].activity.state);
  assert.equal(seeded.detail, wire.view.drives[0].activity.detail);

  // the golden activity event patches the same slot
  store.event(wire.activity_event);
  const patched = state().activity[wire.activity_event.drive];
  assert.equal(patched.state, wire.activity_event.activity.state);
  assert.equal(patched.holder, wire.activity_event.activity.holder);

  // a nil activity means the run ended: the line clears
  store.event({ type: 'makemkv_activity', drive: wire.activity_event.drive, activity: null });
  assert.equal(state().activity[wire.activity_event.drive], null);
});

test('the rip row carries its disposition: the renderer prints, never re-derives', () => {
  const row = wire.view.rips[0];
  // Server side: the row's action is a stamped field of the wire shape.
  assert.equal(row.action, 'cancel_transfer', 'the golden transferring row cancels its transfer');
  // Frontend side: the pure renderer prints exactly the stamped action.
  const st = {
    drives: [], rips: [row],
    progress: {}, transfers: {}, inFlight: {},
    library: { entries: [], series: [], movies: 0, episodes: 0, scanned_at: '' },
  };
  const html = renderRips(st);
  assert.ok(html.includes('data-cmd="rip.cancelTransfer"'), 'the stamped action prints');
  assert.ok(!html.includes('data-cmd="rip.accept"'), 'no re-derived accept button');
});

test('the title row carries its stamped action: the renderer prints, never re-derives', () => {
  const t = wire.view.rips[0].titles[0];
  // Server side: the title's action and its accept button's disable are
  // stamped fields of the wire shape.
  assert.equal(t.action, 'accept', 'the golden pending title offers accept');
  assert.equal(t.accepting, true, 'the golden disable fact is stamped');
  // Frontend side: the renderer prints the stamped action, disabled on
  // the stamped accepting fact.
  const st = {
    drives: [], rips: [wire.view.rips[0]],
    progress: {}, transfers: {}, inFlight: {},
    library: { entries: [], series: [], movies: 0, episodes: 0, scanned_at: '' },
  };
  const html = renderRips(st);
  assert.ok(html.includes('data-cmd="rip.acceptTitle"'), 'the stamped action prints');
  assert.ok(/data-cmd="rip.acceptTitle"[^>]*disabled/.test(html), 'the accepting disable prints');
  assert.ok(!html.includes('data-cmd="rip.resolveCollision"'), 'no re-derived collision question');
});

test('the drive row carries its slot-one primary: the renderer prints, never re-derives', () => {
  const d = wire.view.drives[0];
  // Server side: the card's slot-one verb is a stamped field of the wire
  // shape (the driveAction disposition).
  assert.equal(d.primary, 'cancel_rip', 'the golden armed ripping drive cancels its rip');
  // Frontend side: the pure renderer prints exactly the stamped verb.
  const st = {
    drives: wire.view.drives,
    progress: {}, transfers: {}, inFlight: {},
    library: { entries: [], series: [], movies: 0, episodes: 0, scanned_at: '' },
  };
  const html = renderDrives(st);
  assert.ok(html.includes('data-cmd="rip.cancel"'), 'the stamped verb prints');
  assert.ok(html.includes('data-rip="12"'), 'the cancel targets the Active (rip) link');
  assert.ok(!html.includes('data-cmd="drive.start"'), 'no re-derived Rip button');
});

test('the wire search seed feeds the store: no re-derived fallbacks', () => {
  const store = createStore();
  const effects = [];
  store.subscribe((s, e) => effects.push(...e));
  store.start();
  const f = lastFetch(effects, 'main');
  store.view('main', wire.view, f.seq);

  // drive seed: the View's title and pre-selected result cross as-is
  store.dispatchIntent('search.open', { mode: 'drive', driveIndex: 0 });
  let search = store.state().search;
  assert.equal(search.title, wire.view.drives[0].search_seed.title);
  assert.deepEqual(search.results, wire.view.drives[0].search_seed.results);
  store.dispatchIntent('search.close');

  // rip seed: same, via the rip row
  const ripRow = wire.view.rips[0];
  store.dispatchIntent('search.open', { mode: 'rip', ripId: ripRow.id });
  search = store.state().search;
  assert.equal(search.title, ripRow.search_seed.title);
  assert.deepEqual(search.results, ripRow.search_seed.results);
});

test('the transfer rides the view: the store seeds it (ADR-0023 pattern)', () => {
  const store = createStore();
  const effects = [];
  store.subscribe((s, e) => effects.push(...e));
  const state = () => store.state();
  store.start();
  const f = lastFetch(effects, 'main');
  store.view('main', wire.view, f.seq);
  const row = wire.view.rips[0];
  assert.deepEqual(state().transfers[row.id], row.transfer, 'seeded from the rip row');
  assert.equal(row.transfer.name, 'Inception', 'the golden slot carries the moving title');
  assert.equal(state().transfers[row.id].name, 'Inception', 'the name seeds with the slot');
  assert.deepEqual(
    state().drives[0].transfers[0],
    wire.view.drives[0].transfers[0],
    'the card mirror line is a server fact (ADR-0028)'
  );
});

test('the wire view shape renders through the pure renderers', () => {
  // renderers imported lazily to fail with a clear message on drift
  const st = {
    drives: wire.view.drives, rips: wire.view.rips,
    progress: {}, transfers: {}, inFlight: {},
    library: { entries: [], series: [], movies: 0, episodes: 0, scanned_at: '' },
  };
  // renderDrives must not throw on the golden shape
  const html = renderDrives(st);
  assert.ok(html.includes('data-drive="/dev/sr0"'));
});

test('the activity line renders the server-declared state as copy', () => {
  const drives = wire.view.drives;
  const st = {
    drives, rips: [], progress: {}, transfers: {}, inFlight: {},
    library: { entries: [], series: [], movies: 0, episodes: 0, scanned_at: '' },
  };
  const html = renderDrives(st);
  // the golden drive row is named (kind 'named'), so the line joins the
  // card below the title line
  assert.ok(html.includes('activity-line'), 'activity line rendered');
  assert.ok(html.includes('Reading disc — asking MakeMKV'));
});

test('the activity line never shows a duration', () => {
  const drives = wire.view.drives;
  const st = {
    drives, rips: [], progress: {}, transfers: {}, inFlight: {},
    library: { entries: [], series: [], movies: 0, episodes: 0, scanned_at: '' },
  };
  const html = renderDrives(st);
  const line = html.match(/activity-line">([^<]*)</)?.[1] ?? '';
  assert.ok(!/\d+s\)|\d+m /.test(line), `activity line must not carry a duration, got: ${line}`);
});
