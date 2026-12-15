package rip

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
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
)

// makeMKV implements the Ripper interface using the makemkvcon CLI.
type makeMKV struct {
	mu        sync.RWMutex
	version   string
	avail     bool
	lastCheck time.Time
	path      string
	// proc is the process seam: every makemkvcon invocation goes through
	// it (probe, drive enumeration, disc info, rip). Tests inject a fake.
	proc    runner
	rawMu   sync.Mutex
	rawFile *os.File
	rawPath string

	// minTitleLenSec guards the --minlength value (seconds) passed to Rip
	// invocations; written via SetMinTitleLength from the config PUT handler.
	minTitleLenMu  sync.Mutex
	minTitleLenSec int

	// probeMu serialises re-probes so concurrent IsAvailable calls share
	// one exec instead of stampeding makemkvcon.
	probeMu sync.Mutex

	// infoMu serialises the info-class invocations (availability probe,
	// drive enumeration, disc-info). MakeMKV is a single-instance
	// resource: two concurrent makemkvcon info runs can cross-read each
	// other's disc (ADR-0018 — both drives resolving at once served one
	// drive's title to the other card). Rip processes are NOT serialised:
	// they run concurrently by design, and the mutex is held only for the
	// short-lived info runs.
	infoMu sync.Mutex
}

// collectInfo runs one info-class makemkvcon invocation under infoMu.
// Every disc-info and enumeration call goes through this; the availability
// probe and Rip's mkv invocations go through collect/proc.run directly and
// stay concurrent. timeout, when positive, bounds only the invocation
// itself: the context is created after the lock is held, so waiting behind
// another drive's scan does not consume the budget (the 10s enumeration
// budget once expired while merely waiting, forcing the lying /dev/srN
// suffix fallback and cross-reading the other drive's disc).
func (m *makeMKV) collectInfo(ctx context.Context, timeout time.Duration, args []string, hook func(string)) (string, error) {
	waited := time.Now()
	m.infoMu.Lock()
	if d := time.Since(waited); d > 500*time.Millisecond {
		logger.Info("Info invocation waited for another makemkvcon info run", "waited_ms", d.Milliseconds(), "args", strings.Join(args, " "))
	}
	defer m.infoMu.Unlock()
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	return m.collect(ctx, args, hook)
}

// NewMakeMKV creates a new MakeMKV ripper.
func NewMakeMKV(path string) *makeMKV {
	m := &makeMKV{path: path, proc: &execRunner{path: path}}
	m.check()
	return m
}

// newMakeMKVWithRunner builds a makeMKV with an injected process runner —
// the test adapter. Unlike NewMakeMKV it does not probe availability.
func newMakeMKVWithRunner(path string, r runner) *makeMKV {
	return &makeMKV{path: path, proc: r}
}

// collect runs one makemkvcon invocation to completion and returns the
// merged output as a string plus the exit status. hook, when non-nil, sees
// each raw line as it arrives (the raw-capture path). A start failure
// returns the error with empty output.
func (m *makeMKV) collect(ctx context.Context, args []string, hook func(string)) (string, error) {
	lines, wait, err := m.proc.run(ctx, args)
	if err != nil {
		return "", err
	}
	var out strings.Builder
	for line := range lines {
		out.WriteString(line)
		out.WriteByte('\n')
		if hook != nil {
			hook(line)
		}
	}
	return out.String(), wait()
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

// openRawCapture lazily opens the raw capture file for the given operation.
// Returns nil if RIPLY_MAKEMKV_LOG is not set or if the file fails to open.
func (m *makeMKV) openRawCapture(op string) *os.File {
	path := os.Getenv(rawCaptureEnv)
	if path == "" {
		return nil
	}

	m.rawMu.Lock()
	defer m.rawMu.Unlock()

	// Reuse the same file for the process lifetime.
	if m.rawFile != nil && m.rawPath == path {
		return m.rawFile
	}

	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		logger.Warn("Failed to open MakeMKV raw capture log", "path", path, "error", err)
		return nil
	}

	m.rawFile = f
	m.rawPath = path
	logger.Info("MakeMKV raw capture", "path", path, "operation", op)
	return f
}

