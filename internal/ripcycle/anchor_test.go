package ripcycle

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"riply/internal/rip"

	"riply/internal/accept"
	"riply/internal/placement"
	rs "riply/internal/ripressession"
)

// anchorRipper writes three similar-size MKVs and one small extra, then
// completes — the Episode-estimate fixture shape (placement_test.go's
// writeMKV pattern): the three large files cluster, the small one is an
// extra. `block`, when set, parks the rip so a test can inspect the queued
// request before completion executes it.
type anchorRipper struct {
	baseRipper
	block chan struct{}
}

func (r *anchorRipper) GetDiscName(_ context.Context, _ string) (string, error) {
	return "KLOVN", nil
}

func (r *anchorRipper) Rip(ctx context.Context, _ string, outDir string, _ int64) <-chan rip.Event {
	ch := make(chan rip.Event, 4)
	go func() {
		defer close(ch)
		_ = os.MkdirAll(outDir, 0o755)
		for i := range 3 {
			_ = os.WriteFile(filepath.Join(outDir, "title_t0"+itoa(i+1)+".mkv"), make([]byte, 1<<20), 0o644)
		}
		_ = os.WriteFile(filepath.Join(outDir, "title_t00.mkv"), make([]byte, 512), 0o644)
		if r.block != nil {
			select {
			case <-ctx.Done():
				return
			case <-r.block:
			}
		}
	}()
	return ch
}

// driveRow pulls one drive card out of the View.
func driveRow(c *Cycle, path string) DriveRow {
	for _, d := range c.View(context.Background()).Drives {
		if d.Path == path {
			return d
		}
	}
	return DriveRow{}
}

// ripRow pulls one rip row out of the View.
func ripRow(c *Cycle, id int) RipRow {
	for _, r := range c.View(context.Background()).Rips {
		if r.ID == id {
			return r
		}
	}
	return RipRow{}
}

// pendingAcceptOf reads the session's queued request (the rip-start
// adoption's wire shape).
func pendingAcceptOf(t *testing.T, c *Cycle, id int) *rs.QueuedRequest {
	t.Helper()
	sess, ok := c.session(id)
	if !ok {
		t.Fatal("session missing")
	}
	return sess.Snapshot().PendingAccept
}

// TestSetNameStoresAnchor pins the pick face: a TV pick's
// TvSeason/TvEpisode/TvCount land on the drive's naming position and the
// View serves them as the row's anchor; a later pick replaces it; a movie
// pick leaves none.
func TestSetNameStoresAnchor(t *testing.T) {
	tc := newTestCycle(t, &anchorRipper{})
	ctx := context.Background()

	if _, err := tc.cycle.Apply(ctx, SetName{
		DrivePath: "/dev/sr0", Title: "KLOVN", Provider: "tmdb", ExtID: "42",
		IsTV: true, TvSeason: 2, TvEpisode: 5, TvCount: 3,
	}); err != nil {
		t.Fatalf("tv set name: %v", err)
	}
	if row := driveRow(tc.cycle, "/dev/sr0"); row.Anchor == nil || row.Anchor.Season != 2 || row.Anchor.Episode != 5 || row.Anchor.Count != 3 {
		t.Fatalf("drive anchor = %+v, want {2 5 3}", row.Anchor)
	}

	// A later pick on the same drive replaces the anchor.
	if _, err := tc.cycle.Apply(ctx, SetName{
		DrivePath: "/dev/sr0", Title: "KLOVN", Provider: "tmdb", ExtID: "42",
		IsTV: true, TvSeason: 1, TvEpisode: 1, TvCount: 4,
	}); err != nil {
		t.Fatalf("second set name: %v", err)
	}
	if row := driveRow(tc.cycle, "/dev/sr0"); row.Anchor == nil || row.Anchor.Count != 4 {
		t.Fatalf("replaced anchor = %+v, want count 4", row.Anchor)
	}

	// A manual movie pick clears it: no anchor on the row.
	if _, err := tc.cycle.Apply(ctx, SetName{
		DrivePath: "/dev/sr0", Title: "Inception", Manual: true,
	}); err != nil {
		t.Fatalf("movie set name: %v", err)
	}
	if row := driveRow(tc.cycle, "/dev/sr0"); row.Anchor != nil {
		t.Fatalf("movie pick anchor = %+v, want none", row.Anchor)
	}
}

