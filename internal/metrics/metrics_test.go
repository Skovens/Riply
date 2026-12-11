package metrics

import (
	"encoding/json"
	"testing"
)

// The /api/metrics endpoint and progress reporting read exactly these keys;
// a renamed key silently breaks the dashboard.
func TestSnapshotTracksCounters(t *testing.T) {
	var m Metrics
	tok := m.RipStarted()
	tok.Ended(true)
	accepted := m.RipStarted()
	accepted.Ended(false)
	accepted.Accepted()

	snap := m.Snapshot()
	want := map[string]int64{
		"total_rips":      2,
		"successful_rips": 1,
		"failed_rips":     1,
		"active_rips":     0,
	}
	for k, v := range want {
		if snap[k] != v {
			t.Errorf("Snapshot()[%q] = %d, want %d", k, snap[k], v)
		}
	}
}

// A rip is active from RipStarted until Ended, whatever the outcome.
func TestActiveSpansTheRip(t *testing.T) {
	var m Metrics
	tok := m.RipStarted()
	if got := m.Snapshot()["active_rips"]; got != 1 {
		t.Fatalf("active_rips = %d, want 1 while the rip runs", got)
	}
	tok.Ended(false)
	if got := m.Snapshot()["active_rips"]; got != 0 {
		t.Fatalf("active_rips = %d, want 0 after Ended", got)
	}
}

// A cancelled rip — Ended(false), never Accepted — counts in total_rips
// only: not failed, not successful.
func TestCancelledRipCountsTotalOnly(t *testing.T) {
	var m Metrics
	m.RipStarted().Ended(false)

	snap := m.Snapshot()
	if snap["total_rips"] != 1 {
		t.Errorf("total_rips = %d, want 1", snap["total_rips"])
	}
	if snap["failed_rips"] != 0 {
		t.Errorf("failed_rips = %d, want 0 for a cancelled rip", snap["failed_rips"])
	}
	if snap["successful_rips"] != 0 {
		t.Errorf("successful_rips = %d, want 0 for a cancelled rip", snap["successful_rips"])
	}
}

// A successful rip must not touch failed_rips (guards against moving the
// increment into a shared code path), and only Accepted counts it.
func TestSuccessfulRipDoesNotIncrementFailed(t *testing.T) {
	var m Metrics
	tok := m.RipStarted()
	tok.Ended(false)
	if got := m.Snapshot()["failed_rips"]; got != 0 {
		t.Fatalf("failed_rips = %d, want 0 before Accepted", got)
	}
	tok.Accepted()
	snap := m.Snapshot()
	if snap["successful_rips"] != 1 {
		t.Errorf("successful_rips = %d, want 1", snap["successful_rips"])
	}
	if snap["failed_rips"] != 0 {
		t.Errorf("failed_rips = %d, want 0 for a successful rip", snap["failed_rips"])
	}
}

func TestToJSONMarshalsSnapshot(t *testing.T) {
	var m Metrics
	tok := m.RipStarted()
	tok.Ended(false)
	tok.Accepted()
	data := m.ToJSON()
	var got map[string]int64
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("ToJSON not valid JSON: %v (%s)", err, data)
	}
	if got["total_rips"] != 1 {
		t.Errorf("total_rips = %d, want 1", got["total_rips"])
	}
}
