package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"riply/internal/config"
	"riply/internal/drive"
	"riply/internal/library"
	"riply/internal/metrics"
	"riply/internal/naming"
	"riply/internal/placement"
	"riply/internal/scan"
	"riply/internal/sse"
)

// scanEngineFor wires a real engine over the test store. run==nil selects
// the store adapter; pass a stub for lifecycle tests.
func scanEngineFor(st *library.Store, sseMgr *sse.Manager) *scan.Engine {
	return scan.New(context.Background(), st, sseMgr, nil)
}

func newLibServer(t *testing.T) (*Server, *library.Store) {
	t.Helper()
	st, err := library.Open(filepath.Join(t.TempDir(), "library.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfg := config.Default()
	cfg.MoviesDir = t.TempDir()
	cfg.TempDir = filepath.Join(t.TempDir(), "riply")
	sseMgr := sse.New()
	s := New(cfg, filepath.Join(t.TempDir(), "config.toml"), nil, nil, nil, sseMgr, &metrics.Metrics{}, st, scanEngineFor(st, sseMgr))
	return s, st
}

func TestFillAgainstLibrary(t *testing.T) {
	_, st := newLibServer(t)
	ctx := context.Background()

	// Explicit disc marker wins over the library.
	if err := st.Add(ctx, library.Entry{
		Title: "KLOVN", MediaType: "tv", Season: 2, Episode: 1,
		OutputPath: "/lib/KLOVN (2010)/Season 2/KLOVN - S02E01 - X.mkv",
	}); err != nil {
		t.Fatal(err)
	}
	if d := placement.Decide(ctx, st, "KLOVN - S02E05 - X", placement.GuessUnknown, &naming.Result{Title: "KLOVN", IsTV: true}, placement.Request{}, placement.Decision{}); d != (placement.Decision{Kind: placement.TV, Season: 2, Episode: 5}) {
		t.Errorf("explicit marker = %+v, want S02E05", d)
	}

	// Season hint only: continue after the stored highest episode.
	if d := placement.Decide(ctx, st, "KLOVN S02", placement.GuessUnknown, &naming.Result{Title: "KLOVN", IsTV: true}, placement.Request{}, placement.Decision{}); d != (placement.Decision{Kind: placement.TV, Season: 2, Episode: 2}) {
		t.Errorf("season hint = %+v, want S02E02", d)
	}

	// Movies never autofill.
	if d := placement.Decide(ctx, st, "Inception", placement.GuessMovie, nil, placement.Request{}, placement.Decision{}); d != (placement.Decision{Kind: placement.Movie}) {
		t.Errorf("movie = %+v, want zero", d)
	}

	// No library hit: defaults to S1E1.
	if d := placement.Decide(ctx, st, "Brand New Show", placement.GuessUnknown, &naming.Result{Title: "Brand New Show", IsTV: true}, placement.Request{}, placement.Decision{}); d != (placement.Decision{Kind: placement.TV, Season: 1, Episode: 1}) {
		t.Errorf("unknown show = %+v, want S1E1", d)
	}
}

func newServerWithLib(t *testing.T, lib *library.Store, moviesDir string) *Server {
	t.Helper()
	return newServerWithEngine(t, lib, moviesDir, scanEngineFor(lib, sse.New()))
}

func newServerWithEngine(t *testing.T, lib *library.Store, moviesDir string, eng *scan.Engine) *Server {
	t.Helper()
	cfg := config.Default()
	cfg.MoviesDir = moviesDir
	cfg.TempDir = filepath.Join(t.TempDir(), "riply")
	return New(cfg, filepath.Join(t.TempDir(), "config.toml"), nil, nil, nil, sse.New(), &metrics.Metrics{}, lib, eng)
}

func post(t *testing.T, s *Server, path string) *httptest.ResponseRecorder {
	t.Helper()
	mux := http.NewServeMux()
	s.RegisterRoutes(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, nil))
	return rec
}

func TestLibraryHandlersUnavailable(t *testing.T) {
	// A nil store (database failed to open) must degrade to 503, never panic.
	s := newServerWithLib(t, nil, t.TempDir())
	for _, path := range []string{"/api/library/scan", "/api/library/reset"} {
		if rec := post(t, s, path); rec.Code != http.StatusServiceUnavailable {
			t.Errorf("POST %s with nil store = %d, want 503", path, rec.Code)
		}
	}
	rec := httptest.NewRecorder()
	mux := http.NewServeMux()
	s.RegisterRoutes(mux)
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/library", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("GET /api/library with nil store = %d, want 503", rec.Code)
	}
}

