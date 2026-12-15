package api

import (
	"context"
	"testing"

	"riply/internal/config"
	"riply/internal/rip"
)

// stubRipper satisfies the full Ripper interface so the registry's
// constructor assertion can be exercised; only MinTitleLength carries state.
type stubRipper struct{ minTitleLength int }

func (s *stubRipper) SetMinTitleLength(seconds int) { s.minTitleLength = seconds }

func (s *stubRipper) GetDiscName(context.Context, string) (string, error) {
	return "", nil
}

func (s *stubRipper) GetDiscHash(context.Context, string) (string, error) {
	return "", nil
}
func (s *stubRipper) Rip(context.Context, string, string, int64) <-chan rip.Event {
	return nil
}
func (s *stubRipper) Eject(context.Context, string) error { return nil }
func (s *stubRipper) Version() string                     { return "stub" }
func (s *stubRipper) IsAvailable() bool                   { return true }

// fakeNamer records every push the registry makes.
type fakeNamer struct {
	keys   map[string]string
	movies []string
	tv     []string
}

func (f *fakeNamer) SetAPIKey(name, key string) {
	if f.keys == nil {
		f.keys = map[string]string{}
	}
	f.keys[name] = key
}
func (f *fakeNamer) SetOrders(movies, tv []string) {
	f.movies = movies
	f.tv = tv
}

// fakeConfig builds the snapshot accessor the registry reads at apply time.
func fakeConfig(c *config.Config) func() config.Config {
	return func() config.Config { return *c }
}

// TestLiveSettingsSeed pins construction-time seeding: the ripper gets the
// current min title length and the chain gets the current orders, without
// any main.go involvement.
func TestLiveSettingsSeed(t *testing.T) {
	cfg := config.Config{
		MinTitleLength: 42,
		Metadata: config.MetadataConfig{
			Movies: []string{"tmdb", "omdb"},
			TV:     []string{"omdb", "tmdb"},
		},
	}
	ripper := &stubRipper{minTitleLength: 7}
	namer := &fakeNamer{}

	newLiveSettings(fakeConfig(&cfg), namer, func() rip.Ripper { return ripper })

	if ripper.minTitleLength != 42 {
		t.Errorf("seeded min title length = %d, want 42", ripper.minTitleLength)
	}
	if len(namer.tv) != 2 || namer.tv[0] != "omdb" {
		t.Errorf("seeded orders = %v / %v, want omdb-first tv", namer.movies, namer.tv)
	}
}

// TestLiveSettingsChanged pins the PUT-time propagation: only what the
// store reported changes, read from the store's current snapshot — the
// handler no longer re-derives any of it.
func TestLiveSettingsChanged(t *testing.T) {
	cfg := config.Config{
		MinTitleLength: 60,
		Metadata: config.MetadataConfig{
			Movies: []string{"tmdb", "omdb"},
			TV:     []string{"tmdb", "omdb"},
		},
		Providers: map[string]config.ProviderConfig{
			"tmdb": {APIKey: "k1"},
			"omdb": {APIKey: "k2"},
		},
	}
	ripper := &stubRipper{minTitleLength: 0}
	namer := &fakeNamer{}
	l := newLiveSettings(fakeConfig(&cfg), namer, func() rip.Ripper { return ripper })

	// A config change is applied to the snapshot the accessor returns.
	cfg.MinTitleLength = 90
	cfg.Providers["omdb"] = config.ProviderConfig{APIKey: "k3"}
	cfg.Metadata.TV = []string{"omdb", "tmdb"}

	l.Changed(config.Propagations{
		ProviderKeysChanged:   []string{"omdb"},
		OrdersChanged:         true,
		MinTitleLengthChanged: true,
	})

	if ripper.minTitleLength != 90 {
		t.Errorf("propagated min title length = %d, want 90", ripper.minTitleLength)
	}
	if namer.keys["omdb"] != "k3" {
		t.Errorf("omdb key after propagation = %q, want k3 (all: %v)", namer.keys["omdb"], namer.keys)
	}
	if namer.tv[0] != "omdb" {
		t.Errorf("tv order after propagation = %v, want omdb-first", namer.tv)
	}
}

// TestLiveSettingsChangedSelective pins that only reported changes are
// pushed: a Propagations with no flags touches nothing.
func TestLiveSettingsChangedSelective(t *testing.T) {
	cfg := config.Config{MinTitleLength: 60}
	ripper := &stubRipper{minTitleLength: 60}
	namer := &fakeNamer{}
	l := newLiveSettings(fakeConfig(&cfg), namer, func() rip.Ripper { return ripper })

	l.Changed(config.Propagations{})

	if ripper.minTitleLength != 60 {
		t.Errorf("unreported change reached the ripper: %d", ripper.minTitleLength)
	}
	if namer.keys != nil || namer.movies != nil || namer.tv != nil {
		t.Errorf("unreported changes reached the namer: %v %v %v", namer.keys, namer.movies, namer.tv)
	}
}

// TestLiveSettingsChangedNilGuards pins the nil guards: no namer and no
// MinLengthSetter must not panic on any propagation.
func TestLiveSettingsChangedNilGuards(t *testing.T) {
	cfg := config.Config{MinTitleLength: 30}
	l := newLiveSettings(fakeConfig(&cfg), nil, func() rip.Ripper { return nil })

	l.Changed(config.Propagations{
		ProviderKeysChanged:   []string{"tmdb"},
		OrdersChanged:         true,
		MinTitleLengthChanged: true,
	})
	l.seed()
}
