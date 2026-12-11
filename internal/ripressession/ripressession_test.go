package ripressession

import (
	"testing"

	"riply/internal/naming"
)

// TestTakeQueuedRequest covers the queued auto-execute contract: the pop
// only returns a request when the stored match exists, and it always clears
// the pending request (a queued accept that cannot run must not be
// advertised, and the drop is reported explicitly).
func TestTakeQueuedRequest(t *testing.T) {
	t.Run("pops and adopts match", func(t *testing.T) {
		s := New(1, "/dev/sr0", "DISC", "", "/tmp/out", 0, nil, nil)
		m := &naming.Result{Title: "Inception", Year: 2010}
		s.QueueRequest(&QueuedRequest{Match: m, Season: 2, Episode: 5})
		// The queued request is authoritative at execution time.
		s.SetMatch(&naming.Result{Title: "stale"})

		pa, ok, dropped := s.TakeQueuedRequest()
		if !ok || dropped || pa == nil || pa.Match != m {
			t.Fatalf("TakeQueuedRequest = (%v, %v, %v), want the queued request", pa, ok, dropped)
		}
		if s.Snapshot().State != StateQueued {
			t.Errorf("state = %q, want still queued (caller decides)", s.Snapshot().State)
		}
	})

	t.Run("drops when no match stored", func(t *testing.T) {
		s := New(1, "/dev/sr0", "DISC", "", "/tmp/out", 0, nil, nil)
		s.QueueRequest(&QueuedRequest{Match: &naming.Result{Title: "Inception"}})
		s.SetMatch(nil)

		pa, ok, dropped := s.TakeQueuedRequest()
		if ok || !dropped || pa != nil {
			t.Errorf("TakeQueuedRequest = (%v, %v, %v), want a dropped report", pa, ok, dropped)
		}
		if snap := s.Snapshot(); snap.PendingAccept != nil {
			t.Errorf("pending accept left behind: %+v", snap.PendingAccept)
		}
	})

	t.Run("nothing pending", func(t *testing.T) {
		s := New(1, "/dev/sr0", "DISC", "", "/tmp/out", 0, nil, nil)
		if _, ok, dropped := s.TakeQueuedRequest(); ok || dropped {
			t.Error("TakeQueuedRequest with nothing pending, want nothing at all")
		}
	})
}

// TestMarkCompleteGuards pins the completion guard: a session that already
// failed or was cancelled is never demoted to complete, and the failure
// flags come back so the caller skips its bookkeeping.
func TestMarkCompleteGuards(t *testing.T) {
	t.Run("complete wins", func(t *testing.T) {
		s := New(1, "/dev/sr0", "DISC", "", "/tmp/out", 0, nil, nil)
		failed, cancelled, _ := s.MarkComplete()
		if failed || cancelled {
			t.Errorf("MarkComplete = (%v, %v), want clean completion", failed, cancelled)
		}
		if snap := s.Snapshot(); snap.State != StateComplete {
			t.Errorf("state = %q, want complete", snap.State)
		}
	})

	t.Run("cancelled not demoted", func(t *testing.T) {
		s := New(1, "/dev/sr0", "DISC", "", "/tmp/out", 0, nil, nil)
		s.MarkCancelled()
		failed, cancelled, _ := s.MarkComplete()
		if !cancelled || failed {
			t.Errorf("MarkComplete = (%v, %v), want cancelled", failed, cancelled)
		}
		if snap := s.Snapshot(); snap.State != StateCancelled {
			t.Errorf("state = %q, want cancelled", snap.State)
		}
	})

	t.Run("error not demoted", func(t *testing.T) {
		s := New(1, "/dev/sr0", "DISC", "", "/tmp/out", 0, nil, nil)
		s.Fail("boom")
		failed, _, errMsg := s.MarkComplete()
		if !failed || errMsg != "boom" {
			t.Errorf("MarkComplete = (failed %v, msg %q), want failed boom", failed, errMsg)
		}
		if snap := s.Snapshot(); snap.State != StateError {
			t.Errorf("state = %q, want error", snap.State)
		}
	})
}

// TestMarkErrorCancelledGuard pins the progress-error guard: a rip the user
// cancelled keeps its cancellation; the error must not win the terminal
// state.
func TestMarkErrorCancelledGuard(t *testing.T) {
	s := New(1, "/dev/sr0", "DISC", "", "/tmp/out", 0, nil, nil)
	s.MarkCancelled()
	if s.MarkError("late error") {
		t.Error("MarkError applied after cancellation, want false")
	}
	if snap := s.Snapshot(); snap.State != StateCancelled || snap.Error != "" {
		t.Errorf("state = %q error = %q, want untouched cancellation", snap.State, snap.Error)
	}
}

// TestCancelQueued pins the cancel guard: only a queued session with a
// pending request reverts to ripping.
func TestCancelQueued(t *testing.T) {
	t.Run("queued reverts", func(t *testing.T) {
		s := New(1, "/dev/sr0", "DISC", "", "/tmp/out", 0, nil, nil)
		s.QueueRequest(&QueuedRequest{Match: &naming.Result{Title: "Inception"}})
		if !s.CancelQueued() {
			t.Fatal("CancelQueued = false, want true")
		}
		snap := s.Snapshot()
		if snap.State != StateRipping || snap.PendingAccept != nil {
			t.Errorf("state = %q pending = %v, want ripping with nothing pending", snap.State, snap.PendingAccept)
		}
	})

	t.Run("complete refuses", func(t *testing.T) {
		s := New(1, "/dev/sr0", "DISC", "", "/tmp/out", 0, nil, nil)
		s.MarkComplete()
		if s.CancelQueued() {
			t.Error("CancelQueued on completed session, want false")
		}
	})
}
