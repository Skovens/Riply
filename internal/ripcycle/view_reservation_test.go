package ripcycle

import (
	"context"
	"testing"

	"riply/internal/drive"
	"riply/internal/naming"
	rs "riply/internal/ripressession"
)

// TestViewSuggestsPastInFlightRip pins the Firefly case: disc 1 is mid-rip
// on drive 0 (auto-named, no anchor, no Plan yet — the decision lands at
// completion), disc 2 is inserted on drive 1. Drive 1's suggestion must be
// the first unclaimed episode (S1E4 past disc 1's 3-episode estimate), not
// S1E1.
func TestViewSuggestsPastInFlightRip(t *testing.T) {
	tc := newTestCycle(t, &anchorRipper{})
	match := naming.Result{Title: "Firefly", Year: 2002, Provider: "tmdb", ExtID: "1435", IsTV: true}
	tc.cycle.positions.SetMatch("/dev/sr0", match)
	tc.cycle.positions.SetEstimate("/dev/sr0", 3)
	tc.seedSession(t, 1, "/dev/sr0", "FIREFLY_D1", tc.tempDir, func(sess *rs.Session) { sess.SetMatch(&match) })

	tc.scanner.ApplyEvent(drive.DiscEvent{EventType: drive.DriveDiscovered, Path: "/dev/sr1"})
	tc.scanner.ApplyEvent(drive.DiscEvent{EventType: drive.DiscInserted, Path: "/dev/sr1"})
	tc.scanner.CommitReady("/dev/sr1", "FIREFLY_D2", tc.scanner.InsertGeneration("/dev/sr1"))
	tc.cycle.positions.SetMatch("/dev/sr1", match)

	v := tc.cycle.View(context.Background())
	var row *DriveRow
	for i := range v.Drives {
		if v.Drives[i].Drive.Path == "/dev/sr1" {
			row = &v.Drives[i]
		}
	}
	if row == nil {
		t.Fatal("no drive 1 row")
	}
	if row.Suggestion == nil || row.Suggestion.Season != 1 || row.Suggestion.Episode != 4 {
		t.Fatalf("drive 1 suggestion = %+v, want S1E4 past the in-flight rip", row.Suggestion)
	}
}
