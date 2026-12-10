package ripcycle

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"riply/internal/accept"
	"riply/internal/library"
	"riply/internal/naming"
)

func TestPopulateTitles(t *testing.T) {
	tmpDir := t.TempDir()
	moviesDir := filepath.Join(tmpDir, "movies")
	tvDir := filepath.Join(tmpDir, "tv")
	os.MkdirAll(moviesDir, 0755)

	ripDir := filepath.Join(tmpDir, "rip")
	os.MkdirAll(ripDir, 0755)

	// Create test files
	os.WriteFile(filepath.Join(ripDir, "A1_t00.mkv"), make([]byte, 10*1024*1024), 0644)
	os.WriteFile(filepath.Join(ripDir, "A1_t01.mkv"), make([]byte, 2*1024*1024), 0644)

	// Test 1: No match, movie type
	titles := populateTitles(ripDir, moviesDir, tvDir, nil, "movie", 0, 0)
	if len(titles) != 2 {
		t.Errorf("populateTitles(no match) count = %d, want 2", len(titles))
	}
	if !titles[0].IsMainFile {
		t.Error("populateTitles(no tmdb) first title should be main")
	}

	// Test 2: With match, movie type
	match := &naming.Result{Title: "A", Year: 2020}
	titles2 := populateTitles(ripDir, moviesDir, tvDir, match, "movie", 0, 0)
	if len(titles2) != 2 {
		t.Errorf("populateTitles(match) count = %d, want 2", len(titles2))
	}

	// Main file should have destination like /moviesDir/A (2020)/A (2020).mkv
	expectedMain := filepath.Join(moviesDir, "A (2020)", "A (2020).mkv")
	if titles2[0].ProposedDestination != expectedMain {
		t.Errorf("populateTitles(match) main destination = %q, want %q", titles2[0].ProposedDestination, expectedMain)
	}

	// Extra file should go to Extras/
	expectedExtra := filepath.Join(moviesDir, "A (2020)", "Extras", "A1_t01.mkv")
	if titles2[1].ProposedDestination != expectedExtra {
		t.Errorf("populateTitles(match) extra destination = %q, want %q", titles2[1].ProposedDestination, expectedExtra)
	}
}

// A successful accept moves the rip output and records it in the library as
// a rip entry with the matched metadata.
func TestAcceptRecordsHistory(t *testing.T) {
	st, err := library.Open(filepath.Join(t.TempDir(), "library.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	tc := newTestCycleWithLib(t, &instantRipper{outName: "movie.mkv"}, st)

	ripDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(ripDir, "main.mkv"), make([]byte, 4096), 0644); err != nil {
		t.Fatal(err)
	}

	id := seedCompletedRip(t, tc, "INCEPTION", ripDir, nil)
	sess, _ := tc.cycle.session(id)
	sess.SetMatch(&naming.Result{ID: 27205, ExtID: "27205", Provider: "tmdb", Title: "Inception", Year: 2010})

	rep, err := tc.cycle.Apply(context.Background(), Accept{Rip: id, Req: accept.Request{}})
	if err != nil {
		t.Fatalf("accept: %v", err)
	}
	result := rep.(Moved).Result
	if result == nil {
		t.Fatal("accept reply missing move result")
	}
	mainFile := result.MainFile
	if mainFile == "" {
		t.Fatalf("move result missing main_file: %+v", result)
	}

	snap, err := st.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Entries) != 1 {
		t.Fatalf("library entries = %d, want 1", len(snap.Entries))
	}
	e := snap.Entries[0]
	if e.Title != "Inception" || e.Year != 2010 || e.MediaType != "movie" || e.Source != "rip" {
		t.Errorf("recorded entry = %+v", e)
	}
	if e.OutputPath != mainFile {
		t.Errorf("recorded path = %q, want moved file %q", e.OutputPath, mainFile)
	}
}
