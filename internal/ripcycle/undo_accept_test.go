package ripcycle

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"riply/internal/accept"
)

// A completed rip must never be demoted to "ripping": the command refuses
// undo on a non-queued session, and the goroutine publishes its terminal
// state under the cycle lock before acting on any still-queued accept. (P1-3)
func TestUndoAcceptAfterCompletionKeepsTerminalState(t *testing.T) {
	tc := newTestCycle(t, &instantRipper{outName: "movie.mkv"})

	id := startRip(t, tc)
	if err := waitState(tc.cycle, id, func(st string) bool {
		return st == "complete" || st == "error"
	}, 5*time.Second); err != nil {
		t.Fatalf("rip never completed: %v", err)
	}
	waitDone(tc.cycle, id, time.Second)

	// Undo on a completed (non-queued) session must be rejected.
	_, err := tc.cycle.Apply(context.Background(), UndoAccept{Rip: id})
	if !errors.Is(err, accept.ErrNoQueuedAccept) {
		t.Fatalf("undo on completed rip = %v, want ErrNoQueuedAccept", err)
	}

	sess, _ := tc.cycle.session(id)
	state := string(sess.Snapshot().State)
	if state == "ripping" {
		t.Errorf("undo resurrected completed rip as %q", state)
	}
}

// The real race: a queued accept being undone while the rip goroutine is
// finishing. Whichever order the two take, the session must end in a sane
// state — never stranded "ripping" after completion, and the files stay put
// unless an accept actually executed (undo means no move).
func TestUndoAcceptRacesCompletion(t *testing.T) {
	r := &instantRipper{outName: "movie.mkv", block: make(chan struct{})}
	tc := newTestCycleWithDirs(t, r, t.TempDir())

	id := startRip(t, tc)
	// Queue an accept while the rip is still running.
	if err := waitState(tc.cycle, id, func(st string) bool { return st == "ripping" }, 5*time.Second); err != nil {
		t.Fatalf("rip never started: %v", err)
	}
	if _, err := tc.cycle.Apply(context.Background(), Accept{Rip: id, Req: accept.Request{Title: "Inception"}}); err != nil {
		t.Fatalf("accept: %v", err)
	}

	// Undo immediately — racing the goroutine's completion path.
	_, err := tc.cycle.Apply(context.Background(), UndoAccept{Rip: id})
	if err != nil && !errors.Is(err, accept.ErrNoQueuedAccept) {
		t.Fatalf("undo during completion race = %v", err)
	}

	// Let the rip finish after the undo has already cleared PendingAccept.
	close(r.block)
	waitDone(tc.cycle, id, 5*time.Second)
	time.Sleep(50 * time.Millisecond)

	sess, _ := tc.cycle.session(id)
	snap := sess.Snapshot()
	state := string(snap.State)

	if snap.PendingAccept != nil {
		t.Error("undo left a PendingAccept behind")
	}
	switch state {
	case "complete", "error":
		// The undo won or lost the race; either way the session reached a
		// terminal state and no move happened.
	case "accepted":
		t.Error("undo must not execute the accept; files were moved")
	case "queued", "ripping":
		t.Errorf("session stranded in %q after completion race", state)
	}

	if entries, _ := os.ReadDir(tc.moviesDir); len(entries) != 0 {
		t.Errorf("undo raced into a move: %d entries under movies dir", len(entries))
	}
}

// The normal path must still work: undo while the rip goroutine is genuinely
// running reverts "queued" → "ripping".
func TestUndoAcceptWhileRipRunningRevertsToRipping(t *testing.T) {
	slow := &blockingRipper{outName: "movie.mkv", release: make(chan struct{})}
	tc := newTestCycle(t, slow)

	id := startRip(t, tc)
	if err := waitState(tc.cycle, id, func(st string) bool { return st == "ripping" }, 5*time.Second); err != nil {
		t.Fatalf("rip never started: %v", err)
	}

	// Queue an accept (state ripping → queued).
	if _, err := tc.cycle.Apply(context.Background(), Accept{Rip: id, Req: accept.Request{Title: "Inception"}}); err != nil {
		t.Fatalf("accept: %v", err)
	}

	if _, err := tc.cycle.Apply(context.Background(), UndoAccept{Rip: id}); err != nil {
		t.Fatalf("undo-accept: %v", err)
	}

	sess, _ := tc.cycle.session(id)
	state := string(sess.Snapshot().State)
	if state != "ripping" {
		t.Errorf("state after undo while running = %q, want ripping", state)
	}

	close(slow.release) // let the fake finish so the goroutine exits
	// Wait for the rip goroutine (and its completion bookkeeping) to exit
	// before the test's TempDir cleanup removes the output directory.
	if err := waitRipsIdle(tc.cycle, 5*time.Second); err != nil {
		t.Fatalf("rip goroutine did not exit: %v", err)
	}
}
