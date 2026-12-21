package rip

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"riply/internal/logger"
)

// rawCaptureEnv is the env var that enables raw MakeMKV output capture.
const rawCaptureEnv = "RIPLY_MAKEMKV_LOG"

// availabilityTTL bounds how old the last successful probe may be before
// IsAvailable re-probes on demand (L3: MakeMKV installed after launch must
// not stay disabled until restart). A negative verdict retries sooner so a
// briefly wedged or just-installed binary recovers quickly without
// stampeding makemkvcon on every API call.
var (
	availabilityTTL    = 30 * time.Second
	probeRetryInterval = 5 * time.Second
	// probeTimeout bounds one makemkvcon availability probe; vars so tests
	// can exercise the timeout path quickly.
	probeTimeout = 3 * time.Second
	// resolveWaitHint bounds how long a rip's drive-index resolution may
	// run silently before the stage line reports the queue behind another
	// info-class run (ADR-0018); var so tests can shrink it.
	resolveWaitHint = time.Second
	// startSilenceTimeout bounds how long a spawned makemkvcon may run
	// without emitting a single output line: a wedged instance used to
	// hang a rip invisibly forever; now it fails visibly (ADR-0023). var
	// so tests can shrink it.
	startSilenceTimeout = 2 * time.Minute
	// sampleInterval is the consumer's emit cadence; var so tests can
	// shrink it.
	sampleInterval = time.Second
)

// makeMKV implements the Ripper interface using the makemkvcon CLI: the
// availability probe, the rip pump and eject — the halves that start
// processes that do work (ADR-0020). Disc reads (name, hash, index
// mapping) live on its sibling discResolver.
type makeMKV struct {
	mu        sync.RWMutex
	version   string
	avail     bool
	lastCheck time.Time
	// command is the backend argv that launches makemkvcon (backend.go):
	// makemkvcon on PATH by default, or a flatpak/snap wrapper. Every
	// invocation is assembled through backendArgv.
	// proc is the process seam: every makemkvcon invocation goes through
	// it (probe, rip). Tests inject a fake.
	command []string
	proc    runner

	// resolver maps device paths to MakeMKV drive indices; Rip needs the
	// index before it can start a mkv job. Construction always pairs the
	// two structs on one shared runner (NewMakeMKV), so this is never nil.
	resolver *discResolver

	// minTitleLenSec guards the --minlength value (seconds) passed to Rip
	// invocations; written via SetMinTitleLength from the config PUT handler.
	minTitleLenMu  sync.Mutex
	minTitleLenSec int

	// probeMu serialises re-probes so concurrent IsAvailable calls share
	// one exec instead of stampeding makemkvcon.
	probeMu sync.Mutex
}

// discResolver implements the DiscResolver interface: the info-class reads
// that answer "what is in this drive" — drive-index mapping, the fast disc
// name (~1.6s enumeration, no title scan) and the slow disc hash (full
// title scan, ADR-0019). Split from makeMKV (ADR-0020) because this half is
// where the cross-drive bugs clustered (4314b9a, be516c0, 1e82a42): fixing
// them now lands in one module with its one invariant.
type discResolver struct {
	command []string
	proc    runner

	// infoMu serialises the info-class invocations (drive enumeration,
	// disc-info). MakeMKV is a single-instance resource: two concurrent
	// makemkvcon info runs can cross-read each other's disc (ADR-0018 —
	// both drives resolving at once served one drive's title to the other
	// card). Rip processes are NOT serialised: they run concurrently by
	// design, and the mutex is held only for the short-lived info runs.
	infoMu sync.Mutex

	// act publishes the resolver's info-class invocations as MakeMKV
	// activity (ADR-0026): the drive card's one answer to "what is
	// makemkvcon doing". Never nil — construction pairs it with the
	// resolver on one runner.
	act *activityTracker
}

// collectInfo runs one info-class makemkvcon invocation under infoMu.
// Every disc-info and enumeration call goes through this; the availability
// probe and Rip's mkv invocations go through drainProc/proc.run directly
// and stay concurrent. timeout, when positive, bounds only the invocation
// itself: the context is created after the lock is held, so waiting behind
// another drive's scan does not consume the budget (the 10s enumeration
// budget once expired while merely waiting, forcing the lying /dev/srN
// suffix fallback and cross-reading the other drive's disc).
func (r *discResolver) collectInfo(ctx context.Context, timeout time.Duration, args []string, run *activityRun) (string, error) {
	waited := time.Now()
	// ADR-0026: a contended info resource becomes waiting activity while
	// the run is actually blocked — naming the holder while it still holds
	// the resource. A millisecond contention publishes a waiting/reading
	// pair that coalesces in the render; a delay here would push a rip's
	// own start back, and rips are never serialised (ADR-0018).
	if !r.infoMu.TryLock() {
		r.act.Wait(run)
		r.infoMu.Lock()
	}
	if d := time.Since(waited); d > 500*time.Millisecond {
		logger.Info("Info invocation waited for another makemkvcon info run", "waited_ms", d.Milliseconds(), "args", strings.Join(args, " "))
	}
	r.act.Acquire(run)
	defer func() {
		r.act.Release(run)
		r.infoMu.Unlock()
	}()
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	out, derr := drainProc(ctx, r.proc, backendArgv(r.command, args))
	logger.Debug("collectInfo drain", "args", strings.Join(args, " "), "err", derr, "lines", strings.Count(out, "\n"))
	return out, derr
}

