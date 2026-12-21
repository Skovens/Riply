// Package ripcycle owns the rip lifecycle: the session registry, the
// naming-position store (auto-naming match, pre-rip drive accept), autorip
// gating, the completion pipeline (classify → fallback naming search →
// placement → titles → queued accept → drive state → metrics → SSE), the
// eject choreography, and shutdown. It is a deep module with three entry
// points, in decreasing call frequency:
//
//   - Disc (drive face): the internal/drive event loop's single hook,
//     replacing the six-method DiscHooks. Physical work stays in drive;
//     ripcycle reacts to disc facts.
//   - Apply (command face): every HTTP verb that touches rip state is one
//     command; handlers decode JSON and map outcomes.
//   - Shutdown (lifecycle face): the whole graceful stop.
//
// internal/accept stays a separate module ripcycle is the only caller of;
// internal/ripressession stays a self-guarding record. Neither leaks
// through ripcycle's interface.
//
// Config is never cached: every decision (dirs for a move, autorip
// defaults, fill limits) reads Deps.Cfg at decision time, so a concurrent
// config PUT cannot race a move. Lock order: cfg mutex → cycle mutex →
// record lock, never reversed; rate-limited provider searches always run
// outside the cycle lock.
package ripcycle

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	"riply/internal/accept"
	"riply/internal/drive"
	"riply/internal/library"
	"riply/internal/logger"
	"riply/internal/metrics"
	"riply/internal/move"
	"riply/internal/naming"
	"riply/internal/rip"
	rs "riply/internal/ripressession"
	"riply/internal/sse"
)

// Deps are injected once; nothing here changes while ripcycle runs. Ripper,
// Namer and Lib may be nil (MakeMKV missing, naming disabled, history
// disabled) — every use guards for it, exactly as before the extraction.
type Deps struct {
	// Cfg returns a fresh snapshot of the config fields ripcycle reads.
	// The implementation takes the caller's config lock; callers must not
	// hold that lock across Apply/Disc.
	Cfg      func() Snapshot
	Scanner  *drive.Scanner // drive state machine; owned by drive
	Ripper   rip.Ripper
	Resolver rip.DiscResolver
	Namer    *naming.Chain
	Lib      *library.Store
	SSE      *sse.Manager
	Metrics  *metrics.Metrics
	// Activity is the MakeMKV activity source (ADR-0026): the View seeds
	// each drive card's activity line from it. Nil-guarded — a nil tracker
	// just leaves every card's line empty.
	Activity rip.ActivityTracker
}

// Snapshot is the point-in-time config read ripcycle makes per decision.
type Snapshot struct {
	TempDir, MoviesDir, TVDir string
	AutoSequence, AutoRip     bool
	TempFillLimit             int
	MoveFillLimit             int
	MinTitleLength            int
}

// Cycle owns the rip lifecycle behind the three entry points.
type Cycle struct {
	cfg      func() Snapshot
	scanner  *drive.Scanner
	ripper   rip.Ripper
	resolver rip.DiscResolver
	namer    *naming.Chain
	sse      *sse.Manager
	metrics  *metrics.Metrics
	lib      *library.Store
	activity rip.ActivityTracker // MakeMKV activity (ADR-0026); may be nil

	// accepts owns the Accept (a rip) state machine; constructed and owned
	// here — the fill-limit policy and the auto-eject hook are ripcycle
	// concerns supplied as the coordinator's seams.
	accepts *accept.Coordinator

	baseCtx    context.Context
	cancelBase context.CancelFunc

	// ripMu serialises wg.Add against Wait during shutdown: a count added
	// before shutdown's Wait would leak and stall Shutdown for its whole
	// deadline.
	ripMu        sync.Mutex
	wg           sync.WaitGroup
	shuttingDown atomic.Bool

	// armed is set per drive by a manual StartRip on that drive. Until then
	// autorip is a no-op for it, so Riply does not auto-rip a disc that was
	// already in the tray at startup (GLOSSARY.md: Armed (auto-rip)).
	armed map[string]bool // drivePath → autorip armed (under mu)

	// mu guards the session registry and the re-rip guard. Never held across
	// a provider search, a move, or an eject. The naming-position store
	// locks itself (positions below).
	mu                  sync.Mutex
	rips                map[int]*rs.Session
	ripCount            int
	positions           positions         // drivePath → naming position (match + pre-rip accept)
	estimating          map[string]bool   // drivePath → title-scan in flight (under mu)
	lastAutoEjectedDisc map[string]string // drivePath → re-rip guard

	// diskUsageFn/dirSizeFn are the fill-limit test seams; tests override
	// them instead of depending on real filesystem usage.
	diskUsageFn func(string) (uint64, uint64, error)
	dirSizeFn   func(string) (uint64, error)
}

