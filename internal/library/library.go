// Package library persists Riply's history of owned media (accepted rips and
// scanned files) in a local SQLite database, and derives per-series next-up
// positions from it. It is an index only: resetting or losing the database
// never touches the media files themselves.
package library

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"

	"riply/internal/logger"
)

// Entry is one owned media file: a movie or a single TV episode.
type Entry struct {
	ID         int64  `json:"id"`
	DiscName   string `json:"disc_name,omitempty"`
	Title      string `json:"title"`
	Year       int    `json:"year,omitempty"`
	MediaType  string `json:"media_type"` // "movie" | "tv"
	Season     int    `json:"season,omitempty"`
	Episode    int    `json:"episode,omitempty"`
	TMDBID     int    `json:"tmdb_id,omitempty"` // legacy TMDb numeric id, still written for TMDb matches
	Provider   string `json:"provider,omitempty"`
	ProviderID string `json:"provider_id,omitempty"`
	OutputPath string `json:"output_path"`
	Source     string `json:"source"` // "rip" | "scan"
	Missing    bool   `json:"missing"`
	MovedAt    string `json:"moved_at,omitempty"`
	CreatedAt  string `json:"created_at"`
}

// SeriesSeason is one season of a series with its owned episode numbers.
type SeriesSeason struct {
	Season   int   `json:"season"`
	Episodes []int `json:"episodes"`
}

// Series aggregates the owned episodes of one TV show.
type Series struct {
	Title       string         `json:"title"`
	Year        int            `json:"year,omitempty"`
	TMDBID      int            `json:"tmdb_id,omitempty"`
	Episodes    int            `json:"episodes"`
	Seasons     []SeriesSeason `json:"seasons"`
	NextSeason  int            `json:"next_season,omitempty"`
	NextEpisode int            `json:"next_episode,omitempty"`
}

// Snapshot is the full library state returned by GET /api/library.
type Snapshot struct {
	Entries   []Entry  `json:"entries"`
	Series    []Series `json:"series"`
	Movies    int      `json:"movies"`
	Episodes  int      `json:"episodes"`
	ScannedAt string   `json:"scanned_at,omitempty"`
}

// ScanResult reports one library scan.
type ScanResult struct {
	Added     int    `json:"added"`
	Updated   int    `json:"updated"`
	Missing   int    `json:"missing"`
	ScannedAt string `json:"scanned_at"`
}

// Store is the SQLite-backed library index.
type Store struct {
	db *sql.DB
	mu sync.Mutex // serialises Scan; Add/Snapshot/NextUp rely on sql.DB
}

const upsertEntrySQL = `INSERT INTO library
  (disc_name, title, year, media_type, season, episode, tmdb_id, provider, provider_id, output_path, source, missing, moved_at, created_at)
VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)
ON CONFLICT(output_path) DO UPDATE SET
  disc_name   = CASE WHEN excluded.disc_name <> '' THEN excluded.disc_name ELSE library.disc_name END,
  title       = excluded.title,
  year        = CASE WHEN excluded.year > 0 THEN excluded.year ELSE library.year END,
  media_type  = excluded.media_type,
  season      = excluded.season,
  episode     = excluded.episode,
  tmdb_id     = CASE WHEN excluded.tmdb_id > 0 THEN excluded.tmdb_id ELSE library.tmdb_id END,
  provider    = CASE WHEN excluded.provider <> '' THEN excluded.provider ELSE library.provider END,
  provider_id = CASE WHEN excluded.provider_id <> '' THEN excluded.provider_id ELSE library.provider_id END,
  source      = CASE WHEN excluded.source = 'rip' THEN 'rip' ELSE library.source END,
  missing     = 0,
  moved_at    = CASE WHEN excluded.moved_at <> '' THEN excluded.moved_at ELSE library.moved_at END`

// Open opens (creating when necessary) the SQLite database at path.
func Open(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return nil, fmt.Errorf("library: create database dir: %w", err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("library: open database: %w", err)
	}
	// A single connection keeps writes serialised and avoids SQLITE_BUSY.
	db.SetMaxOpenConns(1)

	if err := initSchema(db); err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db: db}, nil
}

// schemaVersion is the version this build expects; the schema is stamped in
// PRAGMA user_version. Migrations are ordered, each upgrading from version
// N-1 to N. Append one entry per schema change — never edit or renumber an
// existing entry, and never delete one: an installed library.db may be at
// any earlier version.
const schemaVersion = 4

type migration struct {
	version int
	apply   func(*sql.DB) error
}

func migrations() []migration {
	return []migration{
		{1, migrateV1},
		{2, migrateV2},
		{3, migrateV3},
		{4, migrateV4},
	}
}

