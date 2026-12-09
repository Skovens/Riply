package ripcycle

import (
	"context"
	"errors"
	"testing"
	"time"

	"riply/internal/drive"
	"riply/internal/naming"
	"riply/internal/ripressession"
)

// TestEjectSuccess ejects a ready drive: scanner flips to no_disc.
func TestEjectSuccess(t *testing.T) {
	tc := newTestCycle(t, &instantRipper{outName: "movie.mkv"})
	tc.scanner.UpdateState("/dev/sr0", drive.StateReady, "DISC")

	if _, err := tc.cycle.Apply(context.Background(), Eject{DrivePath: "/dev/sr0"}); err != nil {
		t.Fatalf("eject: %v", err)
	}
	d, _ := tc.scanner.Snapshot("/dev/sr0")
	if d.State != drive.StateNoDisc {
		t.Errorf("state = %q, want no_disc", d.State)
	}
}

// Ejecting while a rip runs cancels it: the session ends cancelled.
func TestEjectCancelsActiveRip(t *testing.T) {
	block := make(chan struct{})
	defer close(block)
	tc := newTestCycle(t, &instantRipper{outName: "movie.mkv", block: block})
	tc.scanner.UpdateState("/dev/sr0", drive.StateReady, "DISC")

	id := startRip(t, tc)

	if _, err := tc.cycle.Apply(context.Background(), Eject{DrivePath: "/dev/sr0"}); err != nil {
		t.Fatalf("eject: %v", err)
	}
	sess, _ := tc.cycle.session(id)
	state := string(sess.Snapshot().State)
	if state != string(ripressession.StateCancelled) {
		t.Errorf("session state = %q, want cancelled", state)
	}
}

// TestCancelRipLifecycle: unknown id → 404-class error; a running rip cancels
// once; a terminal rip refuses a second cancel.
func TestCancelRipLifecycle(t *testing.T) {
	block := make(chan struct{})
	tc := newTestCycle(t, &instantRipper{outName: "movie.mkv", block: block})
	tc.scanner.UpdateState("/dev/sr0", drive.StateReady, "DISC")

	if _, err := tc.cycle.Apply(context.Background(), CancelRip{Rip: 99}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing id error = %v, want ErrNotFound", err)
	}

	id := startRip(t, tc)
	if _, err := tc.cycle.Apply(context.Background(), CancelRip{Rip: id}); err != nil {
		t.Fatalf("cancel: %v", err)
	}

	// Cancelling twice: the session is terminal now → conflict.
	if _, err := tc.cycle.Apply(context.Background(), CancelRip{Rip: id}); !errors.Is(err, ErrRipNotActive) {
		t.Fatalf("second cancel error = %v, want ErrRipNotActive", err)
	}
	close(block)
	if err := waitRipsIdle(tc.cycle, 5*time.Second); err != nil { // before TempDir cleanup
		t.Fatal(err)
	}
}

// TestStartRipFailurePaths: an unknown drive and a drive that already rips
// both refuse with the same no-disc-ready error, and a started rip runs.
func TestStartRipFailurePaths(t *testing.T) {
	block := make(chan struct{})
	tc := newTestCycle(t, &instantRipper{outName: "movie.mkv", block: block})

	if _, err := tc.cycle.Apply(context.Background(), StartRip{DrivePath: "/dev/sr9"}); !errors.Is(err, ErrNoDiscReady) {
		t.Fatalf("unknown drive error = %v, want ErrNoDiscReady", err)
	}

	// newTestCycle leaves the drive Ready (disc inserted, no name).
	tc.scanner.UpdateState("/dev/sr0", drive.StateReady, "DISC")
	startRip(t, tc)
	if _, err := tc.cycle.Apply(context.Background(), StartRip{DrivePath: "/dev/sr0"}); !errors.Is(err, ErrNoDiscReady) {
		t.Fatalf("busy drive error = %v, want ErrNoDiscReady", err)
	}
	close(block)
	if err := waitRipsIdle(tc.cycle, 5*time.Second); err != nil { // before TempDir cleanup
		t.Fatal(err)
	}
}

// TestListRipsShape: the view lists the active rip, id descending, and hides
// accepted rips.
func TestListRipsShape(t *testing.T) {
	block := make(chan struct{})
	tc := newTestCycle(t, &instantRipper{outName: "movie.mkv", block: block})
	tc.scanner.UpdateState("/dev/sr0", drive.StateReady, "DISC")

	id := startRip(t, tc)

	rips := tc.cycle.View(context.Background()).Rips
	if len(rips) != 1 {
		t.Fatalf("len = %d, want 1 active rip", len(rips))
	}
	if rips[0].ID != id {
		t.Errorf("id = %d, want %d", rips[0].ID, id)
	}
	if rips[0].State != ripressession.StateRipping {
		t.Errorf("state = %v, want ripping", rips[0].State)
	}

	// Accepted rips are hidden from the list.
	sess, _ := tc.cycle.session(id)
	sess.MarkAccepted("", 0, 0)
	if rips := tc.cycle.View(context.Background()).Rips; len(rips) != 0 {
		t.Errorf("accepted rip listed: %v", rips)
	}
	close(block)
	if err := waitRipsIdle(tc.cycle, 5*time.Second); err != nil { // before TempDir cleanup
		t.Fatal(err)
	}
}

// TestSetName stores the manual match, clearing any drive accept.
func TestSetName(t *testing.T) {
	tc := newTestCycle(t, &instantRipper{outName: "movie.mkv"})
	tc.cycle.mu.Lock()
	tc.cycle.driveAccepts["/dev/sr0"] = driveAccept{result: naming.Result{Title: "Stale"}}
	tc.cycle.mu.Unlock()

	if _, err := tc.cycle.Apply(context.Background(), SetName{DrivePath: "/dev/sr0", Match: naming.Result{
		Provider: "tmdb", ExtID: "27205", Title: "The Mask", Year: 1994,
	}}); err != nil {
		t.Fatalf("set name: %v", err)
	}
	tc.cycle.mu.Lock()
	match := tc.cycle.providerMatches["/dev/sr0"]
	_, acceptLeft := tc.cycle.driveAccepts["/dev/sr0"]
	tc.cycle.mu.Unlock()
	if match.Title != "The Mask" || match.Year != 1994 || match.MatchID() != "27205" {
		t.Errorf("providerMatches = %+v, want The Mask/1994/27205", match)
	}
	if acceptLeft {
		t.Error("drive accept survived SetName")
	}
}

// TestUndoDriveAcceptClearsAccept: a pre-accepted name is removable.
func TestUndoDriveAcceptClearsAccept(t *testing.T) {
	tc := newTestCycle(t, &instantRipper{outName: "movie.mkv"})
	tc.cycle.mu.Lock()
	tc.cycle.driveAccepts["/dev/sr0"] = driveAccept{result: naming.Result{Title: "X"}}
	tc.cycle.mu.Unlock()

	if _, err := tc.cycle.Apply(context.Background(), UndoDriveAccept{DrivePath: "/dev/sr0"}); err != nil {
		t.Fatalf("undo-accept: %v", err)
	}
	tc.cycle.mu.Lock()
	_, ok := tc.cycle.driveAccepts["/dev/sr0"]
	tc.cycle.mu.Unlock()
	if ok {
		t.Error("driveAccepts entry survived undo-accept")
	}
}
