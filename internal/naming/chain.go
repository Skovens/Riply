package naming

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"riply/internal/logger"
)

// searchCacheEntry holds a cached search result set.
type searchCacheEntry struct {
	results   []Result
	expiresAt time.Time
}

const (
	// searchCacheTTL bounds how long a search result set is reused.
	searchCacheTTL = time.Hour
	// searchCacheMaxEntries bounds the in-memory cache size.
	searchCacheMaxEntries = 200
)

// Chain fans out over the registered providers in per-media-type try-orders.
// It implements Provider: Search runs exactly the given type's order
// (manual search toggle, post-rip fallback where classification exists).
// SearchAuto is the disc-insert path: movie order first, TV order
// immediately on shortfall — the naming goroutine never waits for the rip.
type Chain struct {
	providers []Provider
	// ordersMu guards the try-orders: SetOrders rewrites them live from
	// PUT /api/config while orderFor reads them on every search.
	ordersMu    sync.Mutex
	moviesOrder []string
	tvOrder     []string

	cacheMu     sync.Mutex
	searchCache map[string]searchCacheEntry
}

// New builds the provider chain. Construction uses plain parameters
// (ConfiguredProvider) so internal/naming never imports internal/config.
// The moviesOrder/tvOrder lists control priority: listed providers come
// first in list order, any remaining registered provider is appended in
// registration order so a configured key is never silently unused.
func New(providers []ConfiguredProvider, moviesOrder, tvOrder []string) *Chain {
	ps := make([]Provider, 0, len(providers))
	for _, cp := range providers {
		switch cp.Name {
		case "tmdb":
			ps = append(ps, newTMDBProvider(cp.APIKey))
		case "omdb":
			ps = append(ps, newOMDBProvider(cp.APIKey))
		default:
			logger.Warn("Unknown metadata provider; ignoring", "provider", cp.Name)
		}
	}
	return &Chain{
		providers:   ps,
		moviesOrder: moviesOrder,
		tvOrder:     tvOrder,
		searchCache: make(map[string]searchCacheEntry),
	}
}

func (c *Chain) Name() string { return "chain" }

// Enabled reports whether any registered provider has a key.
func (c *Chain) Enabled() bool {
	if c == nil {
		return false
	}
	for _, p := range c.providers {
		if p.Enabled() {
			return true
		}
	}
	return false
}

// SetOrders replaces the per-media-type try-orders live (Settings
// PUT /api/config). Empty lists leave the current order unchanged. The
// search cache is invalidated with the orders: cached results were resolved
// under the old configuration.
func (c *Chain) SetOrders(movies, tv []string) {
	c.ordersMu.Lock()
	if len(movies) > 0 {
		c.moviesOrder = movies
	}
	if len(tv) > 0 {
		c.tvOrder = tv
	}
	c.ordersMu.Unlock()
	c.clearCache()
}

// SetAPIKey updates one provider's key live (Settings PUT /api/config) and
// invalidates the search cache: cached results were produced under the old
// configuration.
func (c *Chain) SetAPIKey(name, key string) {
	for _, p := range c.providers {
		if p.Name() == name {
			if ks, ok := p.(keySetter); ok {
				ks.SetAPIKey(key)
				c.clearCache()
				logger.Info("Metadata provider key updated", "provider", name, "enabled", key != "")
			}
			return
		}
	}
	logger.Warn("SetAPIKey for unknown provider", "provider", name)
}

// orderFor resolves the effective try-order for mediaType: listed providers
// (in list order) followed by any remaining registered providers in
// registration order. Disabled providers are skipped later, at search time,
// so a key added via Settings puts its provider back into play without a
// restart.
func (c *Chain) orderFor(mediaType MediaType) []Provider {
	c.ordersMu.Lock()
	names := c.moviesOrder
	if mediaType == TV {
		names = c.tvOrder
	}
	listed := append([]string(nil), names...)
	c.ordersMu.Unlock()
	out := make([]Provider, 0, len(c.providers))
	used := make(map[string]bool, len(c.providers))
	for _, name := range listed {
		for _, p := range c.providers {
			if p.Name() == name && !used[name] {
				out = append(out, p)
				used[name] = true
				break
			}
		}
	}
	for _, p := range c.providers {
		if !used[p.Name()] {
			out = append(out, p)
		}
	}
	return out
}