func TestScanLibraryRejectsMissingMoviesDir(t *testing.T) {
	st, err := library.Open(filepath.Join(t.TempDir(), "library.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Unconfigured movies_dir.
	s := newServerWithLib(t, st, "  ")
	if rec := post(t, s, "/api/library/scan"); rec.Code != http.StatusBadRequest {
		t.Errorf("scan with blank movies_dir = %d, want 400", rec.Code)
	}

	// Configured but nonexistent.
	s = newServerWithLib(t, st, filepath.Join(t.TempDir(), "missing"))
	if rec := post(t, s, "/api/library/scan"); rec.Code != http.StatusBadRequest {
		t.Errorf("scan with missing movies_dir = %d, want 400", rec.Code)
	}
}

func TestLibraryConflictsWithRunningScan(t *testing.T) {
	st, err := library.Open(filepath.Join(t.TempDir(), "library.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// A scan blocked inside its run simulates an in-flight scan
	// deterministically: Start schedules it, the stub waits for release.
	release := make(chan struct{})
	eng := scan.New(context.Background(), st, sse.New(), func(moviesDir, tvDir string) (library.ScanResult, error) {
		<-release
		return library.ScanResult{}, nil
	})
	s := newServerWithEngine(t, st, t.TempDir(), eng)
	c := s.cfg()
	if err := eng.Start(c.MoviesDir, c.TVDir()); err != nil {
		t.Fatalf("starting the blocked scan: %v", err)
	}

	if rec := post(t, s, "/api/library/scan"); rec.Code != http.StatusConflict {
		t.Errorf("second scan while one runs = %d, want 409", rec.Code)
	}
	if rec := post(t, s, "/api/library/reset"); rec.Code != http.StatusConflict {
		t.Errorf("reset during a scan = %d, want 409", rec.Code)
	}
	close(release)

	// With the scan finished, reset succeeds and clears the index.
	if err := st.Add(context.Background(), library.Entry{
		Title: "Heat", MediaType: "movie", OutputPath: "/lib/Heat.mkv",
	}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if rec := post(t, s, "/api/library/reset"); rec.Code == http.StatusOK {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("reset never succeeded after the scan finished")
		}
		time.Sleep(5 * time.Millisecond)
	}
	snap, err := st.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Entries) != 0 {
		t.Errorf("entries after reset = %d, want 0", len(snap.Entries))
	}
}

func newSeqServer(t *testing.T) (*Server, *library.Store, *drive.Scanner, *sse.Manager) {
	t.Helper()
	st, err := library.Open(filepath.Join(t.TempDir(), "library.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfg := config.Default()
	cfg.MoviesDir = t.TempDir()
	cfg.TempDir = filepath.Join(t.TempDir(), "riply")
	scanner := drive.New()
	scanner.ApplyEvent(drive.DiscEvent{EventType: drive.DriveDiscovered, Path: "/dev/sr9"})
	scanner.ApplyEvent(drive.DiscEvent{EventType: drive.DiscInserted, Path: "/dev/sr9"})
	scanner.CommitReady("/dev/sr9", "KLOVN", scanner.InsertGeneration("/dev/sr9"))
	sseMgr := sse.New()
	s := New(cfg, filepath.Join(t.TempDir(), "config.toml"), scanner, nil, nil, sseMgr, &metrics.Metrics{}, st, scanEngineFor(st, sseMgr))
	return s, st, scanner, sseMgr
}

func addKlovEntry(t *testing.T, st *library.Store) {
	t.Helper()
	if err := st.Add(context.Background(), library.Entry{
		Title: "KLOVN", MediaType: "tv", Season: 1, Episode: 1,
		DiscName:   "KLOVN S01",
		OutputPath: "/x/KLOVN S01/E1.mkv", Source: "rip",
	}); err != nil {
		t.Fatal(err)
	}
}

func TestDrivesLastRipPayload(t *testing.T) {
	s, st, _, _ := newSeqServer(t)
	addKlovEntry(t, st)

	get := func() map[string]any {
		t.Helper()
		mux := http.NewServeMux()
		s.RegisterRoutes(mux)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/drives", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /api/drives = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
		}
		var out []map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		if len(out) != 1 {
			t.Fatalf("drives = %d, want 1", len(out))
		}
		return out[0]
	}

	// AutoSequence default true: last_rip present with the newest entry.
	d := get()
	lr, ok := d["last_rip"].(map[string]any)
	if !ok || lr["title"] != "KLOVN" {
		t.Fatalf("last_rip = %v, want KLOVN", d["last_rip"])
	}
	if d["auto_sequence_enabled"] != true {
		t.Errorf("auto_sequence_enabled = %v, want true", d["auto_sequence_enabled"])
	}
	// Disc has a TV library history and no SxxEyy marker: suggestion continues.
	sg, ok := d["suggest"].(map[string]any)
	if !ok || sg["season"] != float64(1) || sg["episode"] != float64(2) {
		t.Errorf("suggest = %v, want S1E2", d["suggest"])
	}

	// Global off: last_rip absent. Toggled through the settings interface
	// (ADR-0004: no reaching under the config store).
	toggleSeq := func(t *testing.T, on bool) {
		t.Helper()
		rec := httptest.NewRecorder()
		mux := http.NewServeMux()
		s.RegisterRoutes(mux)
		body := `{"auto_sequence":false}`
		if on {
			body = `{"auto_sequence":true}`
		}
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/config", strings.NewReader(body)))
		if rec.Code != http.StatusOK {
			t.Fatalf("PUT auto_sequence = %d %s", rec.Code, rec.Body.String())
		}
	}
	toggleSeq(t, false)
	if _, ok := get()["last_rip"]; ok {
		t.Fatal("last_rip present with AutoSequence disabled")
	}
	toggleSeq(t, true)

	// Per-drive off: last_rip absent for that drive.
	mux := http.NewServeMux()
	s.RegisterRoutes(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/drives/0/auto-sequence", strings.NewReader(`{"enabled":false}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("toggle = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}
	d = get()
	if _, ok := d["last_rip"]; ok {
		t.Fatal("last_rip present with per-drive Auto-Sequence disabled")
	}
	if d["auto_sequence_enabled"] != false {
		t.Errorf("auto_sequence_enabled = %v, want false after toggle", d["auto_sequence_enabled"])
	}
}

func TestConfigAutoSequenceRoundTrip(t *testing.T) {
	s, _, _, _ := newSeqServer(t)
	mux := http.NewServeMux()
	s.RegisterRoutes(mux)

	req := httptest.NewRequest(http.MethodGet, "/api/config", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	var cfg map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg["auto_sequence"] != true {
		t.Fatalf("GET /api/config auto_sequence = %v, want true", cfg["auto_sequence"])
	}

	req = httptest.NewRequest(http.MethodPut, "/api/config", strings.NewReader(`{"auto_sequence":false}`))
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT /api/config = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg["auto_sequence"] != false {
		t.Fatalf("PUT response auto_sequence = %v, want false", cfg["auto_sequence"])
	}

	// Persisted to the config file on disk.
	b, err := os.ReadFile(s.store.Path())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "auto_sequence = false") {
		t.Fatalf("config file:\n%s\nwant auto_sequence = false", string(b))
	}
}

// N2: PUT /api/config min_title_length must update the config (response +
// persisted file) and propagate to the live ripper via MinLengthSetter.
func TestConfigMinTitleLengthRoundTrip(t *testing.T) {
	s, _, _, _ := newSeqServer(t)
	fake := &recordingRipper{}
	s.ripper = fake
	mux := http.NewServeMux()
	s.RegisterRoutes(mux)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/config", strings.NewReader(`{"min_title_length":120}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}
	var cfg map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg["min_title_length"] != float64(120) {
		t.Fatalf("response min_title_length = %v, want 120", cfg["min_title_length"])
	}
	if fake.gotMinLen() != 120 {
		t.Errorf("live ripper min length = %d, want 120", fake.gotMinLen())
	}
	b, err := os.ReadFile(s.store.Path())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "min_title_length = 120") {
		t.Fatalf("config file lacks min_title_length:\n%s", b)
	}

	// 0 disables the flag and propagates too.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/config", strings.NewReader(`{"min_title_length":0}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT 0 = %d, want 200", rec.Code)
	}
	if fake.gotMinLen() != 0 {
		t.Errorf("live ripper min length after 0 = %d, want 0", fake.gotMinLen())
	}
}
