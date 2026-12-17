package config

import (
	"fmt"
	"sync"
)

// DirProbe verifies a candidate directory is usable, creating it when
// absent. The rule "directories named in settings must be usable" lives in
// the Store; the mechanism is injected so config stays free of filesystem
// policy beyond ExpandHome. The server supplies realCheckDirWritable;
// tests supply fakes.
type DirProbe func(dir string) error

// Propagations reports what Apply changed that live consumers must hear
// about without a restart. It names *what* changed, not how to apply it —
// config stays ignorant of the naming chain and the ripper (ADR-0004).
type Propagations struct {
	// ProviderKeysChanged lists provider names whose API key changed.
	ProviderKeysChanged []string
	// OrdersChanged is true when either metadata try-order was replaced.
	OrdersChanged bool
	// MinTitleLengthChanged is true when min_title_length was present.
	MinTitleLengthChanged bool
}

// Store owns the live config: locking, validation, application and
// persistence — the one home for the settings spec (ADR-0004). Callers
// never touch the underlying Config directly; they read copies and apply
// updates through Apply.
type Store struct {
	mu    sync.Mutex
	cfg   *Config
	path  string // config file path for Save; "" disables persistence
	probe DirProbe
}

// NewStore takes ownership of cfg under the store lock. A nil probe
// disables the directory-usability rule.
func NewStore(cfg *Config, path string, probe DirProbe) *Store {
	if cfg.Providers == nil {
		cfg.Providers = map[string]ProviderConfig{"tmdb": {}, "omdb": {}}
	}
	return &Store{cfg: cfg, path: path, probe: probe}
}

// Path returns the config file path (for tests and diagnostics).
func (s *Store) Path() string { return s.path }

// Config returns a coherent copy of the live config.
func (s *Store) Config() Config {
	s.mu.Lock()
	defer s.mu.Unlock()
	return *s.cfg
}

// Scrubbed returns a copy with every provider API key blanked — the wire
// shape for GET /api/config and the PUT response. Keys are never echoed.
func (s *Store) Scrubbed() Config {
	cfg := s.Config()
	if cfg.Providers != nil {
		providers := make(map[string]ProviderConfig, len(cfg.Providers))
		for name := range cfg.Providers {
			providers[name] = ProviderConfig{}
		}
		cfg.Providers = providers
	}
	return cfg
}

// Save persists the live config atomically (Config.Save). Persistence
// failures leave the in-memory config applied — the caller decides the
// response (the handler maps it to 500).
func (s *Store) Save() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg.Save(s.path)
}

