// command-args.test.mjs — the settings form's one mapping between the form
// and the config document (the makemkv_command argv half plus the whole
// form: display values, PUT body, not-dirty guard). Synchronous, no DOM.
import test from 'node:test';
import assert from 'node:assert/strict';
import { splitCommand, joinCommand, presetFor, providerNames, configToForm, formToUpdates, formEquals } from '../command-args.js';

test('splitCommand: empty and whitespace-only input yields no argv', () => {
  assert.deepEqual(splitCommand(''), []);
  assert.deepEqual(splitCommand('   '), []);
});

test('splitCommand: plain words', () => {
  assert.deepEqual(splitCommand('makemkvcon'), ['makemkvcon']);
  assert.deepEqual(splitCommand('flatpak run --command=makemkvcon com.makemkv.MakeMKV'),
    ['flatpak', 'run', '--command=makemkvcon', 'com.makemkv.MakeMKV']);
});

test('splitCommand: double quotes group whitespace', () => {
  assert.deepEqual(splitCommand('"/usr/bin/my makemkvcon" -r'),
    ['/usr/bin/my makemkvcon', '-r']);
  assert.deepEqual(splitCommand('snap run "makemkv makemkvcon"'),
    ['snap', 'run', 'makemkv makemkvcon']);
});

test('splitCommand: backslash escapes', () => {
  assert.deepEqual(splitCommand('a\\ b'), ['a b']);
  assert.deepEqual(splitCommand('"a\\"b"'), ['a"b']);
  assert.deepEqual(splitCommand('c:\\\\temp'), ['c:\\temp']);
});

test('splitCommand: unterminated quote keeps the partial token', () => {
  assert.deepEqual(splitCommand('a "b c'), ['a', 'b c']);
});

test('joinCommand: bare tokens pass through', () => {
  assert.equal(joinCommand(['makemkvcon']), 'makemkvcon');
  assert.equal(joinCommand(['flatpak', 'run', '--command=makemkvcon', 'com.makemkv.MakeMKV']),
    'flatpak run --command=makemkvcon com.makemkv.MakeMKV');
});

test('joinCommand: quotes words with whitespace and escapes quotes', () => {
  assert.equal(joinCommand(['/usr/bin/my makemkvcon']), '"/usr/bin/my makemkvcon"');
  assert.equal(joinCommand(['a"b']), '"a\\"b"');
  assert.equal(joinCommand([]), '');
});

test('presetFor: standard installs map to presets, anything else is custom', () => {
  assert.equal(presetFor(''), 'default');
  assert.equal(presetFor('makemkvcon'), 'custom');
  assert.equal(presetFor('flatpak run --command=makemkvcon com.makemkv.MakeMKV'), 'flatpak');
  assert.equal(presetFor('snap run makemkv.makemkvcon'), 'snap');
  // hand-tuned variants survive as Custom
  assert.equal(presetFor('flatpak run --command=makemkvcon org.custom.MakeMKV'), 'custom');
  assert.equal(presetFor('"/usr/bin/my makemkvcon"'), 'custom');
});

test('round trip: split(join(argv)) equals argv', () => {
  const argvs = [
    [],
    ['makemkvcon'],
    ['flatpak', 'run', '--command=makemkvcon', 'com.makemkv.MakeMKV'],
    ['snap', 'run', 'makemkv.makemkvcon'],
    ['/usr/bin/my makemkvcon', '-r', 'info', 'disc:0'],
    ['a"b', 'c\\d', 'e f'],
  ];
  for (const argv of argvs) {
    assert.deepEqual(splitCommand(joinCommand(argv)), argv, JSON.stringify(argv));
  }
});
// --- the whole-form mapping (configToForm / formToUpdates / formEquals) ---

