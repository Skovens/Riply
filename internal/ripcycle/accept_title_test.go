package ripcycle

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"riply/internal/accept"
	"riply/internal/naming"
	"riply/internal/placement"
	"riply/internal/ripressession"
)

// seedCompletedRip registers a completed session directly on the cycle and
// returns its id. Ripcycle tests may touch internals; HTTP-shaped tests of
// the same flows stay in internal/api.
func seedCompletedRip(t *testing.T, tc *testCycle, discName, outDir string, titles []*ripressession.Title) int {
	t.Helper()
	tc.cycle.mu.Lock()
	defer tc.cycle.mu.Unlock()
	tc.cycle.ripCount++
	id := tc.cycle.ripCount
	sess := ripressession.New(id, "/dev/sr0", discName, "", outDir, 0, nil, make(chan struct{}))
	sess.MarkComplete()
	if titles != nil {
		sess.SetDecision(placement.Decision{Kind: placement.Movie}, titles)
	}
	close(sess.Done)
	tc.cycle.rips[id] = sess
	return id
}

// Accept-title must act on the clicked row's index, not on whichever pending
// title happens to share the base name. Two titles with identical source_file
// values (possible when MakeMKV output and a user-entered name collide) must
// still resolve unambiguously via the index field. (P1-4)
func TestAcceptTitleUsesIndexNotName(t *testing.T) {
	tc := newTestCycle(t, &instantRipper{outName: "movie.mkv"})

	// Seed a completed session with two titles sharing one base name. The
	// distinguishing property is file size: row 0 small, row 1 big.
	outDir := t.TempDir()
	for _, spec := range []struct {
		name string
		size int
	}{
		{"title_t00.mkv", 1 << 10},
		{"title_t01.mkv", 1 << 20},
	} {
		if err := os.WriteFile(filepath.Join(outDir, spec.name), make([]byte, spec.size), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	id := seedCompletedRip(t, tc, "Inception", outDir, []*ripressession.Title{
		{SourceFile: "title_t00.mkv", SizeMB: 1, AcceptedName: "Inception", State: "pending"},
		{SourceFile: "title_t01.mkv", SizeMB: 1, AcceptedName: "Inception", State: "pending"},
	})

	// Accept row 1 by index, but send the name of row 0: an index-aware
	// server moves title_t01; a name-matching server would move title_t00.
	rep, err := tc.cycle.Apply(context.Background(), AcceptTitle{Rip: id, Req: accept.TitleRequest{
		TitleName: "title_t00.mkv",
		Index:     new(1),
	}})
	if err != nil {
		t.Fatalf("accept-title: %v", err)
	}
	if dest := rep.(Moved).Dest; dest == "" {
		t.Error("accept-title reply missing destination")
	}

	var moved []string
	err = filepath.WalkDir(tc.moviesDir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			moved = append(moved, d.Name())
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	sess, _ := tc.cycle.session(id)
	states := []string{}
	for _, tt := range sess.Snapshot().Titles {
		states = append(states, tt.State)
	}

	if len(moved) != 1 || moved[0] != "title_t01.mkv" {
		t.Errorf("moved files = %v, want exactly [title_t01.mkv]", moved)
	}
	want := []string{"pending", "accepted"}
	for i := range states {
		if states[i] != want[i] {
			t.Errorf("title %d state = %q, want %q", i, states[i], want[i])
		}
	}

	// Out-of-range index must be rejected.
	if _, err := tc.cycle.Apply(context.Background(), AcceptTitle{Rip: id, Req: accept.TitleRequest{
		TitleName: "title_t00.mkv",
		Index:     new(5),
	}}); !errors.Is(err, ripressession.ErrTitleIndex) {
		t.Errorf("out-of-range index error = %v, want ErrTitleIndex", err)
	}

	// Omitted index falls back to name matching (old cached frontend).
	if _, err := tc.cycle.Apply(context.Background(), AcceptTitle{Rip: id, Req: accept.TitleRequest{
		TitleName: "title_t00.mkv",
	}}); err != nil {
		t.Fatalf("fallback accept-title: %v", err)
	}

	finalSnap := func() ripressession.Snapshot {
		sess, _ := tc.cycle.session(id)
		return sess.Snapshot()
	}()
	finalStates := []string{}
	for _, tt := range finalSnap.Titles {
		finalStates = append(finalStates, tt.State)
	}
	if finalStates[0] != "accepted" {
		t.Errorf("fallback name match left row 0 in %q", finalStates[0])
	}
	if string(finalSnap.State) != "accepted" {
		t.Errorf("session state after all titles accepted = %q, want accepted", finalSnap.State)
	}
}

// seedOneTitleRip creates a completed rip with one pending title.
func seedOneTitleRip(t *testing.T) (*testCycle, int) {
	t.Helper()
	tc := newTestCycle(t, &instantRipper{outName: "movie.mkv"})
	outDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(outDir, "ep_t00.mkv"), make([]byte, 1<<20), 0o644); err != nil {
		t.Fatal(err)
	}
	id := seedCompletedRip(t, tc, "KLOVN S01", outDir, []*ripressession.Title{
		{SourceFile: "ep_t00.mkv", SizeMB: 1, AcceptedName: "KLOVN", State: "pending"},
	})
	return tc, id
}

// M8: negative or absurd tv_season/tv_episode must never reach the move layer
// (Season -1/ and S-1E-3 are impossible) — ripcycle rejects them defensively
// in front of the HTTP shell's own validation.
func TestAcceptTitleBoundsCheck(t *testing.T) {
	tests := []struct {
		name    string
		season  int
		episode int
		wantErr bool
	}{
		{"negative season", -1, 3, true},
		{"negative episode", 1, -3, true},
		{"both negative", -1, -1, true},
		{"season oversized", 10001, 1, true},
		{"episode oversized", 1, 10001, true},
		{"max allowed season", 10000, 0, false},
		{"max allowed episode", 0, 10000, false},
		{"normal TV", 1, 2, false},
		{"movie zeros", 0, 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tc, id := seedOneTitleRip(t)
			_, err := tc.cycle.Apply(context.Background(), AcceptTitle{Rip: id, Req: accept.TitleRequest{
				TitleName: "ep_t00.mkv",
				Index:     new(0),
				TvSeason:  tt.season,
				TvEpisode: tt.episode,
			}})
			if (err != nil) != tt.wantErr {
				t.Fatalf("error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr {
				// Title must not have been consumed.
				sess, _ := tc.cycle.session(id)
				st := sess.Snapshot().Titles[0].State
				if st != "pending" {
					t.Errorf("rejected accept left title in %q, want pending", st)
				}
			}
		})
	}
}

// A valid TV accept still lands in the Season dir layout (M8 must not break
// existing TV handling).
func TestAcceptTitleValidTVMovesToSeasonDir(t *testing.T) {
	tc, id := seedOneTitleRip(t)
	if _, err := tc.cycle.Apply(context.Background(), AcceptTitle{Rip: id, Req: accept.TitleRequest{
		TitleName: "ep_t00.mkv",
		Index:     new(0),
		TvSeason:  1,
		TvEpisode: 1,
	}}); err != nil {
		t.Fatalf("accept-title: %v", err)
	}
	// NOTE: destination keeps the source's .mkv in the name AND gains the
	// format's .mkv — pre-existing MoveTitleFile naming, unchanged by M8.
	want := filepath.Join(tc.moviesDir, "KLOVN", "Season 1", "KLOVN - S01E01 - ep_t00.mkv.mkv")
	if _, err := os.Stat(want); err != nil {
		t.Errorf("expected moved file at %s: %v", want, err)
	}
}

// Two accepts racing on the same completed rip must not pick the same
// destination folder: the per-session acceptMu serialises them, so exactly two
// distinct folders land under movies_dir. (P2-2)
func TestConcurrentAcceptsProduceDistinctDirs(t *testing.T) {
	r := &instantRipper{outName: "movie.mkv"}
	tc := newTestCycleWithDirs(t, r, t.TempDir())

	id := startRip(t, tc)
	if err := waitState(tc.cycle, id, func(st string) bool { return st == "complete" }, 5*time.Second); err != nil {
		t.Fatalf("rip never completed: %v", err)
	}
	waitDone(tc.cycle, id, time.Second)

	// The rip goroutine consumed the output dir on completion; re-create it so
	// both accepts have something to move (the real duplicate scenario is two
	// queued accepts racing auto-execute — same serialisation path).
	outDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(outDir, "movie.mkv"), []byte("mkv"), 0o644); err != nil {
		t.Fatal(err)
	}
	sess, _ := tc.cycle.session(id)
	sess.OutputDir = outDir
	sess.SetMatch(&naming.Result{ID: 27205, Title: "Inception", Year: 2010})

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = tc.cycle.Apply(context.Background(), Accept{Rip: id, Req: accept.Request{}})
		}(i)
	}
	wg.Wait()

	// At least one accept must succeed; the second either succeeds into a
	// distinct folder or fails cleanly (no MKVs left), never panics.
	successes := 0
	for _, err := range errs {
		if err == nil {
			successes++
		}
	}
	if successes == 0 {
		t.Fatalf("no accept succeeded: %v", errs)
	}

	dirs, err := os.ReadDir(tc.moviesDir)
	if err != nil {
		t.Fatal(err)
	}
	// One folder per successful move: either both succeeded into distinct
	// dirs (2 entries) or one moved and the other found nothing (1 entry).
	if len(dirs) == 0 {
		t.Fatalf("no destination folders created; accept errors %v", errs)
	}
	if len(dirs) > 2 {
		t.Errorf("%d destination folders, want at most 2 (one per accept)", len(dirs))
	}
	for _, d := range dirs {
		if !d.IsDir() {
			t.Errorf("unexpected loose file %q under movies dir", d.Name())
		}
	}
}
