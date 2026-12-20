// command-args.js — the one mapping between the settings form and the
// config document (GLOSSARY.md: Form mapping). Two directions, both pure
// (no DOM, no fetch): configToForm turns the server config into display
// values keyed by field id; formToUpdates turns a form read into the PUT
// body — a blank numeric field omits its key (the server applies only
// present keys, so blank means "keep the current value"; a typed 0 still
// sends 0, the documented disable), and the provider-name list comes from
// the config itself, never a hardcoded copy. formEquals decides whether a
// form read still matches the server's config — the not-dirty guard the
// DOM shell checks before refilling the form.
//
// The makemkv_command half is the original mapping: the server stores the
// backend command as an argv list (["flatpak", "run", "--command=…", …]);
// a text input is what fits the settings form, so splitCommand splits on
// whitespace with double-quote awareness and joinCommand joins back with
// minimal quoting — the same round trip in both directions.

/**
 * Split a command line into argv elements. Double quotes group whitespace;
 * a backslash escapes the next character inside and outside quotes. An
 * empty/whitespace-only input yields [].
 * @param {string} input
 * @returns {string[]}
 */
export function splitCommand(input) {
  const argv = [];
  let cur = '';
  let quoted = false;
  let hasToken = false;
  let i = 0;
  while (i < input.length) {
    const ch = input[i];
    if (ch === '"') {
      // Escaped quotes never reach here: the backslash branch below
      // consumed the escape with the quote.
      quoted = !quoted;
      hasToken = true;
      i++;
      continue;
    }
    if (!quoted && (ch === ' ' || ch === '\t')) {
      if (hasToken) {
        argv.push(cur);
        cur = '';
        hasToken = false;
      }
      i++;
      continue;
    }
    if (ch === '\\' && i + 1 < input.length && input[i + 1] !== '\n') {
      cur += input[i + 1];
      hasToken = true;
      i += 2;
      continue;
    }
    cur += ch;
    hasToken = true;
    i++;
  }
  if (hasToken || quoted) argv.push(cur);
  return argv;
}

/**
 * Join argv elements back into a text input value: bare tokens pass
 * through; tokens with whitespace, quotes or backslashes get double-quoted
 * with inner quotes and backslashes escaped — anything a bare token could
 * lose to the splitter stays intact.
 * @param {string[]} argv
 * @returns {string}
 */