// drainProc runs one makemkvcon invocation to completion and returns the
// merged output as a string plus the exit status. A start failure returns
// the error with empty output.
func drainProc(ctx context.Context, r runner, args []string) (string, error) {
	events, err := r.run(ctx, args)
	if err != nil {
		return "", err
	}
	var out strings.Builder
	var runErr error
	for ev := range events {
		switch e := ev.(type) {
		case procLine:
			out.WriteString(e.text)
			out.WriteByte('\n')
		case procDone:
			runErr = e.err
		}
	}
	// A context deadline surfaces only as the killed process's exit status
	// (exec reports "signal: killed", not context.DeadlineExceeded). When
	// the deadline fired after output was collected, report the context
	// error so callers can distinguish "timed out mid-run" from a genuine
	// exit failure — and still see the collected output.
	if ctx.Err() != nil && runErr != nil {
		runErr = ctx.Err()
	}
	return out.String(), runErr
}

// NewMakeMKV creates the MakeMKV rip process module pair: the Ripper (probe,
// rip, eject) and its DiscResolver (name, hash, index mapping) share one
// capture-decorated process runner.
// NewMakeMKV builds the rip/resolver pair around the backend command — the
// argv that launches makemkvcon. An empty command means "makemkvcon" on
// PATH. The availability probe runs once here; later re-probes are driven
// by IsAvailable's TTL.
func NewMakeMKV(command []string) (Ripper, DiscResolver, ActivityTracker) {
	mk, res, act := newMakeMKVWithRunner(command, &execRunner{})
	mk.check()
	return mk, res, act
}

// newMakeMKVWithRunner builds the rip/resolver pair with an injected process
// runner — the test adapter. Unlike NewMakeMKV it does not probe
// availability.
func newMakeMKVWithRunner(command []string, r runner) (*makeMKV, *discResolver, *activityTracker) {
	if len(command) == 0 {
		command = []string{"makemkvcon"}
	}
	proc := capture(r)
	act := newActivityTracker()
	res := &discResolver{command: command, proc: proc, act: act}
	mk := &makeMKV{command: command, proc: proc, resolver: res}
	return mk, res, act
}

// capture decorates a runner with the RIPLY_MAKEMKV_LOG raw capture — the
// one wiring of the debug plumbing, at the process seam (capture.go).
func capture(r runner) runner {
	c := newRawCapture()
	if !c.enabled() {
		return r
	}
	return captureRunner{inner: r, capture: c}
}

// SetMinTitleLength updates the minimum title length (seconds) passed as
// makemkvcon --minlength to subsequent rips; 0 omits the flag. Satisfies
// MinLengthSetter for runtime config changes (N2).
func (m *makeMKV) SetMinTitleLength(seconds int) {
	if seconds < 0 {
		seconds = 0
	}
	m.minTitleLenMu.Lock()
	defer m.minTitleLenMu.Unlock()
	m.minTitleLenSec = seconds
	logger.Info("MakeMKV min title length updated", "seconds", seconds)
}

func (m *makeMKV) minTitleLength() int {
	m.minTitleLenMu.Lock()
	defer m.minTitleLenMu.Unlock()
	return m.minTitleLenSec
}

// probe runs makemkvcon -r info disc:9999 under a 3s timeout and reports
// what it saw. The old heuristic counted a timeout as "available" — that marks a
// hanging or wedged binary usable and, paired with one-shot checking at
// startup, kept Riply disabled until restart whenever MakeMKV was installed
// or removed after launch. A timeout now means unavailable unless the
// version banner (MSG:1005) had already been printed.
func (m *makeMKV) probe() (available bool, version string, output string) {
	// The probe is an info-class invocation: it goes through collectInfo
	// like every other one (ADR-0018). It only greps the MSG:1005 version
	// banner, and `info disc:9999` prints that banner first and opens no
	// disc (verified on hardware, v1.18.3, ~1.7 s). Serialising it retired
	// the last unserialized info/mkv cross-run: the old disc:0 probe raced
	// a running rip on the same drive the rip was reading. The 3 s budget
	// starts after the infoMu wait, per the fixed wait-consumes-budget bug.
	run := m.resolver.act.Start(ProbeActivityDrive, DetailAskingMakeMKV)
	defer m.resolver.act.End(run)
	// collectInfo builds the timeout context itself (budget starts after
	// the infoMu wait), so the deadline shows up only in drainProc's
	// process exit status: a killed wait is the timeout's only signal.
	pctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s, err := m.resolver.collectInfo(pctx, probeTimeout,
		[]string{"-r", "info", "disc:9999"}, run)
	logger.Debug("probe drain returned", "err", err, "banner", strings.Contains(s, "MSG:1005"), "head", outputHead(s))
	if err != nil && err == context.DeadlineExceeded && strings.Contains(s, "MSG:1005") {
		// Timed out, but the banner proves the binary exists.
		return true, extractVersion(s), s
	}
	if err != nil {
		return false, "", s
	}
	return true, extractVersion(s), s
}

