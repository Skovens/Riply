package rip

import (
	"sync"
	"time"

	"riply/internal/logger"
)

// MakeMKV activity (GLOSSARY.md): the liveness state of one info-class
// makemkvcon invocation, published while it runs and rendered on the drive
// card. The tracker is the one home for "what is makemkvcon doing": it
// observes the info-class runs (the drive enumeration, the wait behind
// another drive's info run) and answers both "what is live right now"
// (Snapshot — the View's seed) and "what changed" (Updates — the patch
// feed). The availability probe and rip invocations never appear here:
// probes are not attributable to a disc, and the running rip has the
// richer Rip-phase channel (ADR-0023), which this deliberately does not
// re-cover. Raw makemkvcon text stays out — that lives in the logs and
// RIPLY_MAKEMKV_LOG.
//
// Closed vocabulary, server-declared: State ∈ {reading, waiting}, Detail
// names what the run is, StartedAt is when it began (the renderer ages the
// elapsed from it — the ADR-0023 rule), and Holder names the drive whose
// run holds the single-instance info resource (ADR-0018) when waiting.
type Activity struct {
	State     string `json:"state"`            // reading | waiting
	Detail    string `json:"detail,omitempty"` // asking_makemkv | waiting_info
	StartedAt int64  `json:"started_at"`       // unix seconds when the run began
	Holder    string `json:"holder,omitempty"` // waiting only: the holding drive's path
}

// Activity states.
const (
	ActivityReading = "reading"
	ActivityWaiting = "waiting"
)

// Activity detail. The waiting detail is the existing DetailWaitingInfo
// (makemkv.go) — the same fact the rip's Preparing stage names.
const DetailAskingMakeMKV = "asking_makemkv"

// ActivityTracker is what consumers of the MakeMKV activity see: the
// current activity per drive path (the View's seed, snapshot-carried like
// the rip progress, ADR-0023) and the live patch feed. The feed is
// best-effort: sends are non-blocking and drop when the consumer lags,
// because the snapshot is the source of truth — a dropped update costs at
// most one heartbeat of stale display, never state.
type ActivityTracker interface {
	// Snapshot returns the live activity per device path; a drive with no
	// active run is absent, so the card's line clears on the next read.
	Snapshot() map[string]Activity
	// Updates streams patches as they happen: an activity appearing,
	// changing (a wait turning into the run, a heartbeat re-aging it), or
	// ending (Activity nil). The channel never closes; consumers stop via
	// their own context.
	Updates() <-chan Update
}

// Update is one activity patch for one drive. Activity nil means the run
// ended: the card's activity line clears.
type Update struct {
	Drive    string
	Activity *Activity
}

// activityHeartbeat is how often an active run re-publishes itself so the
// elapsed time keeps ticking without a timer in the frontend Store. Var so
// tests can shrink it.
var activityHeartbeat = 5 * time.Second

// activityWaitVisible is the queue wait a card must exceed before it is
// worth showing: sub-250ms waits are never visible, so a run that acquires
// the info resource instantly never flickers waiting. Var so tests can
// shrink it.
var activityWaitVisible = 250 * time.Millisecond

// activityRun is one drive's tracked invocation. All fields are immutable
// after Start except the tracker-mutated stop channel.
type activityRun struct {
	drive   string
	detail  string
	started time.Time
	stop    chan struct{} // closed by End to stop the heartbeat goroutine
}

// activityTracker implements ActivityTracker. It is created with the
// Ripper/DiscResolver pair and shared by both (construction-paired on one
// runner, like the resolver).
type activityTracker struct {
	mu      sync.Mutex
	active  map[string]*activityRun // drive path → the latest run for that drive
	states  map[*activityRun]Activity
	holder  *activityRun // the run currently holding the info resource
	updates chan Update
	now     func() time.Time // var for tests
}

func newActivityTracker() *activityTracker {
	return &activityTracker{
		active:  make(map[string]*activityRun),
		states:  make(map[*activityRun]Activity),
		updates: make(chan Update, 64),
		now:     time.Now,
	}
}

// Start registers a drive's info-class run as reading. The run must be
// finished with End (the resolver methods defer it). A second run for the
// same drive supersedes the first in the snapshot, and the first's End
// leaves the second alone.
func (t *activityTracker) Start(drive, detail string) *activityRun {
	run := &activityRun{drive: drive, detail: detail, started: t.now(), stop: make(chan struct{})}
	a := Activity{State: ActivityReading, Detail: detail, StartedAt: run.started.Unix()}
	t.mu.Lock()
	t.active[drive] = run
	t.states[run] = a
	t.mu.Unlock()
	logger.Info("MakeMKV activity started", "drive", drive, "detail", detail)
	t.push(drive, &a)
	t.keepAlive(run)
	return run
}

