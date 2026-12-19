package ripcycle

import (
	"testing"

	"riply/internal/ripressession"
)

// seedTwo stages two sessions on one drive with the given states prepared
// by prep functions.
func seedTwo(t *testing.T, tc *testCycle, prep1, prep2 func(*ripressession.Session)) {
	t.Helper()
	out := t.TempDir()
	tc.seedSession(t, 1, "/dev/sr0", "disc", out, prep1)
	tc.seedSession(t, 2, "/dev/sr0", "disc", out, prep2)
}

// TestActiveLinkLowestIDWins pins the one home for the drive→session link:
// with two sessions on one drive the lowest rip id wins for every named
// variant, independent of map iteration order.
func TestActiveLinkLowestIDWins(t *testing.T) {
	cases := []struct {
		name       string
		prep1      func(*ripressession.Session)
		prep2      func(*ripressession.Session)
		wantActive int
		wantBusy   int
	}{
		{"ripping+queued", nil, func(s *ripressession.Session) {
			s.QueueRequest(&ripressession.QueuedRequest{})
		}, 1, 1},
		{"ripping+complete", nil, func(s *ripressession.Session) {
			s.MarkComplete()
		}, 1, 1},
		{"complete+ripping", func(s *ripressession.Session) {
			s.MarkComplete()
		}, nil, 1, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cyc := newTestCycle(t, &instantRipper{outName: "t.mkv"})
			for range 20 {
				seedTwo(t, cyc, tc.prep1, tc.prep2)
				cyc.cycle.mu.Lock()
				gotActive, ok := cyc.cycle.activeSession("/dev/sr0")
				if !ok || gotActive.ID != tc.wantActive {
					t.Fatalf("activeSession = %v, %v; want id %d", gotActive, ok, tc.wantActive)
				}
				gotBusy, ok := cyc.cycle.busySession("/dev/sr0")
				if !ok || gotBusy.ID != tc.wantBusy {
					t.Fatalf("busySession = %v, %v; want id %d", gotBusy, ok, tc.wantBusy)
				}
				cyc.cycle.mu.Unlock()
				cyc.cycle.mu.Lock()
				delete(cyc.cycle.rips, 1)
				delete(cyc.cycle.rips, 2)
				cyc.cycle.mu.Unlock()
			}
		})
	}
}

// TestBusySessionDropsComplete pins the busy variant's state set: a
// complete-but-unaccepted rip is not busy — it neither takes a cancel nor
// blocks a new rip start.
func TestBusySessionDropsComplete(t *testing.T) {
	cyc := newTestCycle(t, &instantRipper{outName: "t.mkv"})
	out := t.TempDir()
	cyc.seedSession(t, 1, "/dev/sr0", "disc", out, func(s *ripressession.Session) {
		s.MarkComplete()
	})
	cyc.cycle.mu.Lock()
	defer cyc.cycle.mu.Unlock()
	if _, ok := cyc.cycle.busySession("/dev/sr0"); ok {
		t.Fatal("busySession returned a complete-only drive as busy")
	}
	if _, ok := cyc.cycle.activeSession("/dev/sr0"); !ok {
		t.Fatal("activeSession missed the complete-but-unaccepted occupant")
	}
}

// TestViewActiveRipEqualsActiveSession pins that the read projection's
// drive→active-rip link is exactly activeSession's answer.
func TestViewActiveRipEqualsActiveSession(t *testing.T) {
	cyc := newTestCycle(t, &instantRipper{outName: "t.mkv"})
	for range 20 {
		seedTwo(t, cyc, func(s *ripressession.Session) {
			s.MarkComplete()
		}, nil)
		cyc.cycle.mu.Lock()
		want, _ := cyc.cycle.activeSession("/dev/sr0")
		cyc.cycle.mu.Unlock()
		view := cyc.cycle.View(t.Context())
		got := view.Drives[0].ActiveRip
		if want == nil || got == nil {
			t.Fatalf("link missing: view=%v activeSession=%v", got, want)
		}
		if got.ID != want.ID {
			t.Fatalf("View active rip id = %d, activeSession = %d", got.ID, want.ID)
		}
		cyc.cycle.mu.Lock()
		delete(cyc.cycle.rips, 1)
		delete(cyc.cycle.rips, 2)
		cyc.cycle.ripCount = 0
		cyc.cycle.mu.Unlock()
	}
}
