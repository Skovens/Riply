// Display policy (GLOSSARY.md: Display policy) — what each SSE event does to
// the screen, as data. The Store (frontend) consults this table; no renderer,
// handler or connection closure owns a display rule. Every type the server
// publishes (internal/sse.Event) must have a row here or be an overlay/lifecycle
// type handled in the store — an unlisted type is a silent no-op.
//
// Since ADR-0022 the invalidation travels on the event itself (Event.Views):
// the publisher declares the views it invalidated and the Store refetches
// whatever an event names. This table keeps only the display decision.
//
// Row shape:
//   toast          toast level for event.message ('info'|'success'|'warning'|'error')
//   clearProgress  delete the event drive's live rip progress overlay
//   transferDelete delete the event rip's Transfer overlay
//   librarySettle  clear the scan-busy flag (library_* events settle it)
//   {}             a declared decision: silent, refetch comes from the event's views

export const POLICY = {
  drive_ready:         { toast: 'info',    clearProgress: true },
  drive_loading:       { toast: 'info' },
  drive_ejected:       { toast: 'info',    clearProgress: true },
  drive_accepted:      { toast: 'success' },
  rip_duplicate:       { toast: 'warning' },
  naming_started:      { toast: 'info' },
  naming_match:        { toast: 'success' },
  naming_failed:       { toast: 'warning' },
  rip_complete:        { toast: 'success', clearProgress: true },
  rip_failed:          { toast: 'error',   clearProgress: true },
  rip_cancelled:       { toast: 'info',    clearProgress: true },
  rip_started:         {},
  accept_collision:    { toast: 'info' },
  accept_queued:       {},
  // The pre-rip episode estimate landed: an empty row is a declared
  // decision — the event's Views refetch main, and the drive row's
  // episode_estimate is the fact the card/confirm step renders from.
  episode_estimate:    {},
  accept_undone:       {},
  library_scanned:     { toast: 'success', librarySettle: true },
  library_scan_failed: { toast: 'error',   librarySettle: true },
  library_reset:       { toast: 'info',    librarySettle: true },
  // Transfer bookkeeping keyed on rip_id, not drive:
  rip_accepted:        { toast: 'success', transferDelete: true },
  transfer_canceled:   { toast: 'info',    transferDelete: true },
};

// Overlay events: state mutations without toast or refresh. The server sends
// them at byte pace; the store patches the affected slot only.
export const OVERLAYS = {
  // MakeMKV activity (ADR-0026): one info-class run's liveness, patched
  // per drive card. evt.activity null means the run ended — the line clears.
  makemkv_activity: (s, evt) => { s.activity[evt.drive] = evt.activity || null; },
  rip_progress: (s, evt) => { if (evt.progress) s.progress[evt.drive] = evt.progress; },
  // The transfer slot carries the server's own shape (GLOSSARY.md:
  // Transfer) — the same facts the snapshot seeds it with (ADR-0023's
  // pattern); the event patches server-owned state, it is not its only home.
  transfer_progress: (s, evt) => {
    if (evt.progress) s.transfers[evt.rip_id] = evt.progress;
  },

};

// Synthetic events the store consumes (never arrives over the wire).
// The heartbeat also refetches config: no SSE event carries a config
// change, and the beat is the only same-connection channel that can
// surface one (another tab's save, a config.toml edit). The settings
// form's refill is not-dirty-guarded (GLOSSARY.md: Form mapping), so the
// beat never clobbers a form mid-typing.
export const SYNTHETIC = {
  heartbeat: (s) => [fetchEffectOf(s, 'status'), fetchEffectOf(s, 'config')],
};

// What a reconnect (or first connect) resyncs: the atomic /api/view for the
// main surfaces plus the library and the config. A reconnect config refetch
// is safe since the not-dirty refill guard exists — a settings form
// mid-typing is never clobbered.
export const REFRESH_ON_OPEN = ['main', 'library', 'config'];

// Internal: build a fetch effect, bumping the view's monotonic seq so a fetch
// issued before an event can never overwrite state applied after it.
export function fetchEffectOf(s, view, query) {
  const seq = s.seq[view] === undefined ? (s.seq[view] = 1) : ++s.seq[view];
  return { kind: 'fetch', view, seq, query };
}