// driveAccept is a pre-rip drive-level accept. Season/Episode (N1) carry an
// explicit TV position from the accept request; 0 means unset.
type driveAccept struct {
	result  naming.Result
	season  int
	episode int
	count   int
}

// New builds the Cycle with its own base context, WaitGroup and registry.
func New(deps Deps) *Cycle {
	ctx, cancel := context.WithCancel(context.Background())
	c := &Cycle{
		cfg:                 deps.Cfg,
		scanner:             deps.Scanner,
		ripper:              deps.Ripper,
		resolver:            deps.Resolver,
		namer:               deps.Namer,
		sse:                 deps.SSE,
		metrics:             deps.Metrics,
		lib:                 deps.Lib,
		activity:            deps.Activity,
		rips:                make(map[int]*rs.Session),
		positions:           newPositions(),
		estimating:          make(map[string]bool),
		lastAutoEjectedDisc: make(map[string]string),
		armed:               make(map[string]bool),
		baseCtx:             ctx,
		cancelBase:          cancel,
	}
	// diskUsageFn/dirSizeFn are the fill-limit test seams; they default to
	// the real probes and are overridden per-Cycle in tests.
	c.diskUsageFn = move.DiskUsage
	c.dirSizeFn = move.DirSize
	// The coordinator owns the whole Accept pipeline; the fill-limit policy
	// and auto-eject stay here — they are config/drive concerns, not accept
	// concerns.
	c.accepts = accept.NewCoordinator(ctx, deps.Lib, deps.SSE, c.checkMoveFillLimit)

	return c
}

// Error sentinels. classify (taxonomy.go) folds these and the accept/move/
// rippressession sentinels into the closed Error taxonomy every Apply
// error crosses (ADR-0007); the Kind → HTTP status mapping lives in
// respond (internal/api, ADR-0006) — neither side names a status here, so
// the taxonomy cannot drift between the two homes.
var (
	// ErrNoDiscReady: the drive is not StateReady.
	ErrNoDiscReady = errors.New("no disc ready")
	// ErrNotFound: unknown rip id.
	ErrNotFound = errors.New("rip not found")
	// ErrRipNotActive: the rip exists but is no longer running.
	ErrRipNotActive = errors.New("rip is not running")
	// ErrShuttingDown: shutdown began; no new rips.
	ErrShuttingDown = errors.New("shutting down")
	// ErrNoSuggestion: drive accept with neither request nor stored title.
	ErrNoSuggestion = errors.New("no naming suggestion available")
	// ErrNotRetractable: the drive carries no retract offer — no eject of
	// ours is outstanding (GLOSSARY.md: Retract (a tray)).
	ErrNotRetractable = errors.New("no eject to retract")
	// ErrRipperUnavailable: no MakeMKV backend is configured, or its
	// availability probe fails. The exact message the old handler-side 503
	// precheck wrote, so no frontend copy changes.
	ErrRipperUnavailable = errors.New("MakeMKV not installed")
)

// Command is one rip-touching user action — one per HTTP verb today; a CLI
// or tray front-end enters through the same sealed set. Validate is part of
// the interface (validated by construction, ADR-0009): the sealed set
// carries its own request rules, and apply refuses an invalid command
// before any verb runs — a caller cannot forget the bounds the move layer
// needs.
type Command interface {
	isCommand()
	Validate() error
}

