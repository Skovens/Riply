package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"riply/internal/config"
	"riply/internal/drive"
	"riply/internal/metrics"
	"riply/internal/rip"
	"riply/internal/scan"
	"riply/internal/sse"
)

func itoa(i int) string { return strconv.Itoa(i) }

// instantRipper produces one MKV into the session's outDir, optionally waits
// on a block channel, then completes — the fastest realistic path into the
// accept/undo race window.
type instantRipper struct {
	outName string
	block   chan struct{}
}

func (r *instantRipper) GetDiscName(_ context.Context, _ string) (string, error) {
	return "Inception", nil
}

func (r *instantRipper) GetDiscHash(_ context.Context, _ string) (string, error) {
	return "", nil
}

func (r *instantRipper) Rip(ctx context.Context, _ string, outDir string, _ int64) <-chan rip.Event {
	ch := make(chan rip.Event, 4)
	go func() {
		defer close(ch)
		_ = os.MkdirAll(outDir, 0o755)
		_ = os.WriteFile(filepath.Join(outDir, r.outName), []byte("mkv"), 0o644)
		if r.block != nil {
			select {
			case <-ctx.Done():
				return
			case <-r.block:
			}
		}
	}()
	return ch
}

func (r *instantRipper) Eject(_ context.Context, _ string) error { return nil }
func (r *instantRipper) Version() string                         { return "test" }
func (r *instantRipper) IsAvailable() bool                       { return true }

func newRipServer(t *testing.T, ripper rip.Ripper) (*Server, *drive.Scanner) {
	t.Helper()
	scanner := drive.New()
	scanner.ApplyEvent(drive.DiscEvent{EventType: drive.DriveDiscovered, Path: "/dev/sr0"})
	scanner.ApplyEvent(drive.DiscEvent{EventType: drive.DiscInserted, Path: "/dev/sr0"})

	cfg := config.Default()
	cfg.TempDir = t.TempDir()
	cfg.MoviesDir = t.TempDir()
	s := New(cfg, filepath.Join(t.TempDir(), "config.toml"), scanner, ripper, nil, sse.New(), &metrics.Metrics{}, nil, scan.New(context.Background(), nil, sse.New(), nil))
	return s, scanner
}

func doJSON(t *testing.T, s *Server, method, path string, body interface{}) *httptest.ResponseRecorder {
	t.Helper()
	var payload io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		payload = strings.NewReader(string(b))
	} else {
		payload = strings.NewReader("{}")
	}
	mux := http.NewServeMux()
	s.RegisterRoutes(mux)
	req := httptest.NewRequest(method, path, payload)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

// startRipViaAPI kicks off a rip on drive index 0 and returns the rip id.
func startRipViaAPI(t *testing.T, s *Server) int {
	t.Helper()
	rec := doJSON(t, s, http.MethodPost, "/api/drives/0/start", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("start rip = %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		RipID int `json:"rip_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out.RipID
}

// waitMetrics polls GET /api/metrics until pred holds, so a test ends only
// after the rip pipeline's final bookkeeping (counters are bumped at the very
// end of the goroutine) without reaching under ripcycle's interface.
func waitMetrics(t *testing.T, s *Server, pred func(map[string]int64) bool, timeout time.Duration) map[string]int64 {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		rec := doJSON(t, s, http.MethodGet, "/api/metrics", nil)
		var m map[string]int64
		if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
			t.Fatal(err)
		}
		if pred(m) {
			return m
		}
		if time.Now().After(deadline) {
			t.Fatalf("metrics never settled: %v", m)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// recordingRipper is a minimal fake that records SetMinTitleLength calls,
// exercising the optional MinLengthSetter path in handlePutConfig (N2).
type recordingRipper struct {
	mu      sync.Mutex
	minLen  int
	hadCall bool
}

func (r *recordingRipper) GetDiscName(_ context.Context, _ string) (string, error) {
	return "", nil
}

func (r *recordingRipper) GetDiscHash(_ context.Context, _ string) (string, error) {
	return "", nil
}
func (r *recordingRipper) Rip(_ context.Context, _ string, _ string, _ int64) <-chan rip.Event {
	ch := make(chan rip.Event)
	close(ch)
	return ch
}
func (r *recordingRipper) Eject(_ context.Context, _ string) error { return nil }
func (r *recordingRipper) Version() string                         { return "fake" }
func (r *recordingRipper) IsAvailable() bool                       { return true }
func (r *recordingRipper) SetMinTitleLength(seconds int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.minLen = seconds
	r.hadCall = true
}
func (r *recordingRipper) gotMinLen() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.hadCall {
		return -1
	}
	return r.minLen
}