export function joinCommand(argv) {
  return (argv || []).map(el => {
    if (!/[\s"\\]/.test(el)) return el;
    return '"' + el.replace(/(["\\])/g, '\\$1') + '"';
  }).join(' ');
}

/**
 * The provider names the config names — the server's Providers map is the
 * authority, and GET /api/config lists every configured provider even when
 * its API key is scrubbed. The form never hardcodes this list.
 * @param {object|null} cfg
 * @returns {string[]}
 */
export function providerNames(cfg) {
  return Object.keys((cfg && cfg.providers) || {});
}

/**
 * The settings form's display values for one config, keyed by field id:
 * text/number fields as strings, checkboxes as booleans. Provider key
 * inputs always read '' — the server scrubs keys and never echoes them.
 * @param {object|null} cfg
 * @returns {Object<string, string|boolean>}
 */
export function configToForm(cfg) {
  const values = {
    movies_dir: (cfg && cfg.movies_dir) || '',
    tv_shows_dir: (cfg && cfg.tv_shows_dir) || '',
    temp_dir: (cfg && cfg.temp_dir) || '',
    http_port: String((cfg && cfg.http_port) || 3000),
    makemkv_command: joinCommand((cfg && cfg.makemkv_command) || []),
    auto_sequence: !(cfg && cfg.auto_sequence === false),
    temp_fill_limit_percent: String((cfg && cfg.temp_fill_limit_percent) ?? 80),
    move_fill_limit_percent: String((cfg && cfg.move_fill_limit_percent) ?? 95),
  };
  for (const name of providerNames(cfg)) values[name + '_api_key'] = '';
  const movies = (cfg && cfg.metadata && cfg.metadata.movies) || [];
  const tv = (cfg && cfg.metadata && cfg.metadata.tv) || [];
  values.metadata_primary_movies = movies[0] || 'tmdb';
  values.metadata_primary_tv = tv[0] || 'tmdb';
  values.metadata_fallback_movies = movies.length > 1;
  values.metadata_fallback_tv = tv.length > 1;
  return values;
}

// One provider's try-order the form maps back: the primary first, then —
// when the fallback checkbox is on — the rest of what the config names,
// in the config's own order. Unchecked is an order of one.
function metadataOrder(primary, fallback, known) {
  if (!fallback) return [primary];
  return [primary, ...known.filter(n => n !== primary)];
}

/**
 * The PUT /api/config body a form read maps to. `read` holds the form's
 * current field values (same keys as configToForm); `cfg` is the config
 * the form was filled from (null when no config has loaded yet).
 * Blank numeric fields (http_port and the two fill limits) omit their
 * key — the config store applies only present keys, so omission keeps the
 * current value; a typed 0 still sends 0 (the documented disable). Typed
 * provider keys go on the wire only when non-empty.
 * @param {Object<string, string|boolean>} read
 * @param {object|null} cfg
 * @returns {object} updates
 */
export function formToUpdates(read, cfg) {
  const known = providerNames(cfg);
  const updates = {
    movies_dir: read.movies_dir,
    tv_shows_dir: read.tv_shows_dir,
    temp_dir: read.temp_dir,
    auto_sequence: !!read.auto_sequence,
    makemkv_command: splitCommand(read.makemkv_command || ''),
  };
  const number = (raw, key) => {
    const s = String(raw ?? '').trim();
    if (s === '') return; // blank keeps the current value
    const n = parseInt(s, 10);
    if (Number.isFinite(n)) updates[key] = n;
  };
  number(read.http_port, 'http_port');
  number(read.temp_fill_limit_percent, 'temp_fill_limit_percent');
  number(read.move_fill_limit_percent, 'move_fill_limit_percent');
  const providers = {};
  for (const name of known) {
    const typed = String(read[name + '_api_key'] ?? '');
    if (typed) providers[name] = { api_key: typed };
  }
  if (Object.keys(providers).length) updates.providers = providers;
  updates.metadata = {
    movies: metadataOrder(read.metadata_primary_movies, read.metadata_fallback_movies, known),
    tv: metadataOrder(read.metadata_primary_tv, read.metadata_fallback_tv, known),
  };
  return updates;
}

/**
 * Whether a form read still matches the config — the DOM shell's
 * not-dirty guard before refilling the form from a fresh config. Every
 * field configToForm derives is compared; an input the config does not
 * name (a key typed for a provider the config dropped) reads dirty.
 * @param {Object<string, string|boolean>} read
 * @param {object|null} cfg
 * @returns {boolean}
 */
export function formEquals(read, cfg) {
  const expected = configToForm(cfg);
  const keys = new Set([...Object.keys(expected), ...Object.keys(read)]);
  for (const k of keys) {
    const a = read[k] ?? '';
    const b = expected[k] ?? '';
    if (a !== b) return false;
  }
  return true;
}

// The backend-selection dropdown's presets — the command lines a standard
// install needs, one entry each. The text input stays the single source of
// truth: a preset pick prefills it (never saves), and any value that does
// not match a preset exactly reads back as 'custom', so a hand-tuned
// backend survives a re-render.
export const BACKEND_PRESETS = {
  default: '',
  flatpak: 'flatpak run --command=makemkvcon com.makemkv.MakeMKV',
  snap: 'snap run makemkv.makemkvcon',
};

/**
 * Which preset (or 'custom') the current text-input value is.
 * @param {string} commandLine
 * @returns {string}
 */
export function presetFor(commandLine) {
  for (const [preset, line] of Object.entries(BACKEND_PRESETS)) {
    if (commandLine === line) return preset;
  }
  return 'custom';
}
