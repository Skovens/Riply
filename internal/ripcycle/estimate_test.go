package ripcycle

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"riply/internal/drive"
	"riply/internal/library"
	"riply/internal/metrics"
	"riply/internal/rip"
	"riply/internal/sse"
)

// estimateResolver is the DiscResolver fake: the scan returns fixed sizes
// (or an error) and counts its calls. started/release park the scan so a
// test can observe it running.
type estimateResolver struct {
	sizes   []int64
	err     error
	calls   atomic.Int64
	started chan struct{} // non-nil: closed when the scan begins
	release chan struct{} // non-nil: the scan blocks on it
}

func (r *estimateResolver) GetDiscName(context.Context, string) (string, error) { return "", nil }
func (r *estimateResolver) GetTitleSizes(context.Context, string) ([]int64, error) {
	r.calls.Add(1)
	if r.started != nil {
		close(r.started)
	}
	if r.release != nil {
		<-r.release
	}
	return r.sizes, r.err
}

// idleRipper satisfies Ripper with no rip at all: the estimate command
// never rips.
type idleRipper struct{ baseRipper }

func (idleRipper) Rip(context.Context, string, string, int64) <-chan rip.Event {
	ch := make(chan rip.Event)
	close(ch)
	return ch
}

// newEstimateCycle is newTestCycleFull with a DiscResolver wired in — the
// title-scan seam the EstimateDrive command needs.
func newEstimateCycle(t *testing.T, resolver rip.DiscResolver) *testCycle {
	t.Helper()
	scanner := drive.New()
	scanner.ApplyEvent(drive.DiscEvent{EventType: drive.DriveDiscovered, Path: "/dev/sr0"})
	scanner.ApplyEvent(drive.DiscEvent{EventType: drive.DiscInserted, Path: "/dev/sr0"})
	scanner.CommitReady("/dev/sr0", "KLOVN", scanner.InsertGeneration("/dev/sr0"))
	tempDir, moviesDir := t.TempDir(), t.TempDir()
	tc := &testCycle{
		scanner:   scanner,
		cfgSnap:   Snapshot{TempDir: tempDir, MoviesDir: moviesDir, TVDir: moviesDir, AutoSequence: true, AutoRip: true},
		tempDir:   tempDir,
		moviesDir: moviesDir,
	}
	tc.cycle = New(Deps{
		Cfg:      func() Snapshot { return tc.cfgSnap },
		Scanner:  scanner,
		Ripper:   idleRipper{},
		Resolver: resolver,
		Lib:      nil,
		SSE:      sse.New(),
		Metrics:  &metrics.Metrics{},
	})
	return tc
}

