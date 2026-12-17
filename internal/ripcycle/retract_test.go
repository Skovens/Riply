package ripcycle

import (
	"context"
	"errors"
	"testing"

	"riply/internal/drive"
)

// The retract tests pin the verb's contract: the offer exists only on a
// drive whose tray one of our ejects opened (GLOSSARY.md: Retract
// (a tray)) and clears on a successful retract or the disc's return.

func TestRetractAfterOurEjectClosesTheOffer(t *testing.T) {
	tc := newTestCycle(t, &instantRipper{outName: "movie.mkv"})
	tc.scanner.MarkEjected("/dev/sr0")

	rep, err := tc.cycle.Apply(context.Background(), Retract{DrivePath: "/dev/sr0"})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if _, ok := rep.(Done); !ok {
		t.Errorf("reply = %T, want Done", rep)
	}
	d, ok := tc.scanner.Snapshot("/dev/sr0")
	if !ok || d.Retractable {
		t.Errorf("retractable = %v (found %v), want false after retract", d.Retractable, ok)
	}
}

func TestRetractRefusedWithoutAnOutstandingEject(t *testing.T) {
	tc := newTestCycle(t, &instantRipper{outName: "movie.mkv"}) // disc present: no offer

	_, err := tc.cycle.Apply(context.Background(), Retract{DrivePath: "/dev/sr0"})
	var te *Error
	if !errors.As(err, &te) || te.Kind != KindConflict {
		t.Fatalf("err = %v (%T), want KindConflict", err, err)
	}
}

// An insert clears the offer: the disc is back, the tray is closed again.
func TestRetractRefusedAfterDiscReturns(t *testing.T) {
	tc := newTestCycle(t, &instantRipper{outName: "movie.mkv"})
	tc.scanner.MarkEjected("/dev/sr0")
	tc.scanner.ApplyEvent(drive.DiscEvent{EventType: drive.DiscInserted, Path: "/dev/sr0", MediaSize: 1024})

	_, err := tc.cycle.Apply(context.Background(), Retract{DrivePath: "/dev/sr0"})
	var te *Error
	if !errors.As(err, &te) || te.Kind != KindConflict {
		t.Fatalf("err = %v (%T), want KindConflict after re-insert", err, err)
	}
}

func TestRetractUnknownDriveIsNotFound(t *testing.T) {
	tc := newTestCycle(t, &instantRipper{outName: "movie.mkv"})

	_, err := tc.cycle.Apply(context.Background(), Retract{DrivePath: "/dev/sr9"})
	var te *Error
	if !errors.As(err, &te) || te.Kind != KindNotFound {
		t.Fatalf("err = %v (%T), want KindNotFound", err, err)
	}
}