func anyEnabled(providers []Provider) bool {
	for _, p := range providers {
		if p.Enabled() {
			return true
		}
	}
	return false
}

// cacheKey normalizes a query so "MASK", "Mask", and " mask " share one
// entry, namespaced by media type so a movie-chain miss can never serve a
// stale TV-chain result (or vice versa).
func cacheKey(mediaType, query string) string {
	return mediaType + "|" + strings.ToLower(strings.Join(strings.Fields(query), " "))
}

// cachedSearch returns a copy of a live cached result set for key.
func (c *Chain) cachedSearch(key string) ([]Result, bool) {
	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()
	entry, ok := c.searchCache[key]
	if !ok {
		return nil, false
	}
	if time.Now().After(entry.expiresAt) {
		delete(c.searchCache, key)
		return nil, false
	}
	results := make([]Result, len(entry.results))
	copy(results, entry.results)
	return results, true
}

// storeSearch caches results for key, evicting expired then oldest entries.
// Only non-empty sets are cached: an empty set is "no match now" and may
// become matchable as soon as a key is added or a provider recovers.
func (c *Chain) storeSearch(key string, results []Result) {
	if len(results) == 0 {
		return
	}
	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()
	if len(c.searchCache) >= searchCacheMaxEntries {
		now := time.Now()
		for k, e := range c.searchCache {
			if now.After(e.expiresAt) {
				delete(c.searchCache, k)
			}
		}
		for k := range c.searchCache {
			if len(c.searchCache) < searchCacheMaxEntries {
				break
			}
			delete(c.searchCache, k)
		}
	}
	c.searchCache[key] = searchCacheEntry{
		results:   append([]Result(nil), results...),
		expiresAt: time.Now().Add(searchCacheTTL),
	}
}

func (c *Chain) clearCache() {
	c.cacheMu.Lock()
	c.searchCache = make(map[string]searchCacheEntry)
	c.cacheMu.Unlock()
}