// outputHead picks the most telling line of a failed invocation's merged
// output — for a wrapped backend the wrapper's own error (e.g. flatpak's
// "error: APP must be specified") is the diagnosis, not "probe failed".
func outputHead(s string) string {
	for _, line := range strings.Split(strings.TrimSpace(s), "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			if len(line) > 300 {
				line = line[:300]
			}
			return line
		}
	}
	return ""
}

func (m *makeMKV) check() {
	avail, version, output := m.probe()
	m.mu.RLock()
	versionSeen := m.version != ""
	m.mu.RUnlock()
	m.mu.Lock()
	m.avail = avail
	m.lastCheck = time.Now()
	if version != "" {
		m.version = version
	}
	m.mu.Unlock()
	if !avail {
		// A probe failure after a version was seen is almost always transient
		// (makemkvcon busy, drive just ejected/tray open) — Debug keeps the
		// signal without crying wolf every availability TTL (#99). Only a
		// failure with no version ever seen is worth a Warn: the binary may
		// genuinely be missing/broken.
		if versionSeen {
			logger.Debug("MakeMKV probe failed (transient; version seen earlier)", "command", strings.Join(m.command, " "))
		} else if head := outputHead(output); head != "" {
			logger.Warn("MakeMKV probe failed — the backend's own error follows", "command", strings.Join(m.command, " "), "output", head)
		} else {
			logger.Warn("MakeMKV probe failed", "command", strings.Join(m.command, " "))
		}
	}
}

func (m *makeMKV) IsAvailable() bool {
	m.mu.RLock()
	avail := m.avail
	since := time.Since(m.lastCheck)
	interval := availabilityTTL
	if !avail {
		interval = probeRetryInterval
	}
	m.mu.RUnlock()
	if since <= interval {
		return avail
	}
	// Stale verdict: re-probe synchronously, serialised so concurrent
	// callers share one exec instead of stampeding makemkvcon.
	m.probeMu.Lock()
	defer m.probeMu.Unlock()
	m.check()
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.avail
}

func (m *makeMKV) Version() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.version
}

// driveEntry is one DRV line of an enumeration: MakeMKV's own drive index,
// whether the line reports media present, the disc name and the device path.
type driveEntry struct {
	Index  int
	Media  bool
	Name   string
	Device string
}

// enumerate runs one `info disc:9999` invocation and parses its DRV lines.
// The enumeration lists every drive without opening any disc: the whole run
// takes ~1.6s (a full `info disc:N` title scan takes minutes on a slow
// disc), so it is the fast seam for both drive-index mapping and disc
// names. MakeMKV enumerates drives itself and the order is not guaranteed
// to follow /dev/srN numbering (USB vs SATA attach order, non-contiguous
// devices), so the numeric suffix of the path can be a lie (L4).
func (r *discResolver) enumerate(ctx context.Context, run *activityRun) ([]driveEntry, error) {
	out, err := r.collectInfo(ctx, enumerateTimeout, []string{"-r", "info", "disc:9999"}, run)
	if err != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		// A failed invocation's output is not an answer: returning it as
		// a successful (possibly empty) enumeration once masked exit
		// failures as "no drives" and fed the old suffix fallback.
		return nil, err
	}
	var entries []driveEntry
	for _, line := range strings.Split(out, "\n") {
		matches := drvRegex.FindStringSubmatch(line)
		if matches == nil {
			continue
		}
		idx, convErr := strconv.Atoi(matches[1])
		if convErr != nil {
			continue
		}
		flags, _ := strconv.Atoi(matches[4])
		entries = append(entries, driveEntry{
			Index:  idx,
			Media:  flags != 0,
			Name:   matches[6],
			Device: matches[7],
		})
	}
	return entries, nil
}

// entryForDevice picks the enumeration entry for an OS device path, or an
// error when the enumeration cannot answer. There is no /dev/srN suffix
// fallback: the suffix is MakeMKV's *enumeration order*, not a contract
// (L4 — the suffix can lie), and a guessed index opens the wrong physical
// drive (2026-12-18: sr0's rip fell back to suffix 0 while a rip ran on
// sr1, so both makemkvcon processes drove /dev/sg1 and the sr0 disc was
// never read). An unmatched or failed enumeration is an error, and the
// caller fails the operation visibly instead of silently acting on the
// wrong device.
func (r *discResolver) entryForDevice(ctx context.Context, devPath string, run *activityRun) (*driveEntry, error) {
	entries, err := r.enumerate(ctx, run)
	if err != nil {
		logger.Error("enumerate failed; refusing to guess a /dev/srN index",
			"path", devPath, "error", err)
		return nil, fmt.Errorf("drive enumeration failed (%v)", err)
	}
	if len(entries) == 0 {
		logger.Error("enumeration listed no drives; refusing to guess a /dev/srN index", "path", devPath)
		return nil, fmt.Errorf("MakeMKV enumerated no drives")
	}
	for i := range entries {
		if entries[i].Device == devPath {
			if suffix := DriveIndex(devPath); entries[i].Index != suffix {
				logger.Info("MakeMKV index differs from /dev/srN suffix",
					"path", devPath, "mk_index", entries[i].Index, "sr_suffix", suffix)
			}
			return &entries[i], nil
		}
	}
	logger.Error("device not in makemkvcon enumeration; refusing to guess a /dev/srN index",
		"path", devPath, "entries", dumpDriveEntries(entries))
	return nil, fmt.Errorf("%s not listed in MakeMKV drive enumeration (%s)", devPath, dumpDriveEntries(entries))
}

