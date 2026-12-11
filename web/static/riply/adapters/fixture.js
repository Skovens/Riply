// Test adapter: implements the ServerPort contract from a scripted scenario,
// driven synchronously. Tests never touch EventSource, timers or the network —
// they pump events, emit statuses, resolve canned views and scripted commands.
//
// scenario = {
//   views:    { main: {...}, library: {...}, ... },      canned responses
//   commands: { 'rip.accept': (args, n) => ok | {status, body} },  scripted
// }
export function createFixturePort(scenario = {}) {
  let eventHandler = null;
  let statusHandler = null;
  const sends = [];

  return {
    onEvent(fn) { eventHandler = fn; },
    onStatus(fn) { statusHandler = fn; },

    // test-side drivers -------------------------------------------------------
    pump(evt) { eventHandler?.(evt); },
    status(s) { statusHandler?.(s); },
    sends, // record of {method, url, body} the store emitted

    // port contract -----------------------------------------------------------
    async fetchView(name, query) {
      const canned = scenario.views?.[name];
      if (canned === undefined) throw new Error(`fixture: no canned view '${name}'`);
      if (name === 'search' && typeof canned === 'function') return canned(query);
      return structuredClone(canned);
    },

    async send({ method, url, body, name }) {
      sends.push({ method, url, body, name });
      const script = scenario.commands?.[name];
      if (!script) return { status: 'ok' };
      const out = script(body, sends.length);
      if (out && out.status >= 400) {
        throw Object.assign(new Error(out.message || `fixture error ${out.status}`), out);
      }
      return out;
    },

    close() {},
  };
}
