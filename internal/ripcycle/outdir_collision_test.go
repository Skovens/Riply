package ripcycle

import (
	"context"
	"sync"
	"testing"

	"riply/internal/drive"
	"riply/internal/naming"
	"riply/internal/rip"
)

type recordingRipper struct {
	baseRipper
	mu      sync.Mutex
	outDirs []string
	release chan struct{}
}

func (r *recordingRipper) Rip(_ context.Context, _ string, outDir string, _ int64) <-chan rip.Event {
	r.mu.Lock()
	r.outDirs = append(r.outDirs, outDir)
	r.mu.Unlock()
	ch := make(chan rip.Event, 1)
	go func() {
		defer close(ch)
		<-r.release
	}()
	return ch
}

// Two drives ripping the same matched title (Firefly D1 + D2) in the same
// second must not share an output directory: a shared dir makes each
// tracker's mkvStats count the other rip's files, driving percent to 99
// on a just-started rip.
func TestSameTitleRipsGetDistinctOutDirs(t *testing.T) {
	ripper := &recordingRipper{release: make(chan struct{})}
	tc := newTestCycle(t, ripper)
	tc.scanner.ApplyEvent(drive.DiscEvent{EventType: drive.DriveDiscovered, Path: "/dev/sr1"})
	tc.scanner.ApplyEvent(drive.DiscEvent{EventType: drive.DiscInserted, Path: "/dev/sr1"})
	tc.cycle.positions.SetMatch("/dev/sr0", naming.Result{Title: "Firefly", Year: 2002, IsTV: true})
	tc.cycle.positions.SetMatch("/dev/sr1", naming.Result{Title: "Firefly", Year: 2002, IsTV: true})

	for _, path := range []string{"/dev/sr0", "/dev/sr1"} {
		if _, err := tc.cycle.Apply(context.Background(), StartRip{DrivePath: path}); err != nil {
			t.Fatalf("start rip %s: %v", path, err)
		}
	}
	close(ripper.release)
	if err := waitRipsIdle(tc.cycle, 5_000_000_000); err != nil {
		t.Fatal(err)
	}
	ripper.mu.Lock()
	defer ripper.mu.Unlock()
	if len(ripper.outDirs) != 2 {
		t.Fatalf("outDirs = %v, want 2 rips", ripper.outDirs)
	}
	if ripper.outDirs[0] == ripper.outDirs[1] {
		t.Fatalf("both rips share outDir %q", ripper.outDirs[0])
	}
}