// dumpDriveEntries renders an enumeration for logs: one bracket group per
// DRV line, so a missing or corrupted listing is diagnosable after the fact.
func dumpDriveEntries(entries []driveEntry) string {
	parts := make([]string, len(entries))
	for i, e := range entries {
		parts[i] = fmt.Sprintf("[idx=%d media=%v dev=%q]", e.Index, e.Media, e.Device)
	}
	return strings.Join(parts, " ")
}

// resolveDriveIndex maps an OS device path (e.g. /dev/sr1) to the MakeMKV
// drive index. Kept as the index-only face of entryForDevice for Rip; an
// unresolvable device is an error, never a guessed index.
func (r *discResolver) resolveDriveIndex(ctx context.Context, devPath string) (int, error) {
	run := r.act.Start(devPath, DetailAskingMakeMKV)
	defer r.act.End(run)
	entry, err := r.entryForDevice(ctx, devPath, run)
	if err != nil {
		return 0, err
	}
	return entry.Index, nil
}

// GetDiscName resolves the disc name for the drive at devPath from one
// enumeration run (~1.6s, no title scan). The DRV disc-name column carries
// the raw volume label; "" when the line has none or the drive holds no
// media. This is the whole of disc resolution — the old slow half (the
// disc-hash title scan) was removed with the disc fingerprint (ADR-0025).
func (r *discResolver) GetDiscName(ctx context.Context, devPath string) (string, error) {
	run := r.act.Start(devPath, DetailAskingMakeMKV)
	defer r.act.End(run)
	entry, resolveErr := r.entryForDevice(ctx, devPath, run)
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if resolveErr != nil {
		// The name stays unknown — the drive card shows "Unknown disc"
		// and a later enumeration can resolve it. Unlike the rip path,
		// no physical action depends on the answer, so nothing is
		// guessed here either.
		return "", nil
	}
	if entry.Media && entry.Name != "" {
		logger.Info("Disc name from enumeration", "path", devPath, "disc", entry.Name, "mk_index", entry.Index)
		return entry.Name, nil
	}
	return "", nil
}

// GetTitleSizes runs the full title scan (`info disc:<mkIndex>`, minutes on
// a slow disc) and returns one size per title, in bytes. The drive index is
// resolved through entryForDevice — never the /dev/srN suffix (L4) — and the
// activity tracker covers the run like every other info-class read: the
// ADR-0018 mutex via collectInfo is what serialises it against other
// info-class invocations.
func (r *discResolver) GetTitleSizes(ctx context.Context, devPath string) ([]int64, error) {
	run := r.act.Start(devPath, DetailAskingMakeMKV)
	defer r.act.End(run)
	entry, err := r.entryForDevice(ctx, devPath, run)
	if err != nil {
		return nil, err
	}
	out, derr := r.collectInfo(ctx, titleScanTimeout, []string{"-r", "info", "disc:" + strconv.Itoa(entry.Index)}, run)
	if derr != nil {
		return nil, fmt.Errorf("title scan failed (%v)", derr)
	}
	return parseTitleSizes(out), nil
}

// tinfoRegex matches MakeMKV's per-title info line, captured shape
// (RIPLY_MAKEMKV_LOG, Firefly disc 1, 2026-12-21):
//
//	TINFO:<index>,<attr>,<flags>,"<value>"
//
// Attribute tinfoSizeAttr is the title's size in bytes; there is no
// attribute-name field.
var tinfoRegex = regexp.MustCompile(`^TINFO:(\d+),(\d+),[^,]*,"([^"]*)"`)

// tinfoSizeAttr is the attribute id MakeMKV assigns the title's size in
// bytes on the captured output.
const tinfoSizeAttr = 11

// parseTitleSizes extracts one size per title from the scan's TINFO lines
// carrying attribute tinfoSizeAttr — commas/thousands separators stripped
// from the value. One size per title index — later lines win — and
// unrelated TINFO attributes are ignored. Sizes land in the order the
// titles appeared; order is irrelevant to the cluster rule.
func parseTitleSizes(out string) []int64 {
	byIdx := map[int]int64{}
	var idxs []int
	for _, line := range strings.Split(out, "\n") {
		matches := tinfoRegex.FindStringSubmatch(line)
		if matches == nil {
			continue
		}
		attr, err := strconv.Atoi(matches[2])
		if err != nil {
			continue
		}
		if attr != tinfoSizeAttr {
			continue
		}
		idx, err := strconv.Atoi(matches[1])
		if err != nil {
			continue
		}
		v, err := strconv.ParseInt(strings.ReplaceAll(strings.ReplaceAll(matches[3], ",", ""), " ", ""), 10, 64)
		if err != nil || v <= 0 {
			continue
		}
		if _, seen := byIdx[idx]; !seen {
			idxs = append(idxs, idx)
		}
		byIdx[idx] = v
	}
	sizes := make([]int64, 0, len(idxs))
	sort.Slice(idxs, func(i, j int) bool { return idxs[i] < idxs[j] })
	for _, idx := range idxs {
		sizes = append(sizes, byIdx[idx])
	}
	return sizes
}

// enumerateTimeout bounds one `info disc:9999` drive enumeration.
const enumerateTimeout = 10 * time.Second

