// Package metrics owns the rip bookkeeping: the counters /api/metrics
// serves. The counting policy — when a rip counts as total, failed,
// successful, active — is the module's implementation, driven through a
// small verb interface; callers never touch a counter directly.
package metrics

import (
	"encoding/json"
	"sync/atomic"
)

// Metrics holds the rip counters. The zero value is ready to use.
type Metrics struct {
	totalRips      atomic.Int64
	successfulRips atomic.Int64
	failedRips     atomic.Int64
	activeRips     atomic.Int64
}

// RipStarted marks a rip as running: active_rips goes up and the returned
// token carries the rest of the rip's bookkeeping. The pipeline calls
// Ended once the rip process has ended — with the outcome as then known —
// and Accepted when the completion bookkeeping reached the success branch.
func (m *Metrics) RipStarted() *RipCounter {
	m.activeRips.Add(1)
	return &RipCounter{m: m}
}

// RipCounter completes one rip's bookkeeping. The counting policy lives
// here, not at the call sites: a rip that ended counts in total_rips
// whatever the outcome — failed, cancelled, or a success whose queued
// accept was later blocked — but only a failed rip counts in failed_rips,
// and only the success branch counts in successful_rips.
type RipCounter struct {
	m *Metrics
}

// Ended records the rip process ending. failed marks the failed outcome
// (a cancelled rip is not failed); the rip leaves active_rips either way.
func (t *RipCounter) Ended(failed bool) {
	t.m.activeRips.Add(-1)
	t.m.totalRips.Add(1)
	if failed {
		t.m.failedRips.Add(1)
	}
}

// Accepted records the rip's completion bookkeeping reaching the success
// branch. A rip whose queued accept was blocked never gets here, so it
// counts in total_rips only.
func (t *RipCounter) Accepted() {
	t.m.successfulRips.Add(1)
}

// Snapshot returns a JSON-serializable snapshot of current metrics.
func (m *Metrics) Snapshot() map[string]int64 {
	return map[string]int64{
		"total_rips":      m.totalRips.Load(),
		"successful_rips": m.successfulRips.Load(),
		"failed_rips":     m.failedRips.Load(),
		"active_rips":     m.activeRips.Load(),
	}
}

// ToJSON returns the metrics as JSON bytes.
func (m *Metrics) ToJSON() []byte {
	data, err := json.Marshal(m.Snapshot())
	if err != nil {
		return []byte("{}")
	}
	return data
}