func TestEstimateDriveRunsScanStoresAndPublishes(t *testing.T) {
	res := &estimateResolver{sizes: []int64{400 << 20, 350 << 20, 40 << 20}}
	tc := newEstimateCycle(t, res)
	// A TV pick must be stored: the estimate scans only for a TV match.
	if _, err := tc.cycle.Apply(context.Background(), SetName{
		DrivePath: "/dev/sr0", Title: "KLOVN", Provider: "tmdb", ExtID: "42",
		IsTV: true, TvSeason: 1, TvEpisode: 1, TvCount: 3,
	}); err != nil {
		t.Fatalf("tv set name: %v", err)
	}
	sub := tc.cycle.sse.Subscribe()
	defer tc.cycle.sse.Unsubscribe(sub)

	rep, err := tc.cycle.Apply(context.Background(), EstimateDrive{DrivePath: "/dev/sr0"})
	if err != nil {
		t.Fatalf("estimate drive: %v", err)
	}
	if _, ok := rep.(Done); !ok {
		t.Fatalf("reply = %T, want Done", rep)
	}

	// The event lands with the drive and the main-view invalidation.
	ev := waitEvent(t, sub, "episode_estimate")
	if ev.Drive != "/dev/sr0" {
		t.Errorf("episode_estimate drive = %q, want /dev/sr0", ev.Drive)
	}
	if len(ev.Views) != 1 || ev.Views[0] != "main" {
		t.Errorf("episode_estimate views = %v, want [main]", ev.Views)
	}

	// The stored count (3 here) serves the drive row only through the
	// View's TV gate.
	row := driveRow(tc.cycle, "/dev/sr0")
	if row.EpisodeEstimate != 2 {
		t.Errorf("episode_estimate = %d, want 2", row.EpisodeEstimate)
	}
	if row.MediaType != "tv" {
		t.Errorf("media_type = %q, want tv", row.MediaType)
	}

	// A second command while an estimate is already stored is a no-op.
	if _, err := tc.cycle.Apply(context.Background(), EstimateDrive{DrivePath: "/dev/sr0"}); err != nil {
		t.Fatalf("second estimate drive: %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	if res.calls.Load() != 1 {
		t.Errorf("resolver called %d times, want 1", res.calls.Load())
	}
}

// The View gate: a cluster of 1 is indistinguishable from a movie — the
// count is stored (0/1 stay disc facts) but the row serves none.
func TestEstimateDriveViewGatesClusterOfOne(t *testing.T) {
	res := &estimateResolver{sizes: []int64{400 << 20}}
	tc := newEstimateCycle(t, res)
	if _, err := tc.cycle.Apply(context.Background(), SetName{
		DrivePath: "/dev/sr0", Title: "KLOVN", Provider: "tmdb", ExtID: "42",
		IsTV: true, TvSeason: 1, TvEpisode: 1, TvCount: 1,
	}); err != nil {
		t.Fatalf("tv set name: %v", err)
	}
	if _, err := tc.cycle.Apply(context.Background(), EstimateDrive{DrivePath: "/dev/sr0"}); err != nil {
		t.Fatalf("estimate drive: %v", err)
	}
	if err := waitRipsIdle(tc.cycle, 5*time.Second); err != nil {
		t.Fatalf("scan goroutine did not exit: %v", err)
	}
	if n, ok := tc.cycle.positions.Estimate("/dev/sr0"); !ok || n != 1 {
		t.Errorf("stored estimate = %d, %v; want 1, true", n, ok)
	}
	if row := driveRow(tc.cycle, "/dev/sr0"); row.EpisodeEstimate != 0 {
		t.Errorf("row episode_estimate = %d, want 0 (cluster of 1)", row.EpisodeEstimate)
	}
}

// A disc with no naming match is measured all the same: the estimate is a
// disc fact, not a match fact.
func TestEstimateDriveScansWithoutMatch(t *testing.T) {
	res := &estimateResolver{sizes: []int64{400 << 20, 350 << 20}}
	tc := newEstimateCycle(t, res)
	if _, err := tc.cycle.Apply(context.Background(), EstimateDrive{DrivePath: "/dev/sr0"}); err != nil {
		t.Fatalf("estimate drive: %v", err)
	}
	if err := waitRipsIdle(tc.cycle, 5*time.Second); err != nil {
		t.Fatalf("scan goroutine did not exit: %v", err)
	}
	if res.calls.Load() != 1 {
		t.Errorf("resolver called %d times, want 1", res.calls.Load())
	}
	if row := driveRow(tc.cycle, "/dev/sr0"); row.MediaType != "tv" {
		t.Errorf("media_type = %q, want tv (cluster of 2, no match)", row.MediaType)
	}
}

// A movie pick is measured too: the layout outranks the naming match for
// kind, and a movie-named TV disc must show the contradiction.
func TestEstimateDriveScansForMoviePick(t *testing.T) {
	res := &estimateResolver{sizes: []int64{400 << 20, 350 << 20, 380 << 20, 40 << 20}}
	tc := newEstimateCycle(t, res)
	if _, err := tc.cycle.Apply(context.Background(), SetName{
		DrivePath: "/dev/sr0", Title: "Inception", Manual: true,
	}); err != nil {
		t.Fatalf("movie set name: %v", err)
	}
	if _, err := tc.cycle.Apply(context.Background(), EstimateDrive{DrivePath: "/dev/sr0"}); err != nil {
		t.Fatalf("estimate drive: %v", err)
	}
	if err := waitRipsIdle(tc.cycle, 5*time.Second); err != nil {
		t.Fatalf("scan goroutine did not exit: %v", err)
	}
	if res.calls.Load() != 1 {
		t.Errorf("resolver called %d times, want 1", res.calls.Load())
	}
	// The kind override in the View: movie match + count 3 → tv row, the
	// match's identity (title) untouched.
	row := driveRow(tc.cycle, "/dev/sr0")
	if row.MediaType != "tv" {
		t.Errorf("media_type = %q, want tv (estimate 3 outranks the movie match)", row.MediaType)
	}
	if row.EpisodeEstimate != 3 {
		t.Errorf("episode_estimate = %d, want 3", row.EpisodeEstimate)
	}
	if row.CanonicalName != "Inception" {
		t.Errorf("canonical_name = %q, want Inception (identity stays the match's)", row.CanonicalName)
	}
}

// A cluster of 1 keeps the naming match's kind: indistinguishable from a
// movie.
func TestEstimateCountOneKeepsMatchKind(t *testing.T) {
	res := &estimateResolver{sizes: []int64{400 << 20}}
	tc := newEstimateCycle(t, res)
	if _, err := tc.cycle.Apply(context.Background(), SetName{
		DrivePath: "/dev/sr0", Title: "Inception", Manual: true,
	}); err != nil {
		t.Fatalf("movie set name: %v", err)
	}
	if _, err := tc.cycle.Apply(context.Background(), EstimateDrive{DrivePath: "/dev/sr0"}); err != nil {
		t.Fatalf("estimate drive: %v", err)
	}
	if err := waitRipsIdle(tc.cycle, 5*time.Second); err != nil {
		t.Fatalf("scan goroutine did not exit: %v", err)
	}
	row := driveRow(tc.cycle, "/dev/sr0")
	if row.MediaType == "tv" {
		t.Errorf("media_type = %q, want not tv (cluster of 1)", row.MediaType)
	}
	if row.EpisodeEstimate != 0 {
		t.Errorf("episode_estimate = %d, want 0", row.EpisodeEstimate)
	}
}

// Every disc notice clears the estimate with the rest of the position: a
// new disc never sees the old count.
func TestEstimateClearedOnDiscNotice(t *testing.T) {
	res := &estimateResolver{sizes: []int64{400 << 20, 350 << 20}}
	tc := newEstimateCycle(t, res)
	if _, err := tc.cycle.Apply(context.Background(), SetName{
		DrivePath: "/dev/sr0", Title: "KLOVN", Provider: "tmdb", ExtID: "42",
		IsTV: true, TvSeason: 1, TvEpisode: 1, TvCount: 2,
	}); err != nil {
		t.Fatalf("tv set name: %v", err)
	}
	if _, err := tc.cycle.Apply(context.Background(), EstimateDrive{DrivePath: "/dev/sr0"}); err != nil {
		t.Fatalf("estimate drive: %v", err)
	}
	if err := waitRipsIdle(tc.cycle, 5*time.Second); err != nil {
		t.Fatalf("scan goroutine did not exit: %v", err)
	}
	if row := driveRow(tc.cycle, "/dev/sr0"); row.EpisodeEstimate != 2 {
		t.Fatalf("episode_estimate = %d, want 2", row.EpisodeEstimate)
	}

	// Disc gone: the estimate dies with the disc.
	tc.scanner.ApplyEvent(drive.DiscEvent{EventType: drive.DriveRemoved, Path: "/dev/sr0"})
	if row := driveRow(tc.cycle, "/dev/sr0"); row.EpisodeEstimate != 0 {
		t.Errorf("after disc gone, episode_estimate = %d, want 0", row.EpisodeEstimate)
	}
}

// A failed scan logs and stores nothing; a later command may retry.
func TestEstimateDriveScanFailure(t *testing.T) {
	res := &estimateResolver{err: errors.New("disc read error")}
	tc := newEstimateCycle(t, res)
	if _, err := tc.cycle.Apply(context.Background(), SetName{
		DrivePath: "/dev/sr0", Title: "KLOVN", Provider: "tmdb", ExtID: "42",
		IsTV: true,
	}); err != nil {
		t.Fatalf("tv set name: %v", err)
	}
	if _, err := tc.cycle.Apply(context.Background(), EstimateDrive{DrivePath: "/dev/sr0"}); err != nil {
		t.Fatalf("estimate drive: %v", err)
	}
	if err := waitRipsIdle(tc.cycle, 5*time.Second); err != nil {
		t.Fatalf("scan goroutine did not exit: %v", err)
	}
	if _, stored := tc.cycle.positions.Estimate("/dev/sr0"); stored {
		t.Error("failed scan must not store an estimate")
	}
	// Retry: still runnable after the in-flight mark cleared.
	if _, err := tc.cycle.Apply(context.Background(), EstimateDrive{DrivePath: "/dev/sr0"}); err != nil {
		t.Fatalf("retry estimate drive: %v", err)
	}
	if err := waitRipsIdle(tc.cycle, 5*time.Second); err != nil {
		t.Fatalf("retry goroutine did not exit: %v", err)
	}
	if res.calls.Load() != 2 {
		t.Errorf("resolver called %d times, want 2", res.calls.Load())
	}
}

// newEstimateCycleWithLib is newEstimateCycle with a real library store
// wired in — the disc_facts cache seam.
func newEstimateCycleWithLib(t *testing.T, resolver rip.DiscResolver) (*testCycle, *library.Store) {
	t.Helper()
	scanner := drive.New()
	scanner.ApplyEvent(drive.DiscEvent{EventType: drive.DriveDiscovered, Path: "/dev/sr0"})
	scanner.ApplyEvent(drive.DiscEvent{EventType: drive.DiscInserted, Path: "/dev/sr0"})
	scanner.CommitReady("/dev/sr0", "KLOVN", scanner.InsertGeneration("/dev/sr0"))
	tempDir, moviesDir := t.TempDir(), t.TempDir()
	lib, err := library.Open(filepath.Join(t.TempDir(), "library.db"))
	if err != nil {
		t.Fatalf("open library: %v", err)
	}
	t.Cleanup(func() { lib.Close() })
	tc := &testCycle{
		scanner:   scanner,
		cfgSnap:   Snapshot{TempDir: tempDir, MoviesDir: moviesDir, TVDir: moviesDir, AutoSequence: true, AutoRip: true},
		tempDir:   tempDir,
		moviesDir: moviesDir,
	}
	tc.cycle = New(Deps{
		Cfg:      func() Snapshot { return tc.cfgSnap },
		Scanner:  scanner,
		Ripper:   idleRipper{},
		Resolver: resolver,
		Lib:      lib,
		SSE:      sse.New(),
		Metrics:  &metrics.Metrics{},
	})
	return tc, lib
}

// Cache roundtrip: a stored disc fact answers the estimate instantly — no
// scan — and the count still lands beside the position and in the event.
func TestEstimateDriveCacheHitSkipsScan(t *testing.T) {
	res := &estimateResolver{sizes: []int64{400 << 20, 350 << 20, 380 << 20}}
	tc, lib := newEstimateCycleWithLib(t, res)
	if !lib.SaveDiscFacts("KLOVN", 4) {
		t.Fatal("save disc facts")
	}
	sub := tc.cycle.sse.Subscribe()
	defer tc.cycle.sse.Unsubscribe(sub)

	if _, err := tc.cycle.Apply(context.Background(), EstimateDrive{DrivePath: "/dev/sr0"}); err != nil {
		t.Fatalf("estimate drive: %v", err)
	}
	if err := waitRipsIdle(tc.cycle, 5*time.Second); err != nil {
		t.Fatalf("estimate goroutine did not exit: %v", err)
	}
	if res.calls.Load() != 0 {
		t.Errorf("resolver called %d times, want 0 (cache hit)", res.calls.Load())
	}
	if n, ok := tc.cycle.positions.Estimate("/dev/sr0"); !ok || n != 4 {
		t.Errorf("stored estimate = %d, %v; want 4, true", n, ok)
	}
	ev := waitEvent(t, sub, "episode_estimate")
	if ev.Drive != "/dev/sr0" {
		t.Errorf("episode_estimate drive = %q, want /dev/sr0", ev.Drive)
	}
}

// Cache miss: the scan runs and its count lands in the cache for the next
// disc with the same name.
func TestEstimateDriveScanSavesCache(t *testing.T) {
	res := &estimateResolver{sizes: []int64{400 << 20, 350 << 20, 380 << 20}}
	tc, lib := newEstimateCycleWithLib(t, res)
	if _, ok := lib.GetDiscFacts("KLOVN"); ok {
		t.Fatal("cache seeded, want empty")
	}
	if _, err := tc.cycle.Apply(context.Background(), EstimateDrive{DrivePath: "/dev/sr0"}); err != nil {
		t.Fatalf("estimate drive: %v", err)
	}
	if err := waitRipsIdle(tc.cycle, 5*time.Second); err != nil {
		t.Fatalf("scan goroutine did not exit: %v", err)
	}
	if res.calls.Load() != 1 {
		t.Errorf("resolver called %d times, want 1", res.calls.Load())
	}
	if n, ok := lib.GetDiscFacts("KLOVN"); !ok || n != 3 {
		t.Errorf("cached facts = %d, %v; want 3, true", n, ok)
	}
}

// A failed scan leaves the cache untouched.
func TestEstimateDriveScanFailureKeepsCache(t *testing.T) {
	res := &estimateResolver{err: errors.New("disc read error")}
	tc, lib := newEstimateCycleWithLib(t, res)
	lib.SaveDiscFacts("OTHERDISC", 7)
	if _, err := tc.cycle.Apply(context.Background(), EstimateDrive{DrivePath: "/dev/sr0"}); err != nil {
		t.Fatalf("estimate drive: %v", err)
	}
	if err := waitRipsIdle(tc.cycle, 5*time.Second); err != nil {
		t.Fatalf("scan goroutine did not exit: %v", err)
	}
	if _, ok := lib.GetDiscFacts("KLOVN"); ok {
		t.Error("failed scan must not seed the cache")
	}
	if n, ok := lib.GetDiscFacts("OTHERDISC"); !ok || n != 7 {
		t.Errorf("other disc's cached facts = %d, %v; want 7, true", n, ok)
	}
}

// The estimate auto-runs at the naming settle: a disc notice whose naming
// settles immediately (auto-naming off) triggers one scan without any
// search-open POST. waitEstimate polls the stored position — the Disc hook
// schedules the estimate on its own goroutine, so no wait barrier precedes
// the wg.Add.
func waitEstimate(t *testing.T, c *Cycle, path string, timeout time.Duration) (int, bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if n, ok := c.positions.Estimate(path); ok {
			return n, true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return 0, false
}

func TestEstimateAutoRunsAtNamingSettle(t *testing.T) {
	res := &estimateResolver{sizes: []int64{400 << 20, 350 << 20}}
	tc := newEstimateCycle(t, res)
	tc.cycle.Disc(drive.DiscNotice{Kind: drive.NoticeReady, Drive: "/dev/sr0", DiscName: "KLOVN"})
	if _, ok := waitEstimate(t, tc.cycle, "/dev/sr0", 5*time.Second); !ok {
		t.Fatal("auto-run estimate not stored")
	}
	if res.calls.Load() != 1 {
		t.Errorf("resolver called %d times, want 1", res.calls.Load())
	}

	// Already stored: a re-settled naming (and the search-open fallback)
	// scans no more.
	tc.cycle.Disc(drive.DiscNotice{Kind: drive.NoticeReady, Drive: "/dev/sr0", DiscName: "KLOVN"})
	if err := waitRipsIdle(tc.cycle, 5*time.Second); err != nil {
		t.Fatalf("second estimate goroutine did not exit: %v", err)
	}
	if _, err := tc.cycle.Apply(context.Background(), EstimateDrive{DrivePath: "/dev/sr0"}); err != nil {
		t.Fatalf("fallback estimate drive: %v", err)
	}
	if res.calls.Load() != 1 {
		t.Errorf("resolver called %d times after settle repeat, want 1", res.calls.Load())
	}
}

// The in-flight mark prevents a double-scan when two commands race.
func TestEstimateDriveNoDoubleScanWhileRunning(t *testing.T) {
	res := &estimateResolver{
		sizes:   []int64{400 << 20, 350 << 20},
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	tc := newEstimateCycle(t, res)

	if _, err := tc.cycle.Apply(context.Background(), SetName{
		DrivePath: "/dev/sr0", Title: "KLOVN", Provider: "tmdb", ExtID: "42",
		IsTV: true,
	}); err != nil {
		t.Fatalf("tv set name: %v", err)
	}
	if _, err := tc.cycle.Apply(context.Background(), EstimateDrive{DrivePath: "/dev/sr0"}); err != nil {
		t.Fatalf("estimate drive: %v", err)
	}
	<-res.started
	// While parked, a second command must not queue a second scan.
	if _, err := tc.cycle.Apply(context.Background(), EstimateDrive{DrivePath: "/dev/sr0"}); err != nil {
		t.Fatalf("second estimate drive: %v", err)
	}
	close(res.release)
	if err := waitRipsIdle(tc.cycle, 5*time.Second); err != nil {
		t.Fatalf("scan goroutine did not exit: %v", err)
	}
	if res.calls.Load() != 1 {
		t.Errorf("resolver called %d times, want 1", res.calls.Load())
	}
}