// titleScanTimeout bounds one full `info disc:N` title scan. The scan takes
// minutes on a slow disc (the enumeration's own comment), so the bound is
// minutes-class; a wedged makemkvcon is killed visibly at the bound instead
// of hanging the estimate forever.
const titleScanTimeout = 5 * time.Minute

func (m *makeMKV) Rip(ctx context.Context, devPath string, outDir string, totalBytes int64) <-chan Event {
	ch := make(chan Event, 16)

	// The Preparing stage opens the rip's visible lifecycle (ADR-0023): the
	// first progress event is the rip's own, published before any makemkvcon
	// invocation, so the drive card's stage line appears within a second of
	// the click. resolveDriveIndex below can queue behind another drive's
	// info run (ADR-0018); past resolveWaitHint the stage line says so
	// instead of a bare "Preparing…", and the queue's end clears it again.
	// The emitMu/resolved pair makes the hint exactly-once and its clear
	// strictly later than the hint.
	started := time.Now()
	ch <- Progress{RipPhase: RipPreparing, PhaseStarted: started.Unix()}

	var emitMu sync.Mutex
	resolved, waitingSent := false, false
	waitTimer := time.AfterFunc(resolveWaitHint, func() {
		emitMu.Lock()
		defer emitMu.Unlock()
		if resolved {
			return
		}
		waitingSent = true
		ch <- Progress{RipPhase: RipPreparing, Detail: DetailWaitingInfo, PhaseStarted: started.Unix()}
	})
	driveIdx, resolveErr := m.resolver.resolveDriveIndex(ctx, devPath)
	waitTimer.Stop()
	emitMu.Lock()
	resolved = true
	sent := waitingSent
	emitMu.Unlock()
	if sent {
		ch <- Progress{RipPhase: RipPreparing, PhaseStarted: started.Unix()}
	}
	if resolveErr != nil {
		// Failing loudly beats silently opening the wrong physical
		// drive: a wrong disc: index rips another drive's disc or dead
		// -locks two instances on one device (2026-12-18 incident).
		logger.Error("Rip aborted: MakeMKV drive index unresolved", "path", devPath, "error", resolveErr)
		ch <- Failed{Message: fmt.Sprintf(
			"could not resolve the MakeMKV drive index for %s (%v). No guess was made — a wrong index can rip the wrong drive's disc. Retry after the current rip finishes.",
			devPath, resolveErr)}
		close(ch)
		return ch
	}

	// Resolve the effective byte total for progress estimation.
	const ripFactor = 0.75 // MKV output is typically 60-85% of raw media capacity; tunable
	estTotal := int64(float64(totalBytes) * ripFactor)
	if estTotal <= 0 {
		estTotal = int64(float64(mediaCapacityBytes(devPath)) * ripFactor) // sysfs fallback
	}
	logger.Info("Rip progress estimate", "dev_path", devPath, "total_bytes", totalBytes, "est_total", estTotal)

	// Remove any existing directory at this path (MakeMKV v2.0.0 refuses to overwrite)
	os.RemoveAll(outDir)
	// Create output directory
	if err := os.MkdirAll(outDir, 0755); err != nil {
		ch <- Failed{Message: fmt.Sprintf("mkdir: %v", err)}
		close(ch)
		return ch
	}

	// Build command: makemkvcon -r mkv disc:<idx> all <outdir>
	// mkv creates .mkv files (one per title) in a directory
	// --progress=-stdout enables PRGV/PRGC on stdout alongside MSG/DRV
	// --minlength=N (N2) skips titles shorter than N seconds; omitted when 0
	// so MakeMKV keeps its rip-everything default.
	args := []string{"--progress=-stdout"}
	if n := m.minTitleLength(); n > 0 {
		args = append(args, fmt.Sprintf("--minlength=%d", n))
	}
	args = append(args, "-r", "mkv", fmt.Sprintf("disc:%d", driveIdx), "all", outDir)

	// runCtx is the rip's own cancellation handle: the start-silence
	// watchdog in the consumer below kills a wedged makemkvcon through it
	// without touching the caller's ctx (whose cancellation means "user
	// cancelled", a different outcome). The cancel lives with the
	// consumer — Rip returns before the rip ends, so a defer here would
	// kill a healthy rip at return.
	runCtx, cancelRun := context.WithCancel(ctx)
	// The flatpak sandbox can write only ~/.MakeMKV and xdg-videos; the
	// per-run --filesystem grant for the output dir is what lets the rip
	// land on Riply's temp volume (backend.go). outDir exists by now —
	// created above — so the grant binds a real directory.
	events, err := m.proc.run(runCtx, backendArgv(m.command, args, outDir))
	if err != nil {
		cancelRun()
		logger.Error("MakeMKV start failed", "error", err)
		ch <- Failed{Message: fmt.Sprintf("start: %v", err)}
		close(ch)
		return ch
	}

	logger.Info("MakeMKV started", "command", strings.Join(m.command, " "))

	// Consumer: parse MakeMKV events, publish progress from bytes written.
	// All estimation state lives in the tracker (tracker.go); this loop is
	// plumbing: process lifecycle, raw capture, output-dir scans, channel
	// writes.
	go func() {
		defer close(ch)
		defer cancelRun()

		tracker := newTracker(estTotal)

		// Raw capture tail: the last lines, surfaced in exit diagnostics.
		const rawTailLimit = 100
		rawTail := make([]string, 0, rawTailLimit)
		appendRaw := func(line string) {
			if len(rawTail) == rawTailLimit {
				copy(rawTail, rawTail[1:])
				rawTail[rawTailLimit-1] = line
			} else {
				rawTail = append(rawTail, line)
			}
		}

		// Start-silence watchdog: a spawned makemkvcon that never emits a
		// single line (the wedged-instance failure mode, ADR-0018) used to
		// hang the rip invisibly; it now fails visibly with its output
		// tail in the log. Any output line arms the rip for the regular
		// completion path.
		firstLine := time.Now()
		sawOutput := false

		ticker := time.NewTicker(sampleInterval)
		defer ticker.Stop()

		for {
			select {
			case ev, ok := <-events:
				if !ok {
					return
				}
				switch e := ev.(type) {
				case procLine:
					sawOutput = true
					appendRaw(e.text)
					p := parseProgress(e.text)
					if p != nil && tracker.onEvent(p) {
						count, bytes := mkvStats(outDir)
						ch <- tracker.sample(time.Now(), count, bytes)
					}
				case procDone:
					if e.err != nil && ctx.Err() == nil {
						logger.Error("MakeMKV exited with error", "error", e.err, "output_tail", strings.Join(rawTail, "\n"))
						msg := fmt.Sprintf("makemkvcon: %v", e.err)
						if hint := makemkvErrorHint(rawTail); hint != "" {
							msg += fmt.Sprintf(" (%s)", hint)
						}
						ch <- Failed{Message: msg}
						return
					}
					if ctx.Err() != nil {
						return
					}
					count, bytes := mkvStats(outDir)
					savedTitles, failedTitles := tracker.saveResult()
					logger.Info("MakeMKV exited", "files", count,
						"size_mb", fmt.Sprintf("%.1f", float64(bytes)/1024/1024),
						"saved", savedTitles, "failed", failedTitles)
					if savedTitles == 0 && failedTitles > 0 {
						ch <- Failed{Message: fmt.Sprintf("No titles saved (%d failed)", failedTitles)}
						return
					}
					if count == 0 {
						logger.Error("MakeMKV produced no files",
							"saved", savedTitles, "failed", failedTitles,
							"output_tail", strings.Join(rawTail, "\n"))
						ch <- Failed{Message: fmt.Sprintf("No files produced (saved %d, failed %d)", savedTitles, failedTitles)}
						return
					}
					msg := fmt.Sprintf("Rip completed (%d file(s), %.1f MB)", count, float64(bytes)/1024/1024)
					if failedTitles > 0 {
						msg = fmt.Sprintf("Rip completed with %d failed title(s) (%d file(s), %.1f MB)", failedTitles, count, float64(bytes)/1024/1024)
					}
					logger.Info("Rip completed", "summary", msg)
					return
				}
			case now := <-ticker.C:
				if !sawOutput && now.Sub(firstLine) > startSilenceTimeout {
					logger.Error("MakeMKV produced no output since spawn",
						"timeout", startSilenceTimeout, "output_tail", strings.Join(rawTail, "\n"))
					ch <- Failed{Message: fmt.Sprintf("makemkvcon started but produced no output for %s", startSilenceTimeout)}
					cancelRun()
					return
				}
				count, bytes := mkvStats(outDir)
				ch <- tracker.sample(now, count, bytes)
			}
		}
	}()
	return ch
}