type (
	// StartRip starts a manual rip; it arms the drive for autorip.
	StartRip struct{ DrivePath string }
	// CancelRip cancels an active rip by id.
	CancelRip struct{ Rip int }
	// Eject cancels an active rip (≤15s wait), clears the drive accept and
	// physically ejects. The tray stays out until the disc returns or a
	// Retract closes it.
	Eject struct{ DrivePath string }
	// Retract closes the tray a previous Eject opened — the toggle's
	// second half. No rip can be running: the offer only exists on a
	// disc-less drive.
	Retract struct{ DrivePath string }
	// DisarmRip clears a drive's auto-rip gate (GLOSSARY.md: Armed
	// (auto-rip)) — Abort's idle arm. No active rip is touched: cancelling
	// one rides CancelRip, which disarms the drive the same way.
	DisarmRip struct{ DrivePath string }
	// SetName sets a canonical name for a drive: it wins over the auto-match
	// and clears a pending drive accept. The request shape — canonical_name
	// or title, provider+ext_id unless the manual escape — validates at the
	// seam (Validate, ADR-0009); the escape normalizes in the verb
	// (ADR-0024: provider "manual", no ext_id, identity-light). The JSON
	// tags mirror the PUT /api/drives/{index}/name body, which the handler
	// decodes straight into the command.
	SetName struct {
		DrivePath     string
		CanonicalName string `json:"canonical_name"`
		Title         string `json:"title"`
		Provider      string `json:"provider"`
		ExtID         string `json:"ext_id"`
		Year          int    `json:"year"`
		Poster        string `json:"poster"`
		IsTV          bool   `json:"is_tv"`
		Manual        bool   `json:"manual"`
		// TvSeason/TvEpisode/TvCount carry the Anchor (GLOSSARY.md) a TV
		// pick pins: the first episode's position and the disc's episode
		// count. Zero values mean unset; a movie pick never carries one.
		TvSeason  int `json:"tv_season"`
		TvEpisode int `json:"tv_episode"`
		TvCount   int `json:"tv_count"`
	}
	// AcceptDrive accepts a naming suggestion for a drive before/without a rip.
	AcceptDrive struct {
		DrivePath string
		Req       accept.Request
	}
	// UndoDriveAccept cancels a pre-accepted name for a drive; idempotent.
	UndoDriveAccept struct{ DrivePath string }
	// Accept accepts a rip's naming suggestion and moves to the library;
	// while the rip runs it queues.
	Accept struct {
		Rip int
		Req accept.Request
	}
	// AcceptTitle accepts a single title from a multi-title rip.
	AcceptTitle struct {
		Rip int
		Req accept.TitleRequest
	}
	// UndoAccept cancels a queued accept.
	UndoAccept struct{ Rip int }
	// ResolveCollision answers the Override question a held Transfer waits on.
	ResolveCollision struct {
		Rip      int
		Override bool
	}
	// CancelTransfer cancels the session's in-flight Transfer.
	CancelTransfer struct{ Rip int }
	// EstimateDrive runs the pre-rip Episode-estimate fact (GLOSSARY.md:
	// Episode estimate (cluster)) for a drive: a cached disc fact — the
	// library's disc_facts answer instantly, otherwise a background
	// MakeMKV scan clusters the titles' sizes into an episode count (and
	// lands it in the cache). The command answers immediately (Done); the
	// result lands as an episode_estimate event. Every disc is measured,
	// whatever the naming match's kind; the command is a silent no-op when
	// the drive has no disc, or an estimate already stored/underway.
	EstimateDrive struct{ DrivePath string }
	// ToggleDrivePlan toggles a drive's plan fields (ADR-0002: every
	// state-touching verb is one command). A nil field leaves the drive's
	// current value unchanged; the scanner's SetDrivePlan applies it.
	ToggleDrivePlan struct {
		DrivePath    string
		AutoNaming   *bool
		AutoSequence *bool
		AutoRip      *bool
	}
)

func (StartRip) isCommand()         {}
func (CancelRip) isCommand()        {}
func (DisarmRip) isCommand()        {}
func (Eject) isCommand()            {}
func (Retract) isCommand()          {}
func (SetName) isCommand()          {}
func (AcceptDrive) isCommand()      {}
func (UndoDriveAccept) isCommand()  {}
func (Accept) isCommand()           {}
func (AcceptTitle) isCommand()      {}
func (UndoAccept) isCommand()       {}
func (ResolveCollision) isCommand() {}
func (CancelTransfer) isCommand()   {}
func (EstimateDrive) isCommand()    {}
func (ToggleDrivePlan) isCommand()  {}

