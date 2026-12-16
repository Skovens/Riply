package rip

import (
	"testing"
	"testing/synctest"
	"time"
)

// The ladder's tiers, in order: byte estimate, PRGV×titles, PRGV, title count.
func TestSamplePercentLadder(t *testing.T) {
	const mb = 1024 * 1024

	t.Run("byte estimate dominates", func(t *testing.T) {
		tr := newTracker(100 * mb) // est_total = 100 MB
		p := tr.sample(time.Now(), 1, 50*mb)
		if p.Percent != 50.0 {
			t.Errorf("percent = %.1f, want 50.0", p.Percent)
		}
		if p.EstimatedTotal != 100*mb || p.TotalBytes != 50*mb || p.Title != 1 {
			t.Errorf("payload = %+v", p)
		}
	})

	t.Run("PRGV and titles fallback", func(t *testing.T) {
		tr := newTracker(0)
		tr.onEvent(&robotEvent{status: "prgv", percent: 50}) // half through title 2 of 5
		tr.onEvent(&robotEvent{status: "saving", title: 5})
		p := tr.sample(time.Now(), 1, 0)
		// The partial title counts as zero (int(frac) truncates) — the
		// ladder never credits a half-written file.
		if p.Percent != 99*1.0/5 {
			t.Errorf("percent = %.2f, want %.2f", p.Percent, 99*1.0/5)
		}
	})

	t.Run("PRGV without announced titles", func(t *testing.T) {
		tr := newTracker(0)
		tr.onEvent(&robotEvent{status: "prgv", percent: 40})
		if p := tr.sample(time.Now(), 0, 0); p.Percent != 99*0.4 {
			t.Errorf("percent = %.2f, want %.2f", p.Percent, 99*0.4)
		}
	})

	t.Run("title count only", func(t *testing.T) {
		tr := newTracker(0)
		tr.onEvent(&robotEvent{status: "saving", title: 4})
		if p := tr.sample(time.Now(), 2, 0); p.Percent != 99*2.0/4 {
			t.Errorf("percent = %.2f, want %.2f", p.Percent, 99*2.0/4)
		}
	})

	t.Run("nothing known floors at zero", func(t *testing.T) {
		tr := newTracker(0)
		if p := tr.sample(time.Now(), 0, 0); p.Percent != 0 {
			t.Errorf("percent = %.2f, want 0", p.Percent)
		}
	})
}

// Progress never regresses and never exceeds 99 until completion.
func TestSampleClampsAndRegression(t *testing.T) {
	const mb = 1024 * 1024

	t.Run("cap at 99", func(t *testing.T) {
		tr := newTracker(10 * mb)
		if p := tr.sample(time.Now(), 5, 20*mb); p.Percent != 99 {
			t.Errorf("percent = %.1f, want 99", p.Percent)
		}
	})

	t.Run("no regression on a shrinking scan", func(t *testing.T) {
		// mkvStats can report fewer bytes mid-file; the emitted percent must
		// hold at the previous value instead of jumping backwards.
		tr := newTracker(100 * mb)
		if p := tr.sample(time.Now(), 1, 60*mb); p.Percent != 60 {
			t.Fatalf("percent = %.1f, want 60", p.Percent)
		}
		if p := tr.sample(time.Now(), 1, 20*mb); p.Percent != 60 {
			t.Errorf("percent regressed to %.1f, want 60", p.Percent)
		}
	})
}

// The speed window: first sample initializes only; a rate appears at the
// next 5s boundary and averages over the window.
func TestSampleSpeedWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const mb = 1024 * 1024
		tr := newTracker(0)
		base := time.Now()

		p := tr.sample(base, 0, 0)
		if p.SpeedMBPS != 0 {
			t.Errorf("first sample speed = %.2f, want 0 (initializing)", p.SpeedMBPS)
		}

		// +5s: 10 MB written → 2 MB/s.
		p = tr.sample(base.Add(5*time.Second), 1, 10*mb)
		if p.SpeedMBPS != 2.0 {
			t.Errorf("speed = %.2f, want 2.0", p.SpeedMBPS)
		}

		// +10s: another 20 MB in that window → 4 MB/s; average of [2,4] = 3.
		p = tr.sample(base.Add(10*time.Second), 1, 30*mb)
		if p.SpeedMBPS != 3.0 {
			t.Errorf("speed = %.2f, want 3.0 (window average)", p.SpeedMBPS)
		}

		// A fast second-boundary tick inside the window must not take a new
		// rate sample (or the readout would jitter).
		p = tr.sample(base.Add(11*time.Second), 1, 31*mb)
		if p.SpeedMBPS != 3.0 {
			t.Errorf("speed = %.2f, want 3.0 (unchanged between samples)", p.SpeedMBPS)
		}
	})
}

