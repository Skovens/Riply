package drive

import (
	"context"
	"fmt"
	"os/exec"
	"strings"

	"riply/internal/logger"
	"riply/internal/rip"
	"riply/internal/sse"
)

// UnknownDiscName is displayed when neither MakeMKV nor the volume label
// identifies the disc. The device path is never shown in the UI.
const UnknownDiscName = "Unknown disc"

// NoticeKind tells the application which disc-lifecycle fact happened. The
// event loop delivers a notice at exactly the places it used to call the six
// application hooks; physical work (GetDiscInfo probe, lsblk fallback,
// BeginLoading/CommitReady CAS, drive_ready/loading/ejected SSE) stays here.
type NoticeKind int

const (
	// NoticeDiscovered: a drive appeared — defaults only.
	NoticeDiscovered NoticeKind = iota
	// NoticeInserted: a disc tray loaded — naming positions cleared.
	NoticeInserted
	// NoticeReady: the disc name resolved and the CommitReady CAS won —
	// duplicate warning, auto-naming and autorip react here.
	NoticeReady
	// NoticeGone: eject / re-insert — naming positions cleared.
	NoticeGone
)

// DiscNotice is one disc-lifecycle fact handed to DiscHooks.Disc.
type DiscNotice struct {
	Kind     NoticeKind
	Drive    string
	DiscName string // NoticeReady only
}

// DiscPlan is what the event loop seeds into the scanner for a freshly
// (re)discovered disc: the live global Auto-Sequence / Autorip defaults.
type DiscPlan struct {
	AutoSequence bool
	AutoRip      bool
}

// DiscHooks is the application seam: one method, one event per
// disc-lifecycle fact. It keeps internal/drive free of ripcycle/api
// dependencies. Disc must never block on MakeMKV or metadata providers —
// the application schedules its own async work.
type DiscHooks interface {
	Disc(DiscNotice) DiscPlan
}

// EventLoop consumes DiscEvents from a poller channel, applies them to the
// scanner, and resolves disc names asynchronously via MakeMKV with a volume
// label fallback. It runs until ctx is cancelled or eventCh closes.
type EventLoop struct {
	ctx     context.Context
	scanner *Scanner
	ripper  rip.Ripper
	// resolver reads the disc (name, hash); availability stays a Ripper
	// concern. Both are nil-guarded: a server without MakeMKV still runs.
	resolver rip.DiscResolver
	sseMgr   *sse.Manager
	hooks    DiscHooks
	eventCh  <-chan DiscEvent
}

// NewEventLoop creates an EventLoop bound to the given dependencies.
func NewEventLoop(ctx context.Context, scanner *Scanner, ripper rip.Ripper, resolver rip.DiscResolver, sseMgr *sse.Manager, hooks DiscHooks, eventCh <-chan DiscEvent) *EventLoop {
	return &EventLoop{ctx: ctx, scanner: scanner, ripper: ripper, resolver: resolver, sseMgr: sseMgr, hooks: hooks, eventCh: eventCh}
}

// Run processes events until cancelled. Call in a goroutine.
func (l *EventLoop) Run() {
	logger.Info("Event loop started")
	for {
		select {
		case <-l.ctx.Done():
			logger.Info("Event loop exiting")
			return
		case event, ok := <-l.eventCh:
			if !ok {
				logger.Info("Event loop exiting")
				return
			}
			logger.Info("Event received", "type", event.EventType, "path", event.Path)
			l.scanner.ApplyEvent(event)

			switch event.EventType {
			case DriveDiscovered:
				plan := l.hooks.Disc(DiscNotice{Kind: NoticeDiscovered, Drive: event.Path})
				l.scanner.SetDrivePlan(event.Path, DrivePlan{AutoSequence: &plan.AutoSequence, AutoRip: &plan.AutoRip})
			case DiscInserted:
				plan := l.hooks.Disc(DiscNotice{Kind: NoticeInserted, Drive: event.Path})
				l.scanner.SetDrivePlan(event.Path, DrivePlan{AutoSequence: &plan.AutoSequence, AutoRip: &plan.AutoRip})
				go l.resolveDiscName(event.Path)
			case DiscEjected:
				l.hooks.Disc(DiscNotice{Kind: NoticeGone, Drive: event.Path})
				// ADR-0021: the loop is the publisher of the scanner's
				// disc-fact events — except the echo of a Riply eject, whose
				// mutation site (ripcycle's ejectDrive) published eagerly and
				// left an ejected-by-us fact on the scanner. Consuming it here
				// keeps one drive_ejected per physical eject.
				if !l.scanner.TakeEjectedByUs(event.Path) {
					l.sseMgr.Publish(sse.DriveEjected(event.Path))
				}
			}
		}
	}
}