// migrateV1 creates the initial schema. All statements are idempotent so a
// pre-migration database (user_version 0 that already carries these tables
// from the old CREATE TABLE IF NOT EXISTS bootstrap) upgrades cleanly.
func migrateV1(db *sql.DB) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS library (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  disc_name TEXT NOT NULL DEFAULT '',
  title TEXT NOT NULL,
  year INTEGER NOT NULL DEFAULT 0,
  media_type TEXT NOT NULL,
  season INTEGER NOT NULL DEFAULT 0,
  episode INTEGER NOT NULL DEFAULT 0,
  tmdb_id INTEGER NOT NULL DEFAULT 0,
  output_path TEXT NOT NULL UNIQUE,
  source TEXT NOT NULL,
  missing INTEGER NOT NULL DEFAULT 0,
  moved_at TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL
)`,
		`CREATE INDEX IF NOT EXISTS idx_library_title ON library(title COLLATE NOCASE)`,
		`CREATE INDEX IF NOT EXISTS idx_library_tmdb ON library(tmdb_id)`,
		`CREATE TABLE IF NOT EXISTS meta (key TEXT PRIMARY KEY, value TEXT NOT NULL)`,
	}
	for _, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			return fmt.Errorf("migrate v1: %w", err)
		}
	}
	return nil
}

// migrateV2 adds the disc_hash fingerprint column (issue #104): a SHA-256
// over the disc's TINFO metadata, used to detect already-ripped discs whose
// disc_name is generic (e.g. "DVD_VIDEO").
func migrateV2(db *sql.DB) error {
	stmts := []string{
		`ALTER TABLE library ADD COLUMN disc_hash TEXT NOT NULL DEFAULT ''`,
		`CREATE INDEX IF NOT EXISTS idx_library_disc_hash ON library(disc_hash)`,
	}
	for _, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			return fmt.Errorf("migrate v2: %w", err)
		}
	}
	return nil
}

// migrateV3 adds the provider-neutral match-ID columns (issue #124):
// provider ("tmdb" | "omdb" | …) and provider_id (the provider's native id,
// e.g. TMDb "27205" or OMDb "tt1375666"). Existing tmdb_id rows are
// backfilled; the legacy numeric column stays so older consumers keep
// working.
func migrateV3(db *sql.DB) error {
	stmts := []string{
		`ALTER TABLE library ADD COLUMN provider TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE library ADD COLUMN provider_id TEXT NOT NULL DEFAULT ''`,
		`UPDATE library SET provider = 'tmdb', provider_id = CAST(tmdb_id AS TEXT) WHERE tmdb_id > 0`,
		`CREATE INDEX IF NOT EXISTS idx_library_provider ON library(provider_id)`,
	}
	for _, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			return fmt.Errorf("migrate v3: %w", err)
		}
	}
	return nil
}

// migrateV4 adds the disc_facts cache (the Episode estimate as a cached
// disc fact): one row per disc name, the title-scan's clustered episode
// count. It is a cache, not history — overwritten on every fresh scan,
// never cleared.
func migrateV4(db *sql.DB) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS disc_facts (
  disc_name TEXT PRIMARY KEY,
  episode_count INTEGER NOT NULL,
  updated_at TEXT NOT NULL
)`,
	}
	for _, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			return fmt.Errorf("migrate v4: %w", err)
		}
	}
	return nil
}

// initSchema applies pragmas, then every migration above the stamped
// user_version, stamping after each so an interrupted upgrade restarts
// correctly.
func initSchema(db *sql.DB) error {
	for _, pragma := range []string{`PRAGMA journal_mode=WAL`, `PRAGMA busy_timeout=5000`} {
		if _, err := db.Exec(pragma); err != nil {
			return fmt.Errorf("library: %s: %w", pragma, err)
		}
	}

	var current int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&current); err != nil {
		return fmt.Errorf("library: read schema version: %w", err)
	}
	if current > schemaVersion {
		return fmt.Errorf("library: database schema version %d is newer than this build supports (%d)", current, schemaVersion)
	}

	for _, m := range migrations() {
		if m.version <= current {
			continue
		}
		if err := m.apply(db); err != nil {
			return fmt.Errorf("library: migrate to v%d: %w", m.version, err)
		}
		if _, err := db.Exec(fmt.Sprintf(`PRAGMA user_version=%d`, m.version)); err != nil {
			return fmt.Errorf("library: stamp schema version %d: %w", m.version, err)
		}
		logger.Info("Library schema migrated", "from_version", current, "to_version", m.version)
		current = m.version
	}
	return nil
}