// Per-event emit dues and state updates (N3 save position).
func TestOnEventEmitsAndState(t *testing.T) {
	t.Run("phases and prgv emit; titles do not", func(t *testing.T) {
		tr := newTracker(0)
		for _, p := range []*robotEvent{
			{status: "phase", phase: "scanning"},
			{status: "subphase", phase: "reading"},
			{status: "prgv", percent: 10},
			{status: "saving", title: 3},
			{status: "save_result", saved: 3, failed: 0},
			{status: "title_saved", titleIndex: 1, titleTotal: 3},
		} {
			if !tr.onEvent(p) {
				t.Errorf("onEvent(%s) = false, want emit due", p.status)
			}
		}
		if tr.onEvent(&robotEvent{status: "title_added", title: 4}) {
			t.Error("title_added must not emit")
		}
		if tr.onEvent(&robotEvent{status: "subphase", phase: ""}) {
			t.Error("empty subphase must not emit")
		}
	})

	t.Run("rippingPhase flips on saving", func(t *testing.T) {
		tr := newTracker(0)
		if p := tr.sample(time.Now(), 0, 0); p.RipPhase != RipAnalyzing {
			t.Errorf("RipPhase = %q, want %q", p.RipPhase, RipAnalyzing)
		}
		tr.onEvent(&robotEvent{status: "saving", title: 2})
		if p := tr.sample(time.Now(), 0, 0); p.RipPhase != RipSaving {
			t.Errorf("RipPhase = %q, want %q", p.RipPhase, RipSaving)
		}
	})

	// The phase start stamps at the first emit of a phase, stays put within
	// it and restarts when saving arrives (ADR-0023's elapsed readout).
	t.Run("phaseStarted stamps and restarts", func(t *testing.T) {
		tr := newTracker(0)
		base := time.Unix(1000, 0)
		if p := tr.sample(base, 0, 0); p.PhaseStarted != base.Unix() {
			t.Errorf("PhaseStarted = %d, want %d", p.PhaseStarted, base.Unix())
		}
		if p := tr.sample(base.Add(30*time.Second), 0, 0); p.PhaseStarted != base.Unix() {
			t.Errorf("PhaseStarted within phase = %d, want %d", p.PhaseStarted, base.Unix())
		}
		tr.onEvent(&robotEvent{status: "saving", title: 2})
		saveStart := base.Add(60 * time.Second)
		if p := tr.sample(saveStart, 1, 100); p.PhaseStarted != saveStart.Unix() {
			t.Errorf("PhaseStarted after saving = %d, want %d", p.PhaseStarted, saveStart.Unix())
		}
		if p := tr.sample(saveStart.Add(10*time.Second), 1, 200); p.PhaseStarted != saveStart.Unix() {
			t.Errorf("PhaseStarted within saving = %d, want %d", p.PhaseStarted, saveStart.Unix())
		}
	})

	t.Run("save position from explicit index then fallback", func(t *testing.T) {
		tr := newTracker(0)
		tr.onEvent(&robotEvent{status: "saving", title: 5})
		tr.onEvent(&robotEvent{status: "title_saved", titleIndex: 2, titleTotal: 5})
		if p := tr.sample(time.Now(), 0, 0); p.TitleIndex != 2 || p.TitleTotal != 5 {
			t.Errorf("position = %d of %d, want 2 of 5", p.TitleIndex, p.TitleTotal)
		}
		// A 5017 line without trailing numbers: index counts up, total
		// comes from the announced count.
		tr.onEvent(&robotEvent{status: "title_saved"})
		if p := tr.sample(time.Now(), 0, 0); p.TitleIndex != 3 || p.TitleTotal != 5 {
			t.Errorf("position = %d of %d, want 3 of 5", p.TitleIndex, p.TitleTotal)
		}
	})

	t.Run("saveResult getter", func(t *testing.T) {
		tr := newTracker(0)
		tr.onEvent(&robotEvent{status: "save_result", saved: 4, failed: 1})
		if saved, failed := tr.saveResult(); saved != 4 || failed != 1 {
			t.Errorf("saveResult = %d/%d, want 4/1", saved, failed)
		}
	})
}
