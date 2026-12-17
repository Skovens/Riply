package rip

import (
	"context"
	"sync"
	"testing"
	"time"
)

// The tracker tests run transition-only semantics: patches are published
// on state changes and at End, never on a timer.

func collectUpdates(t *testing.T, tr *activityTracker, n int, d time.Duration) []Update {
	t.Helper()
	var got []Update
	deadline := time.After(d)
	for len(got) < n {
		select {
		case u := <-tr.Updates():
			got = append(got, u)
		case <-deadline:
			return got
		}
	}
	return got
}

func drain(t *testing.T, tr *activityTracker) {
	t.Helper()
	for {
		select {
		case <-tr.Updates():
		default:
			return
		}
	}
}

func TestActivityRunLifecycle(t *testing.T) {
	tr := newActivityTracker()

	run := tr.Start("/dev/sr0", DetailAskingMakeMKV)
	ups := collectUpdates(t, tr, 1, time.Second)
	if len(ups) != 1 || ups[0].Activity == nil || ups[0].Activity.State != ActivityReading {
		t.Fatalf("Start must publish reading activity, got %+v", ups)
	}
	if snap := tr.Snapshot(); len(snap) != 1 || snap["/dev/sr0"].State != ActivityReading {
		t.Fatalf("snapshot must carry the reading run, got %+v", snap)
	}

	// Transition-only: no timer re-publishes an unchanged state.
	if ups := collectUpdates(t, tr, 1, 100*time.Millisecond); len(ups) != 0 {
		t.Fatalf("an unchanged run must stay silent, got %+v", ups)
	}

	tr.End(run)
	ups = collectUpdates(t, tr, 1, time.Second)
	if len(ups) != 1 || ups[0].Activity != nil {
		t.Fatalf("End must publish a nil clear, got %+v", ups)
	}
	if snap := tr.Snapshot(); len(snap) != 0 {
		t.Fatalf("ended run must leave the snapshot, got %+v", snap)
	}
}

func TestActivityWaitNamesHolder(t *testing.T) {
	tr := newActivityTracker()

	holder := tr.Start("/dev/sr0", DetailAskingMakeMKV)
	drain(t, tr)
	waiter := tr.Start("/dev/sr1", DetailAskingMakeMKV)
	drain(t, tr)

	tr.Wait(waiter) // no visible holder yet: holder not acquired
	ups := collectUpdates(t, tr, 1, time.Second)
	if len(ups) != 1 || ups[0].Activity.State != ActivityWaiting || ups[0].Activity.Holder != "" {
		t.Fatalf("wait without a tracked holder must publish waiting with no holder, got %+v", ups)
	}

	tr.Acquire(holder) // the holder run now holds the info resource
	drain(t, tr)
	tr.Wait(waiter)
	ups = collectUpdates(t, tr, 1, time.Second)
	if len(ups) != 1 || ups[0].Activity.Holder != "/dev/sr0" {
		t.Fatalf("wait must name the holding drive, got %+v", ups)
	}
	if a := tr.Snapshot()["/dev/sr1"]; a.State != ActivityWaiting || a.Holder != "/dev/sr0" {
		t.Fatalf("snapshot waiting activity must carry the holder, got %+v", a)
	}

	// Acquire flips the waiter back to reading and it becomes the holder
	// for anyone waiting behind it.
	tr.Acquire(waiter)
	ups = collectUpdates(t, tr, 1, time.Second)
	if len(ups) != 1 || ups[0].Activity.State != ActivityReading || ups[0].Activity.Holder != "" {
		t.Fatalf("acquire must flip waiting back to reading, got %+v", ups)
	}

	tr.End(holder)
	tr.End(waiter)
	ups = collectUpdates(t, tr, 2, time.Second)
	if len(ups) != 2 || ups[0].Activity != nil || ups[1].Activity != nil {
		t.Fatalf("both ends must clear, got %+v", ups)
	}
}

func TestActivitySupersededRunEndLeavesNewerRun(t *testing.T) {
	tr := newActivityTracker()

	first := tr.Start("/dev/sr0", DetailAskingMakeMKV)
	drain(t, tr)
	second := tr.Start("/dev/sr0", DetailAskingMakeMKV)
	drain(t, tr)

	tr.End(first) // superseded: must not clear second's line
	if snap := tr.Snapshot(); len(snap) != 1 || snap["/dev/sr0"].State != ActivityReading {
		t.Fatalf("superseded End must leave the newer run, got %+v", snap)
	}
	tr.End(second)
	ups := collectUpdates(t, tr, 1, time.Second)
	if len(ups) != 1 || ups[0].Activity != nil {
		t.Fatalf("the live run's End must clear, got %+v", ups)
	}
}