// Validate carries each command's request rules. The accept commands (the
// season/episode bounds the move layer needs) and SetName (the request
// shape, ADR-0009) have any; commands without request rules validate to
// nil — declaring "no rule" explicitly is part of adding a command.
func (StartRip) Validate() error  { return nil }
func (CancelRip) Validate() error { return nil }
func (DisarmRip) Validate() error { return nil }
func (Eject) Validate() error     { return nil }
func (Retract) Validate() error   { return nil }
func (c SetName) Validate() error {
	if c.CanonicalName == "" && c.Title == "" {
		return errors.New("canonical_name or title is required")
	}
	if !c.Manual && (c.Provider == "" || c.ExtID == "") {
		return errors.New("provider and ext_id are required: matches must come from the search")
	}
	if c.TvSeason < 0 || c.TvSeason > accept.MaxPosition ||
		c.TvEpisode < 0 || c.TvEpisode > accept.MaxPosition ||
		c.TvCount < 0 || c.TvCount > accept.MaxPosition {
		return fmt.Errorf("tv_season, tv_episode and tv_count must be between 0 and %d", accept.MaxPosition)
	}
	return nil
}
func (c AcceptDrive) Validate() error    { return c.Req.Validate() }
func (UndoDriveAccept) Validate() error  { return nil }
func (c Accept) Validate() error         { return c.Req.Validate() }
func (c AcceptTitle) Validate() error    { return c.Req.Validate() }
func (UndoAccept) Validate() error       { return nil }
func (ResolveCollision) Validate() error { return nil }
func (CancelTransfer) Validate() error   { return nil }
func (EstimateDrive) Validate() error    { return nil }
func (ToggleDrivePlan) Validate() error  { return nil }

// Reply is a closed union — exactly one variant per command outcome class.
type Reply interface{ isReply() }

type (
	// Started carries the new rip id (StartRip).
	Started struct{ Rip int }
	// Queued reports a queued accept (Accept on a running rip); Updated
	// distinguishes a first queue from a queued-request update.
	Queued struct{ Updated bool }
	// The reply mirrors the accept sum (ADR-0017): one arm per meaning, no
	// optional fields, no nil encoding.
	// Moved carries an executed whole-rip accept (Accept / ResolveCollision
	// with override): the files are in the library.
	Moved struct{ Result *move.MoveResult }
	// MovedTitle carries the destination of a single title (AcceptTitle).
	MovedTitle struct{ Dest string }
	// Declined: a ResolveCollision override was declined — nothing moved.
	Declined struct{}
	// Accepted carries the stored name's title (AcceptDrive, SetName).
	Accepted struct{ Title string }
	// Done reports a completed cancel / undo / eject / transfer-cancel.
	Done struct{}
)

func (Started) isReply()    {}
func (Queued) isReply()     {}
func (Moved) isReply()      {}
func (MovedTitle) isReply() {}
func (Declined) isReply()   {}
func (Accepted) isReply()   {}
func (Done) isReply()       {}

// Apply is the command seam: the sealed set of rip-touching user actions
// (ADR-0002). The commands validate themselves at the seam (Validate on
// the interface); every other error crosses classify — the closed
// taxonomy is part of the seam's interface (ADR-0007). ctx bounds only
// this call (Eject waits ≤15s for the rip goroutine); long pipelines run
// under ripcycle's own bookkeeping, never the caller's.
func (c *Cycle) Apply(ctx context.Context, cmd Command) (Reply, error) {
	rep, err := c.apply(ctx, cmd)
	return rep, classify(err)
}

// apply dispatches one command to its verb; the unclassified face.
func (c *Cycle) apply(ctx context.Context, cmd Command) (Reply, error) {
	// The command validates itself at the seam (Validate on the Command
	// interface, ADR-0009): a bad request is refused before any verb runs,
	// pre-classified so the mapper answers 400 without learning the
	// command's rules.
	if err := cmd.Validate(); err != nil {
		return nil, &Error{Kind: KindBadRequest, Err: err}
	}
	// MakeMKV availability crosses the command seam once (ADR-0005/0009):
	// the verbs that touch the backend classify an unavailable one here,
	// not in a per-handler precheck.
	switch cmd.(type) {
	case StartRip, Eject, Retract:
		if !c.ripperAvailable() {
			logger.Debug("Rip command refused: MakeMKV unavailable")
			return nil, ErrRipperUnavailable
		}
	}
	switch cmd := cmd.(type) {
	case StartRip:
		return c.startRip(cmd.DrivePath)
	case CancelRip:
		return c.cancelRip(cmd.Rip)
	case DisarmRip:
		return c.disarm(cmd.DrivePath)
	case Eject:
		return c.eject(ctx, cmd.DrivePath)
	case Retract:
		return c.retract(ctx, cmd.DrivePath)
	case SetName:
		return c.setName(cmd)
	case AcceptDrive:
		return c.acceptDrive(cmd.DrivePath, cmd.Req)
	case UndoDriveAccept:
		return c.undoDriveAccept(cmd.DrivePath)
	case Accept:
		return c.acceptRip(cmd.Rip, cmd.Req)
	case AcceptTitle:
		return c.acceptTitle(cmd.Rip, cmd.Req)
	case UndoAccept:
		return c.undoAccept(cmd.Rip)
	case ResolveCollision:
		return c.resolveCollision(cmd.Rip, cmd.Override)
	case CancelTransfer:
		return c.cancelTransfer(cmd.Rip)
	case EstimateDrive:
		return c.estimateDrive(cmd.DrivePath)
	case ToggleDrivePlan:
		return c.toggleDrivePlan(cmd)
	}
	return nil, nil
}

