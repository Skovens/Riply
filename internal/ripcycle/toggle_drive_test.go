package ripcycle

import (
	"context"
	"testing"

	"riply/internal/drive"
)

// TestToggleDrivePlanLandsOnScanner pins the command's effect: the toggled
// fields change the scanner's per-drive plan state, the nil fields keep
// theirs, and the reply is Done.
func TestToggleDrivePlanLandsOnScanner(t *testing.T) {
	tc := newTestCycle(t, &instantRipper{outName: "movie.mkv"})
	tc.scanner.CommitReady("/dev/sr0", "Inception", tc.scanner.InsertGeneration("/dev/sr0"))
	before := findDrive(t, tc, "/dev/sr0")

	rep, err := tc.cycle.Apply(context.Background(), ToggleDrivePlan{
		DrivePath:  "/dev/sr0",
		AutoNaming: new(true),
		AutoRip:    new(false),
	})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if _, ok := rep.(Done); !ok {
		t.Errorf("reply = %T, want Done", rep)
	}

	d := findDrive(t, tc, "/dev/sr0")
	if !d.AutoNamingEnabled {
		t.Error("auto-naming = false, want true")
	}
	if d.AutoRipEnabled {
		t.Error("auto-rip = true, want false")
	}
	if d.AutoSequenceEnabled != before.AutoSequenceEnabled {
		t.Error("auto-sequence changed though the command left it nil")
	}
}

// TestToggleDrivePlanNilOnlyIsNoOp pins leave-unchanged semantics: an all-
// nil plan changes nothing.
func TestToggleDrivePlanNilOnlyIsNoOp(t *testing.T) {
	tc := newTestCycle(t, &instantRipper{outName: "movie.mkv"})
	tc.scanner.CommitReady("/dev/sr0", "Inception", tc.scanner.InsertGeneration("/dev/sr0"))
	before := findDrive(t, tc, "/dev/sr0")

	if _, err := tc.cycle.Apply(context.Background(), ToggleDrivePlan{DrivePath: "/dev/sr0"}); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	after := findDrive(t, tc, "/dev/sr0")
	if before.AutoNamingEnabled != after.AutoNamingEnabled ||
		before.AutoSequenceEnabled != after.AutoSequenceEnabled ||
		before.AutoRipEnabled != after.AutoRipEnabled {
		t.Errorf("all-nil plan changed state: before=%+v after=%+v", before, after)
	}
}

func findDrive(t *testing.T, tc *testCycle, path string) drive.Drive {
	t.Helper()
	for _, d := range tc.scanner.All() {
		if d.Path == path {
			return d
		}
	}
	t.Fatalf("drive %s not found", path)
	return drive.Drive{}
}
