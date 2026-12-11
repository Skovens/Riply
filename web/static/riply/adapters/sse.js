// Production ServerPort adapter: fetch + EventSource. The only file naming
// the browser network APIs. It owns the connection MECHANICS (reconnect
// backoff, shutdown recovery poll, heartbeat); the store owns the POLICY
// reaction to statuses.
import { POLICY, OVERLAYS } from '../policy.js';

const RECONNECT_MIN = 1000;
const RECONNECT_MAX = 30000;
const HEARTBEAT_MS = 5000;   // MakeMKV re-probe while connected
const RECOVERY_MS = 3000;    // poll while the server is stopped

// every wire event type the adapter must listen for
const WIRE_TYPES = [...Object.keys(POLICY), ...Object.keys(OVERLAYS)];

const VIEW_PATHS = {
  main: () => '/api/view',
  library: () => '/api/library',
  config: () => '/api/config',
  status: () => '/api/status',
  search: (q) => `/api/search?q=${encodeURIComponent(q.q ?? '')}&type=${encodeURIComponent(q.type ?? '')}`,
  paths: () => '/api/paths',
  browse: (q) => `/api/paths/browse?dir=${encodeURIComponent(q.dir ?? '')}`,
};

export function ssePort() {
  const eventHandlers = [];
  const statusHandlers = [];
  let es = null;
  let delay = RECONNECT_MIN;
  let stopped = false;
  let heartbeat = null;
  let recovery = null;

  function emitEvent(evt) { for (const fn of eventHandlers) fn(evt); }
  function emitStatus(s) { for (const fn of statusHandlers) fn(s); }

  function startHeartbeat() {
    stopHeartbeat();
    heartbeat = setInterval(() => emitEvent({ type: 'heartbeat' }), HEARTBEAT_MS);
  }
  function stopHeartbeat() {
    if (heartbeat) { clearInterval(heartbeat); heartbeat = null; }
  }

  function connect() {
    if (stopped) return;
    if (es) es.close();
    es = new EventSource('/events');

    for (const type of WIRE_TYPES) {
      es.addEventListener(type, (e) => {
        try { emitEvent(JSON.parse(e.data)); } catch (_) { /* malformed frame: skip */ }
      });
    }

    es.addEventListener('shutdown', (e) => {
      // The server is going away for a restart; EventSource would otherwise
      // reconnect forever against a dead port.
      let data = {};
      try { data = JSON.parse(e.data) || {}; } catch (_) {}
      stopped = true;
      stopHeartbeat();
      es.close();
      es = null;
      emitStatus({ phase: 'stopped', message: data.message || 'Server stopped — waiting for restart.' });
      startRecoveryPoll();
    });

    es.addEventListener('open', () => {
      delay = RECONNECT_MIN;
      emitStatus({ phase: 'open' });
      startHeartbeat();
    });

    es.onerror = () => {
      if (stopped) return; // server shutdown; the recovery poll owns reconnect
      stopHeartbeat();
      es.close();
      es = null;
      emitStatus({ phase: 'reconnecting' });
      setTimeout(connect, delay);
      delay = Math.min(delay * 2, RECONNECT_MAX);
    };
  }

  function startRecoveryPoll() {
    if (recovery) return;
    recovery = setInterval(async () => {
      try {
        const resp = await fetch('/api/config', { cache: 'no-store' });
        if (resp.ok) {
          clearInterval(recovery);
          recovery = null;
          stopped = false;
          emitStatus({ phase: 'open' }); // resync is the store's open rule
          connect();
        }
      } catch (_) { /* not back yet */ }
    }, RECOVERY_MS);
  }

  return {
    onEvent(fn) { eventHandlers.push(fn); },
    onStatus(fn) { statusHandlers.push(fn); },

    async fetchView(name, query) {
      const path = (VIEW_PATHS[name] || (() => { throw new Error(`unknown view: ${name}`); }))(query || {});
      const resp = await fetch(path, { cache: 'no-store' });
      if (!resp.ok) throw Object.assign(new Error(`GET ${path} → ${resp.status}`), { status: resp.status });
      return resp.json();
    },

    async send({ method, url, body }) {
      const resp = await fetch(url, {
        method,
        headers: { 'Content-Type': 'application/json' },
        ...(body !== undefined ? { body: JSON.stringify(body) } : {}),
      });
      if (!resp.ok) {
        const text = await resp.text();
        let parsed = null;
        try { parsed = JSON.parse(text); } catch (_) { /* plain-text error */ }
        throw Object.assign(new Error(parsed?.message || text || `POST ${url} → ${resp.status}`), {
          status: resp.status, body: parsed,
        });
      }
      const text = await resp.text();
      return text ? JSON.parse(text) : null;
    },

    close() {
      stopped = true;
      stopHeartbeat();
      if (recovery) { clearInterval(recovery); recovery = null; }
      if (es) { es.close(); es = null; }
    },

    // explicit: called once after the wiring is in place, so no event can
    // arrive before the store is subscribed
    connect,
  };
}