// setArmed arms or disarms a drive's auto-rip gate (GLOSSARY.md: Armed
// (auto-rip)): an armed drive rips later inserts automatically, until
// Abort (cancel or idle disarm) or an Autorip-off toggle clears it.
func (c *Cycle) setArmed(drivePath string, on bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if on {
		c.armed[drivePath] = true
	} else {
		delete(c.armed, drivePath)
	}
}

// armedFor reports whether a drive's auto-rip gate is set.
func (c *Cycle) armedFor(drivePath string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.armed[drivePath]
}

// activeSession returns the session that occupies the drive under the
// Active (rip) policy: the drive's newest session whose state is ripping,
// queued, or complete-but-unaccepted (StateComplete counts — the drive is
// not yet free until the accept lands, ADR-0028). Locking convention: the
// caller holds c.mu (View's active pass and the command verbs all take it
// around the scan).
func (c *Cycle) activeSession(drivePath string) (*rs.Session, bool) {
	return c.oldestActiveFor(drivePath, func(st rs.State) bool {
		return st == rs.StateRipping || st == rs.StateQueued || st == rs.StateComplete
	})
}

// busySession returns the drive's running-or-queued session — the target
// for cancels and the "may a new rip start" occupancy check. It drops
// complete-but-unaccepted: a complete rip is cancelled or accepted through
// its rip row, not by touching the drive. Same locking convention as
// activeSession.
func (c *Cycle) busySession(drivePath string) (*rs.Session, bool) {
	return c.oldestActiveFor(drivePath, func(st rs.State) bool {
		return st == rs.StateRipping || st == rs.StateQueued
	})
}

// oldestActiveFor is the one scan behind the drive→session link: it walks
// the registry (c.mu held) and returns the matching session with the
// lowest rip id. With two sessions on one drive the oldest wins — a queued
// accept belongs to the earlier rip — so map iteration order is irrelevant.
func (c *Cycle) oldestActiveFor(drivePath string, want func(rs.State) bool) (*rs.Session, bool) {
	var best *rs.Session
	for id, sess := range c.rips {
		if sess.DrivePath != drivePath || !want(sess.Status()) {
			continue
		}
		if best == nil || id < best.ID {
			best = sess
		}
	}
	return best, best != nil
}

// session returns the session with the given id.
func (c *Cycle) session(id int) (*rs.Session, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	session, ok := c.rips[id]
	return session, ok
}

// ripperAvailable reports whether a MakeMKV backend is configured and its
// probe passes — the one availability fact. apply classifies the rip verbs
// against it, maybeStartAutoRip guards on it, and the status endpoint reads
// it through Available(). IsAvailable may re-probe (bounded), so callers
// keep it at decision points, never in a polling loop.
func (c *Cycle) ripperAvailable() bool {
	return c.ripper != nil && c.ripper.IsAvailable()
}

// Available exposes the ripperAvailable fact to read-side callers that sit
// outside the command seam (the status endpoint).
func (c *Cycle) Available() bool { return c.ripperAvailable() }

// RipperVersion returns the MakeMKV backend's version string, empty when
// no backend is configured.
func (c *Cycle) RipperVersion() string {
	if c.ripper == nil {
		return ""
	}
	return c.ripper.Version()
}

// dirs snapshots the destination directories from the live config so a
// concurrent config PUT cannot race the move.
func (c *Cycle) dirs() accept.Dirs {
	snap := c.cfg()
	return accept.Dirs{MoviesDir: snap.MoviesDir, TVDir: snap.TVDir}
}