// Mirrors GET /api/config: provider keys scrubbed (named, values ''), map
// keys arrive in the server's serialization order (alphabetical).
const scrubbed = () => ({
  movies_dir: '/movies', tv_shows_dir: '/tv', temp_dir: '/tmp/riply',
  http_port: 3000, auto_sequence: true,
  temp_fill_limit_percent: 80, move_fill_limit_percent: 95,
  makemkv_command: ['flatpak', 'run', '--command=makemkvcon', 'com.makemkv.MakeMKV'],
  providers: { omdb: { api_key: '' }, tmdb: { api_key: '' } },
  metadata: { movies: ['tmdb', 'omdb'], tv: ['omdb', 'tmdb'] },
});

test('providerNames: the config names the providers, never a hardcoded list', () => {
  assert.deepEqual(providerNames(scrubbed()), ['omdb', 'tmdb']);
  assert.deepEqual(providerNames({ providers: { tmdb: {} } }), ['tmdb']);
  assert.deepEqual(providerNames({}), []);
  assert.deepEqual(providerNames(null), []);
});

test('configToForm: display values and the documented defaults', () => {
  assert.deepEqual(configToForm(scrubbed()), {
    movies_dir: '/movies',
    tv_shows_dir: '/tv',
    temp_dir: '/tmp/riply',
    http_port: '3000',
    makemkv_command: 'flatpak run --command=makemkvcon com.makemkv.MakeMKV',
    auto_sequence: true,
    temp_fill_limit_percent: '80',
    move_fill_limit_percent: '95',
    tmdb_api_key: '',
    omdb_api_key: '',
    metadata_primary_movies: 'tmdb',
    metadata_primary_tv: 'omdb',
    metadata_fallback_movies: true,
    metadata_fallback_tv: true,
  });
});

test('configToForm: defaults for a config missing optional values', () => {
  const values = configToForm({
    movies_dir: '/movies',
    providers: { tmdb: { api_key: '' } },
  });
  assert.equal(values.http_port, '3000');
  assert.equal(values.auto_sequence, true, 'auto_sequence defaults on');
  assert.equal(values.temp_fill_limit_percent, '80');
  assert.equal(values.move_fill_limit_percent, '95');
  assert.equal(values.makemkv_command, '');
  assert.equal(values.tmdb_api_key, '', 'scrubbed keys read empty');
  assert.ok(!('omdb_api_key' in values), 'no input for a provider the config dropped');
  assert.equal(values.metadata_primary_movies, 'tmdb', 'empty order defaults to tmdb');
  assert.equal(values.metadata_fallback_movies, false, 'one provider is no fallback');
});

test('formToUpdates: a BLANK numeric field omits its key — clearing a field never disables the check', () => {
  const updates = formToUpdates({
    ...configToForm(scrubbed()),
    temp_fill_limit_percent: '', move_fill_limit_percent: '', http_port: '',
  }, scrubbed());
  assert.ok(!('temp_fill_limit_percent' in updates), 'blank temp limit omitted');
  assert.ok(!('move_fill_limit_percent' in updates), 'blank move limit omitted');
  assert.ok(!('http_port' in updates), 'blank port omitted too, for symmetry');
});

test('formToUpdates: a typed 0 still sends 0 — the honest disable path', () => {
  const updates = formToUpdates({ ...configToForm(scrubbed()), temp_fill_limit_percent: '0' }, scrubbed());
  assert.equal(updates.temp_fill_limit_percent, 0);
});

test('formToUpdates: typed numbers go on the wire as numbers', () => {
  const updates = formToUpdates({
    ...configToForm(scrubbed()),
    http_port: '8080', temp_fill_limit_percent: '90', move_fill_limit_percent: '99',
  }, scrubbed());
  assert.equal(updates.http_port, 8080);
  assert.equal(updates.temp_fill_limit_percent, 90);
  assert.equal(updates.move_fill_limit_percent, 99);
});

test('formToUpdates: makemkv_command maps through the argv splitter', () => {
  const updates = formToUpdates(configToForm(scrubbed()), scrubbed());
  assert.deepEqual(updates.makemkv_command,
    ['flatpak', 'run', '--command=makemkvcon', 'com.makemkv.MakeMKV']);
});

