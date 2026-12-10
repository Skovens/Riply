package ripcycle

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"riply/internal/drive"
	"riply/internal/naming"
	"riply/internal/ripressession"
)

// TestDriveResponseExposesMediaType pins the API contract the UI badge relies
// on: a drive with a TMDb match carries media_type "tv"/"movie", and a drive
// without one omits it entirely (omitempty), so the frontend can distinguish
// "known type" from "no match yet".
func TestDriveResponseExposesMediaType(t *testing.T) {
	tc := newTestCycle(t, &instantRipper{outName: "movie.mkv"})
	// Seed one movie and one TV match; the second drive stays unmatched.
	tc.scanner.ApplyEvent(drive.DiscEvent{EventType: drive.DriveDiscovered, Path: "/dev/sr1"})
	tc.scanner.ApplyEvent(drive.DiscEvent{EventType: drive.DiscInserted, Path: "/dev/sr1"})
	tc.cycle.mu.Lock()
	tc.cycle.providerMatches["/dev/sr0"] = naming.Result{ID: 1, Title: "Inception", Year: 2010, IsTV: false}
	tc.cycle.providerMatches["/dev/sr1"] = naming.Result{ID: 2, Title: "KLOVN", Year: 2010, IsTV: true}
	tc.cycle.mu.Unlock()

	out, err := json.Marshal(tc.cycle.View(context.Background()).Drives)
	if err != nil {
		t.Fatal(err)
	}
	var drives []map[string]any
	if err := json.Unmarshal(out, &drives); err != nil {
		t.Fatal(err)
	}
	if len(drives) < 2 {
		t.Fatalf("drives = %d, want at least 2", len(drives))
	}

	byPath := map[string]map[string]any{}
	for _, d := range drives {
		byPath[d["path"].(string)] = d
	}

	if got := byPath["/dev/sr0"]["media_type"]; got != "movie" {
		t.Errorf("drive 0 media_type = %v, want movie", got)
	}
	if got := byPath["/dev/sr1"]["media_type"]; got != "tv" {
		t.Errorf("drive 1 media_type = %v, want tv", got)
	}
	for p, d := range byPath {
		if p == "/dev/sr0" || p == "/dev/sr1" {
			continue
		}
		if _, present := d["media_type"]; present {
			t.Errorf("drive %s unexpectedly carries media_type %v", p, d["media_type"])
		}
	}
}

// TestRipRowCarriesResolvedMediaType pins the rip-card badge contract: after
// completion the session exposes the resolved media type. A movie TMDb match
// on a TV-classified disc must report "movie".
func TestRipRowCarriesResolvedMediaType(t *testing.T) {
	tc := newTestCycle(t, &instantRipper{outName: "title_t01.mkv"})
	// A movie match is stored as the auto-naming result before the rip starts.
	tc.cycle.mu.Lock()
	tc.cycle.providerMatches["/dev/sr0"] = naming.Result{ID: 7, Title: "The Mask", Year: 1994, IsTV: false}
	tc.cycle.mu.Unlock()

	id := startRip(t, tc)
	if err := waitState(tc.cycle, id, func(st string) bool { return st == "complete" || st == "error" }, 5*time.Second); err != nil {
		t.Fatalf("rip never completed: %v", err)
	}
	waitDone(tc.cycle, id, time.Second)

	out, err := json.Marshal(tc.cycle.View(context.Background()).Rips)
	if err != nil {
		t.Fatal(err)
	}
	var rips []map[string]any
	if err := json.Unmarshal(out, &rips); err != nil {
		t.Fatal(err)
	}
	var body string
	for _, r := range rips {
		if rid, _ := r["id"].(float64); int(rid) == id {
			b, _ := json.Marshal(r)
			body = string(b)
			break
		}
	}
	if body == "" {
		t.Fatalf("rip %d not in the view: %s", id, out)
	}
	if !strings.Contains(body, `"media_type":"movie"`) {
		t.Errorf("rip response missing media_type movie — %s", body)
	}
}

// TestDriveRowCarriesActiveRip pins the drive→active-rip link (GLOSSARY.md:
// Active (rip)): View computes it under one policy — ripping, queued, or
// complete-but-unaccepted — and carries the match's display facts, so the
// frontend renders without joining the rip rows. An accepted rip no longer
// occupies its drive; a drive with no session carries no link at all.
func TestDriveRowCarriesActiveRip(t *testing.T) {
	tc := newTestCycle(t, &instantRipper{outName: "movie.mkv"})
	for _, p := range []string{"/dev/sr0", "/dev/sr1", "/dev/sr2", "/dev/sr3"} {
		tc.scanner.ApplyEvent(drive.DiscEvent{EventType: drive.DriveDiscovered, Path: p})
	}
	seed := func(id int, drivePath, title string, state ripressession.State) {
		sess := ripressession.New(id, drivePath, "DISC "+title, "", t.TempDir(), 0, nil, make(chan struct{}))
		sess.SetMatch(&naming.Result{ID: id, Title: title, Year: 2020, Provider: "tmdb", ExtID: "123"})
		switch state {
		case ripressession.StateComplete:
			sess.MarkComplete()
		case ripressession.StateAccepted:
			sess.MarkAccepted("/tmp/moved")
		}
		tc.cycle.mu.Lock()
		tc.cycle.rips[id] = sess
		tc.cycle.mu.Unlock()
	}
	seed(1, "/dev/sr0", "Ripping Rip", ripressession.StateRipping)
	seed(2, "/dev/sr1", "Complete Rip", ripressession.StateComplete)
	seed(3, "/dev/sr2", "Accepted Rip", ripressession.StateAccepted)
	// /dev/sr3 stays without a session.

	out, err := json.Marshal(tc.cycle.View(context.Background()).Drives)
	if err != nil {
		t.Fatal(err)
	}
	var drives []map[string]any
	if err := json.Unmarshal(out, &drives); err != nil {
		t.Fatal(err)
	}
	byPath := map[string]map[string]any{}
	for _, d := range drives {
		byPath[d["path"].(string)] = d
	}

	link := func(p string) map[string]any {
		t.Helper()
		raw, ok := byPath[p]["active_rip"]
		if !ok {
			return nil
		}
		return raw.(map[string]any)
	}

	sr0 := link("/dev/sr0")
	if sr0 == nil {
		t.Fatal("ripping session: drive has no active_rip link")
	}
	if sr0["id"].(float64) != 1 || sr0["state"] != "ripping" {
		t.Errorf("sr0 link = %v, want id 1 state ripping", sr0)
	}
	if sr0["title"] != "Ripping Rip" || sr0["year"].(float64) != 2020 {
		t.Errorf("sr0 display facts = %v", sr0)
	}
	sr1 := link("/dev/sr1")
	if sr1 == nil || sr1["state"] != "complete" {
		t.Errorf("complete-but-unaccepted session must stay active, got %v", sr1)
	}
	if link("/dev/sr2") != nil {
		t.Error("accepted rip must not be active")
	}
	if link("/dev/sr3") != nil {
		t.Error("drive without a session must not carry a link")
	}
}