// searchOrder walks the order skipping disabled providers. For each
// provider, its full Query ladder is tried — each candidate is a real,
// cached request (cache checked and stored per candidate) — before the
// next provider runs. A provider error abandons that provider's remaining
// candidates (the next one is likelier to answer); empty result sets move
// on to the next candidate. First non-empty result set wins; if every
// enabled provider errored, the last error is returned.
func (c *Chain) searchOrder(ctx context.Context, queries []string, mediaType MediaType, order []Provider) ([]Result, error) {
	var lastErr error
	for _, p := range order {
		if !p.Enabled() {
			continue
		}
		for _, query := range queries {
			key := cacheKey(string(mediaType), query)
			if results, ok := c.cachedSearch(key); ok {
				logger.Debug("Search cache hit", "type", string(mediaType), "query", query, "count", len(results))
				return results, nil
			}
			results, err := p.Search(ctx, query, mediaType)
			if err != nil {
				if ctx.Err() != nil {
					return nil, err
				}
				lastErr = err
				logger.Warn("Metadata provider search failed", "provider", p.Name(), "query", query, "error", err)
				break
			}
			if len(results) == 0 {
				continue
			}
			c.storeSearch(key, results)
			return results, nil
		}
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, nil
}

// searchOne runs one provider pass: a media type's order over the given
// candidates.
func (c *Chain) searchOne(ctx context.Context, queries []string, mediaType MediaType) ([]Result, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	order := c.orderFor(mediaType)
	if !anyEnabled(order) {
		return nil, errors.New("no metadata provider enabled")
	}
	return c.searchOrder(ctx, queries, mediaType, order)
}

// Search runs the given media type's order with that type's filter. The
// manual path: the query is sent verbatim — no Query ladder.
func (c *Chain) Search(ctx context.Context, query string, mediaType MediaType) ([]Result, error) {
	return c.searchOne(ctx, []string{query}, mediaType)
}

// SearchDisc runs the disc-label path: the Query ladder derived from label,
// walked per provider. A classified mediaType runs exactly that type's
// order; an empty one runs the auto path — movie pass first, TV pass
// immediately on shortfall. This is the only entry point that walks the
// ladder: manual searches carry the user's own query.
func (c *Chain) SearchDisc(ctx context.Context, label string, mediaType MediaType) ([]Result, error) {
	queries := Ladder(label)
	if len(queries) == 0 {
		return nil, nil
	}
	if mediaType != "" {
		return c.searchOne(ctx, queries, mediaType)
	}
	return c.searchAutoQueries(ctx, queries)
}

// Skipped is a provider in a try-order that will not run, and why.
type Skipped struct {
	Name   string
	Reason string
}

// Coverage resolves a media type's effective try-order (the same resolution
// a search uses) and reports which providers would run and which were
// skipped with the reason. The naming events use it so "no match found"
// never reads as "the film doesn't exist" when the stronger provider was
// silently disabled for want of a key.
func (c *Chain) Coverage(mediaType MediaType) (running []string, skipped []Skipped) {
	for _, p := range c.orderFor(mediaType) {
		if p.Enabled() {
			running = append(running, p.Name())
		} else {
			skipped = append(skipped, Skipped{Name: p.Name(), Reason: "no API key"})
		}
	}
	return running, skipped
}

// searchAutoQueries runs the auto path over the given candidates: movie
// pass first; when the movie side comes up short (every enabled provider
// errored or returned empty), the TV pass runs immediately in the same
// goroutine — never gated on rip state. Errors from the movie pass never
// abort the TV pass, and a movie-pass error only surfaces when the TV
// pass comes up empty too.
func (c *Chain) searchAutoQueries(ctx context.Context, queries []string) ([]Result, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var lastErr error

	results, err := c.searchOne(ctx, queries, Movie)
	if ctx.Err() != nil {
		return nil, err
	}
	if err != nil {
		lastErr = err
	} else if len(results) > 0 {
		return results, nil
	}

	// Movie side exhausted → TV side, immediately.
	results, err = c.searchOne(ctx, queries, TV)
	if len(results) > 0 {
		return results, nil
	}
	if err != nil {
		if lastErr != nil {
			return nil, lastErr
		}
		return nil, err
	}
	return results, nil
}

// SearchAuto is the manual, unclassified search: one verbatim query over
// the auto path (movie pass, then TV pass on shortfall). Never walks the
// Query ladder — the query is the user's own.
func (c *Chain) SearchAuto(ctx context.Context, query string) ([]Result, error) {
	return c.searchAutoQueries(ctx, []string{query})
}

// ManualSearch answers the search modal's typed query: a trailing
// release year is selection intent, not title text — it splits off
// and only reorders the results (ParseQueryYear). A classified type
// ("movie"/"tv") runs that type's provider order; anything else runs
// the auto path (movie pass, TV pass on shortfall). The disc-side
// SearchDisc walks the Query ladder instead; a manual query is
// verbatim and never laddered.
func (c *Chain) ManualSearch(ctx context.Context, rawQuery, searchType string) ([]Result, error) {
	title, year := ParseQueryYear(rawQuery)
	logger.Debug("Manual search", "query", title, "year", year, "type", searchType)

	var (
		results []Result
		err     error
	)
	if mt, ok := MediaTypeOf(searchType); ok {
		results, err = c.Search(ctx, title, mt)
	} else {
		results, err = c.SearchAuto(ctx, title)
	}
	return preferYear(results, year), err
}

// ProviderNames returns the registered provider names, for logging.
func (c *Chain) ProviderNames() []string {
	names := make([]string, 0, len(c.providers))
	for _, p := range c.providers {
		names = append(names, p.Name())
	}
	return names
}

var _ Provider = (*Chain)(nil)
