package api

import (
	"net/http"
	"strings"
	"testing"

	"riply/internal/naming"
)

// H1: handleSearch must not echo upstream error text to the browser. The
// namer's error ("TMDb API key not set") must be replaced by the generic
// "search failed" body; the detail only goes to the server log.
func TestHandleSearchGenericErrorBody(t *testing.T) {
	s, _ := newRipServer(t, &instantRipper{outName: "movie.mkv"})
	s.mu.Lock()
	s.namer = naming.New(nil, nil, nil) // non-nil so the 503 guard passes; no providers → SearchAuto always errors
	s.mu.Unlock()

	rec := doJSON(t, s, http.MethodGet, "/api/search?q=Inception", nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	body := rec.Body.String()
	if strings.TrimSpace(body) != "search failed" {
		t.Errorf("body = %q, want %q", body, "search failed\n")
	}
	if strings.Contains(body, "TMDb") || strings.Contains(body, "key") {
		t.Errorf("body leaks upstream error detail: %q", body)
	}
}

// The optional type parameter routes the search: movie/tv run the typed
// order, anything else runs the auto path.
func TestHandleSearchTypeRouting(t *testing.T) {
	s, _ := newRipServer(t, &instantRipper{outName: "movie.mkv"})
	s.mu.Lock()
	s.namer = naming.New(nil, nil, nil) // no providers → every route errors the same way
	s.mu.Unlock()

	for _, tt := range []struct {
		typ  string
		want int
	}{
		{"", http.StatusInternalServerError},
		{"movie", http.StatusInternalServerError},
		{"tv", http.StatusInternalServerError},
		{"bogus", http.StatusInternalServerError},
	} {
		rec := doJSON(t, s, http.MethodGet, "/api/search?q=X&type="+tt.typ, nil)
		if rec.Code != tt.want {
			t.Errorf("search type %q = %d, want %d", tt.typ, rec.Code, tt.want)
		}
	}
}