// TestAcceptDriveAdoptsAnchor pins the empty-body accept: the frontend's
// post-pick accept sends no position, so the drive's stored anchor — season,
// episode and count — adopts into the queued request at rip start.
func TestAcceptDriveAdoptsAnchor(t *testing.T) {
	rip := &anchorRipper{block: make(chan struct{})}
	tc := newTestCycle(t, rip)
	ctx := context.Background()

	// The pick stores the anchor on the naming position.
	if _, err := tc.cycle.Apply(ctx, SetName{
		DrivePath: "/dev/sr0", Title: "KLOVN", Provider: "tmdb", ExtID: "42",
		IsTV: true, TvSeason: 1, TvEpisode: 3, TvCount: 3,
	}); err != nil {
		t.Fatalf("set name: %v", err)
	}
	// The empty-body accept adopts it into the drive's pre-rip accept.
	if _, err := tc.cycle.Apply(ctx, AcceptDrive{DrivePath: "/dev/sr0"}); err != nil {
		t.Fatalf("empty-body drive accept: %v", err)
	}

	id := startRip(t, tc)
	pa := pendingAcceptOf(t, tc.cycle, id)
	if pa == nil || pa.Season != 1 || pa.Episode != 3 || pa.Count != 3 {
		t.Fatalf("queued request = %+v, want S01E03 count 3", pa)
	}

	// Let the blocked rip finish before the TempDir cleanup runs: the
	// ripper goroutine writes files even after the queued request was
	// read, and a late write races the RemoveAll.
	close(rip.block)
	if err := waitRipsIdle(tc.cycle, 10*time.Second); err != nil {
		t.Fatal(err)
	}
}

// TestAcceptDriveExplicitAnchorWins pins the explicit body: the request's
// tv_season/tv_episode/tv_count beat the position's stored anchor.
func TestAcceptDriveExplicitAnchorWins(t *testing.T) {
	rip := &anchorRipper{block: make(chan struct{})}
	tc := newTestCycle(t, rip)
	ctx := context.Background()

	if _, err := tc.cycle.Apply(ctx, SetName{
		DrivePath: "/dev/sr0", Title: "KLOVN", Provider: "tmdb", ExtID: "42",
		IsTV: true, TvSeason: 1, TvEpisode: 3, TvCount: 3,
	}); err != nil {
		t.Fatalf("set name: %v", err)
	}
	if _, err := tc.cycle.Apply(ctx, AcceptDrive{DrivePath: "/dev/sr0", Req: accept.Request{
		Title:     "KLOVN",
		Provider:  "tmdb",
		ExtID:     "42",
		IsTV:      true,
		TvSeason:  2,
		TvEpisode: 7,
		TvCount:   5,
	}}); err != nil {
		t.Fatalf("explicit drive accept: %v", err)
	}

	id := startRip(t, tc)
	pa := pendingAcceptOf(t, tc.cycle, id)
	if pa == nil || pa.Season != 2 || pa.Episode != 7 || pa.Count != 5 {
		t.Fatalf("queued request = %+v, want S02E07 count 5", pa)
	}

	close(rip.block)
	if err := waitRipsIdle(tc.cycle, 10*time.Second); err != nil {
		t.Fatal(err)
	}
}

