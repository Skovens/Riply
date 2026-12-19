package ripcycle

import (
	"testing"

	"riply/internal/naming"
	rs "riply/internal/ripressession"
	"riply/internal/sse"
)

var sseProgress = &sse.Progress{Percent: 33}

// TestRipActionBranches pins the rip-row disposition's branch chain, one
// assertion per branch — the transcription the renderer now prints instead
// of re-deriving.
func TestRipActionBranches(t *testing.T) {
	match := naming.Result{Title: "Show", Year: 2020}
	titles := func(matched bool, state string, collided bool) []*rs.Title {
		var m *naming.Result
		if matched {
			m = &match
		}
		return []*rs.Title{{Match: m, State: state, Collision: collided}}
	}
	cases := []struct {
		name string
		row  rs.Snapshot
		want string
	}{
		{"transferring", rs.Snapshot{State: rs.StateComplete, Transfer: sseProgress}, "cancel_transfer"},
		{"whole-rip collision", rs.Snapshot{State: rs.StateComplete, Collision: []string{"/lib/a.mkv"}}, "resolve_collision"},
		// A per-title hold keeps its own row; the row-level chain falls
		// through to the titles checks (the old renderer's exact order).
		{"per-title collision", rs.Snapshot{State: rs.StateComplete, Collision: []string{"/lib/a.mkv"}, Titles: titles(true, "pending", true)}, "accept_all"},
		{"complete no titles with match", rs.Snapshot{State: rs.StateComplete, Match: &match}, "accept"},
		{"complete titles with match pending", rs.Snapshot{State: rs.StateComplete, Titles: titles(true, "pending", false)}, "accept_all"},
		{"complete titles with match accepted", rs.Snapshot{State: rs.StateComplete, Titles: titles(true, "accepted", false)}, "none"},
		{"complete titles without match", rs.Snapshot{State: rs.StateComplete, Titles: titles(false, "pending", false)}, "none"},
		{"complete no titles no match", rs.Snapshot{State: rs.StateComplete}, "search"},
		{"error", rs.Snapshot{State: rs.StateError}, "search"},
		{"ripping", rs.Snapshot{State: rs.StateRipping}, "none"},
		{"queued", rs.Snapshot{State: rs.StateQueued}, "none"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ripAction(tc.row); got != tc.want {
				t.Errorf("ripAction = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestViewStampsRipAction pins that the wire row carries the disposition
// the View decided — the read projection, not a renderer re-derivation.
func TestViewStampsRipAction(t *testing.T) {
	cyc := newTestCycle(t, &instantRipper{outName: "movie.mkv"})
	out := t.TempDir()
	cyc.seedSession(t, 1, "/dev/sr0", "Inception", out, func(s *rs.Session) {
		s.MarkComplete()
	})
	view := cyc.cycle.View(t.Context())
	if len(view.Rips) != 1 {
		t.Fatalf("rips = %d, want 1", len(view.Rips))
	}
	if got := view.Rips[0].Action; got != "search" {
		t.Fatalf("action = %q, want search (complete, no titles, no match)", got)
	}
}
