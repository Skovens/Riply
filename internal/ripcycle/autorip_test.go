package ripcycle

import (
	"context"
	"fmt"
	"testing"
	"time"

	"riply/internal/accept"
	"riply/internal/drive"
	"riply/internal/naming"
	"riply/internal/ripressession"
)

// Auto-eject after a queued drive-accept executes: the drive frees up and
// the re-rip guard records the disc.
func TestAutoEjectAfterQueuedAccept(t *testing.T) {
	tc := newTestCycle(t, &instantRipper{outName: "movie.mkv"})
	tc.scanner.CommitReady("/dev/sr0", "Inception", tc.scanner.InsertGeneration("/dev/sr0"))

	tc.cycle.positions.SetMatch("/dev/sr0", naming.Result{Title: "Inception", Year: 2010, IsTV: false})

	if _, err := tc.cycle.Apply(context.Background(), AcceptDrive{DrivePath: "/dev/sr0"}); err != nil {
		t.Fatalf("drive accept: %v", err)
	}

	id := startRip(t, tc)
	if err := waitState(tc.cycle, id, func(st string) bool { return st == "accepted" }, 5*time.Second); err != nil {
		t.Fatalf("session never accepted: %v", err)
	}
	waitDone(tc.cycle, id, 5*time.Second)

	d, _ := tc.scanner.Snapshot("/dev/sr0")
	if d.State != drive.StateNoDisc {
		t.Errorf("drive state = %q, want no_disc after auto-eject", d.State)
	}

	tc.cycle.mu.Lock()
	guard := tc.cycle.lastAutoEjectedDisc["/dev/sr0"]
	tc.cycle.mu.Unlock()
	if guard != "Inception" {
		t.Errorf("lastAutoEjectedDisc = %q, want Inception", guard)
	}
}

// Autorip disabled: no auto-eject after accept.
func TestAutoRipDisabledSkipsEject(t *testing.T) {
	tc := newTestCycle(t, &instantRipper{outName: "movie.mkv"})
	tc.scanner.CommitReady("/dev/sr0", "Inception", tc.scanner.InsertGeneration("/dev/sr0"))
	tc.scanner.SetDrivePlan("/dev/sr0", drive.DrivePlan{AutoRip: new(false)})

	tc.cycle.positions.SetMatch("/dev/sr0", naming.Result{Title: "Inception", Year: 2010, IsTV: false})

	if _, err := tc.cycle.Apply(context.Background(), AcceptDrive{DrivePath: "/dev/sr0"}); err != nil {
		t.Fatalf("drive accept: %v", err)
	}

	id := startRip(t, tc)
	if err := waitState(tc.cycle, id, func(st string) bool { return st == "accepted" }, 5*time.Second); err != nil {
		t.Fatalf("session never accepted: %v", err)
	}
	waitDone(tc.cycle, id, 5*time.Second)

	d, _ := tc.scanner.Snapshot("/dev/sr0")
	if d.State == drive.StateNoDisc {
		t.Errorf("drive state = no_disc, want unchanged because autorip is disabled")
	}
}

