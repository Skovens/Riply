package api

import (
	"context"
	"testing"
	"time"

	"riply/internal/rip"
)

// failingRipper reports an error status then closes, mimicking a makemkvcon
// that exits non-zero after the drive read fails.
type failingRipper struct{}

func (failingRipper) GetDiscName(_ context.Context, _ string) (string, error) {
	return "Broken", nil
}

func (failingRipper) GetDiscHash(_ context.Context, _ string) (string, error) {
	return "", nil
}

func (failingRipper) Rip(_ context.Context, _ string, _ string, _ int64) <-chan rip.Event {
	ch := make(chan rip.Event, 2)
	go func() {
		defer close(ch)
		ch <- rip.Progress{Percent: 10}
		ch <- rip.Failed{Message: "disc read error"}
	}()
	return ch
}

func (failingRipper) Eject(_ context.Context, _ string) error { return nil }

func (failingRipper) IsAvailable() bool { return true }

func (failingRipper) Version() string { return "test" }

// M4: the rip-failure branch must bump FailedRips; /api/metrics then shows
// failed_rips: 1 with active_rips back to 0.
func TestFailedRipIncrementsFailedRips(t *testing.T) {
	s, _ := newRipServer(t, failingRipper{})

	startRipViaAPI(t, s)
	m := waitMetrics(t, s, func(m map[string]int64) bool { return m["failed_rips"] == 1 }, 5*time.Second)
	if m["active_rips"] != 0 {
		t.Errorf("active_rips = %d, want 0", m["active_rips"])
	}
	if m["successful_rips"] != 0 {
		t.Errorf("successful_rips = %d, want 0 for a failed rip", m["successful_rips"])
	}
}

// A successful rip must not touch FailedRips (guards against moving the
// increment into a shared code path).
func TestSuccessfulRipDoesNotIncrementFailedRips(t *testing.T) {
	s, _ := newRipServer(t, &instantRipper{outName: "movie.mkv"})

	startRipViaAPI(t, s)
	m := waitMetrics(t, s, func(m map[string]int64) bool { return m["successful_rips"] == 1 }, 5*time.Second)
	if m["failed_rips"] != 0 {
		t.Errorf("metrics = %v, want failed=0", m)
	}
}
