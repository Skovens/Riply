package move

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// H3: re-accepting the identical title/year/episode is a collision — the
// move aborts untouched unless the caller overrides, in which case the
// existing file is replaced.
func TestMoveTitleFileCollision(t *testing.T) {
	tmp := t.TempDir()
	moviesDir := filepath.Join(tmp, "movies")

	mkRip := func(name, content string) string {
		d := filepath.Join(tmp, name)
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "title.mkv"), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
		return d
	}

	r1 := mkRip("rip1", "first")
	r2 := mkRip("rip2", "second")

	res1, ok := MoveTitleFile(r1, Plan(moviesDir, moviesDir, "Inception", 2010, 0, 0), "title.mkv", true, Options{}).(MovedTitle)
	if !ok {
		t.Fatal("first title move did not land")
	}

	// Without Override: a Collision arm carrying the occupied path, and the
	// library file untouched.
	second := MoveTitleFile(r2, Plan(moviesDir, moviesDir, "Inception", 2010, 0, 0), "title.mkv", true, Options{})
	col, ok := second.(Collision)
	if !ok {
		t.Fatalf("second accept outcome = %T, want Collision", second)
	}
	var ce CollisionError
	if !errors.As(col.Err, &ce) {
		t.Fatalf("Collision.Err = %v, want CollisionError", col.Err)
	}
	wantDest := filepath.Join(moviesDir, "Inception (2010)", "Inception (2010).mkv")
	if len(ce.Paths) != 1 || ce.Paths[0] != wantDest {
		t.Errorf("collision paths = %v, want [%s]", ce.Paths, wantDest)
	}
	if b, _ := os.ReadFile(res1.Result.Dest); string(b) != "first" {
		t.Errorf("library file changed without override: %q", b)
	}

	// With Override: the colliding file is replaced.
	res2, ok := MoveTitleFile(r2, Plan(moviesDir, moviesDir, "Inception", 2010, 0, 0), "title.mkv", true, Options{Override: true}).(MovedTitle)
	if !ok {
		t.Fatal("override title move did not land")
	}
	if res2.Result.Dest != wantDest {
		t.Errorf("override dest = %s, want %s", res2.Result.Dest, wantDest)
	}
	if b, _ := os.ReadFile(res2.Result.Dest); string(b) != "second" {
		t.Errorf("override did not replace: %q", b)
	}
}

// H3: two same-base extras from different rips collide — the second move
// aborts untouched unless overridden.
func TestMoveTitleFileExtrasCoexist(t *testing.T) {
	tmp := t.TempDir()
	moviesDir := filepath.Join(tmp, "movies")

	mkRip := func(name, content string) string {
		d := filepath.Join(tmp, name)
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "behindthescenes.mkv"), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
		return d
	}

	r1 := mkRip("rip1", "disc-a-extra")
	r2 := mkRip("rip2", "disc-b-extra")

	res1, ok := MoveTitleFile(r1, Plan(moviesDir, moviesDir, "Inception", 2010, 0, 0), "behindthescenes.mkv", false, Options{}).(MovedTitle)
	if !ok {
		t.Fatal("first extra move did not land")
	}
	second := MoveTitleFile(r2, Plan(moviesDir, moviesDir, "Inception", 2010, 0, 0), "behindthescenes.mkv", false, Options{})
	col, ok := second.(Collision)
	if !ok {
		t.Fatalf("second extra outcome = %T, want Collision", second)
	}
	var ce CollisionError
	if !errors.As(col.Err, &ce) {
		t.Fatalf("Collision.Err = %v, want CollisionError", col.Err)
	}
	if b, _ := os.ReadFile(res1.Result.Dest); string(b) != "disc-a-extra" {
		t.Errorf("library extra changed without override: %q", b)
	}
}

// H3: TV re-accept of identical series/season/episode is a collision.
func TestMoveTitleFileTVReAcceptCollides(t *testing.T) {
	tmp := t.TempDir()
	moviesDir := filepath.Join(tmp, "movies")

	mkRip := func(name, content string) string {
		d := filepath.Join(tmp, name)
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "ep.mkv"), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
		return d
	}

	r1 := mkRip("rip1", "s1e1")
	r2 := mkRip("rip2", "s1e1-take2")

	if _, ok := MoveTitleFile(r1, Plan(moviesDir, moviesDir, "KLOVN", 0, 1, 1), "ep.mkv", false, Options{}).(MovedTitle); !ok {
		t.Fatal("first episode move did not land")
	}
	reaccept := MoveTitleFile(r2, Plan(moviesDir, moviesDir, "KLOVN", 0, 1, 1), "ep.mkv", false, Options{})
	col, ok := reaccept.(Collision)
	if !ok {
		t.Fatalf("re-accept outcome = %T, want Collision", reaccept)
	}
	var ce CollisionError
	if !errors.As(col.Err, &ce) {
		t.Fatalf("Collision.Err = %v, want CollisionError", col.Err)
	}
}
