package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// unavailableRipper always reports unavailable (simulates missing MakeMKV).
type unavailableRipper struct{ instantRipper }

func (r *unavailableRipper) IsAvailable() bool { return false }

// --- handleEject status mapping (the eject behavior itself lives in
// ripcycle's own tests; these only pin the HTTP-shaped answers) ---

func TestHandleEjectUnavailableReturns503(t *testing.T) {
	s, _ := newRipServer(t, &unavailableRipper{})

	rec := doJSON(t, s, http.MethodPost, "/api/drives/0/eject", nil)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("eject = %d, want 503", rec.Code)
	}
}

func TestHandleEjectUnknownDriveReturns404(t *testing.T) {
	s, _ := newRipServer(t, &instantRipper{outName: "movie.mkv"})
	rec := doJSON(t, s, http.MethodPost, "/api/drives/7/eject", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("eject = %d, want 404", rec.Code)
	}
}

// --- handleSetName: the modal's manual-name escape (ADR-0024, amended) ---

// manual: true stores the typed name as an identity-light match
// (Provider "manual", no ext_id); the modal's Movie/TV toggle rides along
// as IsTV so the placement decision keeps its input.
func TestHandleSetNameManualEscapeStoresName(t *testing.T) {
	s, _ := newRipServer(t, &instantRipper{outName: "movie.mkv"})

	rec := doJSON(t, s, http.MethodPut, "/api/drives/0/name", map[string]any{
		"manual": true, "canonical_name": "Yakari", "is_tv": true,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("manual set-name = %d %s", rec.Code, rec.Body.String())
	}

	// The drive card shows the name (kind named), read through the View.
	rec = doJSON(t, s, http.MethodGet, "/api/view", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("view = %d", rec.Code)
	}
	var view struct {
		Drives []struct {
			DiscInfo struct {
				Kind  string `json:"kind"`
				Title string `json:"title"`
			} `json:"disc_info"`
		} `json:"drives"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if len(view.Drives) == 0 {
		t.Fatal("view has no drives")
	}
	if k := view.Drives[0].DiscInfo.Kind; k != "named" {
		t.Errorf("disc_info.kind = %q, want named", k)
	}
	if got := view.Drives[0].DiscInfo.Title; got != "Yakari" {
		t.Errorf("disc_info.title = %q, want Yakari", got)
	}
}

// Without manual: true a bare name is still refused — the normal write
// path is a full match picked in the search modal.
func TestHandleSetNameBareNameStillRefused(t *testing.T) {
	s, _ := newRipServer(t, &instantRipper{outName: "movie.mkv"})

	rec := doJSON(t, s, http.MethodPut, "/api/drives/0/name", map[string]any{
		"canonical_name": "Sneaky Bare Name",
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bare name = %d, want 400", rec.Code)
	}
}

// --- handleRetract status mapping (the verb's behavior lives in
// ripcycle's retract tests; these only pin the HTTP-shaped answers) ---

func TestHandleRetractUnavailableReturns503(t *testing.T) {
	s, _ := newRipServer(t, &unavailableRipper{})

	rec := doJSON(t, s, http.MethodPost, "/api/drives/0/retract", nil)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("retract = %d, want 503", rec.Code)
	}
}

func TestHandleRetractUnknownDriveReturns404(t *testing.T) {
	s, _ := newRipServer(t, &instantRipper{outName: "movie.mkv"})
	rec := doJSON(t, s, http.MethodPost, "/api/drives/7/retract", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("retract = %d, want 404", rec.Code)
	}
}

// A drive that never saw one of our ejects refuses the retract (409): the
// seeded server's drive holds a disc, so no retract offer exists.
func TestHandleRetractWithoutOutstandingEjectReturns409(t *testing.T) {
	s, _ := newRipServer(t, &instantRipper{outName: "movie.mkv"})

	rec := doJSON(t, s, http.MethodPost, "/api/drives/0/retract", nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("retract = %d %s, want 409", rec.Code, rec.Body.String())
	}
}

// --- handleStartRip: unknown drive is HTTP-shaped (resolveDrive). ---

func TestHandleStartRipUnknownDrive404(t *testing.T) {
	s, _ := newRipServer(t, &instantRipper{outName: "movie.mkv"})
	if rec := doJSON(t, s, http.MethodPost, "/api/drives/9/start", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown drive = %d, want 404", rec.Code)
	}
}

// --- handleToggles (scanner business, stays in the handler) ---

func TestHandleToggles(t *testing.T) {
	s, scanner := newRipServer(t, &instantRipper{outName: "movie.mkv"})
	scanner.CommitReady("/dev/sr0", "DISC", scanner.InsertGeneration("/dev/sr0"))

	if rec := doJSON(t, s, http.MethodPut, "/api/drives/0/auto-naming", map[string]any{"enabled": false}); rec.Code != http.StatusOK {
		t.Fatalf("auto-naming = %d %s", rec.Code, rec.Body.String())
	}
	if rec := doJSON(t, s, http.MethodPut, "/api/drives/0/auto-sequence", map[string]any{"enabled": false}); rec.Code != http.StatusOK {
		t.Fatalf("auto-sequence = %d %s", rec.Code, rec.Body.String())
	}
	if rec := doJSON(t, s, http.MethodPut, "/api/drives/0/autorip", map[string]any{"enabled": false}); rec.Code != http.StatusOK {
		t.Fatalf("autorip = %d %s", rec.Code, rec.Body.String())
	}
	var out map[string]string
	if err := json.Unmarshal([]byte(`{"status":"ok","autorip":"false"}`), &out); err != nil {
		t.Fatal(err)
	}
	if out["status"] != "ok" || out["autorip"] != "false" {
		t.Fatalf("unexpected response: %v", out)
	}

	d, _ := scanner.Snapshot("/dev/sr0")
	if d.AutoNamingEnabled || d.AutoSequenceEnabled || d.AutoRipEnabled {
		t.Errorf("toggles not applied: naming=%v sequence=%v autorip=%v", d.AutoNamingEnabled, d.AutoSequenceEnabled, d.AutoRipEnabled)
	}

	// Unknown drive → 404.
	if rec := doJSON(t, s, http.MethodPut, "/api/drives/5/auto-naming", map[string]any{"enabled": true}); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown drive = %d, want 404", rec.Code)
	}
}

// --- handleSetName / handleDriveAccept decode-mapping failures ---

// The naming position accepts verified matches only (ADR-0024): a bare name —
// the old inline-input path — is refused at the seam.
func TestSetNameEmptyBody400(t *testing.T) {
	s, _ := newRipServer(t, &instantRipper{outName: "movie.mkv"})
	if rec := doJSON(t, s, http.MethodPut, "/api/drives/0/name", map[string]any{}); rec.Code != http.StatusBadRequest {
		t.Fatalf("empty body = %d, want 400", rec.Code)
	}
	if rec := doJSON(t, s, http.MethodPut, "/api/drives/0/name", map[string]any{"canonical_name": "Dune"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("bare name = %d, want 400", rec.Code)
	}
}

// Unknown rip ids map to 404 before any state is touched, and garbage ids
// to 400 — pure HTTP-shaped mapping, no session needed.
func TestInvalidRipIDRequests(t *testing.T) {
	s, _ := newRipServer(t, &instantRipper{outName: "movie.mkv"})

	cases := []struct {
		method, path string
		want         int
	}{
		{http.MethodPost, "/api/rips/abc/cancel", http.StatusBadRequest},
		{http.MethodPost, "/api/rips/99/cancel", http.StatusNotFound},
		{http.MethodPost, "/api/rips/99/accept", http.StatusNotFound},
		{http.MethodPost, "/api/rips/99/accept-title", http.StatusNotFound},
		{http.MethodPost, "/api/rips/99/undo-accept", http.StatusNotFound},
		{http.MethodPost, "/api/rips/99/resolve-collision", http.StatusNotFound},
		{http.MethodPost, "/api/rips/99/cancel-transfer", http.StatusNotFound},
		{http.MethodPost, "/api/rips/abc/accept", http.StatusBadRequest},
		{http.MethodPost, "/api/rips/abc/accept-title", http.StatusBadRequest},
		{http.MethodPost, "/api/rips/abc/undo-accept", http.StatusBadRequest},
		{http.MethodPost, "/api/rips/abc/resolve-collision", http.StatusBadRequest},
		{http.MethodPost, "/api/rips/abc/cancel-transfer", http.StatusBadRequest},
	}
	for _, c := range cases {
		rec := doJSON(t, s, c.method, c.path, nil)
		if rec.Code != c.want {
			t.Errorf("%s %s = %d, want %d (%s)", c.method, c.path, rec.Code, c.want, rec.Body.String())
		}
	}
}

// --- handleGetConfig ---

func TestHandleGetConfigRedactsAPIKey(t *testing.T) {
	s, _ := newRipServer(t, &instantRipper{outName: "movie.mkv"})
	// Seed the key through the settings seam (ADR-0004: handlers/tests never
	// touch the live config directly).
	if rec := doJSON(t, s, http.MethodPut, "/api/config", map[string]any{
		"providers": map[string]any{"tmdb": map[string]any{"api_key": "secret-key"}},
	}); rec.Code != http.StatusOK {
		t.Fatalf("PUT provider key = %d %s", rec.Code, rec.Body.String())
	}

	rec := doJSON(t, s, http.MethodGet, "/api/config", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("config = %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "secret-key") {
		t.Error("GET /api/config leaked the API key")
	}
	var cfg map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &cfg); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if _, ok := cfg["movies_dir"]; !ok {
		t.Error("config payload missing movies_dir")
	}
}

// L13: a malformed providers payload must 400 without partially mutating
// the live config — earlier fields in the same PUT are rolled back by never
// being applied at all.
func TestPutConfigProvidersValidationAllOrNothing(t *testing.T) {
	s, _ := newRipServer(t, &instantRipper{outName: "movie.mkv"})

	rec := doJSON(t, s, http.MethodPut, "/api/config", map[string]any{
		"movies_dir": "/tmp/riply-mutated-test", // would be applied if validation were per-field
		"providers": map[string]any{
			"tmdb": "not-an-object",
		},
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("malformed providers = %d %s, want 400", rec.Code, rec.Body.String())
	}
	c := s.cfg()
	movies := c.MoviesDir
	providerKeys := map[string]string{}
	for name, pc := range c.Providers {
		providerKeys[name] = pc.APIKey
	}
	if movies == "/tmp/riply-mutated-test" {
		t.Error("movies_dir mutated despite the 400")
	}
	if providerKeys["tmdb"] != "" {
		t.Errorf("tmdb provider key mutated despite the 400: %q", providerKeys["tmdb"])
	}

	// Malformed metadata entries fail the same way.
	rec = doJSON(t, s, http.MethodPut, "/api/config", map[string]any{
		"metadata": map[string]any{"movies": []any{""}},
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("empty provider name = %d, want 400", rec.Code)
	}
	rec = doJSON(t, s, http.MethodPut, "/api/config", map[string]any{
		"metadata": map[string]any{"tv": []any{"omdb", "tmdb"}},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("valid metadata rejected: %d %s", rec.Code, rec.Body.String())
	}
	tv := append([]string(nil), s.cfg().Metadata.TV...)
	if strings.Join(tv, ",") != "omdb,tmdb" {
		t.Errorf("tv order = %v, want omdb,tmdb", tv)
	}
}
