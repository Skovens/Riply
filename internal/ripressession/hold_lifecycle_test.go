package ripressession

import (
	"errors"
	"testing"

	"riply/internal/naming"
	"riply/internal/placement"
)

// seedTitles gives the record a two-title list so a per-title hold's row
// flag is observable through the snapshot.
func seedTitles(s *Session) {
	s.SetDecision(placement.Decision{Kind: placement.Movie}, []*Title{
		{SourceFile: "t00.mkv", State: "accepted"},
		{SourceFile: "t01.mkv", State: "accepting"},
	})
}

// TestHoldLifecycle pins the record-level Collision hold contract
// (ADR-0010): the hold parks in its own slot with the Override question, a
// second hold is refused, TakeHold pops the request and the question
// together, and DeclineHold drops both and returns the held title's row to
// pending. The question never outlives its request.
func TestHoldLifecycle(t *testing.T) {
	t.Run("parks and refuses a second hold", func(t *testing.T) {
		s := New(1, "/dev/sr0", "DISC", "", "/tmp/out", 0, nil, nil)
		seedTitles(s)
		if err := s.Hold(Hold{
			Request:    QueuedRequest{Match: &naming.Result{Title: "KLOVN"}},
			TitleIndex: 1,
			TitleName:  "t01.mkv",
			Paths:      []string{"/lib/a.mkv"},
		}); err != nil {
			t.Fatalf("Hold = %v, want parked", err)
		}
		if err := s.Hold(Hold{Paths: []string{"/lib/b.mkv"}}); !errors.Is(err, ErrQuestionPending) {
			t.Errorf("second Hold = %v, want ErrQuestionPending", err)
		}
		snap := s.Snapshot()
		if len(snap.Collision) != 1 || snap.Collision[0] != "/lib/a.mkv" {
			t.Errorf("collision = %v, want the first hold's question", snap.Collision)
		}
		if !snap.Titles[1].Collision {
			t.Error("held title's row does not carry the collision flag")
		}
	})

	t.Run("take pops request and question together", func(t *testing.T) {
		s := New(1, "/dev/sr0", "DISC", "", "/tmp/out", 0, nil, nil)
		seedTitles(s)
		if _, ok := s.TakeHold(); ok {
			t.Fatal("TakeHold with nothing parked, want not-ok")
		}
		if err := s.Hold(Hold{
			Request:    QueuedRequest{Match: &naming.Result{Title: "KLOVN"}, Season: 2, Episode: 5},
			TitleName:  "t01.mkv",
			TitleIndex: 1,
			Paths:      []string{"/lib/a.mkv"},
		}); err != nil {
			t.Fatal(err)
		}
		got, ok := s.TakeHold()
		if !ok || got.TitleName != "t01.mkv" || got.TitleIndex != 1 || got.Request.Season != 2 {
			t.Fatalf("TakeHold = (%+v, %v), want the parked hold", got, ok)
		}
		snap := s.Snapshot()
		if snap.Collision != nil {
			t.Errorf("question survived the take: %v", snap.Collision)
		}
		if snap.Titles[1].Collision {
			t.Error("held title's row kept the collision flag after the take")
		}
	})

	t.Run("decline drops both and resets the title row", func(t *testing.T) {
		s := New(1, "/dev/sr0", "DISC", "", "/tmp/out", 0, nil, nil)
		seedTitles(s)
		if s.DeclineHold() {
			t.Fatal("DeclineHold with nothing parked, want false")
		}
		if err := s.Hold(Hold{
			Request:    QueuedRequest{Match: &naming.Result{Title: "KLOVN"}},
			TitleIndex: 1,
			TitleName:  "t01.mkv",
			Paths:      []string{"/lib/a.mkv"},
		}); err != nil {
			t.Fatal(err)
		}
		if !s.DeclineHold() {
			t.Fatal("DeclineHold = false, want true")
		}
		snap := s.Snapshot()
		if snap.Collision != nil {
			t.Errorf("question survived the decline: %v", snap.Collision)
		}
		if snap.Titles[1].State != "pending" || snap.Titles[1].Error != "" {
			t.Errorf("declined title row = %q/%q, want pending/empty", snap.Titles[1].State, snap.Titles[1].Error)
		}
	})
}
