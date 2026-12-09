package ripressession

import (
	"testing"

	"riply/internal/naming"
)

// TestTakeQueuedAccept covers the queued auto-execute contract: the pop only
// returns a request when the stored match exists, and it always clears the
// pending request (a queued accept that cannot run must not be advertised).
func TestTakeQueuedAccept(t *testing.T) {
	t.Run("pops and adopts match", func(t *testing.T) {
		s := New(1, "/dev/sr0", "DISC", "", "/tmp/out", 0, nil, nil)
		m := &naming.Result{Title: "Inception", Year: 2010}
		s.QueueAccept(&PendingAccept{Match: m, Season: 2, Episode: 5})
		// The queued request is authoritative at execution time.
		s.SetMatch(&naming.Result{Title: "stale"})

		pa, ok := s.TakeQueuedAccept()
		if !ok || pa == nil || pa.Match != m {
			t.Fatalf("TakeQueuedAccept = (%v, %v), want the queued request", pa, ok)
		}
		if s.Snapshot().State != StateQueued {
			t.Errorf("state = %q, want still queued (caller decides)", s.Snapshot().State)
		}
	})

	t.Run("drops when no match stored", func(t *testing.T) {
		s := New(1, "/dev/sr0", "DISC", "", "/tmp/out", 0, nil, nil)
		s.QueueAccept(&PendingAccept{Match: &naming.Result{Title: "Inception"}})
		s.SetMatch(nil)

		pa, ok := s.TakeQueuedAccept()
		if ok || pa != nil {
			t.Errorf("TakeQueuedAccept = (%v, %v), want nothing queued", pa, ok)
		}
		if snap := s.Snapshot(); snap.PendingAccept != nil {
			t.Errorf("pending accept left behind: %+v", snap.PendingAccept)
		}
	})

	t.Run("nothing pending", func(t *testing.T) {
		s := New(1, "/dev/sr0", "DISC", "", "/tmp/out", 0, nil, nil)
		if _, ok := s.TakeQueuedAccept(); ok {
			t.Error("TakeQueuedAccept with nothing pending, want false")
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

// TestEffectivePosition pins the N1 positional mechanics at the record: an
// explicit request position wins over the autofilled one, positions floor
// at 1, and a movie accept leaves the stored position untouched.
func TestEffectivePosition(t *testing.T) {
	t.Run("movie leaves position", func(t *testing.T) {
		s := New(1, "/dev/sr0", "DISC", "", "/tmp/out", 0, nil, nil)
		s.SetPlan("movie", 2, 9, nil)
		season, episode := s.EffectivePosition(0, 0, false)
		if season != 0 || episode != 0 {
			t.Errorf("movie position = (%d,%d), want (0,0)", season, episode)
		}
		if snap := s.Snapshot(); snap.SeasonNumber != 2 || snap.EpisodeNumber != 9 {
			t.Errorf("stored position = (%d,%d), want untouched (2,9)", snap.SeasonNumber, snap.EpisodeNumber)
		}
	})

	t.Run("override wins, floors at 1", func(t *testing.T) {
		s := New(1, "/dev/sr0", "DISC", "", "/tmp/out", 0, nil, nil)
		s.SetPlan("tv", 0, 0, nil)
		season, episode := s.EffectivePosition(0, 7, true)
		if season != 1 || episode != 7 {
			t.Errorf("position = (%d,%d), want (1,7)", season, episode)
		}
	})

	t.Run("stored position backs the override", func(t *testing.T) {
		s := New(1, "/dev/sr0", "DISC", "", "/tmp/out", 0, nil, nil)
		s.SetPlan("tv", 2, 0, nil)
		season, episode := s.EffectivePosition(0, 4, true)
		if season != 2 || episode != 4 {
			t.Errorf("position = (%d,%d), want (2,4)", season, episode)
		}
	})
}

// TestUndoQueuedAccept pins the undo guard: only a queued session with a
// pending request reverts to ripping.
func TestUndoQueuedAccept(t *testing.T) {
	t.Run("queued reverts", func(t *testing.T) {
		s := New(1, "/dev/sr0", "DISC", "", "/tmp/out", 0, nil, nil)
		s.QueueAccept(&PendingAccept{Match: &naming.Result{Title: "Inception"}})
		if !s.UndoQueuedAccept() {
			t.Fatal("UndoQueuedAccept = false, want true")
		}
		snap := s.Snapshot()
		if snap.State != StateRipping || snap.PendingAccept != nil {
			t.Errorf("state = %q pending = %v, want ripping with nothing pending", snap.State, snap.PendingAccept)
		}
	})

	t.Run("complete refuses", func(t *testing.T) {
		s := New(1, "/dev/sr0", "DISC", "", "/tmp/out", 0, nil, nil)
		s.MarkComplete()
		if s.UndoQueuedAccept() {
			t.Error("UndoQueuedAccept on completed session, want false")
		}
	})
}
