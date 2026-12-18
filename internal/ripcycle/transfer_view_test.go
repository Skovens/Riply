package ripcycle

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"riply/internal/naming"
	"riply/internal/ripressession"
	"riply/internal/sse"
)

// completeRip drives one rip to completion on the test cycle's first drive
// and returns its session.
func completeRip(t *testing.T, tc *testCycle, match naming.Result) *ripressession.Session {
	t.Helper()
	tc.cycle.positions.SetMatch("/dev/sr0", match)

	id := startRip(t, tc)
	if err := waitState(tc.cycle, id, func(st string) bool { return st == "complete" || st == "error" }, 5*time.Second); err != nil {
		t.Fatalf("rip never completed: %v", err)
	}
	waitDone(tc.cycle, id, time.Second)
	sess, ok := tc.cycle.session(id)
	if !ok {
		t.Fatal("no session for the completed rip")
	}
	return sess
}

// transferTitle reads the drive row's first mirror line's title from a
// marshalled View.
func transferTitle(t *testing.T, c *Cycle) (string, bool) {
	t.Helper()
	out, err := json.Marshal(c.View(context.Background()).Drives)
	if err != nil {
		t.Fatal(err)
	}
	var drives []map[string]any
	if err := json.Unmarshal(out, &drives); err != nil {
		t.Fatal(err)
	}
	for _, d := range drives {
		ts, ok := d["transfers"].([]any)
		if !ok || len(ts) == 0 {
			continue
		}
		title, _ := ts[0].(map[string]any)["title"].(string)
		return title, true
	}
	return "", false
}

// The transfer mirror's display title: the moving title's stamped name wins
// over the session match (a per-title accept moves under the title's own
// accepted name, which may differ from — or replace — the disc's match);
// without a stamp the session match is the fallback.
func TestTransferMirrorCarriesMovingTitle(t *testing.T) {
	match := naming.Result{ID: 7, Title: "The Mask", Year: 1994}

	t.Run("stamped name wins", func(t *testing.T) {
		tc := newTestCycle(t, &instantRipper{outName: "title_t01.mkv"})
		sess := completeRip(t, tc, match)

		// A per-title accept in flight: the slot carries the title's own
		// accepted name.
		sess.SetTransferProgress(&sse.Progress{Phase: "transfer", Name: "Show S01E03"})
		title, ok := transferTitle(t, tc.cycle)
		if !ok {
			t.Fatal("no transfer line on the drive row")
		}
		if title != "Show S01E03" {
			t.Errorf("mirror title = %q, want the stamped moving title", title)
		}
	})

	t.Run("session match is the fallback", func(t *testing.T) {
		tc := newTestCycle(t, &instantRipper{outName: "title_t01.mkv"})
		sess := completeRip(t, tc, match)

		sess.SetTransferProgress(&sse.Progress{Phase: "transfer"})
		title, ok := transferTitle(t, tc.cycle)
		if !ok {
			t.Fatal("no transfer line on the drive row")
		}
		if title != "The Mask" {
			t.Errorf("mirror title = %q, want the session match title", title)
		}
	})
}

// The slot's snapshot copy strips the name: the mirror line carries the
// moving title once, at the top level.
func TestTransferSlotCopyStripsName(t *testing.T) {
	tc := newTestCycle(t, &instantRipper{outName: "title_t01.mkv"})
	sess := completeRip(t, tc, naming.Result{ID: 7, Title: "The Mask", Year: 1994})
	sess.SetTransferProgress(&sse.Progress{Phase: "transfer", Name: "Show S01E03"})

	out, err := json.Marshal(tc.cycle.View(context.Background()).Drives)
	if err != nil {
		t.Fatal(err)
	}
	var drives []map[string]any
	if err := json.Unmarshal(out, &drives); err != nil {
		t.Fatal(err)
	}
	for _, d := range drives {
		ts, ok := d["transfers"].([]any)
		if !ok || len(ts) == 0 {
			continue
		}
		progress, _ := ts[0].(map[string]any)["progress"].(map[string]any)
		if _, present := progress["name"]; present {
			t.Errorf("slot copy carries a duplicate name: %v", progress)
		}
		return
	}
	t.Fatal("no transfer line on the drive row")
}
