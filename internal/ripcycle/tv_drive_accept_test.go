package ripcycle

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"riply/internal/accept"
	"riply/internal/library"
	"riply/internal/rip"
)

// tvRipper writes two MKVs of different sizes and completes immediately.
// Sizes are deliberately close-to-equal so the classifier could go either way;
// the test forces TV-ness through the accept request metadata.
type tvRipper struct{}

func (r *tvRipper) GetDiscInfo(_ context.Context, _ string) (rip.DiscInfo, error) {
	return rip.DiscInfo{Title: "KLOVN"}, nil
}

func (r *tvRipper) Rip(ctx context.Context, _ string, outDir string, _ int64) <-chan rip.RipProgress {
	ch := make(chan rip.RipProgress, 4)
	go func() {
		defer close(ch)
		_ = os.MkdirAll(outDir, 0o755)
		// title_t01 is the biggest file → becomes episode 1.
		_ = os.WriteFile(filepath.Join(outDir, "title_t01.mkv"), make([]byte, 1<<20), 0o644)
		_ = os.WriteFile(filepath.Join(outDir, "title_t00.mkv"), make([]byte, 512), 0o644)
		select {
		case <-ctx.Done():
		case ch <- rip.RipProgress{Status: "complete", Percent: 100}:
		}
	}()
	return ch
}

func (r *tvRipper) Eject(_ context.Context, _ string) error { return nil }
func (r *tvRipper) Version() string                         { return "test" }
func (r *tvRipper) IsAvailable() bool                       { return true }

// N1 acceptance: drive-level Accept with known TV metadata must land files
// at {Series} ({Year})/Season {N}/{Series} - S{NN}E{NN} - {Title}.mkv, keep
// them TV after a library scan, and advance next-up.
func TestDriveAcceptTVLandsSeasonLayout(t *testing.T) {
	st, err := library.Open(filepath.Join(t.TempDir(), "library.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	tc := newTestCycleWithLib(t, &tvRipper{}, st)

	if _, err := tc.cycle.Apply(context.Background(), AcceptDrive{DrivePath: "/dev/sr0", Req: accept.Request{
		Provider:  "tmdb",
		ExtID:     "42",
		Title:     "KLOVN",
		Year:      2010,
		IsTV:      true,
		TvSeason:  1,
		TvEpisode: 1,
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
	seasonDir := filepath.Join(moviesDir, "KLOVN (2010)", "Season 1")

	ep1 := filepath.Join(seasonDir, "KLOVN - S01E01 - title_t01.mkv") // biggest → first
	ep2 := filepath.Join(seasonDir, "KLOVN - S01E02 - title_t00.mkv")
	for _, p := range []string{ep1, ep2} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("missing episode file %v: %v", p, err)
		}
	}
	if _, err := os.Stat(filepath.Join(moviesDir, "KLOVN (2010)", "KLOVN.mkv")); err == nil {
		t.Error("movie-layout file produced for a TV drive accept")
	}

	// Scan the moved files into the store (the HTTP scan endpoint does
	// exactly this scan call) so the entries stay TV and next-up advances.
	if _, err := st.Scan(context.Background(), moviesDir, moviesDir); err != nil {
		t.Fatalf("library scan: %v", err)
	}
	snapshot, err := st.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	tvCount := 0
	for _, e := range snapshot.Entries {
		if e.Title != "KLOVN" {
			continue
		}
		if e.MediaType != "tv" {
			t.Errorf("entry %q scanned as %q, want tv", e.OutputPath, e.MediaType)
		}
		tvCount++
	}
	if tvCount != 2 {
		t.Errorf("scanned KLOVN tv entries = %d, want 2", tvCount)
	}
	found := false
	for _, se := range snapshot.Series {
		if se.Title == "KLOVN" {
			found = true
			if se.NextSeason != 1 || se.NextEpisode != 3 {
				t.Errorf("next up = S%02dE%02d, want S01E03", se.NextSeason, se.NextEpisode)
			}
		}
	}
	if !found {
		t.Error("KLOVN missing from series aggregation")
	}
}
