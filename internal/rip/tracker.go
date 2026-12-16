package rip

import (
	"time"

	"riply/internal/logger"
)

// tracker.go holds ripTracker — the one home for the progress-estimation
// state of a running rip: the byte-driven percent with its PRGV fallback
// ladder, the never-regresses clamp, the ~30s speed window, the phase
// labels and the per-title save position. Lines in, progress out; the Rip
// goroutine is plumbing (process lifecycle, raw capture, output-dir
// stats, channel writes) and tests drive this state deterministically
// with an injected clock and no filesystem.

// ripTracker is created per Rip call and is not safe for concurrent use —
// the goroutine that owns it is its only writer.
type ripTracker struct {
	estTotal int64 // effective byte total; 0 disables the byte ladder

	currentPhase string
	rippingPhase RipPhase
	// phaseStart is when the current RipPhase began (stamped at the first
	// emit after a phase switch, reset when "saving" arrives). Its unix
	// value travels on every Progress so the stage line's elapsed readout
	// survives a page reload (ADR-0023).
	phaseStart time.Time

	prgvFrac        float64
	havePRGV        bool
	announcedTitles int
	lastEmittedPct  float64
	prgvLogged      bool

	totalTitles  int
	savedTitles  int
	failedTitles int
	savedIdx     int
	savedTotal   int

	// Speed readout: sample the write rate every 5s and average the last
	// 6 samples (~30s window) so the UI's MB/s and ETA don't jitter with
	// per-second disk speed fluctuation.
	speedSamples     [6]float64
	speedSampleCount int
	speedSampleIdx   int
	lastSampleTime   time.Time
	lastSampleSize   int64
}

// newTracker returns a tracker for one rip with the given effective byte
// total (0 = unknown, falls back to the PRGV ladder).
func newTracker(estTotal int64) *ripTracker {
	return &ripTracker{
		estTotal:     estTotal,
		rippingPhase: RipAnalyzing,
	}
}

// onEvent ingests one parsed robot event and reports whether an emit is
// due right after it. Unrecognized statuses are never an emit.
func (t *ripTracker) onEvent(p *robotEvent) bool {
	switch p.status {
	case "phase":
		t.currentPhase = p.phase
		logger.Info("MakeMKV phase", "phase", t.currentPhase)
		return true
	case "subphase":
		if p.phase == "" {
			return false
		}
		t.currentPhase = p.phase
		return true
	case "prgv":
		t.prgvFrac = p.percent / 100
		t.havePRGV = true
		if !t.prgvLogged {
			logger.Info("MakeMKV progress stream", "current", p.current, "max", p.max, "percent", int(p.percent))
			t.prgvLogged = true
		}
		return true
	case "saving":
		t.totalTitles = p.title
		t.announcedTitles = p.title
		t.rippingPhase = RipSaving
		t.phaseStart = time.Time{} // restamped at the next emit: the elapsed readout restarts with the phase
		logger.Info("Saving titles", "count", t.totalTitles)
		return true
	case "save_result":
		t.savedTitles, t.failedTitles = p.saved, p.failed
		logger.Info("Save result", "saved", t.savedTitles, "failed", t.failedTitles)
		return true
	case "title_saved":
		if p.titleIndex > 0 {
			t.savedIdx = p.titleIndex
		} else {
			t.savedIdx++
		}
		if p.titleTotal > 0 {
			t.savedTotal = p.titleTotal
		} else if t.totalTitles > 0 {
			t.savedTotal = t.totalTitles
		}
		logger.Info("Title saved", "index", t.savedIdx, "total", t.savedTotal)
		return true
	}
	return false
}

// saveResult reports the saved/failed title counts the exit path uses for
// its terminal messages.
func (t *ripTracker) saveResult() (saved, failed int) {
	return t.savedTitles, t.failedTitles
}

// sample computes the next "ripping" progress to publish. count/bytes come
// from a scan of the output directory; now drives the speed window. The
// percent is byte-driven when an estimate exists, then falls back through
// the PRGV ladder — never above 99, never below the previously emitted
// percent (progress never regresses).
func (t *ripTracker) sample(now time.Time, count int, bytes int64) Progress {
	var pct float64
	if t.estTotal > 0 {
		pct = 100.0 * float64(bytes) / float64(t.estTotal)
	} else if t.havePRGV && t.announcedTitles > 0 {
		pct = 99 * float64(count+int(t.prgvFrac)) / float64(t.announcedTitles)
	} else if t.havePRGV {
		pct = 99 * t.prgvFrac
	} else if t.announcedTitles > 0 {
		pct = 99 * float64(count) / float64(t.announcedTitles)
	}
	if pct < 0 {
		pct = 0
	}
	if pct > 99 {
		pct = 99
	}
	if pct < t.lastEmittedPct {
		pct = t.lastEmittedPct
	}
	t.lastEmittedPct = pct

	var speed float64
	if t.lastSampleTime.IsZero() {
		t.lastSampleTime = now
		t.lastSampleSize = bytes
	} else if now.Sub(t.lastSampleTime) >= 5*time.Second {
		dt := now.Sub(t.lastSampleTime).Seconds()
		rate := float64(bytes-t.lastSampleSize) / 1024 / 1024 / dt
		if rate < 0 {
			rate = 0
		}
		t.speedSamples[t.speedSampleIdx] = rate
		t.speedSampleIdx = (t.speedSampleIdx + 1) % 6
		if t.speedSampleCount < 6 {
			t.speedSampleCount++
		}
		t.lastSampleTime = now
		t.lastSampleSize = bytes
	}
	if t.speedSampleCount > 0 {
		sum := 0.0
		for i := range t.speedSampleCount {
			sum += t.speedSamples[i]
		}
		speed = sum / float64(t.speedSampleCount)
	}

	if t.phaseStart.IsZero() {
		t.phaseStart = now
	}
	logger.Debug("emit", "bytes", bytes, "est_total", t.estTotal, "pct", pct, "speed", speed)
	return Progress{
		Title:          count,
		Percent:        pct,
		SpeedMBPS:      speed,
		TotalBytes:     bytes,
		EstimatedTotal: t.estTotal,
		Phase:          t.currentPhase,
		RipPhase:       t.rippingPhase,
		PhaseStarted:   t.phaseStart.Unix(),
		TitleIndex:     t.savedIdx,
		TitleTotal:     t.savedTotal,
	}
}
