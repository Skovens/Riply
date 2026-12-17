package config

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// fakeProbe records probed dirs; failingDir makes that one dir fail.
func fakeProbe(failingDir string, dirs *[]string) DirProbe {
	return func(dir string) error {
		*dirs = append(*dirs, dir)
		if dir == failingDir {
			return fmt.Errorf("read-only")
		}
		return nil
	}
}

func newTestStore(t *testing.T, failingDir string) (*Store, *[]string) {
	t.Helper()
	probed := &[]string{}
	probe := fakeProbe(failingDir, probed)
	return NewStore(Default(), "", probe), probed
}

// L13: a rejected PUT must not partially mutate the live config — invalid
// values are caught before anything changes.
func TestApplyRejectsInvalidValuesWithoutMutation(t *testing.T) {
	cases := []struct {
		name string
		body map[string]interface{}
		want string // substring of the error
	}{
		{"port zero", map[string]interface{}{"http_port": float64(0)}, "http_port"},
		{"port over range", map[string]interface{}{"http_port": float64(70000)}, "http_port"},
		{"port string", map[string]interface{}{"http_port": "8080"}, "http_port"},
		{"movies_dir empty", map[string]interface{}{"movies_dir": ""}, "movies_dir"},
		{"temp_dir empty", map[string]interface{}{"temp_dir": ""}, "temp_dir"},
		{"tv_shows_dir non-string", map[string]interface{}{"tv_shows_dir": 17}, "tv_shows_dir"},
		{"provider not an object", map[string]interface{}{"providers": map[string]interface{}{"tmdb": "x"}}, "providers.tmdb"},
		{"empty provider name", map[string]interface{}{"metadata": map[string]interface{}{"movies": []interface{}{""}}}, "metadata.movies"},
		{"backend not a list", map[string]interface{}{"makemkv_command": "flatpak"}, "makemkv_command"},
		{"backend empty entry", map[string]interface{}{"makemkv_command": []interface{}{"flatpak", "run", ""}}, "makemkv_command"},
		{"backend non-string entry", map[string]interface{}{"makemkv_command": []interface{}{17}}, "makemkv_command"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, _ := newTestStore(t, "")
			before := s.Config()
			if _, err := s.Apply(c.body); err == nil {
				t.Fatalf("Apply %v = nil error, want %q", c.body, c.want)
			} else if !strings.Contains(err.Error(), c.want) {
				t.Errorf("error %q lacks %q", err.Error(), c.want)
			}
			if got := s.Config(); !reflect.DeepEqual(got, before) {
				t.Errorf("config mutated by rejected Apply:\n got %+v\nwant %+v", got, before)
			}
		})
	}
}

// Unwritable directories are probed with the injected DirProbe and every
// error names the offending key; a valid dir in the same PUT rejects BOTH.
func TestApplyRejectsUnwritableDirs(t *testing.T) {
	ro := "/readonly/test/dir"
	s, probed := newTestStore(t, ro)
	before := s.Config()

	_, err := s.Apply(map[string]interface{}{"temp_dir": ro})
	if err == nil || !strings.Contains(err.Error(), "temp_dir") || !strings.Contains(err.Error(), ro) {
		t.Fatalf("Apply temp_dir = %v, want named-key usability error", err)
	}
	if !reflect.DeepEqual(s.Config(), before) {
		t.Error("config mutated despite probe failure")
	}

	// All-or-nothing: valid movies_dir + failing temp_dir rejects both.
	*probed = nil
	_, err = s.Apply(map[string]interface{}{"movies_dir": "/ok/movies", "temp_dir": ro})
	if err == nil {
		t.Fatal("mixed Apply = nil error, want failure")
	}
	c := s.Config()
	if c.MoviesDir != before.MoviesDir || c.TempDir != before.TempDir {
		t.Errorf("both dirs must be untouched on mixed rejection: %+v", c)
	}
	if len(*probed) != 2 {
		t.Errorf("probe called %d times, want 2 (movies_dir and temp_dir)", len(*probed))
	}
}

// A "~/Movies" value is expanded before the probe and assignment.
func TestApplyExpandsTilde(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	s, _ := newTestStore(t, "")
	if _, err := s.Apply(map[string]interface{}{"movies_dir": "~/Movies"}); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if got := s.Config().MoviesDir; got != home+"/Movies" {
		t.Errorf("MoviesDir = %q, want %q", got, home+"/Movies")
	}
}

// The legacy flat tmdb_api_key maps onto the TMDb provider and reports the
// change for live propagation; nested providers report per name.
func TestApplyProviderKeysAndPropagations(t *testing.T) {
	s, _ := newTestStore(t, "")

	p, err := s.Apply(map[string]interface{}{"tmdb_api_key": "legacy-key"})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	c := s.Config()
	if c.ProviderKey("tmdb") != "legacy-key" {
		t.Errorf("tmdb key = %q, want legacy-key", c.ProviderKey("tmdb"))
	}
	if len(p.ProviderKeysChanged) != 1 || p.ProviderKeysChanged[0] != "tmdb" ||
		p.OrdersChanged || p.MinTitleLengthChanged {
		t.Errorf("propagations = %+v, want only tmdb key", p)
	}

	p, err = s.Apply(map[string]interface{}{
		"providers":        map[string]interface{}{"omdb": map[string]interface{}{"api_key": "omdb-k"}},
		"min_title_length": float64(120),
	})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	c = s.Config()
	if c.ProviderKey("omdb") != "omdb-k" {
		t.Errorf("omdb key = %q", c.ProviderKey("omdb"))
	}
	if len(p.ProviderKeysChanged) != 1 || p.ProviderKeysChanged[0] != "omdb" || !p.MinTitleLengthChanged {
		t.Errorf("propagations = %+v, want omdb key + min length", p)
	}
}

// Metadata try-orders: a non-empty list replaces the order and reports
// OrdersChanged; an empty list is ignored (keeps the current order).
func TestApplyMetadataOrders(t *testing.T) {
	s, _ := newTestStore(t, "")

	p, err := s.Apply(map[string]interface{}{
		"metadata": map[string]interface{}{"movies": []interface{}{"omdb", "tmdb"}},
	})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	c := s.Config()
	if strings.Join(c.Metadata.Movies, ",") != "omdb,tmdb" || !p.OrdersChanged {
		t.Errorf("movies order = %v, propagations = %+v", c.Metadata.Movies, p)
	}

	// Sending only tv propagates the store's current order for BOTH sides —
	// the caller reads the store after Apply, so the absent side is its
	// current value, not a wipe.
	if _, err := s.Apply(map[string]interface{}{
		"metadata": map[string]interface{}{"tv": []interface{}{"omdb"}},
	}); err != nil {
		t.Fatalf("Apply tv: %v", err)
	}
	c = s.Config()
	if strings.Join(c.Metadata.TV, ",") != "omdb" || strings.Join(c.Metadata.Movies, ",") != "omdb,tmdb" {
		t.Errorf("orders after tv-only PUT: %+v", c.Metadata)
	}
}

// Scrubbed blanks every provider key; Config does not.
func TestScrubbedBlanksKeys(t *testing.T) {
	s, _ := newTestStore(t, "")
	if _, err := s.Apply(map[string]interface{}{
		"providers": map[string]interface{}{"tmdb": map[string]interface{}{"api_key": "secret"}},
	}); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	c := s.Config()
	if c.ProviderKey("tmdb") != "secret" {
		t.Error("Config must keep the key")
	}
	for name, pc := range s.Scrubbed().Providers {
		if pc.APIKey != "" {
			t.Errorf("Scrubbed leaked %s key: %q", name, pc.APIKey)
		}
	}
}
