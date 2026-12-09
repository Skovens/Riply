package api

import (
	"os"
	"path/filepath"
	"testing"

	"riply/internal/naming"
)

func TestPopulateTitles(t *testing.T) {
	tmpDir := t.TempDir()
	moviesDir := filepath.Join(tmpDir, "movies")
	os.MkdirAll(moviesDir, 0755)

	ripDir := filepath.Join(tmpDir, "rip")
	os.MkdirAll(ripDir, 0755)

	// Create test files
	os.WriteFile(filepath.Join(ripDir, "A1_t00.mkv"), make([]byte, 10*1024*1024), 0644)
	os.WriteFile(filepath.Join(ripDir, "A1_t01.mkv"), make([]byte, 2*1024*1024), 0644)

	// Test 1: No match, movie type
	titles := populateTitles(ripDir, moviesDir, nil, "movie", 0, 0)
	if len(titles) != 2 {
		t.Errorf("populateTitles(no match) count = %d, want 2", len(titles))
	}
	if !titles[0].IsMainFile {
		t.Error("populateTitles(no tmdb) first title should be main")
	}

	// Test 2: With match, movie type
	match := &naming.Result{Title: "A", Year: 2020}
	titles2 := populateTitles(ripDir, moviesDir, match, "movie", 0, 0)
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
