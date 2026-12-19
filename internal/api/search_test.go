package api

import (
	"net/http"
	"strings"
	"testing"

	"riply/internal/naming"
)

// The transport's nil-namer guard: naming not configured is a 503, not a
// panic or a routed call.
func TestHandleSearchNilNamer(t *testing.T) {
	s, _ := newRipServer(t, &instantRipper{outName: "movie.mkv"}) // s.namer stays nil
	rec := doJSON(t, s, http.MethodGet, "/api/search?q=Inception", nil)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
}

// A missing query is bad input, rejected before the naming call.
func TestHandleSearchMissingQuery(t *testing.T) {
	s, _ := newRipServer(t, &instantRipper{outName: "movie.mkv"})
	s.namer = naming.New(nil, nil, nil)

	rec := doJSON(t, s, http.MethodGet, "/api/search", nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	if body := rec.Body.String(); !strings.Contains(body, "missing query parameter") {
		t.Errorf("body = %q, want missing-query text", body)
	}
}

// H1: handleSearch must not echo upstream error text to the browser. The
// namer's error ("TMDb API key not set") must be replaced by the generic
// "search failed" body; the detail only goes to the server log.
func TestHandleSearchGenericErrorBody(t *testing.T) {
	s, _ := newRipServer(t, &instantRipper{outName: "movie.mkv"})
	s.namer = naming.New(nil, nil, nil) // non-nil so the 503 guard passes; no providers → SearchAuto always errors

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
