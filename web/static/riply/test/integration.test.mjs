// Integration tests: store + fixture adapter, driven exactly the way app.js
// wires them. No DOM, no timers — but the full input→effect→result loop
// including the transport contract the production adapter satisfies.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { createStore } from '../store.js';
import { createFixturePort } from '../adapters/fixture.js';

// wiring mirrors web/static/app.js
function wire(store, port) {
  port.onEvent(e => store.event(e));
  port.onStatus(s => store.status(s));
  store.subscribe((state, effects) => {
    for (const eff of effects) {
      switch (eff.kind) {
        case 'send':
          port.send(eff).then(
            r => store.commandResult(eff.key, true, r),
            e => store.commandResult(eff.key, false, e),
          );
          break;
        case 'fetch':
          port.fetchView(eff.view, eff.query).then(
            d => store.view(eff.view, d, eff.seq),
            e => store.fetchFailed(eff.view, eff.seq, eff.query),
          );
          break;
      }
    }
  });
}

test('full loop: start → resolve → accept → collision → hold question state', async () => {
  const port = createFixturePort({
    views: {
      main: { drives: [{ path: '/dev/sr0', name: 'BD-RE', state: 'complete', has_disc: true, disc_name: 'MOVIE', active_rip: null }], rips: [{ id: 9, disc_name: 'MOVIE', state: 'complete', match: { title: 'Movie', year: 2019 } }], status: { makemkv_available: true } },
      library: { entries: [], series: [], movies: 0, episodes: 0, scanned_at: '' },
      search: { q: null },
    },
    commands: {
      'rip.accept': () => ({ status: 409, message: 'collision', body: { collision: ['/lib/Movie (2019)/Movie.mkv'] } }),
    },
  });
  const store = createStore();
  const toasts = [];
  store.subscribe((state, effects) => {
    for (const e of effects) if (e.kind === 'toast') toasts.push(e);
  });
  wire(store, port);
  store.start();

  // wait for the wiring's async view resolution
  await new Promise(r => setImmediate(r));
  await new Promise(r => setImmediate(r));
  assert.equal(store.state().drives.length, 1);
  assert.equal(store.state().rips[0].id, 9);

  // accept → collision → nothing moved, hold parks server-side
  await assert.rejects(store.dispatch('rip.accept', { ripId: 9 }));
  assert.equal(port.sends.length, 1, 'exactly one wire send');
  assert.equal(port.sends[0].method, 'POST');
  assert.ok(port.sends[0].url.includes('/api/rips/9/accept'));
  assert.ok(toasts.some(e => e.level === 'info' && /already exists/.test(e.message)));

  // the collision refetch happened through the same wiring
  await new Promise(r => setImmediate(r));
  await new Promise(r => setImmediate(r));
  assert.equal(port.sends.length, 1, 'no duplicate send');
});

test('search query runs through the port and the stale seq guard holds', async () => {
  const port = createFixturePort({
    views: {
      main: { drives: [], rips: [], status: { makemkv_available: true } },
      search: (q) => [{ title: `Result for ${q.q}`, year: 2000 }],
    },
  });
  const store = createStore();
  const fetches = [];
  store.subscribe((state, effects) => {
    for (const eff of effects) {
      switch (eff.kind) {
        case 'send':
          port.send(eff).then(r => store.commandResult(eff.key, true, r), e => store.commandResult(eff.key, false, e));
          break;
        case 'fetch':
          fetches.push(eff);
          port.fetchView(eff.view, eff.query).then(d => store.view(eff.view, d, eff.seq), () => {});
          break;
      }
    }
  });
  store.start();
  await new Promise(r => setImmediate(r));

  // two queries race; the slow first one must be dropped by the seq guard
  store.dispatch('search.query', { q: 'bat' });
  store.dispatch('search.query', { q: 'batter' });
  await new Promise(r => setImmediate(r));
  await new Promise(r => setImmediate(r));
  assert.equal(store.state().search.results[0].title, 'Result for batter');

  // the first query's response arrives LAST — resolving its seq now is a no-op
  const stale = fetches.find(e => e.query?.q === 'bat');
  assert.ok(stale, 'both queries fetched');
  store.view('search', [{ title: 'Result for bat', year: 2000 }], stale.seq);
  assert.equal(store.state().search.results[0].title, 'Result for batter');
});
