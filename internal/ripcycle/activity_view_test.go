package ripcycle

import (
	"context"
	"encoding/json"
	"testing"

	"riply/internal/drive"
	rip "riply/internal/rip"
)

// stubActivity is the ActivityTracker adapter in tests: a frozen snapshot
// and a dead feed (the View only reads the snapshot).
type stubActivity struct{ snap map[string]rip.Activity }

func (s stubActivity) Snapshot() map[string]rip.Activity { return s.snap }
func (s stubActivity) Updates() <-chan rip.Update {
	c := make(chan rip.Update)
	return c
}

// TestDriveRowCarriesActivity pins the MakeMKV activity seed (ADR-0026):
// the View reads the tracker's snapshot in one read and seeds each drive
// row's activity — a live run crosses, a drive without one omits the field
// (omitempty), and a nil tracker leaves every line empty.
func TestDriveRowCarriesActivity(t *testing.T) {
	tc := newTestCycle(t, &instantRipper{outName: "movie.mkv"})
	tc.scanner.ApplyEvent(drive.DiscEvent{EventType: drive.DriveDiscovered, Path: "/dev/sr1"})
	tc.cycle.activity = stubActivity{snap: map[string]rip.Activity{
		"/dev/sr0": {State: rip.ActivityWaiting, Detail: rip.DetailWaitingInfo, Holder: "/dev/sr1"},
	}}

	out, err := json.Marshal(tc.cycle.View(context.Background()).Drives)
	if err != nil {
		t.Fatal(err)
	}
	var drives []map[string]any
	if err := json.Unmarshal(out, &drives); err != nil {
		t.Fatal(err)
	}

	var with, without map[string]any
	for _, d := range drives {
		if d["path"].(string) == "/dev/sr0" {
			with = d
		} else {
			without = d
		}
	}
	if with == nil || without == nil {
		t.Fatalf("expected two drives, got %d", len(drives))
	}
	act, _ := with["activity"].(map[string]any)
	if act == nil || act["state"] != "waiting" || act["holder"] != "/dev/sr1" || act["detail"] != "waiting_info" {
		t.Fatalf("drive with a live run must carry the activity, got %v", with["activity"])
	}
	if _, present := act["started_at"]; present {
		t.Fatalf("activity must not carry a started_at (transition-only, ADR-0026), got %v", act)
	}
	if _, present := without["activity"]; present {
		t.Fatalf("drive without a run must omit activity, got %v", without["activity"])
	}
}