// Close closes the underlying database.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// Add upserts one entry keyed by output_path, keeping richer existing values.
func (s *Store) Add(ctx context.Context, e Entry) error {
	if strings.TrimSpace(e.Title) == "" || e.OutputPath == "" {
		return fmt.Errorf("library: entry needs title and output_path")
	}
	if e.Source == "" {
		e.Source = "scan"
	}
	if e.CreatedAt == "" {
		e.CreatedAt = time.Now().UTC().Format(time.RFC3339)
	}
	_, err := s.db.ExecContext(ctx, upsertEntrySQL,
		e.DiscName, e.Title, e.Year, e.MediaType, e.Season, e.Episode,
		e.TMDBID, e.Provider, e.ProviderID, e.OutputPath, e.Source, 0, e.MovedAt, e.CreatedAt)
	if err != nil {
		return fmt.Errorf("library: upsert entry %q: %w", e.OutputPath, err)
	}
	return nil
}

// entryColumns is the one column list every full-entry query selects; a new
// column means one edit here — migration v3 already paid the multi-copy
// cost once (backfilling legacy columns across every query).
const entryColumns = `id, disc_name, title, year, media_type, season, episode, tmdb_id, provider, provider_id, output_path, source, missing, moved_at, created_at`

// scanEntry scans one library row (entryColumns order) into an Entry.
func scanEntry(scan func(dest ...any) error) (Entry, error) {
	var (
		e       Entry
		missing int
	)
	if err := scan(&e.ID, &e.DiscName, &e.Title, &e.Year, &e.MediaType,
		&e.Season, &e.Episode, &e.TMDBID, &e.Provider, &e.ProviderID, &e.OutputPath, &e.Source,
		&missing, &e.MovedAt, &e.CreatedAt); err != nil {
		return Entry{}, err
	}
	e.Missing = missing != 0
	return e, nil
}