// Apply validates every key in updates up front — all-or-nothing, a
// rejected PUT must not partially mutate the live config — then applies
// them under the store lock and reports what changed for live
// propagation. Unknown keys are ignored. Dir values are "~"-expanded and
// probed with the injected DirProbe; every validation error names the
// offending key.
func (s *Store) Apply(updates map[string]interface{}) (Propagations, error) {
	var p Propagations

	// --- validation (no mutation) ---
	if raw, ok := updates["http_port"]; ok {
		n, isNum := raw.(float64)
		if !isNum || n < 1 || n > 65535 {
			return p, fmt.Errorf("http_port must be an integer between 1 and 65535, got %v", raw)
		}
	}
	type dirRule struct {
		key     string
		allowed bool // empty allowed (tv_shows_dir falls back to movies_dir)
	}
	for _, rule := range []dirRule{{"movies_dir", false}, {"temp_dir", false}, {"tv_shows_dir", true}} {
		raw, ok := updates[rule.key]
		if !ok {
			continue
		}
		v, isStr := raw.(string)
		if !isStr {
			return p, fmt.Errorf("%s must be a string, got %v", rule.key, raw)
		}
		if v == "" {
			if !rule.allowed {
				return p, fmt.Errorf("%s must be a non-empty string", rule.key)
			}
			continue
		}
		v = ExpandHome(v)
		updates[rule.key] = v
		if s.probe != nil {
			if err := s.probe(v); err != nil {
				return p, fmt.Errorf("%s %q is not usable: %v", rule.key, v, err)
			}
		}
	}
	if rawCmd, ok := updates["makemkv_command"]; ok {
		list, isList := rawCmd.([]interface{})
		if !isList {
			return p, fmt.Errorf("makemkv_command must be an array of strings, got %v", rawCmd)
		}
		for _, raw := range list {
			s, isStr := raw.(string)
			if !isStr || s == "" {
				return p, fmt.Errorf("makemkv_command entries must be non-empty strings")
			}
		}
	}
	if rawProviders, ok := updates["providers"].(map[string]interface{}); ok {
		for name, raw := range rawProviders {
			if _, ok := raw.(map[string]interface{}); !ok {
				return p, fmt.Errorf("providers.%s must be an object", name)
			}
		}
	}
	if rawMeta, ok := updates["metadata"].(map[string]interface{}); ok {
		for _, key := range []string{"movies", "tv"} {
			rawList, ok := rawMeta[key].([]interface{})
			if !ok {
				continue
			}
			for _, raw := range rawList {
				name, isStr := raw.(string)
				if !isStr || name == "" {
					return p, fmt.Errorf("metadata.%s entries must be non-empty provider names", key)
				}
			}
		}
	}

	// --- application (under the lock, no early returns) ---
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.cfg
	if v, ok := updates["movies_dir"].(string); ok && v != "" {
		c.MoviesDir = v
	}
	if v, ok := updates["tv_shows_dir"].(string); ok {
		c.TVShowsDir = v
	}
	if v, ok := updates["temp_dir"].(string); ok && v != "" {
		c.TempDir = v
	}
	if rawCmd, ok := updates["makemkv_command"].([]interface{}); ok {
		// Shape was validated above; stringList converts. An empty list
		// clears back to the default (makemkvcon on PATH).
		if cmd := stringList(rawCmd); len(cmd) > 0 {
			c.MakemkvCommand = cmd
		} else {
			c.MakemkvCommand = nil
		}
	}
	if newKey, ok := updates["tmdb_api_key"].(string); ok {
		// Legacy flat key: map onto the TMDb provider so old clients keep
		// working until they adopt the nested form.
		if c.Providers == nil {
			c.Providers = map[string]ProviderConfig{"tmdb": {}, "omdb": {}}
		}
		pc := c.Providers["tmdb"]
		pc.APIKey = newKey
		c.Providers["tmdb"] = pc
		p.ProviderKeysChanged = append(p.ProviderKeysChanged, "tmdb")
	}
	if rawProviders, ok := updates["providers"].(map[string]interface{}); ok {
		if c.Providers == nil {
			c.Providers = map[string]ProviderConfig{"tmdb": {}, "omdb": {}}
		}
		for name, raw := range rawProviders {
			pcMap, _ := raw.(map[string]interface{})
			newKey, _ := pcMap["api_key"].(string)
			pc := c.Providers[name]
			pc.APIKey = newKey
			c.Providers[name] = pc
			p.ProviderKeysChanged = append(p.ProviderKeysChanged, name)
		}
	}
	if rawMeta, ok := updates["metadata"].(map[string]interface{}); ok {
		for _, key := range []string{"movies", "tv"} {
			rawList, ok := rawMeta[key].([]interface{})
			if !ok {
				continue
			}
			order := stringList(rawList)
			if len(order) > 0 {
				switch key {
				case "movies":
					c.Metadata.Movies = order
				case "tv":
					c.Metadata.TV = order
				}
				p.OrdersChanged = true
			}
		}
	}
	if v, ok := updates["http_port"].(float64); ok && v > 0 {
		c.HTTPPort = int(v)
	}
	if v, ok := updates["http_host"].(string); ok && v != "" {
		c.HTTPHost = v
	}
	if v, ok := updates["auto_sequence"].(bool); ok {
		c.AutoSequence = v
	}
	if v, ok := updates["autorip"].(bool); ok {
		c.AutoRip = v
	}
	if v, ok := updates["min_title_length"].(float64); ok {
		n := int(v)
		if n < 0 {
			n = 0
		}
		c.MinTitleLength = n
		p.MinTitleLengthChanged = true
	}
	for _, kv := range []struct {
		key    string
		target *int
	}{
		{"temp_fill_limit_percent", &c.TempFillLimitPercent},
		{"move_fill_limit_percent", &c.MoveFillLimitPercent},
	} {
		if v, ok := updates[kv.key].(float64); ok {
			n := int(v)
			if n < 0 {
				n = 0
			}
			if n > 100 {
				n = 100
			}
			*kv.target = n
		}
	}
	return p, nil
}

// stringList converts an interface{} list to a string list, skipping
// non-strings and empty strings (shape was validated by Apply).
func stringList(raw []interface{}) []string {
	out := make([]string, 0, len(raw))
	for _, v := range raw {
		s, ok := v.(string)
		if ok && s != "" {
			out = append(out, s)
		}
	}
	return out
}
