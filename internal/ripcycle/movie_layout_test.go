package ripcycle

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"riply/internal/accept"
	"riply/internal/library"
	"riply/internal/naming"
	"riply/internal/rip"
)

// movieRipper writes five MKVs with strongly varying sizes — one 40 MB main
// feature plus four small extras, the exact shape the size heuristic
// misclassifies as TV (min/max ratio far below 0.5). The TMDb match is a
// movie, so the resolved media type must force the movie layout regardless.
type movieRipper struct{}

func (r *movieRipper) GetDiscInfo(_ context.Context, _ string) (rip.DiscInfo, error) {
	return rip.DiscInfo{Title: "MASK"}, nil
}

func (r *movieRipper) Rip(ctx context.Context, _ string, outDir string, _ int64) <-chan rip.RipProgress {
	ch := make(chan rip.RipProgress, 8)
	go func() {
		defer close(ch)
		_ = os.MkdirAll(outDir, 0o755)
		// Main feature: largest file by far.
		_ = os.WriteFile(filepath.Join(outDir, "title_t01.mkv"), make([]byte, 40<<20), 0o644)
		// Four small extras.
		for i, name := range []string{"title_t00.mkv", "title_t02.mkv", "title_t03.mkv", "title_t04.mkv"} {
			_ = os.WriteFile(filepath.Join(outDir, name), make([]byte, (i+1)<<20), 0o644)
		}
		select {
		case <-ctx.Done():
		case ch <- rip.RipProgress{Status: "complete", Percent: 100}:
		}
	}()
	return ch
}

func (r *movieRipper) Eject(_ context.Context, _ string) error { return nil }
func (r *movieRipper) Version() string                         { return "test" }
func (r *movieRipper) IsAvailable() bool                       { return true }

// containsTVMarker reports whether a file name carries a TV episode marker.
func containsTVMarker(name string) bool {
	return strings.Contains(name, "S01E")
}

// Regression: a movie TMDb match on a disc whose file sizes classify as TV
// must still land in the movie layout — main at {Title} ({Year})/{Title} ({Year}).mkv,
// extras under Extras/ — never Season N/S01E0x. The queued drive-accept path
// is what mis-filed the real MASK rip.
func TestMovieTMDBMatchLandsMovieLayout(t *testing.T) {
	st, err := library.Open(filepath.Join(t.TempDir(), "library.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	tc := newTestCycleWithLib(t, &movieRipper{}, st)

	if _, err := tc.cycle.Apply(context.Background(), AcceptDrive{DrivePath: "/dev/sr0", Req: accept.Request{
		Provider: "tmdb",
		ExtID:    "12345",
		Title:    "The Mask",
		Year:     1994,
		IsTV:     false,
	}}); err != nil {
		t.Fatalf("drive accept: %v", err)
	}

	id := startRip(t, tc)
	if err := waitState(tc.cycle, id, func(st string) bool { return st == "accepted" }, 10*time.Second); err != nil {
		sess, _ := tc.cycle.session(id)
		errMsg := ""
		if sess != nil {
			errMsg = sess.Snapshot().Error
		}
		t.Fatalf("session never accepted: %v (err=%q)", err, errMsg)
	}
	waitDone(tc.cycle, id, 10*time.Second)

	moviesDir := tc.moviesDir
	titleDir := filepath.Join(moviesDir, "The Mask (1994)")
	mainFile := filepath.Join(titleDir, "The Mask (1994).mkv")
	if _, err := os.Stat(mainFile); err != nil {
		t.Fatalf("missing main movie file: %v", err)
	}

	// Extras must land under Extras/ with their original names.
	extrasDir := filepath.Join(titleDir, "Extras")
	for _, name := range []string{"title_t00.mkv", "title_t02.mkv", "title_t03.mkv", "title_t04.mkv"} {
		if _, err := os.Stat(filepath.Join(extrasDir, name)); err != nil {
			t.Errorf("missing extra %s: %v", name, err)
		}
	}

	// No TV layout may exist anywhere under the title folder.
	if _, err := os.Stat(filepath.Join(titleDir, "Season 1")); !os.IsNotExist(err) {
		t.Error("Season 1 directory produced for a movie TMDb match")
	}
	var tvFiles []string
	_ = filepath.Walk(moviesDir, func(path string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() && containsTVMarker(info.Name()) {
			tvFiles = append(tvFiles, path)
		}
		return nil
	})
	if len(tvFiles) > 0 {
		t.Errorf("TV-named files produced for a movie match: %v", tvFiles)
	}

	// The session must advertise the resolved movie type so the UI badge is right.
	sess, _ := tc.cycle.session(id)
	snap := sess.Snapshot()
	if snap.MediaType != "movie" {
		t.Errorf("session media_type = %q, want movie", snap.MediaType)
	}
	if snap.SeasonNumber != 0 {
		t.Errorf("session season_number = %d, want 0 for a movie", snap.SeasonNumber)
	}

	// The library entry must record the movie layout. Scan the moved files
	// into the store (the HTTP scan endpoint does exactly this scan call) so
	// the recorded entries and the scan-derived media_type are visible.
	if _, err := st.Scan(context.Background(), moviesDir, moviesDir); err != nil {
		t.Fatalf("library scan: %v", err)
	}
	snapshot, err := st.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range snapshot.Entries {
		if e.Title != "The Mask" {
			continue
		}
		found = true
		if e.MediaType != "movie" {
			t.Errorf("entry %q media_type = %q, want movie", e.OutputPath, e.MediaType)
		}
		if e.Season != 0 {
			t.Errorf("entry %q season = %d, want 0", e.OutputPath, e.Season)
		}
	}
	if !found {
		t.Error("The Mask missing from library entries")
	}
}

// TestDriveAcceptEmptyBodyPreservesYear verifies that a front-end drive-level
// Accept (empty request) copies the full stored TMDb match, including the
// year, so the move lands in {Title} ({Year})/{Title} ({Year}).mkv.
func TestDriveAcceptEmptyBodyPreservesYear(t *testing.T) {
	tc := newTestCycle(t, &movieRipper{})

	// Seed a TMDb match but send an empty-body accept, mirroring the UI.
	tc.cycle.mu.Lock()
	tc.cycle.providerMatches["/dev/sr0"] = naming.Result{ID: 12345, Title: "The Mask", Year: 1994, IsTV: false}
	tc.cycle.mu.Unlock()

	if _, err := tc.cycle.Apply(context.Background(), AcceptDrive{DrivePath: "/dev/sr0"}); err != nil {
		t.Fatalf("drive accept: %v", err)
	}

	id := startRip(t, tc)
	if err := waitState(tc.cycle, id, func(st string) bool { return st == "accepted" }, 10*time.Second); err != nil {
		t.Fatalf("session never accepted: %v", err)
	}
	waitDone(tc.cycle, id, 10*time.Second)

	titleDir := filepath.Join(tc.moviesDir, "The Mask (1994)")
	mainFile := filepath.Join(titleDir, "The Mask (1994).mkv")
	if _, err := os.Stat(mainFile); err != nil {
		t.Fatalf("missing main movie file with year: %v", err)
	}
}