// queryEntries runs the store's one full-entry SELECT: SELECT
// <entryColumns> FROM library <tail> — the tail carries WHERE/ORDER BY and
// any args. Ordering (Snapshot) and dedup (RipMatches) stay
// per-caller.
func (s *Store) queryEntries(ctx context.Context, tail string, args ...any) ([]Entry, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+entryColumns+` FROM library `+tail, args...)
	if err != nil {
		return nil, fmt.Errorf("library: query entries: %w", err)
	}
	defer rows.Close()
	out := make([]Entry, 0)
	for rows.Next() {
		e, err := scanEntry(rows.Scan)
		if err != nil {
			return nil, fmt.Errorf("library: scan entry: %w", err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("library: read entries: %w", err)
	}
	return out, nil
}

// Snapshot returns every entry plus aggregated series and counters.
func (s *Store) Snapshot(ctx context.Context) (Snapshot, error) {
	entries, err := s.queryEntries(ctx, `ORDER BY title COLLATE NOCASE, season, episode`)
	if err != nil {
		return Snapshot{}, err
	}
	snap := Snapshot{Entries: entries}

	var tv []Entry
	for _, e := range snap.Entries {
		if !e.Missing && e.MediaType == "tv" {
			tv = append(tv, e)
		}
	}

	var scannedAt sql.NullString
	err = s.db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key='scanned_at'`).Scan(&scannedAt)
	if err != nil && err != sql.ErrNoRows {
		return snap, fmt.Errorf("library: read scanned_at: %w", err)
	}
	if scannedAt.Valid {
		snap.ScannedAt = scannedAt.String
	}

	for _, e := range snap.Entries {
		if e.Missing {
			continue
		}
		switch e.MediaType {
		case "movie":
			snap.Movies++
		case "tv":
			snap.Episodes++
		}
	}
	snap.Series = buildSeries(tv)
	return snap, nil
}

// seriesNext is the one "what comes next for this series" derivation
// (GLOSSARY.md's next-up): the highest season carrying rows, one past its
// highest episode; with a seasonHint > 0, one past the highest episode in
// that season, or (hint, 1) when that season has no rows yet. ok is false
// when no row carries a season > 0 and no hint was given — an unknown
// position is honest, not invented. buildSeries' series rows and NextUp's
// autofill/suggest path both call it, so the two answers cannot drift.
func seriesNext(rows []Entry, seasonHint int) (season, episode int, ok bool) {
	if seasonHint > 0 {
		highest := 0
		found := false
		for _, r := range rows {
			if r.Season == seasonHint && r.Episode > highest {
				highest = r.Episode
				found = true
			}
		}
		if !found {
			return seasonHint, 1, true
		}
		return seasonHint, highest + 1, true
	}
	highestSeason := 0
	for _, r := range rows {
		if r.Season > highestSeason {
			highestSeason = r.Season
		}
	}
	if highestSeason == 0 {
		return 0, 0, false
	}
	highestEp := 0
	for _, r := range rows {
		if r.Season == highestSeason && r.Episode > highestEp {
			highestEp = r.Episode
		}
	}
	return highestSeason, highestEp + 1, true
}

// buildSeries groups non-missing TV entries by lowercased title.
func buildSeries(entries []Entry) []Series {
	type agg struct {
		title   string
		year    int
		tmdbID  int
		present map[int]map[int]bool
		rows    []Entry // the group's rows, for seriesNext
		count   int
	}
	var order []string
	groups := make(map[string]*agg)
	for _, e := range entries {
		key := strings.ToLower(strings.TrimSpace(e.Title))
		g, ok := groups[key]
		if !ok {
			g = &agg{present: make(map[int]map[int]bool)}
			groups[key] = g
			order = append(order, key)
		}
		g.count++
		if g.title == "" {
			g.title = e.Title
		}
		if g.year == 0 {
			g.year = e.Year
		}
		if g.tmdbID == 0 {
			g.tmdbID = e.TMDBID
		}
		if g.present[e.Season] == nil {
			g.present[e.Season] = make(map[int]bool)
		}
		g.present[e.Season][e.Episode] = true
		g.rows = append(g.rows, e)
	}

	series := make([]Series, 0, len(groups))
	for _, key := range order {
		g := groups[key]
		seasons := make([]int, 0, len(g.present))
		for sN := range g.present {
			seasons = append(seasons, sN)
		}
		sort.Ints(seasons)
		var seasonsOut []SeriesSeason
		for _, sN := range seasons {
			eps := make([]int, 0, len(g.present[sN]))
			for ep := range g.present[sN] {
				eps = append(eps, ep)
			}
			sort.Ints(eps)
			seasonsOut = append(seasonsOut, SeriesSeason{Season: sN, Episodes: eps})
		}
		if seasonsOut == nil {
			seasonsOut = []SeriesSeason{}
		}
		out := Series{
			Title:    g.title,
			Year:     g.year,
			TMDBID:   g.tmdbID,
			Episodes: g.count,
			Seasons:  seasonsOut,
		}
		// Next up: the one derivation, hint 0 (series rows carry no request).
		out.NextSeason, out.NextEpisode, _ = seriesNext(g.rows, 0)
		series = append(series, out)
	}
	sort.SliceStable(series, func(i, j int) bool {
		return strings.ToLower(series[i].Title) < strings.ToLower(series[j].Title)
	})
	return series
}

// NextUp returns the next season/episode to rip for a title. ok is false when
// no stored episode carries a season number > 0 for that title and no hint
// narrows it. providerID (with its provider) is the provider-neutral match
// id; rows match on provider+provider_id when both sides know one, else by
// title. The position itself comes from seriesNext — the same derivation
// the /api/library series rows use.
//
// A non-nil err is an infrastructure failure (the query failed), not "no
// history": callers floor or skip on it exactly as on ok=false — the accept
// queue never stalls (ADR-0001) — but the fault is observable, not silent
// (ADR-0012). The store logs it; callers stay silent.
//
// The SQL is a prefilter only: it narrows to the candidate rows (by
// provider id, or by title as an escaped LIKE substring), and the exact
// match decision stays in Go below — EqualFold's Unicode case folding is
// preserved, and no call loads the whole TV table.
func (s *Store) NextUp(ctx context.Context, title, provider, providerID string, seasonHint int) (season, episode int, ok bool, err error) {
	want := strings.TrimSpace(title)
	rows, err := s.queryEntries(ctx,
		`WHERE media_type = 'tv' AND missing = 0 AND ((? != '' AND provider_id = ? AND (? = '' OR provider = '' OR provider = ?)) OR (? != '' AND title LIKE ? ESCAPE '\'))`,
		providerID, providerID, provider, provider, want, "%"+likeEscape(want)+"%")
	if err != nil {
		logger.Warn("Next-up query failed", "error", err)
		return 0, 0, false, err
	}

	var filtered []Entry
	for _, r := range rows {
		if providerID != "" && r.ProviderID != "" {
			if r.ProviderID == providerID && (provider == "" || r.Provider == "" || r.Provider == provider) {
				filtered = append(filtered, r)
			}
			continue
		}
		if strings.EqualFold(strings.TrimSpace(r.Title), want) && want != "" {
			filtered = append(filtered, r)
		}
	}
	season, episode, ok = seriesNext(filtered, seasonHint)
	return season, episode, ok, nil
}

// likeEscape escapes the LIKE wildcards in a prefilter pattern; the
// backslash is the pattern's ESCAPE character.
func likeEscape(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

// LastRip is the most recently moved/recorded library entry.
type LastRip struct {
	Title      string `json:"title"`
	Year       int    `json:"year"`
	MediaType  string `json:"media_type"`
	Season     int    `json:"season"`
	Episode    int    `json:"episode"`
	TMDBID     int    `json:"tmdb_id"`
	Provider   string `json:"provider,omitempty"`
	ProviderID string `json:"provider_id,omitempty"`
}

// LastRip returns the most recently recorded library entry (by moved_at, then
// created_at). ok is false when the index holds no entries (err nil) or the
// query failed (err non-nil, logged — an infrastructure failure, not an
// empty index; ADR-0012).
func (s *Store) LastRip(ctx context.Context) (LastRip, bool, error) {
	var lr LastRip
	row := s.db.QueryRowContext(ctx, `SELECT title, year, media_type, season, episode, tmdb_id, provider, provider_id FROM library ORDER BY moved_at DESC, created_at DESC LIMIT 1`)
	if err := row.Scan(&lr.Title, &lr.Year, &lr.MediaType, &lr.Season, &lr.Episode, &lr.TMDBID, &lr.Provider, &lr.ProviderID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return LastRip{}, false, nil
		}
		logger.Warn("Last-rip query failed", "error", err)
		return LastRip{}, false, err
	}
	return lr, true, nil
}

// RipMatches reports library entries whose disc_name matches name
// case-insensitively (SQLite LIKE is case-insensitive for ASCII). The most
// recent entry per distinct output_path is returned, newest first.
func (s *Store) RipMatches(ctx context.Context, name string) ([]Entry, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, nil
	}
	entries, err := s.queryEntries(ctx, `WHERE disc_name LIKE ? ESCAPE '\' AND missing = 0 ORDER BY moved_at DESC, created_at DESC`, escapeLike(name))
	if err != nil {
		return nil, fmt.Errorf("library: rip matches: %w", err)
	}
	out := make([]Entry, 0)
	seen := make(map[string]bool)
	for _, e := range entries {
		if seen[e.OutputPath] {
			continue
		}
		seen[e.OutputPath] = true
		out = append(out, e)
	}
	return out, nil
}

// GetDiscFacts reads the cached Episode estimate (cluster) for a disc name:
// the count the last title scan landed on, or ok=false when none is cached.
// A read failure is logged and reports ok=false — the cache must never
// block a fresh scan.
func (s *Store) GetDiscFacts(discName string) (int, bool) {
	discName = strings.TrimSpace(discName)
	if discName == "" {
		return 0, false
	}
	var count int
	err := s.db.QueryRow(`SELECT episode_count FROM disc_facts WHERE disc_name = ?`, discName).Scan(&count)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			logger.Warn("Disc-facts read failed", "disc", discName, "error", err)
		}
		return 0, false
	}
	return count, true
}

