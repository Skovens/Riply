package move

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// N1: a TV move (season > 0) must land every MKV in
// {Series} ({Year})/Season {N}/{Series} - S{NN}E{NN} - {Title}.mkv
// instead of the movie layout {Series} ({Year})/{Series}.mkv.
func TestMoveTVSeasonLayout(t *testing.T) {
	tmp := t.TempDir()
	ripDir := filepath.Join(tmp, "rip")
	moviesDir := filepath.Join(tmp, "movies")
	if err := os.MkdirAll(ripDir, 0755); err != nil {
		t.Fatal(err)
	}
	// Both files are in the size cluster (≥75% of the largest), so the
	// sequence follows the title index: t00 → E03, t01 → E04.
	if err := os.WriteFile(filepath.Join(ripDir, "title_t01.mkv"), make([]byte, 1<<20), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ripDir, "title_t00.mkv"), make([]byte, 1<<20), 0o644); err != nil {
		t.Fatal(err)
	}

	outc := Move(ripDir, Plan(moviesDir, moviesDir, "The Test", 2015, 2, 3), Options{})
	m, ok := outc.(Moved)
	if !ok {
		t.Fatalf("outcome = %T, want Moved", outc)
	}
	if len(m.Landing.Episodes) != 2 {
		t.Fatalf("Episodes = %d, want 2", len(m.Landing.Episodes))
	}

	// Biggest file (t00) must be the first episode: S02E03.
	want1 := filepath.Join(moviesDir, "The Test (2015)", "Season 2", "The Test - S02E03 - title_t00.mkv")
	want2 := filepath.Join(moviesDir, "The Test (2015)", "Season 2", "The Test - S02E04 - title_t01.mkv")
	for _, want := range []string{want1, want2} {
		if _, err := os.Stat(want); err != nil {
			t.Errorf("missing episode %v: %v", want, err)
		}
	}
	if m.Landing.Episodes[0].Path != want1 || m.Landing.Episodes[0].Episode != 3 {
		t.Errorf("first landed = %+v, want %s ep3", m.Landing.Episodes[0], want1)
	}
	// Movie layout must NOT be produced.
	if _, err := os.Stat(filepath.Join(moviesDir, "The Test (2015)", "The Test.mkv")); err == nil {
		t.Error("movie-layout main file produced for a TV move")
	}
	// Rip dir cleaned up after full success.
	if _, err := os.Stat(ripDir); !os.IsNotExist(err) {
		t.Errorf("rip dir should be removed on success: %v", err)
	}
}

// N1: re-accepting an overlapping episode range is a per-episode collision
// — the colliding destinations are held back (nothing else is in the plan
// here, so nothing moves), the original episode is never overwritten, and
// the colliding rip's file stays in its rip dir for the MovePlanned
// continuation.
func TestMoveTVCollisionHolds(t *testing.T) {
	tmp := t.TempDir()
	moviesDir := filepath.Join(tmp, "movies")

	rip1 := filepath.Join(tmp, "rip1")
	if err := os.MkdirAll(rip1, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rip1, "title_t00.mkv"), []byte("first"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, ok := Move(rip1, Plan(moviesDir, moviesDir, "Show", 2020, 1, 1), Options{}).(Moved); !ok {
		t.Fatal("first move did not land")
	}

	rip2 := filepath.Join(tmp, "rip2")
	if err := os.MkdirAll(rip2, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rip2, "title_t00.mkv"), []byte("second"), 0o644); err != nil {
		t.Fatal(err)
	}
	outc2 := Move(rip2, Plan(moviesDir, moviesDir, "Show", 2020, 1, 1), Options{})
	c, ok := outc2.(HeldPartial)
	if !ok {
		t.Fatalf("overlapping re-accept outcome = %T, want HeldPartial", outc2)
	}
	var ce CollisionError = c.Err
	if len(ce.Paths) != 1 {
		t.Errorf("held paths = %v, want the one colliding destination", ce.Paths)
	}
	if c.Landing != nil {
		t.Errorf("HeldPartial.Landing = %+v, want nil (nothing landed)", c.Landing)
	}

	seasonDir := filepath.Join(moviesDir, "Show (2020)", "Season 1")
	orig := filepath.Join(seasonDir, "Show - S01E01 - title_t00.mkv")
	data, err := os.ReadFile(orig)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "first" {
		t.Errorf("original episode overwritten: %q", data)
	}
	// Nothing moved from the colliding rip: its file stays in the rip dir.
	if _, err := os.Stat(filepath.Join(rip2, "title_t00.mkv")); err != nil {
		t.Errorf("colliding episode removed from rip dir: %v", err)
	}
	matches, _ := filepath.Glob(filepath.Join(seasonDir, "Show - S01E01 - title_t00 (Copy *.mkv"))
	if len(matches) != 0 {
		t.Errorf("no (Copy N) suffixing anymore, got %q", matches)
	}
}

