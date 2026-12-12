// Render tests — pure state → HTML string assertions.
// The Collision hold question, the DiscInfo disposition branches, the action
// buttons and transfer slots are printed here from state; these tests pin
// the kind → branch mapping.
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
  assert.ok(ask.includes('name-input'), 'ask_name renders the name input');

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