func (m *makeMKV) Eject(ctx context.Context, devPath string) error {
	devName := devPath

	// MakeMKV v2.0.0 removed the eject command entirely.
	// Try multiple fallback methods for ejecting.

	// 1. Try system eject utility
	if err := tryEjectCmd(ctx, devName); err == nil {
		return nil
	}

	// 2. Try MakeMKV info to verify disc is gone (best effort)
	logger.Info("System eject failed", "device", devName, "message", "disc may still be loaded")
	return fmt.Errorf("eject %s: all methods failed", devName)
}

// Retract closes the tray of the drive at devPath. MakeMKV has no
// tray-close command; the system eject utility's -t flag is the fallback.
func (m *makeMKV) Retract(ctx context.Context, devPath string) error {
	devName := devPath
	if err := tryEjectCmd(ctx, "-t", devName); err != nil {
		logger.Error("Retract failed", "device", devName, "error", err)
		return fmt.Errorf("retract %s: %w", devName, err)
	}
	return nil
}

// tryEjectCmd attempts a tray operation using the system eject utility
// (plain eject to open, "eject -t" to close the tray).
func tryEjectCmd(ctx context.Context, args ...string) error {
	cmd := exec.CommandContext(ctx, "eject", args...)
	out, err := cmd.CombinedOutput()
	if err == nil {
		return nil
	}
	logger.Debug("eject utility failed", "device", args[len(args)-1], "error", err, "output", string(out))
	return err
}

// drvRegex matches MakeMKV v2.0.0 DRV lines: DRV:index,visible,enabled,flags,"drive name","disc name","device"
var drvRegex = regexp.MustCompile(`^DRV:(\d+),(\d+),(\d+),(\d+),"([^"]+)","([^"]+)","([^"]*)"`)

