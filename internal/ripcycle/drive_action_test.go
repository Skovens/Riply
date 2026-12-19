package ripcycle

import (
	"testing"
	"time"

	"riply/internal/drive"
	rs "riply/internal/ripressession"
)

// TestDriveActionBranches pins the drive card's slot-one disposition's
// branch chain, one assertion per branch — the transcription the renderer
// now prints instead of re-deriving. Armed wins over the complete state
// (the armed card's answer to "start or stop" is always Abort), and the
// verb is "none" wherever only the state-appropriate placeholder prints.
func TestDriveActionBranches(t *testing.T) {
	ripping := &ActiveRip{ID: 1, State: string(rs.StateRipping)}
	queued := &ActiveRip{ID: 2, State: string(rs.StateQueued)}
	completeActive := &ActiveRip{ID: 3, State: string(rs.StateComplete)}
	cases := []struct {
		name   string
		active *ActiveRip
		armed  bool
		state  drive.State
		want   string
	}{
		{"armed ripping cancels the rip", ripping, true, drive.StateRipping, "cancel_rip"},
		{"armed queued cancels the rip", queued, true, drive.StateReady, "cancel_rip"},
		{"armed idle disarms", nil, true, drive.StateReady, "disarm"},
		{"armed wins over the complete state", completeActive, true, drive.StateComplete, "disarm"},
		{"unarmed ready starts", nil, false, drive.StateReady, "start"},
		{"unarmed complete prints the placeholder verb", nil, false, drive.StateComplete, "complete"},
		{"unarmed ripping prints none", ripping, false, drive.StateRipping, "none"},
		{"loading prints none", nil, false, drive.StateLoading, "none"},
		{"no disc prints none", nil, false, drive.StateNoDisc, "none"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := driveAction(tc.active, tc.armed, tc.state); got != tc.want {
				t.Errorf("driveAction = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestViewStampsDrivePrimary pins that the wire drive row carries the
// slot-one verb the View decided — through the real drive state machine,
// the armed gate and a real session, the read projection, not a renderer
// re-derivation.
func TestViewStampsDrivePrimary(t *testing.T) {
	primary := func(t *testing.T, tc *testCycle) string {
		t.Helper()
		rows := tc.cycle.View(t.Context()).Drives
		if len(rows) != 1 {
			t.Fatalf("drives = %d, want 1", len(rows))
		}
		return rows[0].Primary
	}

	// A disc on an unarmed drive: Rip.
	release := make(chan struct{})
	tc := newTestCycle(t, &blockingRipper{outName: "movie.mkv", release: release})
	tc.scanner.CommitReady("/dev/sr0", "DISC", tc.scanner.InsertGeneration("/dev/sr0"))
	if got := primary(t, tc); got != "start" {
		t.Fatalf("unarmed ready drive primary = %q, want start", got)
	}

	// The disc resolving: the placeholder prints, no verb.
	tc.scanner.BeginLoading("/dev/sr0")
	if got := primary(t, tc); got != "none" {
		t.Fatalf("loading drive primary = %q, want none", got)
	}
	tc.scanner.CommitReady("/dev/sr0", "DISC", tc.scanner.InsertGeneration("/dev/sr0"))

	// Armed and idle: Abort answers the "start or stop" question.
	tc.cycle.setArmed("/dev/sr0", true)
	if got := primary(t, tc); got != "disarm" {
		t.Fatalf("armed idle drive primary = %q, want disarm", got)
	}

	// Armed while a rip runs: the Abort cancels that rip, through the row's
	// Active (rip) link.
	id := startRip(t, tc)
	if err := waitState(tc.cycle, id, func(st string) bool { return st == string(rs.StateRipping) }, 5*time.Second); err != nil {
		t.Fatalf("session never started ripping: %v", err)
	}
	view := tc.cycle.View(t.Context())
	if got := view.Drives[0].Primary; got != "cancel_rip" {
		t.Fatalf("armed ripping drive primary = %q, want cancel_rip", got)
	}
	if view.Drives[0].ActiveRip == nil {
		t.Fatal("cancel_rip stamped without the Active (rip) link to target")
	}
	close(release) // let the fake finish so the goroutine exits
	waitDone(tc.cycle, id, 5*time.Second)
	if err := waitRipsIdle(tc.cycle, 5*time.Second); err != nil {
		t.Fatal(err)
	}
}

// TestViewStampsDrivePrimaryComplete pins the complete-card branches: an
// unarmed complete drive offers the disabled Complete placeholder, and the
// armed gate wins over it — the armed card's Abort never turns into a
// Complete.
func TestViewStampsDrivePrimaryComplete(t *testing.T) {
	// Complete-but-unaccepted rip on an unarmed complete drive: complete.
	cyc := newTestCycle(t, &instantRipper{outName: "movie.mkv"})
	out := t.TempDir()
	cyc.seedSession(t, 1, "/dev/sr0", "DISC", out, func(s *rs.Session) {
		s.MarkComplete()
	})
	cyc.scanner.MarkRipEnded("/dev/sr0", drive.RipComplete, "DISC")
	rows := cyc.cycle.View(t.Context()).Drives
	if len(rows) != 1 {
		t.Fatalf("drives = %d, want 1", len(rows))
	}
	if got := rows[0].Primary; got != "complete" {
		t.Fatalf("unarmed complete drive primary = %q, want complete", got)
	}

	// The same card with the gate set: Abort (disarm), never Complete.
	tc := newTestCycle(t, &instantRipper{outName: "movie.mkv"})
	out2 := t.TempDir()
	tc.seedSession(t, 1, "/dev/sr0", "DISC", out2, func(s *rs.Session) {
		s.MarkComplete()
	})
	tc.scanner.MarkRipEnded("/dev/sr0", drive.RipComplete, "DISC")
	tc.cycle.setArmed("/dev/sr0", true)
	rows = tc.cycle.View(t.Context()).Drives
	if got := rows[0].Primary; got != "disarm" {
		t.Fatalf("armed complete drive primary = %q, want disarm", got)
	}
}