// writeRawLine writes a single raw line to the capture file.
func (m *makeMKV) writeRawLine(line string) {
	m.rawMu.Lock()
	defer m.rawMu.Unlock()

	if m.rawFile == nil {
		return
	}
	if _, err := fmt.Fprintln(m.rawFile, line); err != nil {
		logger.Warn("Failed to write MakeMKV raw capture", "error", err)
	}
}

// probe runs makemkvcon -r info disc:0 under a 3s timeout and reports what
// it saw. The old heuristic counted a timeout as "available" — that marks a
// hanging or wedged binary usable and, paired with one-shot checking at
// startup, kept Riply disabled until restart whenever MakeMKV was installed
// or removed after launch. A timeout now means unavailable unless the
// version banner (MSG:1005) had already been printed.
func (m *makeMKV) probe() (available bool, version string) {
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()

	// Plain collect, not collectInfo: the probe only greps the MSG:1005
	// version banner, so the MakeMKV single-instance cross-read (ADR-0018)
	// cannot corrupt its verdict — and serialising it would make every
	// IsAvailable caller (api handlers) block behind a 120s disc-info scan.
	s, err := m.collect(ctx, []string{"-r", "info", "disc:0"}, nil)
	if err != nil {
		if ctx.Err() != nil && strings.Contains(s, "MSG:1005") {
			// Timed out, but the banner proves the binary exists.
			return true, extractVersion(s)
		}
		return false, ""
	}
	return true, extractVersion(s)
}