// titleAddedRegex matches MSG:3028 title-added lines.
// Example: MSG:3028,0,3,"Title #1 was added (18 cell(s), 2:10:16)",...
var titleAddedRegex = regexp.MustCompile(`MSG:3028,\d+,\d+,"Title #(\d+) was added`)

// ripStartedRegex matches MSG:5014 saving line.
// Example: MSG:5014,131072,2,"Saving 1 titles into directory file:///tmp/mkv_rip",...
var ripStartedRegex = regexp.MustCompile(`MSG:5014,\d+,\d+,"Saving (\d+) titles`)

// ripCompleteRegex matches MSG:5011 completion line.
var ripCompleteRegex = regexp.MustCompile(`MSG:5011,\d+,\d+,"Operation successfully completed"`)

// prgtRegex matches phase transitions: PRGT:code,0,"phase name"
var prgtRegex = regexp.MustCompile(`^PRGT:\d+,\d+,"([^"]*)"`)

// saveResultRegex matches MSG:5004 "X titles saved, Y failed"
var saveResultRegex = regexp.MustCompile(`MSG:5004,\d+,\d+,"(\d+) titles saved, (\d+) failed"`)

// prgcRegex matches per-title progress: PRGC:id,current,"Title #N ..."
var prgcRegex = regexp.MustCompile(`^PRGC:\d+,\d+,"([^"]*)"`)

// titleNumberRegex extracts title number from PRGC name.
var titleNumberRegex = regexp.MustCompile(`Title #(\d+)`)

// prgvRegex matches MakeMKV progress lines: PRGV:current,total,max
var prgvRegex = regexp.MustCompile(`^PRGV:(\d+),(\d+),(\d+)$`)

// msg5017Regex captures MSG:5017, the per-title "title N saved" message.
// usage.txt documents only the generic MSG line shape
// (MSG:code,flags,count,"message",format,param0,param1,...), so the title
// index/total are read from the trailing numeric params (locale-independent)
// and fall back to the "N of M" pair inside the localized message text.
var msg5017Regex = regexp.MustCompile(`^MSG:5017,\d+,\d+,"((?:[^"\\]|\\.)*)"(.*)$`)

// savedOfRegex extracts "N of M" from a title-saved message text.
var savedOfRegex = regexp.MustCompile(`(\d+)\D{1,10}(\d+)`)

// robotTrailingParams returns the unquoted param fields of a MSG line given
// the remainder after the message field's closing quote: it skips the
// (quoted) format field, then splits on commas and drops quoted values —
// only bare tokens (numbers in practice) are returned.
func robotTrailingParams(rest string) []string {
	// Skip separator + format field.
	rest = strings.TrimPrefix(rest, ",")
	if strings.HasPrefix(rest, `"`) {
		// Scan past the escaped-quote-aware format string.
		i := 1
		for i < len(rest) {
			if rest[i] == '\\' {
				i += 2
				continue
			}
			if rest[i] == '"' {
				break
			}
			i++
		}
		if i >= len(rest) {
			return nil
		}
		rest = strings.TrimPrefix(rest[i+1:], ",")
	}
	var out []string
	for _, f := range strings.Split(rest, ",") {
		if f != "" && !strings.HasPrefix(f, `"`) {
			out = append(out, f)
		}
	}
	return out
}

// robotEvent is one parsed robot-mode line: the implementation's internal
// parse vocabulary, consumed by the tracker. It never leaves the package —
// callers see only the narrowed Progress/Failed union.
type robotEvent struct {
	status     string // phase | subphase | title | save_result | title_saved | title_added | saving | makemkv_complete | prgv
	phase      string // phase label (PRGT/PRGC)
	title      int    // title count (PRGC discovery / MSG:5014)
	saved      int    // MSG:5004 saved count
	failed     int    // MSG:5004 failed count
	current    int    // PRGV current value
	max        int    // PRGV max value
	percent    float64
	titleIndex int // MSG:5017 1-based index of the just-saved title
	titleTotal int // MSG:5017 total titles in this rip
	message    string
}

