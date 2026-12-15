package api

import (
	"encoding/json"
	"net/http"
	"testing"
)

// A drive accept issued while the drive's rip is still running routes to
// the active rip and queues (ripcycle acceptDrive → acceptRip). The reply
// is ripcycle.Queued, and the respond mapper must render its arm instead of
// asserting Accepted — the missing Queued case panicked every handler
// goroutine (net/http recovered per connection, so the accept silently
// landed with a dead reply and a goroutine dump per frontend retry).
func TestDriveAcceptWhileRipRunningReturnsQueued(t *testing.T) {
	block := make(chan struct{})
	ripper := &instantRipper{outName: "movie.mkv", block: block}
	defer close(block)
	s, _ := newRipServer(t, ripper)

	ripID := startRipViaAPI(t, s)
	if ripID == 0 {
		t.Fatal("rip never started")
	}

	rec := doJSON(t, s, http.MethodPost, "/api/drives/0/accept", map[string]any{"title": "Dune", "year": 1984})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("drive accept during rip = %d %s, want 202 queued", rec.Code, rec.Body.String())
	}
	var body map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["status"] != "queued" {
		t.Errorf("status = %q, want queued", body["status"])
	}
	if body["message"] == "" {
		t.Error("empty queued message")
	}
}
