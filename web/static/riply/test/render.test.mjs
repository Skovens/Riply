// Render tests — pure state → HTML string assertions.
// The Collision hold question, queued-accept Undo, needs-input visibility and
// transfer slots are all derived here from state; these tests pin those rules.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { renderDrives, renderRips, renderLibrarySeries } from '../render.js';

const base = { progress: {}, transfers: {}, inFlight: {} };

const drive = (over = {}) => ({
  path: '/dev/sr0', name: 'BD-RE', state: 'ready', has_disc: true,
  disc_name: 'MOVIE', auto_naming_enabled: true, auto_sequence_enabled: true,
  autorip_enabled: false, ...over,
});

test('queued accept renders the rip-level Undo on the drive card', () => {
  const html = renderDrives({
    ...base,
    drives: [drive({
      state: 'complete', accepted_name: 'Movie (2019)', canonical_name: 'Movie',
      active_rip: { id: 7, state: 'queued', title: 'Movie' },
    })],
  });
  assert.ok(html.includes('data-cmd="rip.undo"'), 'queued accept → rip undo');
  assert.ok(html.includes('data-rip="7"'));
});

test('drive-level accepted name renders the drive undo', () => {
  const html = renderDrives({
    ...base,
    drives: [drive({ state: 'complete', accepted_name: 'Movie (2019)', canonical_name: 'Movie' })],
  });
  assert.ok(html.includes('data-cmd="drive.undoAccept"'));
});

test('collision hold renders the Override question on the title row', () => {
  const html = renderRips({
    ...base,
    rips: [{
      id: 42, disc_name: 'SHOW', state: 'complete', media_type: 'tv',
      titles: [{
        source_file: 'SHOW_t00.mkv', state: 'pending', is_main_file: true,
        accepted_name: 'Show', collision: true,
      }],
    }],
  });
  assert.ok(html.includes('collision-question'));
  assert.ok(html.includes('data-cmd="rip.resolveCollision"'));
  assert.ok(html.includes('data-override="true"'));
  assert.ok(html.includes('data-override="false"'));
  assert.ok(!html.includes('data-cmd="rip.acceptTitle"'), 'colliding title has no plain accept button');
});

test('whole-rip collision question lists the colliding files', () => {
  const html = renderRips({
    ...base,
    rips: [{ id: 43, disc_name: 'MOVIE', state: 'complete', collision: ['/lib/Movie (2019)/a.mkv'] }],
  });
  assert.ok(html.includes('a.mkv'));
  assert.ok(html.includes('data-cmd="rip.resolveCollision"'));
});

test('transfer slot renders the live bar for a transferring rip', () => {
  const html = renderRips({
    ...base,
    transfers: { 42: { pct: 33, speed: 12 } },
    rips: [{ id: 42, disc_name: 'MOVIE', state: 'complete' }],
  });
  assert.ok(html.includes('transfer-live'));
  assert.ok(html.includes('33%'));
  assert.ok(html.includes('data-cmd="rip.cancelTransfer"'));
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
      { id: 44, disc_name: 'MOVIE', state: 'complete', match: { title: 'Movie', year: 2019 } },
      {
        id: 45, disc_name: 'SHOW', state: 'complete', media_type: 'tv', season_number: 1,
        titles: [{ source_file: 't00.mkv', state: 'pending', is_main_file: true, accepted_name: 'Ep 1' }],
      },
    ],
  });
  assert.ok(html.includes('data-cmd="rip.accept"'));
  assert.ok(html.includes('data-cmd="rip.acceptTitle"'));
  assert.ok(html.includes('data-title-index="0"'));
});
