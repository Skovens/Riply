package api

import (
	"encoding/json"
	"net/http"
	"testing"
)

// GET /api/view is the atomic composite read the frontend Store (frontend)
// consumes: drives + rips + status in ONE response — a snapshot apply is
// never two racing fetches.
func TestHandleViewComposite(t *testing.T) {
	s, _ := newRipServer(t, &instantRipper{outName: "Inception.mkv"})
	rec := doJSON(t, s, http.MethodGet, "/api/view", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/view = %d %s", rec.Code, rec.Body.String())
	}

	var out viewResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Drives) != 1 || out.Drives[0].Path != "/dev/sr0" {
		t.Fatalf("expected the scanner's drive in the composite, got %+v", out.Drives)
	}
	if !out.Status.MakemkvAvailable {
		t.Fatal("status payload missing from the composite")
	}
	if out.Rips == nil {
		t.Fatal("rips must be present (possibly empty), not null")
	}
}

// The individual endpoints keep serving their slices — the frontend's port
// maps 'main' to /api/view but the wire contract keeps the slices as-is.
func TestViewKeepsSliceEndpoints(t *testing.T) {
	s, _ := newRipServer(t, &instantRipper{outName: "Inception.mkv"})
	if rec := doJSON(t, s, http.MethodGet, "/api/drives", nil); rec.Code != http.StatusOK {
		t.Fatalf("GET /api/drives = %d", rec.Code)
	}
	if rec := doJSON(t, s, http.MethodGet, "/api/rips", nil); rec.Code != http.StatusOK {
		t.Fatalf("GET /api/rips = %d", rec.Code)
	}
}
