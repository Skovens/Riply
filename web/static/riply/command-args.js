// command-args.js — the one mapping between the settings form's single text
// input and the config's makemkv_command argv array. The server stores the
// backend command as an argv list (["flatpak", "run", "--command=…", …]);
// a text input is what fits the settings form, so this module splits on
// whitespace with double-quote awareness and joins back with minimal
// quoting — the same round trip in both directions. Pure: no DOM, no fetch.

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