// TestViewAnchorAndEpisodeEstimate pins the read projection: a completed
// TV-decision session's row carries the decision's Anchor and the Episode
// estimate from the rip dir's cluster (3 similar MKVs + 1 extra → 3); a
// movie decision carries neither.
func TestViewAnchorAndEpisodeEstimate(t *testing.T) {
	tc := newTestCycle(t, &anchorRipper{})

	ripDir := filepath.Join(tc.tempDir, "anchor-rip")
	if err := os.MkdirAll(ripDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		if err := os.WriteFile(filepath.Join(ripDir, "title_t0"+itoa(i+1)+".mkv"), make([]byte, 1<<20), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(ripDir, "title_t00.mkv"), make([]byte, 512), 0o644); err != nil {
		t.Fatal(err)
	}

	id := tc.seedSession(t, 1, "/dev/sr0", "KLOVN", ripDir, func(sess *rs.Session) {
		sess.SetDecision(placement.Decision{Kind: placement.TV, Season: 1, Episode: 3, Count: 3}, nil)
		sess.MarkComplete()
	})

	row := ripRow(tc.cycle, id)
	if row.Anchor == nil || row.Anchor.Season != 1 || row.Anchor.Episode != 3 || row.Anchor.Count != 3 {
		t.Fatalf("rip anchor = %+v, want {1 3 3}", row.Anchor)
	}
	if row.EpisodeEstimate != 3 {
		t.Fatalf("episode_estimate = %d, want 3", row.EpisodeEstimate)
	}

	// A movie decision carries neither field.
	tc.seedSession(t, 2, "/dev/sr0", "Inception", ripDir, func(sess *rs.Session) {
		sess.SetDecision(placement.Decision{Kind: placement.Movie}, nil)
		sess.MarkComplete()
	})
	if row := ripRow(tc.cycle, 2); row.Anchor != nil || row.EpisodeEstimate != 0 {
		t.Fatalf("movie row anchor/estimate = %+v/%d, want none/0", row.Anchor, row.EpisodeEstimate)
	}

	// A ripping session has no decision yet: no anchor, no estimate.
	tc.seedSession(t, 3, "/dev/sr0", "KLOVN", ripDir, nil)
	if row := ripRow(tc.cycle, 3); row.Anchor != nil || row.EpisodeEstimate != 0 {
		t.Fatalf("ripping row anchor/estimate = %+v/%d, want none/0", row.Anchor, row.EpisodeEstimate)
	}
}

// TestAnchorSaveKeepsPendingAccept pins the card's real flow: the user
// accepts first, then edits the anchor row — the save must not displace a
// pending drive accept that names the same match; the accept's TV position
// follows the anchor dims the save provided. A save naming a different
// match still displaces the pending accept.
func TestAnchorSaveKeepsPendingAccept(t *testing.T) {
	tc := newTestCycle(t, &anchorRipper{})
	ctx := context.Background()

	if _, err := tc.cycle.Apply(ctx, AcceptDrive{DrivePath: "/dev/sr0", Req: accept.Request{
		Title: "KLOVN", Provider: "tmdb", ExtID: "42", IsTV: true,
		TvSeason: 2, TvEpisode: 5,
	}}); err != nil {
		t.Fatalf("drive accept: %v", err)
	}

	// Anchor save on the same match: the pending accept survives and its
	// position moves to the anchor.
	if _, err := tc.cycle.Apply(ctx, SetName{
		DrivePath: "/dev/sr0", Title: "KLOVN", Provider: "tmdb", ExtID: "42",
		IsTV: true, TvSeason: 1, TvEpisode: 7, TvCount: 3,
	}); err != nil {
		t.Fatalf("anchor save: %v", err)
	}
	row := driveRow(tc.cycle, "/dev/sr0")
	if row.DiscInfo == nil || row.DiscInfo.Action != "undo_accept" {
		t.Fatalf("drive action after anchor save = %+v, want undo_accept (pending accept kept)", row.DiscInfo)
	}
	if row.Anchor == nil || row.Anchor.Season != 1 || row.Anchor.Episode != 7 || row.Anchor.Count != 3 {
		t.Fatalf("drive anchor = %+v, want {1 7 3}", row.Anchor)
	}

	// A rename to a different show displaces the pending accept.
	if _, err := tc.cycle.Apply(ctx, SetName{
		DrivePath: "/dev/sr0", Title: "Other Show", Provider: "tmdb", ExtID: "99",
	}); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if row := driveRow(tc.cycle, "/dev/sr0"); row.DiscInfo != nil && row.DiscInfo.Action == "undo_accept" {
		t.Error("pending accept survived a rename to a different match")
	}
}
