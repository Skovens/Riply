package ripcycle

import (
	"context"
	"testing"
	"time"

	"riply/internal/accept"
	"riply/internal/naming"
	"riply/internal/ripressession"
	"riply/internal/sse"
)

// waitEvent reads events until one of the wanted type arrives, skipping
// anything else the fixture's rip emits on the way (progress, completion).
func waitEvent(t *testing.T, sub *sse.Subscriber, want string) sse.Event {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case ev := <-sub.Chan():
			if ev.Type == want {
				return ev
			}
		case <-deadline:
			t.Fatalf("no %q event published", want)
		}
	}
}

// ADR-0021: every path into the rip spine publishes rip_started, or the
// drive card stays Ready while the first progress overlays already flow.
func TestStartRipPublishesRipStarted(t *testing.T) {
	tc := newTestCycle(t, &instantRipper{outName: "movie.mkv"})
	sub := tc.cycle.sse.Subscribe()
	defer tc.cycle.sse.Unsubscribe(sub)

	id := startRip(t, tc)
	ev := waitEvent(t, sub, "rip_started")
	if ev.Drive != "/dev/sr0" || ev.RipID != id {
		t.Errorf("rip_started = %+v, want drive /dev/sr0 rip %d", ev, id)
	}
	if len(ev.Views) != 1 || ev.Views[0] != "main" {
		t.Errorf("rip_started views = %v, want [main]", ev.Views)
	}

	if err := waitRipsIdle(tc.cycle, 5*time.Second); err != nil {
		t.Fatalf("rip goroutine did not exit: %v", err)
	}
}

// Queue-time and undo are otherwise silent: the "queued" badge and the
// return to pending appear only through these events (ADR-0021).
func TestQueueAndUndoAcceptPublish(t *testing.T) {
	slow := &blockingRipper{outName: "movie.mkv", release: make(chan struct{})}
	tc := newTestCycle(t, slow)
	sub := tc.cycle.sse.Subscribe()
	defer tc.cycle.sse.Unsubscribe(sub)

	id := startRip(t, tc)
	if err := waitState(tc.cycle, id, func(st string) bool { return st == "ripping" }, 5*time.Second); err != nil {
		t.Fatalf("rip never started: %v", err)
	}
	if _, err := tc.cycle.Apply(context.Background(), Accept{Rip: id, Req: accept.Request{Title: "Inception"}}); err != nil {
		t.Fatalf("accept: %v", err)
	}
	if ev := waitEvent(t, sub, "accept_queued"); ev.RipID != id {
		t.Errorf("accept_queued rip = %d, want %d", ev.RipID, id)
	}

	if _, err := tc.cycle.Apply(context.Background(), UndoAccept{Rip: id}); err != nil {
		t.Fatalf("undo: %v", err)
	}
	if ev := waitEvent(t, sub, "accept_undone"); ev.RipID != id {
		t.Errorf("accept_undone rip = %d, want %d", ev.RipID, id)
	}

	close(slow.release)
	if err := waitRipsIdle(tc.cycle, 5*time.Second); err != nil {
		t.Fatalf("rip goroutine did not exit: %v", err)
	}
}

// Undoing a pre-rip drive accept returns the card to the Accept affordance
// only through this event (ADR-0021).
func TestUndoDriveAcceptPublishes(t *testing.T) {
	tc := newTestCycle(t, &instantRipper{outName: "movie.mkv"})
	sub := tc.cycle.sse.Subscribe()
	defer tc.cycle.sse.Unsubscribe(sub)

	if _, err := tc.cycle.Apply(context.Background(), UndoDriveAccept{DrivePath: "/dev/sr0"}); err != nil {
		t.Fatalf("undo drive accept: %v", err)
	}
	if ev := waitEvent(t, sub, "accept_undone"); ev.Drive != "/dev/sr0" {
		t.Errorf("accept_undone drive = %q, want /dev/sr0", ev.Drive)
	}
}

// A declined Override question parks nothing and moves nothing; the row
// returns to pending only through this event (ADR-0021).
func TestDeclinedCollisionPublishesAcceptUndone(t *testing.T) {
	tc := newTestCycle(t, &instantRipper{outName: "movie.mkv"})
	id := startRip(t, tc)
	if err := waitState(tc.cycle, id, func(st string) bool {
		return st == "complete" || st == "error"
	}, 5*time.Second); err != nil {
		t.Fatalf("rip never completed: %v", err)
	}
	waitDone(tc.cycle, id, time.Second)

	sess, _ := tc.cycle.session(id)
	if err := sess.Hold(ripressession.Hold{
		Request: ripressession.QueuedRequest{Match: &naming.Result{Title: "Inception"}},
		Paths:   []string{"/lib/a.mkv"},
	}); err != nil {
		t.Fatalf("hold: %v", err)
	}

	sub := tc.cycle.sse.Subscribe()
	defer tc.cycle.sse.Unsubscribe(sub)
	rep, err := tc.cycle.Apply(context.Background(), ResolveCollision{Rip: id, Override: false})
	if err != nil {
		t.Fatalf("resolve collision: %v", err)
	}
	if _, ok := rep.(Declined); !ok {
		t.Fatalf("reply = %T, want Declined", rep)
	}
	if ev := waitEvent(t, sub, "accept_undone"); ev.RipID != id {
		t.Errorf("accept_undone rip = %d, want %d", ev.RipID, id)
	}

	if err := waitRipsIdle(tc.cycle, 5*time.Second); err != nil {
		t.Fatalf("rip goroutine did not exit: %v", err)
	}
}
