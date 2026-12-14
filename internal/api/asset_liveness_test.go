package api

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

// Liveness (page): the index shell stamps asset URLs with the asset-tree
// content hash and never caches itself; the static handler marks
// hash-matched URLs immutable and everything else revalidating.
func TestIndexStampsAssetURLs(t *testing.T) {
	s, _ := newRipServer(t, &instantRipper{})
	hash := s.assetsHash()
	if hash == "" {
		t.Fatal("assetsHash empty")
	}
	if len(hash) != 16 {
		t.Errorf("assetsHash = %q, want a 16-hex truncation", hash)
	}

	mux := http.NewServeMux()
	s.RegisterRoutes(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))

	body := rec.Body.String()
	if !strings.Contains(body, "/static/app.js?v="+hash) {
		t.Errorf("index does not stamp app.js with the hash:\n%s", body)
	}
	if !strings.Contains(body, "/static/style.css?v="+hash) {
		t.Errorf("index does not stamp style.css with the hash:\n%s", body)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("index Cache-Control = %q, want no-store", got)
	}
}

func TestStaticCacheHeaders(t *testing.T) {
	s, _ := newRipServer(t, &instantRipper{})
	hash := s.assetsHash()
	mux := http.NewServeMux()
	s.RegisterRoutes(mux)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/static/app.js?v="+hash, nil))
	if got := rec.Header().Get("Cache-Control"); got != "public, max-age=31536000, immutable" {
		t.Errorf("stamped asset Cache-Control = %q, want immutable", got)
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/static/app.js", nil))
	if got := rec.Header().Get("Cache-Control"); got != "no-cache" {
		t.Errorf("unstamped asset Cache-Control = %q, want no-cache", got)
	}
}

// The hash tracks the tree's contents: change one byte, get a new hash.
func TestAssetsHashTracksContent(t *testing.T) {
	tree := fstest.MapFS{
		"a.js": &fstest.MapFile{Data: []byte("one")},
	}
	sub, _ := fs.Sub(tree, ".")
	h := assetsHashOf(sub)
	tree["a.js"] = &fstest.MapFile{Data: []byte("two")}
	if assetsHashOf(sub) == h {
		t.Error("hash unchanged after content change")
	}
}