// resolveDiscName resolves the drive's disc name fast (MakeMKV enumeration
// first, then the filesystem volume label), commits Ready, starts
// auto-naming, and publishes drive_ready.
func (l *EventLoop) resolveDiscName(path string) {
	logger.Info("Disc name resolution started", "path", path)
	gen := l.scanner.InsertGeneration(path)
	logger.Debug("resolveDiscName generation", "path", path, "gen", gen)
	drives := l.scanner.All()
	logger.Info("Scanner returned drives", "count", len(drives))
	for idx, d := range drives {
		logger.Info("Drive scan", "index", idx, "path", d.Path, "state", d.State, "disc_name", d.DiscName)
		if d.Path != path {
			continue
		}
		discName := ""
		logger.Info("Found matching drive", "index", idx)
		// M5: a hotswap DiscInserted during a rip must not demote the ripping
		// card to loading; BeginLoading refuses while ripping or empty, so the
		// rip consumer keeps sole ownership of the drive state.
		if !l.scanner.BeginLoading(d.Path) {
			logger.Info("Resolve skipped: drive not loadable (ripping or empty)", "path", d.Path)
			return
		}
		l.sseMgr.Publish(sse.Event{
			Type:    "drive_loading",
			Drive:   d.Path,
			Message: "Loading disc...",
			Views:   []string{"main"},
		})

		// Fast name: one MakeMKV enumeration (~1.6s, no title scan).
		if l.ripper != nil && l.resolver != nil && l.ripper.IsAvailable() {
			name, err := l.resolver.GetDiscName(l.ctx, d.Path)
			if err != nil {
				logger.Warn("GetDiscName failed", "path", path, "error", err, "message", "using fallback name")
			} else if name != "" {
				discName = name
				logger.Info("Disc name resolved from enumeration", "title", discName)
			}
		}

		// M6: the re-check below is advisory; the authoritative atomicity comes
		// from CommitReady's generation compare-and-swap, so an eject (or a
		// second insert) landing after the re-check still drops this resolve.
		current, ok := l.scanner.Snapshot(d.Path)
		if !ok || current.State != StateLoading || !current.HasDisc {
			logger.Info("Disc info discarded", "path", d.Path, "state", current.State, "has_disc", current.HasDisc, "message", "disc ejected during info lookup")
			return
		}

		// Normalize the resolved name
		resolved := strings.TrimSpace(discName)
		if resolved == "" || strings.EqualFold(resolved, "unknown") {
			resolved = discLabel(l.ctx, d.Path)
			logger.Info("Disc name fallback", "path", d.Path, "source", "volume-label", "raw", resolved)
		}
		if resolved == "" || strings.EqualFold(resolved, "unknown") ||
			resolved == "DVDVolume" || resolved == "Blu-ray Disc" {
			resolved = UnknownDiscName
			logger.Warn("Disc name unresolved", "path", d.Path, "fallback", resolved)
		}
		discName = resolved

		// Apply state atomically (M6): only lands if no eject/insert happened
		// while MakeMKV was running.
		if !l.scanner.CommitReady(d.Path, discName, gen) {
			logger.Info("Ready commit dropped: stale resolve", "path", d.Path, "disc_name", discName)
			return
		}
		if discName != UnknownDiscName {
			l.hooks.Disc(DiscNotice{Kind: NoticeReady, Drive: d.Path, DiscName: discName})
		}
		logger.Info("Publishing drive_ready SSE event", "drive", d.Path, "disc_name", discName)
		l.sseMgr.Publish(sse.Event{
			Type:    "drive_ready",
			Drive:   d.Path,
			Message: fmt.Sprintf("Disc detected: %s", discName),
			Views:   []string{"main"},
		})
		break
	}
	logger.Info("Disc name resolution completed", "path", path)
}

// discLabel returns the filesystem volume label for devPath, or "" when it
// cannot be read. lsblk prints one line per partition; the first non-empty
// label wins.
func discLabel(ctx context.Context, devPath string) string {
	out, err := exec.CommandContext(ctx, "lsblk", "-no", "LABEL", devPath).Output()
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(out), "\n") {
		if label := strings.TrimSpace(line); label != "" {
			return label
		}
	}
	return ""
}
