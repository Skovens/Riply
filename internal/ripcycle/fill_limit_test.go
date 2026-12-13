package ripcycle

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"riply/internal/move"
)

func TestOverLimit(t *testing.T) {
	cases := []struct {
		used, need, total uint64
		limit             int
		want              bool
	}{
		{0, 0, 1000, 80, false},     // nothing used
		{700, 0, 1000, 80, false},   // at 70%
		{700, 100, 1000, 80, false}, // exactly 80%: not over
		{700, 101, 1000, 80, true},  // 80.1%: over
		{0, 801, 1000, 80, true},    // need alone pushes over
		{900, 500, 1000, 80, true},  // far over
		{999, 999, 1000, 0, false},  // 0 disables
		{999, 999, 1000, -5, false}, // negative disables
		{0, 0, 0, 80, false},        // unknown total: never block
		{999, 999, 1000, 100, true}, // 199% even vs 100
	}
	for i, c := range cases {
		if got := move.OverLimit(c.used, c.need, c.total, c.limit); got != c.want {
			t.Errorf("case %d: OverLimit(%d,%d,%d,%d) = %v, want %v", i, c.used, c.need, c.total, c.limit, got, c.want)
		}
	}
}

// TestTempFillLimitBlocksRip: usage above the limit must block startRipForPath
// with an explanatory error and publish rip_failed — and never register a session.
func TestTempFillLimitBlocksRip(t *testing.T) {
	tc := newTestCycle(t, &instantRipper{outName: "movie.mkv"})
	tc.cycle.diskUsageFn = func(string) (uint64, uint64, error) {
		return 1000, 100, nil // 90% used
	}
	tc.cfgSnap.TempFillLimit = 80
	tc.scanner.CommitReady("/dev/sr0", "DISC", tc.scanner.InsertGeneration("/dev/sr0"))

	sub := tc.cycle.sse.Subscribe()
	defer tc.cycle.sse.Unsubscribe(sub)

	if _, err := tc.cycle.startRipForPath("/dev/sr0"); err == nil {
		t.Fatal("rip started although temp fill limit exceeded, want block")
	} else if !strings.Contains(err.Error(), "fill limit") {
		t.Errorf("error = %v, want fill-limit explanation", err)
	}

	select {
	case ev := <-sub.Chan():
		if ev.Type != "rip_failed" {
			t.Fatalf("event type = %q, want rip_failed", ev.Type)
		}
		if !strings.Contains(ev.Message, "fill limit") {
			t.Errorf("message = %q, want fill-limit wording", ev.Message)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no rip_failed event published")
	}

	if err := assertRipCount(tc.cycle, 0); err != nil {
		t.Errorf("%v (blocked rip must not register)", err)
	}
}

// TestTempFillLimitZeroDisables: limit 0 must never block, whatever usage says.
func TestTempFillLimitZeroDisables(t *testing.T) {
	tc := newTestCycle(t, &instantRipper{outName: "movie.mkv"})
	tc.cycle.diskUsageFn = func(string) (uint64, uint64, error) {
		return 1000, 1, nil // 99.9% used
	}
	tc.cfgSnap.TempFillLimit = 0
	tc.scanner.CommitReady("/dev/sr0", "DISC", tc.scanner.InsertGeneration("/dev/sr0"))

	if _, err := tc.cycle.startRipForPath("/dev/sr0"); err != nil {
		t.Fatalf("rip blocked despite disabled check: %v", err)
	}
	if err := waitRipsIdle(tc.cycle, 5*time.Second); err != nil { // goroutine must finish before TempDir cleanup
		t.Fatal(err)
	}
}

// TestMoveFillLimitBlocksAccept: an over-limit destination must reject the
// move with the fill-limit error and publish rip_failed.
func TestMoveFillLimitBlocksAccept(t *testing.T) {
	tc := newTestCycle(t, &instantRipper{outName: "movie.mkv"})
	tc.cycle.diskUsageFn = func(string) (uint64, uint64, error) {
		return 1000, 50, nil // 95% used
	}
	tc.cycle.dirSizeFn = func(string) (uint64, error) {
		return 100, nil // would push to 105%
	}
	tc.cfgSnap.MoveFillLimit = 95

	if err := tc.cycle.checkMoveFillLimit("/dev/sr0", tc.moviesDir, tc.tempDir); err == nil {
		t.Fatal("move not blocked although destination fill limit exceeded")
	}
}

// TestFillLimitUnknownUsageProceeds: an unavailable usage query must never
// block (unknown ≠ full).
func TestFillLimitUnknownUsageProceeds(t *testing.T) {
	tc := newTestCycle(t, &instantRipper{outName: "movie.mkv"})
	tc.cycle.diskUsageFn = func(string) (uint64, uint64, error) {
		return 0, 0, fmt.Errorf("statfs unavailable")
	}
	tc.cfgSnap.TempFillLimit = 80
	tc.scanner.CommitReady("/dev/sr0", "DISC", tc.scanner.InsertGeneration("/dev/sr0"))

	if _, err := tc.cycle.startRipForPath("/dev/sr0"); err != nil {
		t.Fatalf("rip blocked on unknown usage: %v", err)
	}
	if err := waitRipsIdle(tc.cycle, 5*time.Second); err != nil { // goroutine must finish before TempDir cleanup
		t.Fatal(err)
	}
}

// The shutdown wait must not hang on a blocked rip: the WaitGroup count is
// added only after every early return, so a fill-limit block never registers.
func TestBlockedRipNeverRegistersWithShutdown(t *testing.T) {
	tc := newTestCycle(t, &instantRipper{outName: "movie.mkv"})
	tc.cycle.diskUsageFn = func(string) (uint64, uint64, error) {
		return 1000, 100, nil // 90% used
	}
	tc.cfgSnap.TempFillLimit = 80
	tc.scanner.CommitReady("/dev/sr0", "DISC", tc.scanner.InsertGeneration("/dev/sr0"))

	if _, err := tc.cycle.startRipForPath("/dev/sr0"); err == nil {
		t.Fatal("expected fill-limit block")
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := tc.cycle.Shutdown(shutdownCtx); err != nil {
		t.Fatalf("shutdown blocked on a rip that never registered: %v", err)
	}
}
