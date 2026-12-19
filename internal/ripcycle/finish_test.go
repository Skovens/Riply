package ripcycle

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"riply/internal/drive"
	"riply/internal/naming"
	"riply/internal/ripressession"
	"riply/internal/sse"
)

// recordingEjector is the order pin's seam: Eject records the events the
// SSE subscriber had already received before the call — publish order is
// delivery order on the buffered subscriber channel, so the log is the
// choreography's sequence.
type recordingEjector struct {
	instantRipper
	mu  sync.Mutex
	log []string
	sub *sse.Subscriber
}

func (r *recordingEjector) Eject(ctx context.Context, path string) error {
	r.mu.Lock()
	for {
		select {
		case ev := <-r.sub.Chan():
			r.log = append(r.log, "sse:"+ev.Type)
			continue
		default:
		}
		break
	}
	r.log = append(r.log, "eject:"+path)
	r.mu.Unlock()
	return r.instantRipper.Eject(ctx, path)
}

func (r *recordingEjector) calls() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.log...)
}

// subscriber drains the cycle's SSE events into a slice.
func subscriber(t *testing.T, tc *testCycle) *sse.Subscriber {
	t.Helper()
	return tc.cycle.sse.Subscribe()
}

// finishEnded seeds a complete session carrying a queued accept (the match
// the pop adopts) and an MKV in the rip dir, then calls finishRip directly.
func finishEnded(t *testing.T, ejector *recordingEjector) (*testCycle, *ripressession.Session) {
	t.Helper()
	tc := newTestCycle(t, ejector)
	ejector.sub = subscriber(t, tc)
	tc.scanner.CommitReady("/dev/sr0", "Inception", tc.scanner.InsertGeneration("/dev/sr0"))

	outDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(outDir, "movie.mkv"), []byte("mkv"), 0o644); err != nil {
		t.Fatal(err)
	}
	match := naming.Result{Title: "Inception", Year: 2010}
	sess, _ := tc.cycle.session(tc.seedSession(t, 1, "/dev/sr0", "Inception", outDir, func(s *ripressession.Session) {
		s.SetMatch(&match)
		s.QueueRequest(&ripressession.QueuedRequest{Match: &match})
		s.MarkComplete()
	}))

	ejector.instantRipper = instantRipper{outName: "movie.mkv"}
	tc.cycle.finishRip(sess, "/dev/sr0", outDir, "Inception",
		ripOutcome{kind: ripEnded, stats: mkvStats{guess: "movie", medianMB: 4000}}, tc.cycle.metrics.RipStarted())
	return tc, sess
}

// TestFinishRipEnded pins the ended choreography's order (ADR-0028): the
// drive transition and rip_complete land before the auto-eject, and the
// queued accept executes afterwards — the session ends accepted.
func TestFinishRipEnded(t *testing.T) {
	ejector := &recordingEjector{}
	tc, sess := finishEnded(t, ejector)

	// Stage one ran synchronously: the queued accept executes in stage
	// two, so the session reaches accepted.
	if err := waitState(tc.cycle, sess.ID, func(st string) bool { return st == string(ripressession.StateAccepted) }, 5*time.Second); err != nil {
		t.Fatalf("queued accept never executed: %v", err)
	}
	if err := waitRipsIdle(tc.cycle, 5*time.Second); err != nil {
		t.Fatal(err)
	}

	// The eject hook fired after rip_complete was published.
	calls := ejector.calls()
	if len(calls) != 2 || calls[0] != "sse:rip_complete" || calls[1] != "eject:/dev/sr0" {
		t.Fatalf("choreography order = %v, want [sse:rip_complete eject:/dev/sr0]", calls)
	}
}

// TestFinishRipFailed pins the failed outcome: the drive parks in error,
// rip_failed publishes to main (the ADR-0023 terminal-event rule), and no
// eject fires.
func TestFinishRipFailed(t *testing.T) {
	ejector := &recordingEjector{instantRipper: instantRipper{outName: "movie.mkv"}}
	tc := newTestCycle(t, ejector)
	sub := subscriber(t, tc)
	tc.scanner.CommitReady("/dev/sr0", "Inception", tc.scanner.InsertGeneration("/dev/sr0"))

	outDir := t.TempDir()
	sess, _ := tc.cycle.session(tc.seedSession(t, 1, "/dev/sr0", "Inception", outDir, func(s *ripressession.Session) {
		s.MarkError("disc read error")
	}))

	tc.cycle.finishRip(sess, "/dev/sr0", outDir, "Inception",
		ripOutcome{kind: ripFailed, err: errors.New("disc read error")}, tc.cycle.metrics.RipStarted())

	if snap := sess.Snapshot(); snap.State != ripressession.StateError {
		t.Fatalf("state = %q, want error", snap.State)
	}
	if d, ok := tc.scanner.Snapshot("/dev/sr0"); !ok || d.State != drive.StateError {
		t.Fatalf("drive = %v, %v; want error", d, ok)
	}
	ev := <-sub.Chan()
	if ev.Type != "rip_failed" || len(ev.Views) != 1 || ev.Views[0] != "main" {
		t.Fatalf("event = %+v, want rip_failed published to main", ev)
	}
	if calls := ejector.calls(); len(calls) != 0 {
		t.Fatalf("failed rip ejected: %v", calls)
	}
}

// TestFinishRipCanceled pins the canceled outcome: the partial rip dir is
// removed, rip_cancelled publishes, no rip_complete, no queued accept and
// no eject.
func TestFinishRipCanceled(t *testing.T) {
	ejector := &recordingEjector{instantRipper: instantRipper{outName: "movie.mkv"}}
	tc := newTestCycle(t, ejector)
	sub := subscriber(t, tc)
	tc.scanner.CommitReady("/dev/sr0", "Inception", tc.scanner.InsertGeneration("/dev/sr0"))

	outDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(outDir, "partial.mkv"), []byte("mkv"), 0o644); err != nil {
		t.Fatal(err)
	}
	match := naming.Result{Title: "Inception", Year: 2010}
	sess, _ := tc.cycle.session(tc.seedSession(t, 1, "/dev/sr0", "Inception", outDir, func(s *ripressession.Session) {
		s.SetMatch(&match)
		s.QueueRequest(&ripressession.QueuedRequest{Match: &match})
		s.MarkCancelled()
	}))

	tc.cycle.finishRip(sess, "/dev/sr0", outDir, "Inception",
		ripOutcome{kind: ripCanceled}, tc.cycle.metrics.RipStarted())

	if _, err := os.Stat(outDir); !os.IsNotExist(err) {
		t.Fatalf("cancelled rip dir survived: %v", err)
	}
	if snap := sess.Snapshot(); snap.State != ripressession.StateCancelled {
		t.Fatalf("state = %q, want cancelled", snap.State)
	}
	if _, ok, _ := sess.TakeQueuedRequest(); ok {
		t.Fatal("cancelled rip still carries its queued accept")
	}
	if d, ok := tc.scanner.Snapshot("/dev/sr0"); !ok || d.State != drive.StateReady {
		t.Fatalf("drive = %v, %v; want ready", d, ok)
	}
	ev := <-sub.Chan()
	if ev.Type != "rip_cancelled" {
		t.Fatalf("event = %+v, want rip_cancelled", ev)
	}
	select {
	case other := <-sub.Chan():
		t.Fatalf("extra event %q — canceled must not publish rip_complete", other.Type)
	default:
	}
	if calls := ejector.calls(); len(calls) != 0 {
		t.Fatalf("canceled rip ejected: %v", calls)
	}
}
