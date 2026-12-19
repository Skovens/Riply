package drive

import (
	"context"
	"testing"
	"time"

	"riply/internal/sse"
)

// hookRecorder is a DiscHooks fake that signals when a NoticeGone notice
// has been delivered. The event loop calls hooks.Disc synchronously in the
// DiscEjected case — the drive_ejected publish decision follows it in the
// same goroutine — so after the signal (plus a short grace for the publish
// itself) the subscriber channel holds the event's final count.
type hookRecorder struct {
	gone chan struct{}
}

func newHookRecorder() *hookRecorder {
	return &hookRecorder{gone: make(chan struct{}, 4)}
}

func (h *hookRecorder) Disc(n DiscNotice) DiscPlan {
	if n.Kind == NoticeGone {
		select {
		case h.gone <- struct{}{}:
		default:
		}
	}
	return DiscPlan{}
}

// runLoop starts an EventLoop over ch with the given hooks and returns its
// sse subscriber; the caller cancels the context when done.
func runLoop(t *testing.T, scanner *Scanner, hooks DiscHooks) (*sse.Subscriber, chan<- DiscEvent, context.CancelFunc) {
	t.Helper()
	mgr := sse.New()
	sub := mgr.Subscribe()
	ch := make(chan DiscEvent, 4)
	ctx, cancel := context.WithCancel(context.Background())
	loop := NewEventLoop(ctx, scanner, nil, nil, mgr, hooks, ch)
	go loop.Run()
	return sub, ch, cancel
}

// waitGone blocks until the hooks saw a NoticeGone, bounding the wait.
func waitGone(t *testing.T, hooks *hookRecorder) {
	t.Helper()
	select {
	case <-hooks.gone:
	case <-time.After(3 * time.Second):
		t.Fatal("no NoticeGone delivered to hooks")
	}
}

// countEjected drains the subscriber of every drive_ejected event.
func countEjected(sub *sse.Subscriber) []sse.Event {
	var events []sse.Event
	for {
		select {
		case ev := <-sub.Chan():
			if ev.Type == "drive_ejected" {
				events = append(events, ev)
			}
		default:
			return events
		}
	}
}

// One physical eject (no Riply eject before it) publishes exactly one
// drive_ejected through the loop — the loop is the publisher of the
// scanner's disc-fact events (ADR-0021).
func TestEventLoopPublishesPhysicalEjectOnce(t *testing.T) {
	scanner := New()
	scanner.ApplyEvent(DiscEvent{EventType: DriveDiscovered, Path: "/dev/sr0"})
	scanner.ApplyEvent(DiscEvent{EventType: DiscInserted, Path: "/dev/sr0"})
	hooks := newHookRecorder()
	sub, ch, cancel := runLoop(t, scanner, hooks)
	defer cancel()

	ch <- DiscEvent{Path: "/dev/sr0", EventType: DiscEjected, Time: time.Now()}
	waitGone(t, hooks)
	time.Sleep(100 * time.Millisecond) // the publish follows the notice in the same case

	events := countEjected(sub)
	if len(events) != 1 {
		t.Fatalf("drive_ejected count = %d, want 1", len(events))
	}
	if events[0].Drive != "/dev/sr0" || events[0].Message != "Disc ejected" ||
		len(events[0].Views) != 1 || events[0].Views[0] != "main" {
		t.Errorf("drive_ejected = %+v, want drive /dev/sr0, message \"Disc ejected\", views [main]", events[0])
	}
}

// A poller DiscEjected for a drive the scanner already MarkEjected (a
// Riply eject) must NOT publish a second drive_ejected: the eject
// mutation published eagerly at the mutation site (ADR-0021), and the
// scanner's ejected-by-us fact suppresses the poller's echo end to end.
func TestEventLoopSuppressesEchoOfRiplyEject(t *testing.T) {
	scanner := New()
	scanner.ApplyEvent(DiscEvent{EventType: DriveDiscovered, Path: "/dev/sr0"})
	scanner.ApplyEvent(DiscEvent{EventType: DiscInserted, Path: "/dev/sr0"})
	scanner.MarkEjected("/dev/sr0")
	hooks := newHookRecorder()
	sub, ch, cancel := runLoop(t, scanner, hooks)
	defer cancel()

	ch <- DiscEvent{Path: "/dev/sr0", EventType: DiscEjected, Time: time.Now()}
	waitGone(t, hooks)
	time.Sleep(100 * time.Millisecond)

	if events := countEjected(sub); len(events) != 0 {
		t.Fatalf("drive_ejected published %d times for a Riply eject's echo, want 0", len(events))
	}
}