// gateRunner holds its first invocation open until released — the
// contention the infoMu serialization produces on two drives.
type gateRunner struct {
	startOnce sync.Once
	gate      chan struct{}
	started   chan struct{}
}

func newGateRunner() *gateRunner {
	return &gateRunner{gate: make(chan struct{}), started: make(chan struct{})}
}

func (g *gateRunner) run(ctx context.Context, args []string) (<-chan procEvent, error) {
	g.startOnce.Do(func() { close(g.started) })
	<-g.gate
	ch := make(chan procEvent, 2)
	ch <- procLine{text: `DRV:0,2,9999,1,"NAME","/dev/sr0"`}
	ch <- procDone{}
	close(ch)
	return ch, nil
}

// TestCollectInfoWaitingNamesHolder drives the resolver end to end through
// real infoMu contention: the second drive's blocked run must publish
// waiting while it is actually blocked, naming the drive that holds the
// resource — not after the lock is already free.
func TestCollectInfoWaitingNamesHolder(t *testing.T) {
	gr := newGateRunner()
	_, res, tr := newMakeMKVWithRunner(nil, gr)

	go res.GetDiscName(context.Background(), "/dev/sr0")
	<-gr.started // the holder run is inside its invocation, holding infoMu
	drain(t, tr) // the holder's Start patch is not what this test collects

	waiterDone := make(chan struct{})
	go func() {
		defer close(waiterDone)
		res.GetDiscName(context.Background(), "/dev/sr1")
	}()

	// The waiter must publish waiting naming the holder while blocked.
	// Its own Start patch (reading) races in first; the waiting patch is
	// the one under test.
	ups := collectUpdates(t, tr, 2, 2*time.Second)
	if len(ups) != 2 || ups[1].Drive != "/dev/sr1" || ups[1].Activity == nil {
		t.Fatalf("blocked waiter must publish waiting, got %+v", ups)
	}
	if ups[1].Activity.State != ActivityWaiting || ups[1].Activity.Holder != "/dev/sr0" {
		t.Fatalf("waiting activity must name the holding drive, got %+v", ups[1].Activity)
	}

	close(gr.gate) // release the holder; the waiter proceeds and clears
	<-waiterDone
	// The holder's own End patch interleaves with the waiter's patches in
	// runner-dependent order; filter to the waiter's drive and require both
	// of its patches, in their causal order.
	var reading, cleared bool
	deadline := time.After(5 * time.Second)
	for !reading || !cleared {
		select {
		case u := <-tr.Updates():
			if u.Drive != "/dev/sr1" {
				continue
			}
			if u.Activity == nil {
				cleared = true
			} else if u.Activity.State == ActivityReading {
				reading = true
			}
		case <-deadline:
			t.Fatalf("never saw acquire-then-clear for the waiter; reading=%v cleared=%v", reading, cleared)
		}
	}
}

// TestGetDiscNamePublishesActivity drives the resolver end to end on a
// fake runner: the enumeration's activity appears at Start and clears at
// End, and the tracker satisfies the ActivityTracker consumers see.
func TestGetDiscNamePublishesActivity(t *testing.T) {
	fr := &fakeRunner{lines: []string{
		`DRV:0,2,9999,1,"MY_MOVIE","/dev/sr0"`,
	}}
	_, res, tr := newMakeMKVWithRunner(nil, fr)

	var iface ActivityTracker = tr
	_, err := res.GetDiscName(context.Background(), "/dev/sr0")
	if err != nil {
		t.Fatalf("GetDiscName: %v", err)
	}

	ups := collectUpdates(t, tr, 2, time.Second)
	if len(ups) != 2 || ups[0].Activity == nil || ups[0].Drive != "/dev/sr0" {
		t.Fatalf("enumeration must publish its start, got %+v", ups)
	}
	if ups[0].Activity.State != ActivityReading || ups[0].Activity.Detail != DetailAskingMakeMKV {
		t.Fatalf("start patch must be reading/asking_makemkv, got %+v", ups[0].Activity)
	}
	if ups[1].Activity != nil {
		t.Fatalf("enumeration end must clear, got %+v", ups)
	}
	if snap := iface.Snapshot(); len(snap) != 0 {
		t.Fatalf("no activity after a finished run, got %+v", snap)
	}
}