func parseProgress(line string) *robotEvent {
	// PRGT: phase transition
	if matches := prgtRegex.FindStringSubmatch(line); matches != nil {
		return &robotEvent{status: "phase", phase: matches[1]}
	}

	// PRGC: sub-phase label, or "Title #N" discovery
	if matches := prgcRegex.FindStringSubmatch(line); matches != nil {
		name := matches[1]
		if tn := titleNumberRegex.FindStringSubmatch(name); tn != nil {
			n, _ := strconv.Atoi(tn[1])
			return &robotEvent{status: "title", title: n}
		}
		return &robotEvent{status: "subphase", phase: name}
	}

	// MSG:5004 final save count
	if matches := saveResultRegex.FindStringSubmatch(line); matches != nil {
		saved, _ := strconv.Atoi(matches[1])
		failed, _ := strconv.Atoi(matches[2])
		return &robotEvent{status: "save_result", saved: saved, failed: failed,
			message: fmt.Sprintf("%d titles saved, %d failed", saved, failed)}
	}

	// MSG:5017 per-title saved: index/total from the trailing numeric params,
	// falling back to an "N of M" pair inside the localized message text.
	// N3 — drives the "Saving title N of M" label in the UI.
	if m := msg5017Regex.FindStringSubmatch(line); m != nil {
		idx, total := 0, 0
		for _, tok := range robotTrailingParams(m[2]) {
			n, err := strconv.Atoi(tok)
			if err != nil || n <= 0 {
				continue
			}
			if idx == 0 {
				idx = n
			} else if total == 0 {
				total = n
			}
		}
		if idx == 0 || total == 0 {
			if p := savedOfRegex.FindStringSubmatch(m[1]); p != nil {
				a, _ := strconv.Atoi(p[1])
				b, _ := strconv.Atoi(p[2])
				if idx == 0 {
					idx = a
				}
				if total == 0 {
					total = b
				}
			}
		}
		if total < idx {
			total = idx
		}
		return &robotEvent{
			status:     "title_saved",
			titleIndex: idx,
			titleTotal: total,
			message:    fmt.Sprintf("Saving title %d of %d", idx, total),
		}
	}

	// MSG:3028 title-added messages
	if matches := titleAddedRegex.FindStringSubmatch(line); matches != nil {
		titleNum, _ := strconv.Atoi(matches[1])
		return &robotEvent{
			title:   titleNum,
			status:  "title_added",
			message: fmt.Sprintf("Title #%d discovered", titleNum),
		}
	}

	// MSG:5014 saving started
	if matches := ripStartedRegex.FindStringSubmatch(line); matches != nil {
		numTitles, _ := strconv.Atoi(matches[1])
		return &robotEvent{
			title:   numTitles,
			status:  "saving",
			message: fmt.Sprintf("Ripping %d title(s)", numTitles),
		}
	}

	// MSG:5011 completion (log only; never triggers completion — file writes may still be in progress)
	if ripCompleteRegex.MatchString(line) {
		return &robotEvent{status: "makemkv_complete"}
	}

	// PRGV: progress line — current,total,max
	if matches := prgvRegex.FindStringSubmatch(line); matches != nil {
		cur, _ := strconv.Atoi(matches[1])
		max, _ := strconv.Atoi(matches[3])
		if max == 0 {
			return nil
		}
		pct := 100.0 * float64(cur) / float64(max)
		return &robotEvent{status: "prgv", percent: pct, current: cur, max: max}
	}

	return nil
}

// mkvStats counts .mkv files and total bytes in a directory.
func mkvStats(dir string) (count int, sizeBytes int64) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, 0
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if strings.HasSuffix(strings.ToLower(e.Name()), ".mkv") {
			count++
			info, err := e.Info()
			if err == nil {
				sizeBytes += info.Size()
			}
		}
	}
	return count, sizeBytes
}

// mediaCapacityBytes reads the kernel-observed media capacity from sysfs.
// /sys/block/<name>/size is in 512-byte sectors. Returns 0 when unknown.
func mediaCapacityBytes(devPath string) int64 {
	name := strings.TrimPrefix(devPath, "/dev/")
	data, err := os.ReadFile("/sys/block/" + name + "/size")
	if err != nil {
		return 0
	}
	sectors, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	if err != nil || sectors <= 0 {
		return 0
	}
	return sectors * 512
}

// extractVersion parses the MakeMKV version from the MSG:1005 output line.
// Example: MSG:1005,0,1,"MakeMKV v2.0.0 linux(x64-release) started",...
func extractVersion(output string) string {
	for _, line := range strings.Split(output, "\n") {
		if strings.Contains(line, `MSG:1005`) {
			re := regexp.MustCompile(`MakeMKV\s+(v[\d.]+)`)
			if m := re.FindStringSubmatch(line); m != nil {
				return m[1]
			}
		}
	}
	return "unknown"
}

// DriveIndex derives the MakeMKV drive index from a device path like /dev/sr12.
// It parses the numeric suffix; /dev/sr0 → 0, /dev/sr1 → 1, /dev/sr12 → 12.
// Paths that do not match /dev/srN return 0 and log a warning.
func DriveIndex(devPath string) int {
	const prefix = "/dev/sr"
	if !strings.HasPrefix(devPath, prefix) {
		logger.Warn("DriveIndex: unrecognized device path", "path", devPath)
		return 0
	}
	suffix := devPath[len(prefix):]
	idx, err := strconv.Atoi(suffix)
	if err != nil {
		logger.Warn("DriveIndex: non-numeric suffix", "path", devPath)
		return 0
	}
	return idx
}

// errMSGTextRegex extracts the message text field of a robot-mode MSG line.
var errMSGTextRegex = regexp.MustCompile(`^MSG:\d+,\d+,\d+,"((?:[^"\\]|\\.)*)"`)

// makemkvErrorHint picks the most recent human-readable MSG text from the raw
// output tail so a failed rip reports MakeMKV's own reason (e.g. "Failed to
// open disc", "The program can't find any usable optical drives.") instead of
// the opaque bare "exit status 11". Scans backwards because the terminal
// error is emitted last; returns "" when the tail holds no usable text.
func makemkvErrorHint(lines []string) string {
	for i := len(lines) - 1; i >= 0; i-- {
		m := errMSGTextRegex.FindStringSubmatch(lines[i])
		if m == nil {
			continue
		}
		text := strings.TrimSpace(strings.ReplaceAll(m[1], `\"`, `"`))
		if text == "" || strings.Contains(text, "started") {
			continue // banner and empty messages are not failure reasons
		}
		return truncate(text, 200)
	}
	return ""
}