test('formToUpdates: providers carry only typed keys, named by the config', () => {
  const updates = formToUpdates({ ...configToForm(scrubbed()), tmdb_api_key: 'secret' }, scrubbed());
  assert.deepEqual(updates.providers, { tmdb: { api_key: 'secret' } },
    'one typed key, one provider entry — omdb untouched');
  const noKeys = formToUpdates(configToForm(scrubbed()), scrubbed());
  assert.ok(!('providers' in noKeys), 'nothing typed → no providers key');
});

test('formToUpdates: metadata order is primary + toggled fallbacks from the config names', () => {
  const updates = formToUpdates(configToForm(scrubbed()), scrubbed());
  assert.deepEqual(updates.metadata.movies, ['tmdb', 'omdb']);
  assert.deepEqual(updates.metadata.tv, ['omdb', 'tmdb']);

  // fallback off → an order of one
  const single = formToUpdates({ ...configToForm(scrubbed()), metadata_fallback_movies: false }, scrubbed());
  assert.deepEqual(single.metadata.movies, ['tmdb']);

  // known comes from the config's provider names, not a hardcoded list
  const onlyTmdb = formToUpdates({
    ...configToForm(scrubbed()),
    metadata_primary_tv: 'tmdb', metadata_fallback_tv: true,
  }, { providers: { tmdb: {} } });
  assert.deepEqual(onlyTmdb.metadata.tv, ['tmdb'], 'one known provider → order of one');
});

test('formToUpdates: null config still maps a body (no providers, orders of one)', () => {
  const updates = formToUpdates({
    movies_dir: '/m', tv_shows_dir: '/t', temp_dir: '/tmp',
    http_port: '3000', auto_sequence: true,
    makemkv_command: 'makemkvcon',
    metadata_primary_movies: 'tmdb', metadata_fallback_movies: true,
    metadata_primary_tv: 'tmdb', metadata_fallback_tv: true,
  }, null);
  assert.ok(!('providers' in updates), 'no config names no providers');
  assert.deepEqual(updates.metadata, { movies: ['tmdb'], tv: ['tmdb'] });
});

test('round trip: formToUpdates(configToForm(cfg), cfg) reproduces the config', () => {
  const read = configToForm(scrubbed());
  assert.deepEqual(formToUpdates(read, scrubbed()), {
    movies_dir: '/movies',
    tv_shows_dir: '/tv',
    temp_dir: '/tmp/riply',
    http_port: 3000,
    auto_sequence: true,
    temp_fill_limit_percent: 80,
    move_fill_limit_percent: 95,
    makemkv_command: ['flatpak', 'run', '--command=makemkvcon', 'com.makemkv.MakeMKV'],
    metadata: { movies: ['tmdb', 'omdb'], tv: ['omdb', 'tmdb'] },
  });
});

test('formEquals: a form still reading back the config is clean', () => {
  assert.equal(formEquals(configToForm(scrubbed()), scrubbed()), true);
  assert.equal(formEquals(configToForm(null), null), true);
});

test('formEquals: an edit — a field, a checkbox, a typed key — reads dirty', () => {
  assert.equal(formEquals({ ...configToForm(scrubbed()), movies_dir: '/other' }, scrubbed()), false);
  assert.equal(formEquals({ ...configToForm(scrubbed()), auto_sequence: false }, scrubbed()), false);
  assert.equal(formEquals({ ...configToForm(scrubbed()), metadata_fallback_tv: false }, scrubbed()), false);
  assert.equal(formEquals({ ...configToForm(scrubbed()), temp_fill_limit_percent: '' }, scrubbed()), false,
    'a held blank is a held value: dirty against a config that names 80');
  assert.equal(formEquals({ ...configToForm(scrubbed()), tmdb_api_key: 'secret' }, scrubbed()), false,
    'a typed key is dirty');
});
