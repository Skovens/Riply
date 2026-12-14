// Riply frontend — entry module. Wiring only: store + transport adapter +
// DOM shell, and the effect pump that turns the store's side-effect list into
// network calls. No state, no policy, no HTML lives here.
import { createStore } from './riply/store.js';
import { ssePort } from './riply/adapters/sse.js';
import { mountUI } from './riply/ui.js';

const store = createStore();
const port = ssePort();
const ui = mountUI(document.body, store);

port.onEvent(e => store.event(e));
port.onStatus(s => store.status(s));

store.subscribe((state, effects) => {
  ui.render(state);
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
          () => store.fetchFailed(eff.view, eff.seq, eff.query),
        );
        break;
      case 'toast':
        ui.toast(eff.message, eff.level);
        break;
      case 'custom':
        runCustomEffect(eff);
        break;
    }
  }
});

// Liveness (page): the store decided the page runs older code than the
// server. Reload when nothing is in the way — no modal, no focused input —
// otherwise show a persistent banner; the user reloads when ready.
function runCustomEffect(eff) {
  if (eff.name === 'staleCode') {
    const active = document.activeElement;
    const typing = active && ['INPUT', 'TEXTAREA', 'SELECT'].includes(active.tagName);
    const busy = store.state().search.open || store.state().dir.targetId !== null;
    if (busy || typing) {
      ui.staleBanner();
    } else {
      location.reload();
    }
    return;
  }
  if (eff.name === 'clearProviderKeys') {
    document.getElementById('tmdb_api_key').value = '';
    document.getElementById('omdb_api_key').value = '';
  }
}

store.start();
port.connect();