// A ready drive with autorip enabled after the first manual rip auto-rips.
func TestMaybeStartAutoRip(t *testing.T) {
	tc := newTestCycle(t, &instantRipper{outName: "movie.mkv"})
	tc.scanner.CommitReady("/dev/sr0", "DISC", tc.scanner.InsertGeneration("/dev/sr0"))
	tc.cycle.setArmed("/dev/sr0", true)

	tc.cycle.maybeStartAutoRip("/dev/sr0", "DISC")

	// Wait for the auto-started rip goroutine to finish entirely (it keeps
	// working after the session state flips: classification, eject) so it
	// is not racing t.TempDir cleanup.
	if err := waitForRipCount(tc.cycle, 1, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := waitRipsIdle(tc.cycle, 5*time.Second); err != nil {
		t.Fatal(err)
	}
}

// Autorip disabled per drive: no rip starts.
func TestMaybeStartAutoRipDisabled(t *testing.T) {
	tc := newTestCycle(t, &instantRipper{outName: "movie.mkv"})
	tc.scanner.CommitReady("/dev/sr0", "DISC", tc.scanner.InsertGeneration("/dev/sr0"))
	tc.scanner.SetDrivePlan("/dev/sr0", drive.DrivePlan{AutoRip: new(false)})
	tc.cycle.setArmed("/dev/sr0", true)

	tc.cycle.maybeStartAutoRip("/dev/sr0", "DISC")

	time.Sleep(50 * time.Millisecond)
	if err := assertRipCount(tc.cycle, 0); err != nil {
		t.Errorf("ripCount = %v, want 0 when autorip disabled", err)
	}
}

// The re-rip guard: the disc that was just auto-ejected does not auto-rip
// again, and the guard entry is consumed on the hit.
func TestMaybeStartAutoRipSameDiscGuard(t *testing.T) {
	tc := newTestCycle(t, &instantRipper{outName: "movie.mkv"})
	tc.scanner.CommitReady("/dev/sr0", "DISC", tc.scanner.InsertGeneration("/dev/sr0"))

	tc.cycle.mu.Lock()
	tc.cycle.lastAutoEjectedDisc["/dev/sr0"] = "DISC"
	tc.cycle.mu.Unlock()
	tc.cycle.setArmed("/dev/sr0", true)

	tc.cycle.maybeStartAutoRip("/dev/sr0", "DISC")

	time.Sleep(50 * time.Millisecond)
	if err := assertRipCount(tc.cycle, 0); err != nil {
		t.Errorf("ripCount = %v, want 0 for same-disc guard", err)
	}
	tc.cycle.mu.Lock()
	_, guardLeft := tc.cycle.lastAutoEjectedDisc["/dev/sr0"]
	tc.cycle.mu.Unlock()
	if guardLeft {
		t.Error("same-disc guard entry not consumed on the hit")
	}
}

// A manual rip arms only the drive it started on.
func TestStartRipArmsOnlyThatDrive(t *testing.T) {
	tc := newTestCycle(t, &instantRipper{outName: "movie.mkv"})
	tc.scanner.CommitReady("/dev/sr0", "DISC", tc.scanner.InsertGeneration("/dev/sr0"))

	startRip(t, tc)
	// The instant rip still completes on a detached goroutine; wait for it
	// before the test's TempDir cleanup (the 761c30e rule).
	if err := waitRipsIdle(tc.cycle, 5*time.Second); err != nil {
		t.Fatal(err)
	}

	if !tc.cycle.armedFor("/dev/sr0") {
		t.Error("starting a rip did not arm the drive")
	}
	if tc.cycle.armedFor("/dev/sr1") {
		t.Error("starting a rip armed a different drive")
	}
}

// Abort while a rip runs cancels the rip and disarms the drive.
func TestCancelRipDisarms(t *testing.T) {
	block := make(chan struct{})
	tc := newTestCycle(t, &instantRipper{outName: "movie.mkv", block: block})
	defer close(block)
	tc.scanner.CommitReady("/dev/sr0", "DISC", tc.scanner.InsertGeneration("/dev/sr0"))

	id := startRip(t, tc)
	if _, err := tc.cycle.Apply(context.Background(), CancelRip{Rip: id}); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if err := waitRipsIdle(tc.cycle, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if tc.cycle.armedFor("/dev/sr0") {
		t.Error("aborting a rip left the drive armed")
	}
}

// The idle Abort arm: DisarmRip clears the gate, idempotently.
func TestDisarmRipCommand(t *testing.T) {
	tc := newTestCycle(t, &instantRipper{outName: "movie.mkv"})
	tc.scanner.CommitReady("/dev/sr0", "DISC", tc.scanner.InsertGeneration("/dev/sr0"))
	tc.cycle.setArmed("/dev/sr0", true)

	for i := 0; i < 2; i++ {
		if _, err := tc.cycle.Apply(context.Background(), DisarmRip{DrivePath: "/dev/sr0"}); err != nil {
			t.Fatalf("disarm %d: %v", i+1, err)
		}
	}
	if tc.cycle.armedFor("/dev/sr0") {
		t.Error("DisarmRip left the gate set")
	}
}

// An Autorip-off toggle disarms the drive; re-enabling does not re-arm.
func TestToggleAutoRipOffDisarms(t *testing.T) {
	tc := newTestCycle(t, &instantRipper{outName: "movie.mkv"})
	tc.scanner.CommitReady("/dev/sr0", "DISC", tc.scanner.InsertGeneration("/dev/sr0"))
	tc.cycle.setArmed("/dev/sr0", true)

	if _, err := tc.cycle.Apply(context.Background(), ToggleDrivePlan{DrivePath: "/dev/sr0", AutoRip: new(false)}); err != nil {
		t.Fatalf("toggle: %v", err)
	}
	if tc.cycle.armedFor("/dev/sr0") {
		t.Error("Autorip-off toggle left the drive armed")
	}

	if _, err := tc.cycle.Apply(context.Background(), ToggleDrivePlan{DrivePath: "/dev/sr0", AutoRip: new(true)}); err != nil {
		t.Fatalf("re-toggle: %v", err)
	}
	if tc.cycle.armedFor("/dev/sr0") {
		t.Error("re-enabling Autorip re-armed the drive")
	}
}

// assertRipCount reports an error when the registry is not empty.
func assertRipCount(c *Cycle, want int) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.rips) != want {
		return fmt.Errorf("ripCount = %d, want %d", len(c.rips), want)
	}
	return nil
}

