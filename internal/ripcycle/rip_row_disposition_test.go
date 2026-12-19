package ripcycle

import (
	"fmt"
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
		// A parked per-title hold parks the row too: the held title is
		// pending and matched, but accept-all would dispatch it and the
		// Hold refuses a second question — the pending titles after it
		// would never accept. The Override question prints on the held
		// title's row; the rip row offers nothing.
		{"per-title collision", rs.Snapshot{State: rs.StateComplete, Collision: []string{"/lib/a.mkv"}, Titles: titles(true, "pending", true)}, "none"},
		{"per-title hold parks other pending titles", rs.Snapshot{State: rs.StateComplete, Collision: []string{"/lib/a.mkv"}, Titles: []*rs.Title{
			{Match: &match, State: "pending", Collision: true},
			{Match: &match, State: "pending"},
		}}, "none"},
		{"complete no titles with match", rs.Snapshot{State: rs.StateComplete, Match: &match}, "accept"},
		{"complete titles with match pending", rs.Snapshot{State: rs.StateComplete, Titles: titles(true, "pending", false)}, "accept_all"},
		{"hold answered restores accept_all", rs.Snapshot{State: rs.StateComplete, Titles: []*rs.Title{
			{Match: &match, State: "pending"},
			{Match: &match, State: "pending"},
		}}, "accept_all"},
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

// TestTitleActionBranches pins the title-row disposition's branch chain,
// one assertion per branch — the transcription the renderer now prints
// instead of re-deriving. The chain is exact: pending ∧ uncollided ∧
// anyPending ∧ !allAccepted, else the Collision hold's question, else
// nothing.
func TestTitleActionBranches(t *testing.T) {
	type tSpec struct {
		state     string
		collision bool
	}
	match := naming.Result{Title: "Show", Year: 2020}
	titles := func(specs ...tSpec) []*rs.Title {
		out := make([]*rs.Title, 0, len(specs))
		for i, s := range specs {
			out = append(out, &rs.Title{
				SourceFile: fmt.Sprintf("SHOW_t%02d.mkv", i),
				State:      s.state,
				Collision:  s.collision,
				Match:      &match,
			})
		}
		return out
	}
	cases := []struct {
		name string
		row  rs.Snapshot
		idx  int
		want string
	}{
		{"pending title offered", rs.Snapshot{State: rs.StateComplete, Titles: titles(tSpec{"accepted", false}, tSpec{"pending", false})}, 1, "accept"},
		{"accepted title silent", rs.Snapshot{State: rs.StateComplete, Titles: titles(tSpec{"accepted", false}, tSpec{"pending", false})}, 0, "none"},
		{"errored title silent", rs.Snapshot{State: rs.StateComplete, Titles: titles(tSpec{"error", false}, tSpec{"pending", false})}, 0, "none"},
		{"accepting title silent", rs.Snapshot{State: rs.StateComplete, Titles: titles(tSpec{"accepting", false}, tSpec{"pending", false})}, 0, "none"},
		{"colliding title holds the question", rs.Snapshot{State: rs.StateComplete, Titles: titles(tSpec{"pending", true})}, 0, "collision"},
		{"fully accepted rip keeps rows silent", rs.Snapshot{State: rs.StateComplete, Titles: titles(tSpec{"accepted", false}, tSpec{"accepted", false})}, 1, "none"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := titleAction(tc.row, tc.row.Titles[tc.idx]); got != tc.want {
				t.Errorf("titleAction = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestViewStampsTitleActions pins that the wire titles carry the
// dispositions the View decided — through a real completed session, the
// accepting disable stamped beside the accept action.
func TestViewStampsTitleActions(t *testing.T) {
	tc := newTestCycle(t, &instantRipper{outName: "movie.mkv"})
	out := t.TempDir()
	id := seedCompletedRip(t, tc, "Show", out, []*rs.Title{
		{SourceFile: "t00.mkv", SizeMB: 1, AcceptedName: "Ep 0", State: "accepted"},
		{SourceFile: "t01.mkv", SizeMB: 1, AcceptedName: "Ep 1", State: "accepting"},
		{SourceFile: "t02.mkv", SizeMB: 1, AcceptedName: "Ep 2", State: "pending"},
		{SourceFile: "t03.mkv", SizeMB: 1, AcceptedName: "Ep 3", State: "pending", Collision: true},
	})
	view := tc.cycle.View(t.Context())
	var row *RipRow
	for i := range view.Rips {
		if view.Rips[i].ID == id {
			row = &view.Rips[i]
		}
	}
	if row == nil {
		t.Fatalf("rip %d missing from the view", id)
	}
	want := []string{"none", "none", "accept", "collision"}
	for i, w := range want {
		if got := row.Titles[i].Action; got != w {
			t.Errorf("title %d action = %q, want %q", i, got, w)
		}
		if got := row.Titles[i].Accepting; !got {
			t.Errorf("title %d accepting = false, want true (one title is moving)", i)
		}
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
