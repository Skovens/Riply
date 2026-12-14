package ripcycle

import (
	"context"
	"testing"
	"time"

	"riply/internal/accept"
	"riply/internal/naming"
)

// A drive-level accept while the disc is already ripping must land on the
// running rip — queued and executed at completion — not refuse with 409:
// rip progress or not, the user's pick counts. The resolved drive position
// (request > stored match) is adopted onto the session by the coordinator.
func TestDriveAcceptWhileRippingQueuesOnTheRip(t *testing.T) {
	slow := &blockingRipper{outName: "movie.mkv", release: make(chan struct{})}
	tc := newTestCycle(t, slow)

	id := startRip(t, tc)
	if err := waitState(tc.cycle, id, func(st string) bool { return st == "ripping" }, 5*time.Second); err != nil {
		t.Fatalf("rip never started: %v", err)
	}

	// The user picked a name for the unnamed/generic disc (search.pick →
	// SetName) before hitting Accept.
	tc.cycle.positions.SetMatch("/dev/sr0", naming.Result{
		Provider: "omdb", ExtID: "tt0090998", Title: "Dune", Year: 1984,
	})

	rep, err := tc.cycle.Apply(context.Background(), AcceptDrive{DrivePath: "/dev/sr0", Req: accept.Request{}})
	if err != nil {
		t.Fatalf("drive accept while ripping: %v", err)
	}
	if _, ok := rep.(Queued); !ok {
		t.Fatalf("reply = %T, want Queued", rep)
	}

	// The queued request carries the drive's resolved position, not the
	// auto-match the session started with.
	sess, _ := tc.cycle.session(id)
	m := sess.Snapshot().Match
	if m == nil || m.Title != "Dune" || m.Year != 1984 {
		t.Errorf("session match = %+v, want Dune (1984)", m)
	}

	close(slow.release)
	if err := waitState(tc.cycle, id, func(st string) bool { return st == "accepted" }, 10*time.Second); err != nil {
		t.Fatalf("session never accepted: %v", err)
	}
	if err := waitRipsIdle(tc.cycle, 5*time.Second); err != nil {
		t.Fatalf("rip goroutine did not exit: %v", err)
	}
}

// A bodyless drive accept without a stored match on a ripping drive is a
// 400 (no suggestion), not a queue.
func TestDriveAcceptWhileRippingWithoutSuggestionRefused(t *testing.T) {
	slow := &blockingRipper{outName: "movie.mkv", release: make(chan struct{})}
	tc := newTestCycle(t, slow)

	id := startRip(t, tc)
	if err := waitState(tc.cycle, id, func(st string) bool { return st == "ripping" }, 5*time.Second); err != nil {
		t.Fatalf("rip never started: %v", err)
	}

	if _, err := tc.cycle.Apply(context.Background(), AcceptDrive{DrivePath: "/dev/sr0", Req: accept.Request{}}); err == nil {
		t.Fatal("bodyless accept without a stored match must be refused")
	}

	close(slow.release)
	if err := waitRipsIdle(tc.cycle, 5*time.Second); err != nil {
		t.Fatalf("rip goroutine did not exit: %v", err)
	}
}