// Before the first manual rip, autorip is a no-op so Riply does not auto-rip
// a disc that was already in the tray at startup.
func TestMaybeStartAutoRipBlockedBeforeManualRip(t *testing.T) {
	tc := newTestCycle(t, &instantRipper{outName: "movie.mkv"})
	tc.scanner.CommitReady("/dev/sr0", "DISC", tc.scanner.InsertGeneration("/dev/sr0"))

	// The gate is unset (zero value) — autorip must not start.
	tc.cycle.maybeStartAutoRip("/dev/sr0", "DISC")

	time.Sleep(50 * time.Millisecond)
	if err := assertRipCount(tc.cycle, 0); err != nil {
		t.Errorf("ripCount = %v, want 0 before manual rip", err)
	}
}

// The first manual rip enables autorip for later inserts.
func TestManualRipEnablesAutorip(t *testing.T) {
	tc := newTestCycle(t, &instantRipper{outName: "movie.mkv"})
	tc.scanner.CommitReady("/dev/sr0", "DISC", tc.scanner.InsertGeneration("/dev/sr0"))

	// First: manual rip.
	id := startRip(t, tc)
	waitDone(tc.cycle, id, 5*time.Second)

	// Now: simulate a new disc insert with autorip enabled. The first rip
	// auto-ejected (the drive frees at rip end, ADR-0028), so the insert
	// goes through the scanner's own event first.
	tc.scanner.ApplyEvent(drive.DiscEvent{EventType: drive.DiscInserted, Path: "/dev/sr0"})
	tc.scanner.CommitReady("/dev/sr0", "DISC2", tc.scanner.InsertGeneration("/dev/sr0"))
	tc.cycle.maybeStartAutoRip("/dev/sr0", "DISC2")

	// The auto-started second rip completes in ~1 ms; wait for its goroutine
	// to finish so it does not race t.TempDir cleanup.
	if err := waitForRipCount(tc.cycle, 2, 5*time.Second); err != nil {
		t.Fatalf("autorip did not start after manual rip: %v", err)
	}
	if err := waitRipsIdle(tc.cycle, 5*time.Second); err != nil {
		t.Fatal(err)
	}
}

// A drive-accept is consumed exactly once, at rip start, and carries the
// explicit TV position into the queued accept (ADR-0001).
func TestDriveAcceptConsumedAtRipStart(t *testing.T) {
	tc := newTestCycle(t, &instantRipper{outName: "movie.mkv"})
	tc.scanner.CommitReady("/dev/sr0", "DISC", tc.scanner.InsertGeneration("/dev/sr0"))

	rep, err := tc.cycle.Apply(context.Background(), AcceptDrive{DrivePath: "/dev/sr0", Req: accept.Request{
		Title: "KLOVN", IsTV: true, TvSeason: 2, TvEpisode: 5,
	}})
	if err != nil {
		t.Fatalf("drive accept: %v", err)
	}
	if title := rep.(Accepted).Title; title != "KLOVN" {
		t.Errorf("accepted title = %q, want KLOVN", title)
	}

	id := startRip(t, tc)
	sess, _ := tc.cycle.session(id)
	snap := sess.Snapshot()
	if snap.State != ripressession.StateQueued {
		t.Fatalf("state = %q, want queued (drive accept seeds the queued accept)", snap.State)
	}
	if snap.PendingAccept == nil || snap.PendingAccept.Season != 2 || snap.PendingAccept.Episode != 5 {
		t.Errorf("pending accept = %+v, want S2E5", snap.PendingAccept)
	}

	if _, consumed := tc.cycle.positions.TakeAccept("/dev/sr0"); consumed {
		t.Error("drive accept not consumed at rip start")
	}

	sess.Cancel()
	if err := waitRipsIdle(tc.cycle, 5*time.Second); err != nil {
		t.Fatal(err)
	}
}
