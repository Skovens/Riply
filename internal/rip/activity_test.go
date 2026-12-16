package rip

import (
	"context"
	"testing"
	"time"
)

// The tracker tests use the real clock with shrunken intervals — the same
// shape the tracker publishes in production, only faster.

func shortenActivityVars(t *testing.T) {
	t.Helper()
	oldWait, oldBeat := activityWaitVisible, activityHeartbeat
	activityWaitVisible = time.Millisecond
	activityHeartbeat = 10 * time.Millisecond
	t.Cleanup(func() {
		activityWaitVisible = oldWait
		activityHeartbeat = oldBeat
	})
}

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

func TestActivityRunLifecycle(t *testing.T) {
	shortenActivityVars(t)
	tr := newActivityTracker()

	run := tr.Start("/dev/sr0", DetailAskingMakeMKV)
	ups := collectUpdates(t, tr, 1, time.Second)
	if len(ups) != 1 || ups[0].Activity == nil || ups[0].Activity.State != ActivityReading {
		t.Fatalf("Start must publish reading activity, got %+v", ups)
	}
	if snap := tr.Snapshot(); len(snap) != 1 || snap["/dev/sr0"].State != ActivityReading {
		t.Fatalf("snapshot must carry the reading run, got %+v", snap)
	}

	// The heartbeat keeps re-publishing so elapsed keeps ticking.
	ups = collectUpdates(t, tr, 1, time.Second)
	if len(ups) != 1 || ups[0].Activity == nil {
		t.Fatalf("heartbeat must re-publish the live run, got %+v", ups)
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
	shortenActivityVars(t)
	// The heartbeat re-publishes on its own cadence and would race this
	// test's expectation of "exactly one patch per decision"; the lifecycle
	// test covers the heartbeat.
	oldBeat, oldWait := activityHeartbeat, activityWaitVisible
	activityHeartbeat = time.Hour
	activityWaitVisible = 0 // elapsed-since-Start races a 1ms threshold; 0 always shows
	t.Cleanup(func() { activityHeartbeat, activityWaitVisible = oldBeat, oldWait })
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

func TestActivitySubThresholdWaitNeverVisible(t *testing.T) {
	tr := newActivityTracker()
	oldWait := activityWaitVisible
	activityWaitVisible = time.Hour // nothing crosses it
	t.Cleanup(func() { activityWaitVisible = oldWait })

	run := tr.Start("/dev/sr0", DetailAskingMakeMKV)
	tr.Wait(run) // below the visibility threshold
	tr.Acquire(run)
	tr.End(run)
	ups := collectUpdates(t, tr, 2, 200*time.Millisecond)
	if len(ups) != 2 {
		t.Fatalf("expected exactly Start and End patches, got %+v", ups)
	}
	if ups[0].Activity.State != ActivityReading || ups[1].Activity != nil {
		t.Fatalf("no waiting patch may appear for a sub-threshold wait, got %+v", ups)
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

// TestGetDiscNamePublishesActivity drives the resolver end to end on a
// fake runner: the enumeration's activity appears at Start and clears at
// End, and the tracker satisfies the ActivityTracker consumers see.
func TestGetDiscNamePublishesActivity(t *testing.T) {
	shortenActivityVars(t)
	oldBeat := activityHeartbeat
	activityHeartbeat = time.Hour // the assertions want the exact start/clear pair
	t.Cleanup(func() { activityHeartbeat = oldBeat })
	fr := &fakeRunner{lines: []string{
		`DRV:0,2,9999,1,"MY_MOVIE","/dev/sr0"`,
	}}
	_, res, tr := newMakeMKVWithRunner("", fr)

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
