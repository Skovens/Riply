package move

import (
	"context"
	"time"
)

// Progress is one report from a running Transfer: cumulative bytes and,
// when computable between reports, the transfer speed.
type Progress struct {
	Done      int64
	Total     int64
	SpeedMBPS float64
}

// Publisher receives a running Transfer's publications. The event type is
// the caller's wire vocabulary ("transfer_progress"); the Transfer module
// owns only what a Transfer owns: the byte totals, the per-MiB cadence,
// and the speed computed between reports.
type Publisher func(eventType string, p Progress)

// Transfer is one running Transfer: the cancel identity, the byte
// bookkeeping, and the progress publication. Created with StartTransfer;
// the move verbs read it from Options.Transfer. The zero state is "no
// Transfer in flight": Options with a nil Transfer move with no cancel
// checks and no reports.
type Transfer struct {
	ctx    context.Context
	cancel context.CancelFunc
	pub    Publisher

	// total/done are the staged byte totals; done is advanced by the
	// mover (one goroutine), so the bookkeeping needs no lock.
	total      int64
	done       int64
	lastReport int64

	// lastSent/lastBytes are the speed-computation window between reports.
	lastSent  time.Time
	lastBytes int64
}

// StartTransfer opens a Transfer. publish may be nil (no publication);
// ctx is the long-lived server context — Cancel closes Done, and the
// mover's next cancel check stops the copy, removes what the move
// created, and returns ErrCanceled.
func StartTransfer(ctx context.Context, publish Publisher) *Transfer {
	tctx, cancel := context.WithCancel(ctx)
	return &Transfer{ctx: tctx, cancel: cancel, pub: publish, lastSent: time.Now()}
}

// Done closes when the Transfer is canceled.
func (t *Transfer) Done() <-chan struct{} { return t.ctx.Done() }

// Cancel requests cancellation. It is safe from any goroutine and safe on
// a Transfer that already ended.
func (t *Transfer) Cancel() { t.cancel() }

// canceled reports whether the Transfer has been canceled.
func (t *Transfer) canceled() bool {
	select {
	case <-t.ctx.Done():
		return true
	default:
		return false
	}
}

// report emits cumulative progress at most once per MiB and always at the
// end of a file, with the speed computed between reports.
func (t *Transfer) report() {
	if t.pub == nil || t.total == 0 {
		return
	}
	if t.done >= t.total || t.done-t.lastReport >= 1<<20 {
		p := Progress{Done: t.done, Total: t.total}
		if elapsed := time.Since(t.lastSent); elapsed > 0 && t.done > t.lastBytes {
			p.SpeedMBPS = float64(t.done-t.lastBytes) / 1e6 / elapsed.Seconds()
		}
		t.lastSent = time.Now()
		t.lastBytes = t.done
		t.pub("transfer_progress", p)
		t.lastReport = t.done
	}
}
