package move

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// seededDir returns a rip dir holding the named MKVs with the given sizes.
func seededDir(t *testing.T, names ...string) string {
	t.Helper()
	ripDir := filepath.Join(t.TempDir(), "rip")
	if err := os.MkdirAll(ripDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		if err := os.WriteFile(filepath.Join(ripDir, n), make([]byte, 1024), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return ripDir
}

// TestTitlesNoMatch pins the fallback inventory: each title is named after
// its own file by the caller, the biggest file is main only when the media
// type is movie, TV episode numbering starts at episode and increments,
// and no destination was planned.
func TestTitlesNoMatch(t *testing.T) {
	ripDir := seededDir(t, "small.mkv", "big.mkv")
	if err := os.WriteFile(filepath.Join(ripDir, "big.mkv"), make([]byte, 4096), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Run("movie marks the biggest main", func(t *testing.T) {
		got := Titles(ripDir, "/movies", "/tv", "movie", "", 0, 0, 0)
		if len(got) != 2 {
			t.Fatalf("titles = %d, want 2", len(got))
		}
		for _, p := range got {
			if p.SourceFile == "big.mkv" && !p.IsMainFile {
				t.Error("biggest file not marked main for a movie")
			}
			if p.SourceFile == "small.mkv" && p.IsMainFile {
				t.Error("small file marked main")
			}
			if p.ProposedDestination != "" {
				t.Errorf("no-match title planned a destination: %q", p.ProposedDestination)
			}
		}
	})

	t.Run("tv does not mark a main file", func(t *testing.T) {
		got := Titles(ripDir, "/movies", "/tv", "tv", "", 0, 1, 5)
		for _, p := range got {
			if p.IsMainFile {
				t.Errorf("%s marked main for tv", p.SourceFile)
			}
		}
	})

	t.Run("tv episodes number from episode", func(t *testing.T) {
		got := Titles(ripDir, "/movies", "/tv", "tv", "", 0, 2, 5)
		// The inventory walks the dir's read order: big.mkv, then small.mkv.
		want := map[string]int{"big.mkv": 5, "small.mkv": 6}
		for _, p := range got {
			if p.TvSeason != 2 || p.TvEpisode != want[p.SourceFile] {
				t.Errorf("%s S%dE%d, want S2E%d", p.SourceFile, p.TvSeason, p.TvEpisode, want[p.SourceFile])
			}
		}
	})
}

// TestTitlesWithMatch pins that the planned naming matches PreviewTitles
// exactly (same main/extras/S+E rules).
func TestTitlesWithMatch(t *testing.T) {
	ripDir := seededDir(t, "A1_t00.mkv", "A1_t01.mkv")
	got := Titles(ripDir, "/movies", "/tv", "tv", "Series", 2020, 2, 5)
	want, err := PreviewTitles(ripDir, Plan("/movies", "/tv", "Series", 2020, 2, 5))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(want) {
		t.Fatalf("titles = %d, PreviewTitles = %d", len(got), len(want))
	}
	for i, p := range got {
		if p.SourceFile != want[i].SourceFile || p.SizeMB != want[i].SizeMB ||
			p.IsMainFile != want[i].IsMainFile ||
			p.ProposedDestination != want[i].ProposedDestination ||
			p.TvSeason != want[i].TvSeason || p.TvEpisode != want[i].TvEpisode {
			t.Errorf("title %d = %+v, want %+v", i, p, want[i])
		}
	}
}

// TestTitlesEmptyDir pins the empty-dir tolerance: no titles, no error.
func TestTitlesEmptyDir(t *testing.T) {
	ripDir := seededDir(t)
	if got := Titles(ripDir, "/movies", "/tv", "movie", "", 0, 0, 0); len(got) != 0 {
		t.Fatalf("titles = %d, want 0", len(got))
	}
	if got := Titles(ripDir, "/movies", "/tv", "movie", "Named", 2020, 0, 0); len(got) != 0 {
		t.Fatalf("match-path titles = %d, want 0", len(got))
	}
}

// TestTitlesStatFailureTolerance pins the stat-skip rule: a file that
// cannot be stat'ed is skipped, never fatal.
func TestTitlesStatFailureTolerance(t *testing.T) {
	ripDir := seededDir(t, "readable.mkv")
	// A dangling symlink stats as an error without disturbing the others.
	if err := os.Symlink(filepath.Join(ripDir, "missing.mkv"), filepath.Join(ripDir, "unreadable.mkv")); err != nil {
		t.Fatal(err)
	}
	got := Titles(ripDir, "/movies", "/tv", "movie", "", 0, 0, 0)
	if len(got) != 1 || got[0].SourceFile != "readable.mkv" {
		t.Fatalf("titles = %+v, want only readable.mkv", got)
	}
	if !strings.HasSuffix(got[0].SourceFile, "readable.mkv") {
		t.Errorf("source file = %q", got[0].SourceFile)
	}
}