// moveTV keeps the rip dir and reports partial failure (mirrors H2 for movies).
// The injection goes through the renameFile seam plus an unreadable source,
// because episodes move through the transfer-controlled path, not the
// extras' moveFile seam.
func TestMoveTVPartialFailureKeepsRipDir(t *testing.T) {
	tmp := t.TempDir()
	ripDir := filepath.Join(tmp, "rip")
	moviesDir := filepath.Join(tmp, "movies")
	if err := os.MkdirAll(ripDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ripDir, "good.mkv"), make([]byte, 2<<20), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ripDir, "bad.mkv"), make([]byte, 1024), 0o644); err != nil {
		t.Fatal(err)
	}

	origRename := renameFile
	t.Cleanup(func() { renameFile = origRename })
	renameFile = func(src, dst string) error {
		if filepath.Base(src) == "bad.mkv" {
			return os.ErrPermission
		}
		return os.Rename(src, dst)
	}
	// The copy fallback would still land the file; make its source unreadable
	// so the episode genuinely fails and stays in the rip dir.
	if err := os.Chmod(filepath.Join(ripDir, "bad.mkv"), 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(ripDir, "bad.mkv"), 0o644) })

	tvOutc := Move(ripDir, Plan(moviesDir, moviesDir, "Show", 2020, 1, 1), Options{})
	p, ok := tvOutc.(Partial)
	if !ok {
		t.Fatalf("outcome = %T, want Partial", tvOutc)
	}
	if p.Landing == nil || len(p.Landing.Episodes) != 1 {
		t.Error("Partial.Landing missing the landed episode")
	}
	if !strings.Contains(p.Err.Error(), "1 episode(s)") {
		t.Errorf("Partial.Err must name the failed count: %v", p.Err)
	}
	// The failed episode must survive in the kept rip dir...
	if _, err := os.Stat(filepath.Join(ripDir, "bad.mkv")); err != nil {
		t.Errorf("failed episode deleted from rip dir: %v", err)
	}
	// ...while the successful one landed in the season dir.
	if _, err := os.Stat(filepath.Join(moviesDir, "Show (2020)", "Season 1", "Show - S01E01 - good.mkv")); err != nil {
		t.Errorf("successful episode not moved: %v", err)
	}
}

// A TV move into a directory whose show folder already exists merges into
// the same folder rather than producing "(Copy N)".
func TestMoveTVMergesIntoExistingShowFolder(t *testing.T) {
	tmp := t.TempDir()
	moviesDir := filepath.Join(tmp, "movies")

	rip1 := filepath.Join(tmp, "rip1")
	if err := os.MkdirAll(rip1, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rip1, "a.mkv"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, ok := Move(rip1, Plan(moviesDir, moviesDir, "Show", 2020, 1, 1), Options{}).(Moved); !ok {
		t.Fatal("first move did not land")
	}

	rip2 := filepath.Join(tmp, "rip2")
	if err := os.MkdirAll(rip2, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rip2, "b.mkv"), []byte("b"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, ok := Move(rip2, Plan(moviesDir, moviesDir, "Show", 2020, 2, 1), Options{}).(Moved); !ok {
		t.Fatal("second move did not land")
	}

	entries, err := os.ReadDir(moviesDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), "(Copy") {
			t.Errorf("TV move created duplicate show folder %q; must merge", e.Name())
		}
	}
	for _, want := range []string{
		filepath.Join("Show (2020)", "Season 1", "Show - S01E01 - a.mkv"),
		filepath.Join("Show (2020)", "Season 2", "Show - S02E01 - b.mkv"),
	} {
		if _, err := os.Stat(filepath.Join(moviesDir, want)); err != nil {
			t.Errorf("missing %s: %v", want, err)
		}
	}
}
