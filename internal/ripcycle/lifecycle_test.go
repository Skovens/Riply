package ripcycle

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"riply/internal/accept"
	"riply/internal/drive"
	"riply/internal/naming"
	"riply/internal/ripressession"
)

// TestEjectSuccess ejects a ready drive: scanner flips to no_disc.
func TestEjectSuccess(t *testing.T) {
	tc := newTestCycle(t, &instantRipper{outName: "movie.mkv"})
	tc.scanner.CommitReady("/dev/sr0", "DISC", tc.scanner.InsertGeneration("/dev/sr0"))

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
	tc.scanner.CommitReady("/dev/sr0", "DISC", tc.scanner.InsertGeneration("/dev/sr0"))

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

// ADR-0028's Retry row: a failed move parks on the record — the session
// stays complete and re-acceptable, the row shows the failure, and a
// manual accept (the same state machine, from the temp staging dir) lands
// it. The drive freed in the disc-finished stage regardless.
func TestFailedTransferParksForRetry(t *testing.T) {
	tc := newTestCycle(t, &instantRipper{outName: "movie.mkv"})
	tc.scanner.CommitReady("/dev/sr0", "Inception", tc.scanner.InsertGeneration("/dev/sr0"))

	// A completed session with the accept queued (the match the pop
	// adopts) — the finishRip seam replaces the real rip: only the
	// publishing stage's failure is under test here.
	outDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(outDir, "movie.mkv"), []byte("mkv"), 0o644); err != nil {
		t.Fatal(err)
	}
	match := naming.Result{Title: "Inception", Year: 2010, IsTV: false}
	sess, ok := tc.cycle.session(tc.seedSession(t, 1, "/dev/sr0", "Inception", outDir, func(s *ripressession.Session) {
		s.SetMatch(&match)
		s.QueueRequest(&ripressession.QueuedRequest{Match: &match})
		s.MarkComplete()
	}))
	if !ok {
		t.Fatal("session missing")
	}
	id := sess.ID

	// Make the destination unwritable so the move fails before anything
	// lands (a source-side failure can leave a partial landing, and the
	// retry would correctly collide — a different story).
	if err := os.Chmod(tc.moviesDir, 0o555); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(tc.moviesDir, 0o755) })

	tc.cycle.finishRip(sess, "/dev/sr0", outDir, "Inception",
		ripOutcome{kind: ripEnded, stats: mkvStats{guess: "movie", medianMB: 4000}}, tc.cycle.metrics.RipStarted())

	// The publishing stage fails and parks: the state stays complete, the
	// record carries the failure, the drive is free.
	deadline := time.Now().Add(5 * time.Second)
	for {
		snap := sess.Snapshot()
		if snap.State == ripressession.StateComplete && snap.Error != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("failure never parked: state=%q error=%q", snap.State, snap.Error)
		}
		time.Sleep(2 * time.Millisecond)
	}

	// Recovery: the move works again; the same row's accept — the Retry —
	// lands, and the parked error clears.
	if err := os.Chmod(tc.moviesDir, 0o755); err != nil {
		t.Fatalf("chmod back: %v", err)
	}
	if _, err := tc.cycle.Apply(context.Background(), Accept{Rip: id, Req: accept.Request{}}); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if err := waitState(tc.cycle, id, func(st string) bool { return st == string(ripressession.StateAccepted) }, 5*time.Second); err != nil {
		t.Fatalf("session never accepted: %v", err)
	}
	if snap := sess.Snapshot(); snap.Error != "" {
		t.Errorf("parked error survived the retry: %q", snap.Error)
	}
	if err := waitRipsIdle(tc.cycle, 5*time.Second); err != nil {
		t.Fatal(err)
	}
}

// TestCancelRipLifecycle: unknown id → 404-class error; a running rip cancels
// once; a terminal rip refuses a second cancel.
func TestCancelRipLifecycle(t *testing.T) {
	block := make(chan struct{})
	tc := newTestCycle(t, &instantRipper{outName: "movie.mkv", block: block})
	tc.scanner.CommitReady("/dev/sr0", "DISC", tc.scanner.InsertGeneration("/dev/sr0"))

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
	tc.scanner.CommitReady("/dev/sr0", "DISC", tc.scanner.InsertGeneration("/dev/sr0"))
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
	tc.scanner.CommitReady("/dev/sr0", "DISC", tc.scanner.InsertGeneration("/dev/sr0"))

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
	sess.MarkAccepted("")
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
	tc.cycle.positions.Accept("/dev/sr0", driveAccept{result: naming.Result{Title: "Stale"}})

	if _, err := tc.cycle.Apply(context.Background(), SetName{DrivePath: "/dev/sr0", Match: naming.Result{
		Provider: "tmdb", ExtID: "27205", Title: "The Mask", Year: 1994,
	}}); err != nil {
		t.Fatalf("set name: %v", err)
	}
	match, _ := tc.cycle.positions.Match("/dev/sr0")
	_, acceptLeft := tc.cycle.positions.TakeAccept("/dev/sr0")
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
	tc.cycle.positions.Accept("/dev/sr0", driveAccept{result: naming.Result{Title: "X"}})

	if _, err := tc.cycle.Apply(context.Background(), UndoDriveAccept{DrivePath: "/dev/sr0"}); err != nil {
		t.Fatalf("undo-accept: %v", err)
	}
	if _, consumed := tc.cycle.positions.TakeAccept("/dev/sr0"); consumed {
		t.Error("driveAccepts entry survived undo-accept")
	}
}
