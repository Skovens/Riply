package move

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// seededRip creates a rip dir with the named MKVs at the given byte sizes
// and returns its path.
func seededRip(t *testing.T, files map[string]int) string {
	t.Helper()
	ripDir := filepath.Join(t.TempDir(), "rip")
	if err := os.MkdirAll(ripDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, size := range files {
		if err := os.WriteFile(filepath.Join(ripDir, name), make([]byte, size), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return ripDir
}

func readAll(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Anchor ordering: ascending title index numbers the sequence, regardless
// of file sizes or directory order.
func TestMoveTVTitleIndexOrdering(t *testing.T) {
	moviesDir := filepath.Join(t.TempDir(), "movies")
	ripDir := seededRip(t, map[string]int{
		"title_t02.mkv": 1000,
		"title_t00.mkv": 1000,
		"title_t01.mkv": 1000,
	})

	out := Move(ripDir, PlanTV(moviesDir, moviesDir, "Show", 2020, 1, 4, 0), Options{})
	m, ok := out.(Moved)
	if !ok {
		t.Fatalf("outcome = %T, want Moved", out)
	}
	seasonDir := filepath.Join(moviesDir, "Show (2020)", "Season 1")
	want := []MovedEpisode{
		{Path: filepath.Join(seasonDir, "Show - S01E04 - title_t00.mkv"), Episode: 4},
		{Path: filepath.Join(seasonDir, "Show - S01E05 - title_t01.mkv"), Episode: 5},
		{Path: filepath.Join(seasonDir, "Show - S01E06 - title_t02.mkv"), Episode: 6},
	}
	if len(m.Landing.Episodes) != len(want) {
		t.Fatalf("Episodes = %v, want %v", m.Landing.Episodes, want)
	}
	for i, w := range want {
		if m.Landing.Episodes[i] != w {
			t.Errorf("Episodes[%d] = %+v, want %+v", i, m.Landing.Episodes[i], w)
		}
		if _, err := os.Stat(w.Path); err != nil {
			t.Errorf("episode %d missing: %v", i, err)
		}
	}
}

// Unmarked files sort after the indexed ones, stable by name.
func TestTitleIndexParseAndSort(t *testing.T) {
	files := []string{
		"zz.mkv", "title_t10.mkv", "aa.mkv", "title_t02.mkv", "title_t1.mkv",
	}
	got := sortByTitleIndex(files)
	want := []string{"title_t1.mkv", "title_t02.mkv", "title_t10.mkv", "aa.mkv", "zz.mkv"}
	for i, w := range want {
		if got[i] != w {
			t.Fatalf("sorted[%d] = %q, want %q (full: %v)", i, got[i], w, got)
		}
	}
	if n, ok := titleIndex("title_t07.mkv"); !ok || n != 7 {
		t.Errorf("titleIndex(t07) = %d, %v; want 7, true", n, ok)
	}
	if _, ok := titleIndex("title.mkv"); ok {
		t.Error("titleIndex(title.mkv) should be unindexed")
	}
	if _, ok := titleIndex("title_txx.mkv"); ok {
		t.Error("titleIndex(title_txx.mkv) should be unindexed")
	}
}

// Episode estimate: below-cluster files are extras; beyond-Count cluster
// members are extras too. Extras land under {Show} ({Year})/Extras/.
func TestMoveTVClusterSplit(t *testing.T) {
	t.Run("below 75% is an extra", func(t *testing.T) {
		moviesDir := filepath.Join(t.TempDir(), "movies")
		ripDir := seededRip(t, map[string]int{
			"title_t00.mkv": 1000,
			"title_t01.mkv": 990,
			"bonus_t02.mkv": 100, // 10% of the largest: below cluster
		})
		out := Move(ripDir, PlanTV(moviesDir, moviesDir, "Show", 2020, 1, 1, 0), Options{})
		m, ok := out.(Moved)
		if !ok {
			t.Fatalf("outcome = %T, want Moved", out)
		}
		if len(m.Landing.Episodes) != 2 {
			t.Fatalf("Episodes = %v, want the 2 cluster files", m.Landing.Episodes)
		}
		extra := filepath.Join(moviesDir, "Show (2020)", "Extras", "bonus_t02.mkv")
		if _, err := os.Stat(extra); err != nil {
			t.Errorf("extra not under Extras/: %v", err)
		}
		if _, err := os.Stat(filepath.Join(moviesDir, "Show (2020)", "Season 1", "Show - S01E02 - bonus_t02.mkv")); err == nil {
			t.Error("below-cluster file numbered as an episode")
		}
	})

	t.Run("cluster members beyond Count are extras", func(t *testing.T) {
		moviesDir := filepath.Join(t.TempDir(), "movies")
		ripDir := seededRip(t, map[string]int{
			"title_t00.mkv": 1000,
			"title_t01.mkv": 900,
			"title_t02.mkv": 950,
		})
		out := Move(ripDir, PlanTV(moviesDir, moviesDir, "Show", 2020, 1, 1, 2), Options{})
		m, ok := out.(Moved)
		if !ok {
			t.Fatalf("outcome = %T, want Moved", out)
		}
		if len(m.Landing.Episodes) != 2 {
			t.Fatalf("Episodes = %v, want 2 (Count cap)", m.Landing.Episodes)
		}
		if m.Landing.Episodes[1].Episode != 2 || !strings.HasSuffix(m.Landing.Episodes[1].Path, "S01E02 - title_t01.mkv") {
			t.Errorf("second episode = %+v, want t01 as E02", m.Landing.Episodes[1])
		}
		extra := filepath.Join(moviesDir, "Show (2020)", "Extras", "title_t02.mkv")
		if _, err := os.Stat(extra); err != nil {
			t.Errorf("beyond-Count file not under Extras/: %v", err)
		}
	})
}

// HeldPartial: the non-colliding episodes land in the same pass, the
// colliding destinations stay untouched and reported, the rip dir is kept.
func TestMoveTVHeldPartial(t *testing.T) {
	tmp := t.TempDir()
	moviesDir := filepath.Join(tmp, "movies")
	seasonDir := filepath.Join(moviesDir, "Show (2020)", "Season 1")
	if err := os.MkdirAll(seasonDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// An existing episode at E02 (t01's planned destination) blocks t01 only.
	if err := os.WriteFile(filepath.Join(seasonDir, "Show - S01E02 - title_t01.mkv"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	ripDir := seededRip(t, map[string]int{
		"title_t00.mkv": 50,
		"title_t01.mkv": 50,
		"title_t02.mkv": 50,
	})

	out := Move(ripDir, PlanTV(moviesDir, moviesDir, "Show", 2020, 1, 1, 0), Options{})
	hp, ok := out.(HeldPartial)
	if !ok {
		t.Fatalf("outcome = %T, want HeldPartial", out)
	}
	wantHeld := filepath.Join(seasonDir, "Show - S01E02 - title_t01.mkv")
	if len(hp.Err.Paths) != 1 || hp.Err.Paths[0] != wantHeld {
		t.Errorf("Err.Paths = %v, want [%s]", hp.Err.Paths, wantHeld)
	}
	if hp.Landing == nil {
		t.Fatal("HeldPartial.Landing = nil, want the two landed episodes")
	}
	if len(hp.Landing.Episodes) != 2 {
		t.Fatalf("Landing.Episodes = %v, want 2", hp.Landing.Episodes)
	}
	// Non-colliding episodes landed...
	// ...the colliding destination was not touched...
	if got := readAll(t, filepath.Join(seasonDir, "Show - S01E02 - title_t01.mkv")); got != "old" {
		t.Errorf("colliding destination overwritten: %q", got)
	}
	// ...and the colliding file stays in the rip dir.
	if _, err := os.Stat(filepath.Join(ripDir, "title_t01.mkv")); err != nil {
		t.Errorf("held file removed from rip dir: %v", err)
	}
	// The rip dir is kept (other files still there).
	if _, err := os.Stat(ripDir); err != nil {
		t.Errorf("rip dir removed on HeldPartial: %v", err)
	}
}

// MovePlanned continues a held move: named sources to planned destinations,
// replacing them, with nothing re-derived from the rip dir.
func TestMovePlanned(t *testing.T) {
	t.Run("success replaces and removes empty rip dir", func(t *testing.T) {
		tmp := t.TempDir()
		moviesDir := filepath.Join(tmp, "movies")
		seasonDir := filepath.Join(moviesDir, "Show (2020)", "Season 1")
		if err := os.MkdirAll(seasonDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(seasonDir, "Show - S01E02 - title_t01.mkv"), []byte("old"), 0o644); err != nil {
			t.Fatal(err)
		}
		ripDir := filepath.Join(t.TempDir(), "rip")
		if err := os.MkdirAll(ripDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ripDir, "title_t01.mkv"), []byte("planned"), 0o644); err != nil {
			t.Fatal(err)
		}

		dest := filepath.Join(seasonDir, "Show - S01E02 - title_t01.mkv")
		out := MovePlanned(ripDir, []Planned{{SourceBase: "title_t01.mkv", DestPath: dest, Episode: 2}}, Options{Override: true})
		m, ok := out.(Moved)
		if !ok {
			t.Fatalf("outcome = %T, want Moved", out)
		}
		if len(m.Landing.Episodes) != 1 || m.Landing.Episodes[0].Episode != 2 || m.Landing.Episodes[0].Path != dest {
			t.Errorf("Episodes = %v, want [E02 → %s]", m.Landing.Episodes, dest)
		}
		if got := readAll(t, dest); got != "planned" {
			t.Errorf("dest content = %q, want the replaced file's content", got)
		}
		if _, err := os.Stat(ripDir); !os.IsNotExist(err) {
			t.Errorf("rip dir not removed after full planned move: %v", err)
		}
	})

	t.Run("failure keeps the source and reports Partial", func(t *testing.T) {
		ripDir := seededRip(t, map[string]int{"title_t01.mkv": 10})
		moviesDir := filepath.Join(t.TempDir(), "movies")
		dest := filepath.Join(moviesDir, "Show (2020)", "Season 1", "Show - S01E02 - title_t01.mkv")
		out := MovePlanned(ripDir, []Planned{{SourceBase: "missing.mkv", DestPath: dest, Episode: 2}}, Options{Override: true})
		p, ok := out.(Partial)
		if !ok {
			t.Fatalf("outcome = %T, want Partial", out)
		}
		if len(p.Landing.Episodes) != 0 {
			t.Errorf("Partial.Episodes = %v, want none landed", p.Landing.Episodes)
		}
		if _, err := os.Stat(dest); !os.IsNotExist(err) {
			t.Error("destination created despite the failure")
		}
		if _, err := os.Stat(ripDir); err != nil {
			t.Errorf("rip dir removed despite the failure: %v", err)
		}
	})

	t.Run("cancel rolls back and reports Canceled", func(t *testing.T) {
		ripDir := seededRip(t, map[string]int{
			"a_t00.mkv": 1<<20 + 100,
			"b_t01.mkv": 1<<20 + 100,
		})
		moviesDir := filepath.Join(t.TempDir(), "movies")

		origRename := renameFile
		t.Cleanup(func() { renameFile = origRename })
		// Cross-device seam forces the counting copy path, and the cancel
		// fires mid-move via the first progress report.
		renameFile = func(_, _ string) error { return &os.LinkError{Op: "rename", Err: syscall.EXDEV} }

		var tr *Transfer
		tr = StartTransfer(context.Background(), func(_ string, _ Progress) { tr.Cancel() })
		pairs := []Planned{
			{SourceBase: "a_t00.mkv", DestPath: filepath.Join(moviesDir, "Show (2020)", "Season 1", "Show - S01E01 - a_t00.mkv"), Episode: 1},
			{SourceBase: "b_t01.mkv", DestPath: filepath.Join(moviesDir, "Show (2020)", "Season 1", "Show - S01E02 - b_t01.mkv"), Episode: 2},
		}
		out := MovePlanned(ripDir, pairs, Options{Override: true, Transfer: tr})
		if _, ok := out.(Canceled); !ok {
			t.Fatalf("outcome = %T, want Canceled", out)
		}
		// Rollback removed what landed; rip dir untouched.
		if entries, err := os.ReadDir(filepath.Join(moviesDir, "Show (2020)", "Season 1")); err == nil && len(entries) > 0 {
			t.Errorf("library not rolled back: %d entries left", len(entries))
		}
		for _, name := range []string{"a_t00.mkv", "b_t01.mkv"} {
			if _, err := os.Stat(filepath.Join(ripDir, name)); err != nil {
				t.Errorf("source %s missing after cancel: %v", name, err)
			}
		}
	})
}