// SaveDiscFacts writes the Episode estimate (cluster) for a disc name,
// overwriting any previous row. A failure is logged and returns false — the
// caller's scan result stays the stored estimate either way; only the cache
// miss costs a future scan.
func (s *Store) SaveDiscFacts(discName string, count int) bool {
	discName = strings.TrimSpace(discName)
	if discName == "" {
		return false
	}
	_, err := s.db.Exec(`INSERT INTO disc_facts (disc_name, episode_count, updated_at) VALUES (?,?,?)
		ON CONFLICT(disc_name) DO UPDATE SET episode_count = excluded.episode_count, updated_at = excluded.updated_at`,
		discName, count, time.Now().UTC().Format(time.RFC3339))
	if err != nil {
		logger.Warn("Disc-facts save failed", "disc", discName, "error", err)
		return false
	}
	return true
}

// escapeLike escapes LIKE metacharacters so a disc name matches literally.
func escapeLike(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `%`, `\%`)
	s = strings.ReplaceAll(s, `_`, `\_`)
	return s
}

// Reset clears the library index (entries, meta, auto-increment counter).
// It never touches the database file itself or any media files.
func (s *Store) Reset(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("library: begin reset: %w", err)
	}
	for _, stmt := range []string{
		`DELETE FROM library`,
		`DELETE FROM meta`,
		`DELETE FROM sqlite_sequence WHERE name = 'library'`,
	} {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			tx.Rollback()
			return fmt.Errorf("library: reset: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("library: commit reset: %w", err)
	}
	logger.Info("Library database cleared", "entries", "all")
	return nil
}
