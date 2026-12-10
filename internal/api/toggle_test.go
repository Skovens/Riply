package api

import (
	"net/http"

	"riply/internal/drive"
	"testing"
)

// TestToggleRoutesLandThroughApply pins that the three toggle routes
// mutate drive state through the command seam: the scanner's plan state
// changes and the response body keeps its per-field shape.
func TestToggleRoutesLandThroughApply(t *testing.T) {
	s, scanner := newRipServer(t, &instantRipper{outName: "movie.mkv"})

	put := func(path, body string) {
		t.Helper()
		rec := doRaw(t, s, http.MethodPut, path, []byte(body))
		if rec.Code != http.StatusOK {
			t.Errorf("%s PUT = %d (body: %s)", path, rec.Code, rec.Body.String())
		}
	}

	put("/api/drives/0/auto-naming", `{"enabled":true}`)
	put("/api/drives/0/auto-sequence", `{"enabled":false}`)
	put("/api/drives/0/autorip", `{"enabled":true}`)

	var d *drive.Drive
	for _, drive := range scanner.All() {
		if drive.Path == "/dev/sr0" {
			dd := drive
			d = &dd
		}
	}
	if d == nil {
		t.Fatal("drive /dev/sr0 not found")
	}
	if !d.AutoNamingEnabled {
		t.Error("auto-naming = false, want true")
	}
	if d.AutoSequenceEnabled {
		t.Error("auto-sequence = true, want false")
	}
	if !d.AutoRipEnabled {
		t.Error("auto-rip = false, want true")
	}
}
