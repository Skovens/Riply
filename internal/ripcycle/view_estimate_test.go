package ripcycle

import (
	"os"
	"path/filepath"
	"testing"

	"riply/internal/placement"
	rs "riply/internal/ripressession"
)

func TestRipEpisodeEstimate(t *testing.T) {
	dir := t.TempDir()
	for i := range 3 {
		if err := os.WriteFile(filepath.Join(dir, "t"+itoa(i)+".mkv"), make([]byte, 1<<20), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	tv := placement.Decision{Kind: placement.TV}
	tests := []struct {
		name     string
		plan     placement.Decision
		state    rs.State
		dir      string
		expected int
	}{
		{"complete TV clusters", tv, rs.StateComplete, dir, 3},
		{"movie decision", placement.Decision{Kind: placement.Movie}, rs.StateComplete, dir, 0},
		{"ripping TV", tv, rs.StateRipping, dir, 0},
		{"missing dir", tv, rs.StateComplete, filepath.Join(dir, "gone"), 0},
		{"empty dir", tv, rs.StateComplete, t.TempDir(), 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := ripEpisodeEstimate(tc.plan, tc.state, tc.dir); got != tc.expected {
				t.Errorf("ripEpisodeEstimate = %d, want %d", got, tc.expected)
			}
		})
	}
}
