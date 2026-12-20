package accept

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"riply/internal/library"
	"riply/internal/naming"
	"riply/internal/placement"
	"riply/internal/ripressession"
)

// TestRecordLandingOneEntryPerEpisode pins the N1 recording rule at the
// Execute seam: a whole-rip TV move records one Ripped (title) entry per
// landed episode file — each with its own episode number, the disc facts,
// an absolute path under the TV root, and source "rip" — so the series
// next-up advances over all of them.
func TestRecordLandingOneEntryPerEpisode(t *testing.T) {
	c, st := newCoordinator(t)
	tvDir := t.TempDir()

	ripDir := filepath.Join(t.TempDir(), "ripout")
	if err := os.MkdirAll(ripDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Three cluster files (each ≥75% of the largest, so all are episodes);
	// the anchor orders unindexed names alphabetically, so the expected
	// episode numbers are ep.mkv→1, mid.mkv→2, small.mkv→3.
	write := func(name string, size int) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(ripDir, name), make([]byte, size), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("ep.mkv", 1000)
	write("mid.mkv", 900)
	write("small.mkv", 850)

	sess := ripressession.New(1, "", "SERIES DISC", ripDir, 0, nil, nil)
	sess.SetMatch(&naming.Result{Provider: "tmdb", Title: "Solo Series", Year: 2020, IsTV: true})
	sess.SetDecision(placement.Decision{Kind: placement.TV, Season: 1, Episode: 1}, nil)

	if _, err := c.Execute(sess, Signals{}, Dirs{MoviesDir: t.TempDir(), TVDir: tvDir}); err != nil {
		t.Fatalf("Execute: %v", err)
	}

	snapLib, err := st.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(snapLib.Entries) != 3 {
		t.Fatalf("recorded %d entries, want one per episode file (3)", len(snapLib.Entries))
	}
	seen := map[int]library.Entry{}
	for _, e := range snapLib.Entries {
		if e.MediaType != "tv" || e.Season != 1 {
			t.Errorf("entry %s media_type/season = (%q,%d), want (tv,1)", e.OutputPath, e.MediaType, e.Season)
		}
		if e.Source != "rip" || e.DiscName != "SERIES DISC" {
			t.Errorf("entry %s identity = (%q,%q), want (rip,SERIES DISC)", e.OutputPath, e.Source, e.DiscName)
		}
		if !filepath.IsAbs(e.OutputPath) {
			t.Errorf("entry path %q is relative, want absolute", e.OutputPath)
		}
		if _, err := os.Stat(e.OutputPath); err != nil {
			t.Errorf("entry path %q does not exist", e.OutputPath)
		}
		seen[e.Episode] = e
	}
	if len(seen) != 3 {
		t.Fatalf("episodes recorded = %v, want 1..3", seen)
	}
	// The anchor orders the unindexed names alphabetically: ep.mkv→1,
	// mid.mkv→2, small.mkv→3, each named S01E<NN> in the landed path.
	for _, ep := range []int{1, 2, 3} {
		e, ok := seen[ep]
		if !ok {
			t.Fatalf("no entry for episode %d", ep)
		}
		if base := filepath.Base(e.OutputPath); !strings.Contains(base, "S01E0"+strconv.Itoa(ep)) {
			t.Errorf("episode %d path = %q, want an S01E0%d name", ep, base, ep)
		}
	}
}