// Wait marks the run waiting: it queued behind another drive's info run
// (ADR-0018), and the holder identity names whose. A sub-threshold wait is
// never shown.
func (t *activityTracker) Wait(run *activityRun) {
	elapsed := time.Since(run.started)
	if elapsed < activityWaitVisible {
		return
	}
	t.mu.Lock()
	holder := ""
	if t.holder != nil && t.holder != run {
		holder = t.holder.drive
	}
	a := Activity{State: ActivityWaiting, Detail: DetailWaitingInfo, StartedAt: run.started.Unix(), Holder: holder}
	t.states[run] = a
	t.mu.Unlock()
	logger.Info("MakeMKV activity waiting", "drive", run.drive, "holder", holder, "waited_ms", elapsed.Milliseconds())
	t.push(run.drive, &a)
}

// Acquire marks the run as holding the info resource, so later waiters
// name this run as their holder — whether or not the run itself ever
// visibly waited (the first run acquires instantly). A patch is published
// only when the run's own state changed (a visible wait turning into the
// run); an instant acquire changes nothing on the card.
func (t *activityTracker) Acquire(run *activityRun) {
	t.mu.Lock()
	a, ok := t.states[run]
	if !ok {
		t.mu.Unlock()
		return
	}
	changed := a.State == ActivityWaiting
	if changed {
		a.State = ActivityReading
		a.Holder = ""
		t.states[run] = a
	}
	t.holder = run
	held := a
	t.mu.Unlock()
	if changed {
		logger.Info("MakeMKV activity acquired", "drive", run.drive)
		t.push(run.drive, &held)
	}
}

// Release clears the run's hold on the info resource.
func (t *activityTracker) Release(run *activityRun) {
	t.mu.Lock()
	if t.holder == run {
		t.holder = nil
	}
	t.mu.Unlock()
}

// End ends the run: the snapshot drops it and the feed carries the clear.
// The active-slot check is a pointer compare so a superseded run's End
// never clears a newer run's line.
func (t *activityTracker) End(run *activityRun) {
	t.mu.Lock()
	if t.holder == run {
		t.holder = nil
	}
	_, live := t.states[run]
	if t.active[run.drive] != run {
		delete(t.states, run)
		t.mu.Unlock()
		close(run.stop)
		return
	}
	delete(t.active, run.drive)
	delete(t.states, run)
	t.mu.Unlock()
	close(run.stop)
	if live {
		logger.Info("MakeMKV activity ended", "drive", run.drive)
		t.push(run.drive, nil)
	}
}

// Snapshot returns the live activity per drive path.
func (t *activityTracker) Snapshot() map[string]Activity {
	t.mu.Lock()
	defer t.mu.Unlock()
	snap := make(map[string]Activity, len(t.states))
	for run, a := range t.states {
		snap[run.drive] = a
	}
	return snap
}

// Updates exposes the patch feed. The channel never closes; consumers stop
// via their own context.
func (t *activityTracker) Updates() <-chan Update {
	return t.updates
}

// keepAlive re-publishes an active run every heartbeat so the elapsed time
// on the card keeps ticking with no timer in the frontend Store. One
// goroutine per run; End closes the stop channel. A heartbeat of a waiting
// run re-reads the holder so the named drive never goes stale.
func (t *activityTracker) keepAlive(run *activityRun) {
	ticker := time.NewTicker(activityHeartbeat)
	go func() {
		defer ticker.Stop()
		for {
			select {
			case <-run.stop:
				return
			case <-ticker.C:
				t.mu.Lock()
				a, ok := t.states[run]
				if ok && a.State == ActivityWaiting && t.holder != nil && t.holder != run {
					a.Holder = t.holder.drive
					t.states[run] = a
				}
				t.mu.Unlock()
				if ok {
					t.push(run.drive, &a)
				}
			}
		}
	}()
}

// push sends one update, dropping it when the consumer lags: the snapshot
// is the source of truth, so a dropped patch costs at most one heartbeat.
func (t *activityTracker) push(drive string, a *Activity) {
	var c *Activity // nil means "the run ended"; a non-nil patch is copied so
	if a != nil {   // the pointer never aliases tracker state
		c = new(Activity)
		*c = *a
	}
	select {
	case t.updates <- Update{Drive: drive, Activity: c}:
	default:
	}
}