func (m *makeMKV) check() {
	avail, version := m.probe()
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
			logger.Debug("MakeMKV probe failed (transient; version seen earlier)", "path", m.path)
		} else {
			logger.Warn("MakeMKV probe failed", "path", m.path)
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
func (m *makeMKV) enumerate(ctx context.Context) ([]driveEntry, error) {
	out, err := m.collectInfo(ctx, enumerateTimeout, []string{"-r", "info", "disc:9999"}, m.rawCaptureHook("enumerate"))
	if err != nil && ctx.Err() != nil {
		return nil, ctx.Err()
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

// entryForDevice picks the enumeration entry for an OS device path. A timed
// out or failed enumeration returns nil; an unmatched device falls back to
// the /dev/srN suffix index (L4, logged — the suffix can lie).
func (m *makeMKV) entryForDevice(ctx context.Context, devPath string) *driveEntry {
	fallback := DriveIndex(devPath)
	entries, err := m.enumerate(ctx)
	if err != nil || entries == nil {
		logger.Warn("enumerate failed; falling back to /dev/srN suffix",
			"path", devPath, "fallback_index", fallback, "error", err)
		return &driveEntry{Index: fallback}
	}
	for i := range entries {
		if entries[i].Device == devPath {
			if entries[i].Index != fallback {
				logger.Info("MakeMKV index differs from /dev/srN suffix",
					"path", devPath, "mk_index", entries[i].Index, "sr_suffix", fallback)
			}
			return &entries[i]
		}
	}
	logger.Warn("device not in makemkvcon enumeration; falling back to /dev/srN suffix",
		"path", devPath, "fallback_index", fallback)
	return &driveEntry{Index: fallback}
}

// resolveDriveIndex maps an OS device path (e.g. /dev/sr1) to the MakeMKV
// drive index. Kept as the index-only face of entryForDevice for Rip.
func (m *makeMKV) resolveDriveIndex(ctx context.Context, devPath string) int {
	return m.entryForDevice(ctx, devPath).Index
}

// GetDiscName resolves the disc name for the drive at devPath from one
// enumeration run (~1.6s, no title scan). The DRV disc-name column carries
// the raw volume label; "" when the line has none or the drive holds no
// media. This is the fast half of disc resolution — the title metadata
// scan (GetDiscHash) is the slow half and runs in the caller's own time.
func (m *makeMKV) GetDiscName(ctx context.Context, devPath string) (string, error) {
	entry := m.entryForDevice(ctx, devPath)
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if entry.Media && entry.Name != "" {
		logger.Info("Disc name from enumeration", "path", devPath, "disc", entry.Name, "mk_index", entry.Index)
		return entry.Name, nil
	}
	return "", nil
}

// GetDiscHash computes the disc fingerprint (SHA-256 over the sorted TINFO
// triples) for the drive at devPath with one full `info disc:N` run — no
// retry loop. MakeMKV emits TINFO only after its title scan finishes,
// which takes tens of seconds to minutes on a slow disc (#104); the caller
// schedules that cost off the disc-name path. Empty string when the scan
// yielded no TINFO metadata.
func (m *makeMKV) GetDiscHash(ctx context.Context, devPath string) (string, error) {
	idx := m.resolveDriveIndex(ctx, devPath)
	if err := ctx.Err(); err != nil {
		return "", err
	}
	info, _ := m.readDiscInfo(ctx, idx)
	logger.Info("Disc hash computed", "path", devPath, "hash", info.Hash)
	return info.Hash, nil
}

// enumerateTimeout bounds one `info disc:9999` drive enumeration.
const enumerateTimeout = 10 * time.Second

// discInfoTimeout bounds one `info` run. MakeMKV prints DRV/title lines early
// but only emits TINFO metadata (the disc-hash input, #104) after its title
// scan finishes, which can take tens of seconds on a slow disc — the old 10s
// cap killed the scan before any TINFO line appeared.
const discInfoTimeout = 120 * time.Second

// rawCaptureHook returns a hook that appends each raw robot-mode line to
// the capture file when RIPLY_MAKEMKV_LOG is set; nil otherwise.
func (m *makeMKV) rawCaptureHook(op string) func(string) {
	if m.openRawCapture(op) == nil {
		return nil
	}
	return m.writeRawLine
}

func (m *makeMKV) readDiscInfo(ctx context.Context, driveIdx int) (DiscInfo, bool) {
	// Raw capture hook, enabled lazily.
	hook := m.rawCaptureHook("info")

	// Scan the whole output: cancelling on title would truncate the TINFO
	// metadata the disc hash is computed from.
	out, _ := m.collectInfo(ctx, discInfoTimeout, []string{"-r", "info", fmt.Sprintf("disc:%d", driveIdx)}, hook)

	info := parseDiscInfo(out, driveIdx)
	logger.Debug("readDiscInfo result", "drive", driveIdx, "disc", info.Title, "hash", info.Hash)
	return info, hasMediaInOutput(out)
}

// hasMediaInOutput checks if any DRV line has a non-zero media flag (4th field).
func hasMediaInOutput(output string) bool {
	lines := strings.Split(output, "\n")
	for _, line := range lines {
		if m := drvRegex.FindStringSubmatch(line); m != nil {
			// m[4] is the flags field (AP_DskFsFlagXXX bitmask)
			if flags, err := strconv.Atoi(m[4]); err == nil && flags != 0 {
				return true
			}
		}
	}
	return false
}

func (m *makeMKV) Rip(ctx context.Context, devPath string, outDir string, totalBytes int64) <-chan Event {
	ch := make(chan Event, 16)
	driveIdx := m.resolveDriveIndex(ctx, devPath)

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

	lines, wait, err := m.proc.run(ctx, args)
	if err != nil {
		logger.Error("MakeMKV start failed", "error", err)
		ch <- Failed{Message: fmt.Sprintf("start: %v", err)}
		close(ch)
		return ch
	}

	// Open raw capture file if enabled.
	rawFile := m.openRawCapture("rip")
	logger.Info("MakeMKV started", "path", m.path)

	// Consumer: parse MakeMKV events, publish progress from bytes written.
	// All estimation state lives in the tracker (tracker.go); this loop is
	// plumbing: process lifecycle, raw capture, output-dir scans, channel
	// writes.
	go func() {
		defer close(ch)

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

		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()

		for {
			select {
			case line, ok := <-lines:
				if !ok {
					if err := wait(); err != nil && ctx.Err() == nil {
						logger.Error("MakeMKV exited with error", "error", err, "output_tail", strings.Join(rawTail, "\n"))
						msg := fmt.Sprintf("makemkvcon: %v", err)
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
				appendRaw(line)
				if rawFile != nil {
					m.writeRawLine(line)
				}
				p := parseProgress(line)
				if p != nil && tracker.onEvent(p) {
					count, bytes := mkvStats(outDir)
					ch <- tracker.sample(time.Now(), count, bytes)
				}
			case now := <-ticker.C:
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

// tryEjectCmd attempts to eject using the system eject utility.
func tryEjectCmd(ctx context.Context, devName string) error {
	cmd := exec.CommandContext(ctx, "eject", devName)
	out, err := cmd.CombinedOutput()
	if err == nil {
		return nil
	}
	logger.Debug("eject utility failed", "device", devName, "error", err, "output", string(out))
	return err
}

// drvRegex matches MakeMKV v2.0.0 DRV lines: DRV:index,visible,enabled,flags,"drive name","disc name","device"
var drvRegex = regexp.MustCompile(`^DRV:(\d+),(\d+),(\d+),(\d+),"([^"]+)","([^"]+)","([^"]*)"`)

// tinfoRegex matches title metadata: TINFO:titleIndex,code,flags,"value"
var tinfoRegex = regexp.MustCompile(`^TINFO:(\d+),(\d+),\d+,"(.*)"`)

// parseDiscInfo parses makemkvcon info output to extract disc info.
// MakeMKV v2.0.0 changed output format: DRV lines now contain disc name.
// Only the v2 robot-mode DRV format is supported; an older TITLE:/STREO:
// fallback once lived here but never matched real output and was removed.
//
// The disc hash is SHA-256 over the sorted (titleIndex, code, value) TINFO
// triples, so identically-named discs with different title structure hash
// differently while the same disc hashes stably across runs.
// parseDriveIndex selects the DRV line whose MakeMKV drive index equals
// driveIdx: `info disc:N` output carries DRV lines for ALL drives, each
// with that drive's own disc name, so the old first-valid-DVR-line pick
// served one drive's title to the other drive's card when both drives
// held discs. Returns -1 when no DRV line carries the index (older or
// degenerate output) so the caller can fall back.
func parseDriveIndex(line string) int {
	matches := drvRegex.FindStringSubmatch(line)
	if matches == nil {
		return -1
	}
	idx, err := strconv.Atoi(matches[1])
	if err != nil {
		return -1
	}
	return idx
}

func parseDiscInfo(output string, driveIdx int) DiscInfo {
	lines := strings.Split(output, "\n")

	var title string
	type titleMeta struct {
		pairs []string
	}
	metas := map[string]*titleMeta{}

	for _, line := range lines {
		// DRV format: DRV:index,visible,enabled,flags,"drive name","disc name","/dev/sr0"
		// matches[5]=drive name, matches[6]=disc name, matches[7]=device
		if matches := drvRegex.FindStringSubmatch(line); matches != nil {
			driveName := matches[5]
			discName := matches[6]
			if discName != "" {
				logger.Debug("parseDiscInfo DRV", "drive", driveName, "disc", discName)
			}
			// Only the requested drive's DRV line names this disc; the
			// enumeration section lists every drive's own disc name.
			if idx := parseDriveIndex(line); idx == driveIdx {
				if title == "" && discName != "" && discName != "DVDVolume" && discName != "Blu-ray Disc" {
					title = discName
					logger.Info("parseDiscInfo using disc name", "title", title, "drive_index", idx)
				}
			}
			continue
		}
		// TINFO:2,28,0,"0" — collect every (code,value) pair per title.
		if matches := tinfoRegex.FindStringSubmatch(line); matches != nil {
			idx, code := matches[1], matches[2]
			meta, ok := metas[idx]
			if !ok {
				meta = &titleMeta{}
				metas[idx] = meta
			}
			meta.pairs = append(meta.pairs, code+"="+matches[3])
		}
	}

	var hash string
	if len(metas) > 0 {
		ids := make([]string, 0, len(metas))
		for id := range metas {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		var b strings.Builder
		for _, id := range ids {
			meta := metas[id]
			sort.Strings(meta.pairs)
			b.WriteString(fmt.Sprintf("T%s;%s\n", id, strings.Join(meta.pairs, ";")))
		}
		sum := sha256.Sum256([]byte(b.String()))
		hash = hex.EncodeToString(sum[:])
	}

	return DiscInfo{
		Title: title,
		Hash:  hash,
	}
}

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
