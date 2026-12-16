// Display policy (GLOSSARY.md: Display policy) — what each SSE event does to
// the screen, as data. The Store (frontend) consults this table; no renderer,
// handler or connection closure owns a display rule. Every type the server
// publishes (internal/sse.Event) must have a row here or be an overlay/lifecycle
// type handled in the store — an unlisted type is a silent no-op.
//
// Row shape:
//   toast          toast level for event.message ('info'|'success'|'warning'|'error')
//   refresh        view names to refetch (resolved by the transport
//                  adapter's view-path map, adapters/sse.js VIEW_PATHS)
//   clearProgress  delete the event drive's live rip progress overlay
//   transferDelete delete the event rip's Transfer overlay
//   librarySettle  clear the scan-busy flag (library_* events settle it)

export const POLICY = {
  drive_ready:         { toast: 'info',    refresh: ['main'], clearProgress: true },
  drive_loading:       { toast: 'info',    refresh: ['main'] },
  drive_ejected:       { toast: 'info',    refresh: ['main'], clearProgress: true },
  drive_accepted:      { toast: 'success', refresh: ['main'] },
  rip_duplicate:       { toast: 'warning' },
  naming_started:      { toast: 'info' },
  naming_match:        { toast: 'success', refresh: ['main'] },
  naming_failed:       { toast: 'warning', refresh: ['main'] },
  rip_complete:        { toast: 'success', refresh: ['main'], clearProgress: true },
  rip_failed:          { toast: 'error',   refresh: ['main'], clearProgress: true },
  rip_cancelled:       { toast: 'info',    refresh: ['main'], clearProgress: true },
  rip_started:         { refresh: ['main'] },
  accept_collision:    { toast: 'info',    refresh: ['main'] },
  accept_queued:       { refresh: ['main'] },
  accept_undone:       { refresh: ['main'] },
  library_scanned:     { toast: 'success', refresh: ['library'], librarySettle: true },
  library_scan_failed: { toast: 'error',   refresh: ['library'], librarySettle: true },
  library_reset:       { toast: 'info',    refresh: ['library'], librarySettle: true },
  // Transfer bookkeeping keyed on rip_id, not drive:
  rip_accepted:        { toast: 'success', refresh: ['main', 'library'], transferDelete: true },
  transfer_canceled:   { toast: 'info',    refresh: ['main'], transferDelete: true },
};

// Overlay events: state mutations without toast or refresh. The server sends
// them at byte pace; the store patches the affected slot only.
export const OVERLAYS = {
  rip_progress: (s, evt) => { if (evt.progress) s.progress[evt.drive] = evt.progress; },
  transfer_progress: (s, evt) => {
    if (evt.progress) s.transfers[evt.rip_id] = { pct: evt.progress.percent, speed: evt.progress.speed_mbps };
  },
};

// Synthetic events the store consumes (never arrives over the wire).
export const SYNTHETIC = {
  heartbeat: (s) => [fetchEffectOf(s, 'status')],
};

// What a reconnect (or first connect) resyncs: the atomic /api/view for the
// main surfaces plus the library. Config and paths load once at start — a
// reconnect refetch would clobber a settings form mid-typing.
export const REFRESH_ON_OPEN = ['main', 'library'];

// Internal: build a fetch effect, bumping the view's monotonic seq so a fetch
// issued before an event can never overwrite state applied after it.
export function fetchEffectOf(s, view, query) {
  const seq = s.seq[view] === undefined ? (s.seq[view] = 1) : ++s.seq[view];
  return { kind: 'fetch', view, seq, query };
}
