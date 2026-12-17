// command-args.test.mjs — the settings form's one mapping between a text
// input and the makemkv_command argv array. Synchronous, no DOM.
import test from 'node:test';
import assert from 'node:assert/strict';
import { splitCommand, joinCommand, presetFor } from '../command-args.js';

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
