package ripcycle

import (
	"context"
	"testing"
	"time"

	"riply/internal/drive"
)

// goneSignal is the drive face hook the end-to-end eject test wraps the
// Cycle with: a NoticeGone delivery is the event loop's synchronous marker
// that a DiscEjected event has been fully processed — the publish (or the
// suppression) decision follows it in the same goroutine.
type goneSignal struct {
	inner drive.DiscHooks
	gone  chan struct{}
}

func (g goneSignal) Disc(n drive.DiscNotice) drive.DiscPlan {
	p := g.inner.Disc(n)
	if n.Kind == drive.NoticeGone {
		select {
		case g.gone <- struct{}{}:
		default:
		}
	}
	return p
}

// The pin: one physical eject publishes exactly ONE drive_ejected (and one
// NoticeGone), even when the eject is Riply's own. The Eject command
// publishes eagerly at the mutation site (ADR-0021); the poller's next-tick
// echo — delivered here as the DiscEjected event the real poller emits
// after a Riply eject — must not publish a second one.
func TestEjectPublishesExactlyOneDriveEjected(t *testing.T) {
	tc := newTestCycle(t, &instantRipper{outName: "movie.mkv"})
	tc.scanner.CommitReady("/dev/sr0", "DISC", tc.scanner.InsertGeneration("/dev/sr0"))

	sub := tc.cycle.sse.Subscribe()
	defer tc.cycle.sse.Unsubscribe(sub)

	// The event loop over the same scanner and sse manager, with the cycle
	// as its hook — the server's real wiring, at loop level.
	gone := make(chan struct{}, 4)
	hooks := goneSignal{inner: tc.cycle, gone: gone}
	ch := make(chan drive.DiscEvent, 4)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	loop := drive.NewEventLoop(ctx, tc.scanner, tc.cycle.ripper, nil, tc.cycle.sse, hooks, ch)
	go loop.Run()

	if _, err := tc.cycle.Apply(context.Background(), Eject{DrivePath: "/dev/sr0"}); err != nil {
		t.Fatalf("eject: %v", err)
	}

	ev := waitEvent(t, sub, "drive_ejected")
	if ev.Drive != "/dev/sr0" || ev.Message != "Disc ejected" ||
		len(ev.Views) != 1 || ev.Views[0] != "main" {
		t.Errorf("drive_ejected = %+v, want drive /dev/sr0, message \"Disc ejected\", views [main]", ev)
	}

	// The poller's echo: the disc is physically absent after the eject.
	ch <- drive.DiscEvent{Path: "/dev/sr0", EventType: drive.DiscEjected, Time: time.Now()}
	select {
	case <-gone:
	case <-time.After(3 * time.Second):
		t.Fatal("event loop never processed the echo")
	}
	time.Sleep(100 * time.Millisecond) // the publish follows the notice in the same case

	count := 0
	for {
		select {
		case e := <-sub.Chan():
			if e.Type == "drive_ejected" {
				count++
			}
		default:
			if count != 0 {
				t.Fatalf("drive_ejected published %d extra time(s) after the Riply eject, want 0", count)
			}
			return
		}
	}
}
