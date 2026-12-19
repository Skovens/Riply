package move

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"errors"

	"riply/internal/logger"
)

// MovedEpisode is one TV episode file landed in the library.
type MovedEpisode struct {
	Path    string `json:"path"`
	Episode int    `json:"episode"`
}

// MoveResult is the landing payload of a completed move: what moved, and
// where it landed. The outcome a move returns is Outcome (ADR-0016) — the
// landing is the success-shaped arms' payload, not a decision of its own,
// so it carries no Success/Error fields.
type MoveResult struct {
	Source      string `json:"source"`
	Destination string `json:"destination"`
	MainFile    string `json:"main_file"`
	// Episodes lists every episode file landed by a TV move (N1); empty
	// for movie moves, which are fully described by MainFile.
	Episodes []MovedEpisode `json:"episodes,omitempty"`
}

// Outcome is the one answer Move returns (ADR-0016): a sealed sum over
// everything a move can decide, so no caller ever weighs a result against
// an error. It mirrors the accept Result sum (ADR-0013) one layer down.
// Callers type-switch once; errors.Is/As reaches the sentinels through the
// arms' Err payloads.
type Outcome interface{ isMoveOutcome() }

// Moved: every file landed in the library; the rip dir was removed.
type Moved struct{ Landing *MoveResult }

// Partial: some files landed, some did not (H2 — the failed files stay in
// the rip dir, which is kept). Err carries the human-readable summary,
// naming the failed count.
type Partial struct {
	Landing *MoveResult
	Err     error
}

// Canceled: the Transfer was canceled mid-move; state was rolled back to
// the untouched pre-move layout.
type Canceled struct{}

// Collision: the move was refused before anything moved — destinations
// already exist and Override was not set. Err is the CollisionError.
type Collision struct{ Err CollisionError }

// Failed: the move failed with no state change (missing rip dir, mkdir
// error, a file that would not move at all). Err is the cause.
type Failed struct{ Err error }

// MovedTitle: the per-title move landed exactly the selected file.
type MovedTitle struct{ Result *MoveTitlesResult }

func (Moved) isMoveOutcome()      {}
func (Partial) isMoveOutcome()    {}
func (Canceled) isMoveOutcome()   {}
func (Collision) isMoveOutcome()  {}
func (Failed) isMoveOutcome()     {}
func (MovedTitle) isMoveOutcome() {}

// Move moves a ripped folder to the library with Jellyfin-compliant naming.
// Target.Season > 0 selects the TV layout (see moveTV) rooted at Target.Root;
// Season == 0 is the movie layout: {Title} ({Year})/{Title} ({Year}).mkv
// with remaining MKVs under Extras/. year 0 means unknown.
func Move(ripDir string, target Target, opt Options) Outcome {
	if target.Season > 0 {
		return moveTV(ripDir, target, opt)
	}
	logger.Info("Moving to library", "title", target.Title, "year", target.Year, "rip_dir", ripDir)

	moviesDir := target.Root
	t := newTransfer(opt, moviesDir)

	// Destination layout: {Title} ({Year})/ with extras in Extras/. The
	// folder merges with an existing one; per-file collisions are staged
	// below and abort the move untouched (the caller asks or holds).
	destDir := titleDir(moviesDir, target.Title, target.Year)
	extrasPath := extrasDir(moviesDir, target.Title, target.Year)

	files, err := findMKVs(ripDir)
	if err != nil {
		return Failed{fmt.Errorf("find MKVs: %w", err)}
	}
	if len(files) == 0 {
		return Failed{fmt.Errorf("no MKV files found in %s", ripDir)}
	}
	biggest, err := biggestFile(files)
	if err != nil {
		return Failed{err}
	}

	// Stage every planned file pair: main file {Title} ({Year}).mkv, extras
	// under Extras/. An existing destination without Override aborts here,
	// before anything moves, with every colliding path listed.
	mainDest := movieFile(moviesDir, target.Title, target.Year)
	var collision []string
	if col, err := t.stageOne(biggest, mainDest); err != nil {
		return Failed{err}
	} else if col {
		collision = append(collision, mainDest)
	}
	var failed []string
	staged := make(map[string]bool)
	for _, f := range files {
		if f == biggest {
			continue
		}
		col, err := t.stageOne(f, extraFile(moviesDir, target.Title, target.Year, filepath.Base(f)))
		if err != nil {
			// An unstaging extra counts as failed, like a failed move.
			logger.Warn("Could not stage extra", "file", f, "error", err)
			failed = append(failed, filepath.Base(f))
			continue
		}
		if col {
			collision = append(collision, extraFile(moviesDir, target.Title, target.Year, filepath.Base(f)))
			continue
		}
		staged[f] = true
	}
	if len(collision) > 0 {
		return Collision{CollisionError{Paths: collision}}
	}

	// Create destination directories
	if err := os.MkdirAll(destDir, 0755); err != nil {
		return Failed{fmt.Errorf("mkdir %s: %w", destDir, err)}
	}
	if err := os.MkdirAll(extrasPath, 0755); err != nil {
		return Failed{fmt.Errorf("create extras dir: %w", err)}
	}

	// Move main file: {Title} ({Year}).mkv, or {Title}.mkv when year is unknown.
	if err := t.safeMove(biggest, mainDest); err != nil {
		if errors.Is(err, ErrCanceled) {
			t.rollback()
			return Canceled{}
		}
		return Failed{fmt.Errorf("move main file: %w", err)}
	}

	// Move extras to Extras/ subfolder
	for _, f := range files {
		if f == biggest || !staged[f] {
			continue
		}
		dest := extraFile(moviesDir, target.Title, target.Year, filepath.Base(f))
		if err := t.moveOne(f, dest); err != nil {
			if errors.Is(err, ErrCanceled) {
				t.rollback()
				return Canceled{}
			}
			logger.Warn("Could not move extra", "file", f, "error", err)
			failed = append(failed, filepath.Base(f))
		}
	}

	// H2: failed extras still live in ripDir — removing it would destroy
	// data while reporting success. Keep the dir and report partial failure.
	if len(failed) > 0 {
		msg := fmt.Sprintf("%d extra(s) failed to move; rip dir kept at %s", len(failed), ripDir)
		logger.Error(msg, "title", target.Title)
		return Partial{
			Landing: &MoveResult{Source: ripDir, Destination: destDir, MainFile: mainDest},
			Err:     fmt.Errorf("%s", msg),
		}
	}

	// Clean up empty rip directory
	if err := os.RemoveAll(ripDir); err != nil {
		logger.Warn("Failed to remove rip dir after move", "path", ripDir, "error", err)
	}

	return Moved{&MoveResult{
		Source:      ripDir,
		Destination: destDir,
		MainFile:    mainDest,
	}}
}

// Target is the planned landing of a move: the library root the Placement
// decision selects, plus the title/year/season/episode position the verbs
// apply. Plan builds it once per move, so the fill-limit check and the
// move read the same answer; no caller re-decodes kind or season.
type Target struct {
	Root    string
	Title   string
	Year    int
	Season  int
	Episode int
}

// Plan builds the Target for a move from the caller's two library roots
// and the placement position. Season > 0 selects the TV layout rooted at
// tvDir, Season == 0 the movie layout rooted at moviesDir — the decode the
// callers previously applied themselves, now concentrated here, so Root
// and Season always agree.
func Plan(moviesDir, tvDir, title string, year, season, episode int) Target {
	root := moviesDir
	if season > 0 {
		root = tvDir
	}
	return Target{
		Root:    root,
		Title:   SanitizeName(title),
		Year:    year,
		Season:  season,
		Episode: episode,
	}
}

// moveTV lands every ripped MKV as a numbered episode in the TV layout:
//
//	{Series} ({Year})/Season {N}/{Series} - S{NN}E{NN} - {base}.mkv
//
// Files are ordered largest-first (mirrors the movie main-file rule) so the
// biggest file becomes the first episode. The show folder merges with an
// existing one (unlike movies, a second copy of the same show folder would
// split the series across "(Copy N)" dirs); per-file collisions go through
// uniqueDest. Episode numbers count up from `episode` (<=0 → 1).
// An episode that fails to move keeps the rip dir and reports partial
// failure through the result, mirroring the movie extras contract.
func moveTV(ripDir string, target Target, opt Options) Outcome {
	moviesDir, title, year, season, episode := target.Root, target.Title, target.Year, target.Season, target.Episode
	logger.Info("Moving to library as TV", "title", title, "year", year, "season", season, "episode", episode, "rip_dir", ripDir)

	if episode <= 0 {
		episode = 1
	}

	seasonDir := filepath.Join(titleDir(moviesDir, title, year), fmt.Sprintf("Season %d", season))

	files, err := findMKVs(ripDir)
	if err != nil {
		return Failed{fmt.Errorf("find MKVs: %w", err)}
	}
	if len(files) == 0 {
		return Failed{fmt.Errorf("no MKV files found in %s", ripDir)}
	}

	// Largest first: same ordering rule as the movie layout's biggest-file
	// pick, so a disc's main feature leads the episode sequence.
	biggest, err := biggestFile(files)
	if err != nil {
		return Failed{err}
	}
	ordered := []string{biggest}
	for _, f := range files {
		if f != biggest {
			ordered = append(ordered, f)
		}
	}

	t := newTransfer(opt, moviesDir)

	// Stage the whole episode sequence first: the show folder merges with
	// an existing one, but an occupied episode file aborts the move
	// untouched (the caller asks or holds), with every collision listed.
	var collision []string
	for i, f := range ordered {
		epNum := episode + i
		dest := episodeFile(moviesDir, title, year, season, epNum, strings.TrimSuffix(filepath.Base(f), ".mkv"))
		col, err := t.stageOne(f, dest)
		if err != nil {
			return Failed{err}
		}
		if col {
			collision = append(collision, dest)
		}
	}
	if len(collision) > 0 {
		return Collision{CollisionError{Paths: collision}}
	}

	if err := os.MkdirAll(seasonDir, 0755); err != nil {
		return Failed{fmt.Errorf("mkdir %s: %w", seasonDir, err)}
	}

	var landed []MovedEpisode
	var failed []string
	for i, f := range ordered {
		epNum := episode + i
		dest := episodeFile(moviesDir, title, year, season, epNum, strings.TrimSuffix(filepath.Base(f), ".mkv"))
		if err := t.safeMove(f, dest); err != nil {
			if errors.Is(err, ErrCanceled) {
				t.rollback()
				return Canceled{}
			}
			logger.Warn("Could not move episode", "file", f, "error", err)
			failed = append(failed, filepath.Base(f))
			continue
		}
		landed = append(landed, MovedEpisode{Path: dest, Episode: epNum})
	}

	if len(failed) > 0 {
		msg := fmt.Sprintf("%d episode(s) failed to move; rip dir kept at %s", len(failed), ripDir)
		logger.Error(msg, "title", target.Title)
		return Partial{
			Landing: &MoveResult{Source: ripDir, Destination: seasonDir, MainFile: firstPath(landed), Episodes: landed},
			Err:     fmt.Errorf("%s", msg),
		}
	}

	// Clean up empty rip directory (all files moved).
	if err := os.RemoveAll(ripDir); err != nil {
		logger.Warn("Failed to remove rip dir after move", "path", ripDir, "error", err)
	}

	logger.Info("TV move complete", "title", title, "episodes", len(landed), "season_dir", seasonDir)
	return Moved{&MoveResult{
		Source:      ripDir,
		Destination: seasonDir,
		MainFile:    firstPath(landed),
		Episodes:    landed,
	}}
}

func firstPath(l []MovedEpisode) string {
	if len(l) > 0 {
		return l[0].Path
	}
	return ""
}

// MoveTitlesResult is the landing payload of a per-title move: the moved
// file, not a decision of its own — the outcome is Outcome (ADR-0016).
type MoveTitlesResult struct {
	Title  string `json:"title"`
	Source string `json:"source"`
	Dest   string `json:"dest"`
}

// MoveTitleFile moves exactly the named source file from ripDir into the
// library, applying the Jellyfin naming used by Move/moveTV. It never
// re-picks a file by name/size heuristics — the caller already knows which
// file the user selected, and guessing moved the wrong MKV when titles
// shared base names or sizes.
func MoveTitleFile(ripDir string, target Target, sourceBase string, isMainFile bool, opt Options) Outcome {
	logger.Info("Moving title to library", "source", sourceBase, "title", target.Title)

	src := filepath.Join(ripDir, sourceBase)
	if info, err := os.Stat(src); err != nil || info.IsDir() {
		return Failed{fmt.Errorf("source file %s not found in rip output", sourceBase)}
	}

	base := sourceBase
	var dest string
	if target.Season > 0 {
		dest = episodeFile(target.Root, target.Title, target.Year, target.Season, target.Episode, base)
	} else if isMainFile {
		dest = movieFile(target.Root, target.Title, target.Year)
	} else {
		dest = extraFile(target.Root, target.Title, target.Year, base)
	}

	// H3: an occupied destination is a collision, never a silent replace —
	// re-accepting the same title/season/episode, or landing two same-named
	// extras from different discs in one folder, asks or holds instead.
	t := newTransfer(opt, target.Root)
	col, err := t.stageOne(src, dest)
	if err != nil {
		return Failed{err}
	}
	if col {
		return Collision{CollisionError{Paths: []string{dest}}}
	}

	if err := os.MkdirAll(filepath.Dir(dest), 0755); err != nil {
		return Failed{fmt.Errorf("mkdir %s: %w", filepath.Dir(dest), err)}
	}
	if err := t.safeMove(src, dest); err != nil {
		if errors.Is(err, ErrCanceled) {
			t.rollback()
			return Canceled{}
		}
		return Failed{fmt.Errorf("move file: %w", err)}
	}

	return MovedTitle{&MoveTitlesResult{
		Title:  target.Title,
		Source: src,
		Dest:   dest,
	}}
}

// PreviewTitlesResult represents the proposed destination for a single title.
type PreviewTitlesResult struct {
	SourceFile          string  `json:"source_file"`
	SourcePath          string  `json:"source_path"`
	SizeMB              float64 `json:"size_mb"`
	IsMainFile          bool    `json:"is_main_file"`
	TitleName           string  `json:"title_name"`
	ProposedDestination string  `json:"proposed_destination"`
	TvSeason            int     `json:"tv_season,omitempty"`
	TvEpisode           int     `json:"tv_episode,omitempty"`
}

// PreviewTitles computes proposed Jellyfin-compliant paths without moving files.
// The layout and root selection go through the same planner as the moving
// verbs (the Target Plan built). For TV, episodes are numbered
// sequentially from Episode (the first title on the disc gets Episode, the
// next Episode+1, and so on).
func PreviewTitles(ripDir string, target Target) ([]PreviewTitlesResult, error) {
	files, err := findMKVs(ripDir)
	if err != nil {
		return nil, fmt.Errorf("find MKVs: %w", err)
	}

	if len(files) == 0 {
		return nil, fmt.Errorf("no MKV files found in %s", ripDir)
	}

	root := target.Root
	var biggest string
	if target.Season == 0 {
		biggest, _ = biggestFile(files)
	}

	var results []PreviewTitlesResult
	for idx, f := range files {
		info, err := os.Stat(f)
		if err != nil {
			continue
		}
		sizeMB := float64(info.Size()) / 1024 / 1024
		base := filepath.Base(f)
		isMain := target.Season == 0 && f == biggest

		ep := target.Episode
		if target.Season > 0 {
			ep = target.Episode + idx
		}

		var dest string
		if target.Season > 0 {
			dest = episodeFile(root, target.Title, target.Year, target.Season, ep, base)
		} else if isMain {
			dest = movieFile(root, target.Title, target.Year)
		} else {
			dest = extraFile(root, target.Title, target.Year, base)
		}

		results = append(results, PreviewTitlesResult{
			SourceFile:          base,
			SourcePath:          f,
			SizeMB:              sizeMB,
			IsMainFile:          isMain,
			TitleName:           base,
			ProposedDestination: dest,
			TvSeason:            target.Season,
			TvEpisode:           ep,
		})
	}

	return results, nil
}

// TitlePreview is one file in the rip dir with its planned destination
// and title metadata under a (possibly nil) naming match (an empty title
// means none).
type TitlePreview struct {
	SourceFile          string // base name
	SizeMB              float64
	IsMainFile          bool   // biggest file when the layout has one
	ProposedDestination string // empty on the fallback path: nothing was planned
	TvSeason, TvEpisode int
}

// Titles inventories the rip dir as pending titles — the one home for the
// per-title list mechanics. With a title (the naming match's name) the
// PreviewTitles naming applies; without one — or when the planned naming
// cannot be computed, e.g. an empty rip dir — the fallback lists the files
// with no planned destination. Same main/extras/Season+N episode rules as
// PreviewTitles; the caller names each title from the match or the file.
func Titles(ripDir, moviesDir, tvDir string, mediaType, title string, year, season, episode int) []TitlePreview {
	if title != "" {
		if previews, err := PreviewTitles(ripDir, Plan(moviesDir, tvDir, title, year, season, episode)); err == nil {
			out := make([]TitlePreview, 0, len(previews))
			for _, p := range previews {
				out = append(out, TitlePreview{
					SourceFile:          p.SourceFile,
					SizeMB:              p.SizeMB,
					IsMainFile:          p.IsMainFile,
					ProposedDestination: p.ProposedDestination,
					TvSeason:            p.TvSeason,
					TvEpisode:           p.TvEpisode,
				})
			}
			return out
		}
	}
	files, err := findMKVs(ripDir)
	if err != nil || len(files) == 0 {
		return nil
	}
	biggest, err := biggestFile(files)
	if err != nil {
		biggest = files[0]
	}
	var out []TitlePreview
	for i, f := range files {
		info, err := os.Stat(f)
		if err != nil {
			continue
		}
		tvSeason, tvEpisode := 0, 0
		if season > 0 {
			tvSeason = season
			tvEpisode = episode + i
		}
		out = append(out, TitlePreview{
			SourceFile: filepath.Base(f),
			SizeMB:     float64(info.Size()) / 1024 / 1024,
			IsMainFile: f == biggest && mediaType == "movie",
			TvSeason:   tvSeason,
			TvEpisode:  tvEpisode,
		})
	}
	return out
}

func findMKVs(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}

	var files []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(strings.ToLower(e.Name()), ".mkv") {
			files = append(files, filepath.Join(dir, e.Name()))
		}
	}
	logger.Debug("Found MKV files", "count", len(files), "dir", dir)
	return files, nil
}

func biggestFile(files []string) (string, error) {
	if len(files) == 0 {
		return "", fmt.Errorf("no files")
	}

	var biggest string
	var max int64
	for _, f := range files {
		info, err := os.Stat(f)
		if err != nil {
			continue
		}
		if info.Size() > max {
			max = info.Size()
			biggest = f
		}
	}

	if biggest == "" {
		return files[0], nil
	}
	return biggest, nil
}

// moveFile is the move primitive used by Move's extra loop. Tests replace it
// to inject deterministic per-file failures; production uses safeMove.
var moveFile = safeMove

// Options carries the Transfer controls for a move. The zero value moves
// with no Transfer in flight: no progress reporting, no cancellation, and
// no override — a destination collision aborts the move untouched.
type Options struct {
	// Override replaces existing destination files. When false, any
	// existing destination aborts the move with a CollisionError before
	// anything is touched — the caller asks the user (manual accepts) or
	// holds the Transfer (queued accepts).
	Override bool
	// Transfer carries the running Transfer (internal/move/transfer.go):
	// cancellation, byte bookkeeping, and progress publication all live
	// behind it. Nil means none of the three.
	Transfer *Transfer
}

// CollisionError reports the destination files that already exist. The move
// made no changes; the caller decides whether to override or hold.
type CollisionError struct{ Paths []string }

func (e CollisionError) Error() string {
	return fmt.Sprintf("destination file(s) already exist: %s", strings.Join(e.Paths, ", "))
}

// ErrCanceled is returned when a Transfer was canceled mid-flight.
var ErrCanceled = errors.New("transfer canceled")

// transfer tracks one in-flight move: the per-destination bookkeeping for
// the cancel rollback, plus the Options.Transfer's byte totals and
// progress publication (nil Transfer: no cancel checks, no reports).
type transfer struct {
	opt Options
	tr  *Transfer
	// created records each planned destination with whether the path
	// already existed. Cancel rollback removes only newly created files:
	// an override-replaced file cannot be restored, and it was a valid
	// copy of the same title anyway.
	created []destRecord
	// bases are the library roots the move writes into; rollback prunes
	// emptied directories only down to these.
	bases []string
}

type destRecord struct {
	path    string
	existed bool
}

func newTransfer(opt Options, bases ...string) *transfer {
	return &transfer{opt: opt, tr: opt.Transfer, bases: bases}
}

// stageOne records one planned file pair: it stats the source (size feeds
// Progress) and the destination (existed feeds the cancel rollback).
// Returns collision=true when the destination exists and Override is off.
func (t *transfer) stageOne(src, dst string) (collision bool, err error) {
	info, err := os.Stat(src)
	if err != nil {
		return false, err
	}
	existed := false
	if _, err := os.Stat(dst); err == nil {
		existed = true
	} else if !os.IsNotExist(err) {
		return false, err
	}
	t.created = append(t.created, destRecord{path: dst, existed: existed})
	if existed && !t.opt.Override {
		return true, nil
	}
	if t.tr != nil {
		t.tr.total += info.Size()
	}
	return false, nil
}

// canceled reports whether the Transfer has been canceled.
func (t *transfer) canceled() bool {
	return t.tr != nil && t.tr.canceled()
}

// report emits cumulative progress at most once per MiB and always at the
// end of a file.
func (t *transfer) report() {
	if t.tr != nil {
		t.tr.report()
	}
}

// moveOne moves via the moveFile seam (extras failures stay per-file) with
// the transfer's controls: cancel check, byte counting, progress.
func (t *transfer) moveOne(src, dst string) error {
	if t.canceled() {
		return ErrCanceled
	}
	info, err := os.Stat(src)
	if err != nil {
		return err
	}
	if err := moveFile(src, dst); err != nil {
		return err
	}
	if t.tr != nil {
		t.tr.done += info.Size()
	}
	t.report()
	logger.Info("File moved to library", "src", src, "dst", dst)
	return nil
}

// rollback removes the files the move created in the library plus
// directories it emptied, leaving pre-existing files and the rip directory
// alone. Called when a Transfer is canceled.
func (t *transfer) rollback() {
	for _, r := range t.created {
		if r.existed {
			continue
		}
		if err := os.Remove(r.path); err != nil && !os.IsNotExist(err) {
			logger.Warn("Transfer rollback could not remove destination", "path", r.path, "error", err)
		}
		// Best effort: drop directories the move made that are now empty
		// (Extras/, then the title folder) — never above the library roots.
		dir := filepath.Dir(r.path)
		for range 2 {
			if dirContains(t.bases, dir) {
				break
			}
			if err := os.Remove(dir); err != nil {
				break // not empty or already gone; stop pruning
			}
			dir = filepath.Dir(dir)
		}
	}
}

func dirContains(bases []string, dir string) bool {
	for _, b := range bases {
		if b == dir {
			return true
		}
	}
	return false
}

// noReadFrom hides io.ReaderFrom so io.Copy streams through the progress
// reader instead of the destination's kernel-side copy shortcut, which
// would bypass byte counting and the cancel check.
type noReadFrom struct{ io.Writer }

// progressReader counts copied bytes and aborts the read when the Transfer
// is canceled, so io.Copy returns promptly mid-file. It holds the file in a
// field (never embeds it): *os.File's io.WriterTo would let io.Copy take a
// kernel-side shortcut that bypasses counting and the cancel check.
type progressReader struct {
	f  *os.File
	t  *transfer
	tr *Transfer
}

func (p *progressReader) Read(b []byte) (int, error) {
	if p.t.canceled() {
		return 0, ErrCanceled
	}
	n, err := p.f.Read(b)
	if n > 0 && p.tr != nil {
		p.tr.done += int64(n)
	}
	p.t.report()
	return n, err
}

func (p *progressReader) Stat() (os.FileInfo, error) { return p.f.Stat() }

// renameFile/copyData are seams for tests to force the cross-device fallback
// and to inject mid-copy failures; production uses os.Rename/io.Copy.
var (
	renameFile = os.Rename
	copyData   = io.Copy
)

// safeMove moves a file, falling back to copy+delete for cross-device moves.
func safeMove(src, dst string) error {
	if err := renameFile(src, dst); err == nil {
		return nil
	}

	// Fallback: copy + delete (cross-device)
	srcFile, err := os.Open(src)
	if err != nil {
		return err
	}
	defer srcFile.Close()

	return safeMoveFrom(src, dst, srcFile, nil)
}

// statReader is a copy source the free-space check can size: *os.File and
// progressReader both satisfy it.
type statReader interface {
	io.Reader
	Stat() (os.FileInfo, error)
}

// safeMoveFrom copies srcFile's content to dst and removes src once the
// copy has fully succeeded. M10: any copy/sync/close failure removes the
// partial destination before returning — a truncated file left behind would
// silently masquerade as a complete rip (and be overwritten by a later
// accept of the same name).
// L7: the copy fallback first checks free space on the destination volume
// and refuses to start when the source does not fit (renames never need it —
// they do not consume space).
func safeMoveFrom(src, dst string, srcFile statReader, wrapDst func(io.Writer) io.Writer) error {
	srcInfo, err := srcFile.Stat()
	if err != nil {
		return err
	}
	if free, ferr := FreeSpace(filepath.Dir(dst)); ferr == nil && free < uint64(srcInfo.Size()) {
		return fmt.Errorf("insufficient space to move %s: %d free, need %d", filepath.Base(dst), free, srcInfo.Size())
	}

	dstFile, err := os.Create(dst)
	if err != nil {
		return err
	}

	dstW := io.Writer(dstFile)
	if wrapDst != nil {
		dstW = wrapDst(dstFile)
	}
	if _, err := copyData(dstW, srcFile); err != nil {
		dstFile.Close()
		os.Remove(dst)
		return err
	}

	if err := dstFile.Sync(); err != nil {
		dstFile.Close()
		os.Remove(dst)
		return err
	}

	if err := dstFile.Close(); err != nil {
		os.Remove(dst)
		return err
	}

	return os.Remove(src)
}

// safeMove with the transfer's controls: cancel checks before and during
// the copy, byte counting for Progress. A canceled or failed copy removes
// the partial destination; rollback of already-landed files is the
// caller's (it needs the whole plan, not one file).
func (t *transfer) safeMove(src, dst string) error {
	if t.canceled() {
		return ErrCanceled
	}
	if err := renameFile(src, dst); err == nil {
		if info, serr := os.Stat(dst); serr == nil {
			if t.tr != nil {
				t.tr.done += info.Size()
			}
			t.report()
		}
		logger.Info("File moved to library", "src", src, "dst", dst)
		return nil
	}
	if t.canceled() {
		return ErrCanceled
	}

	srcFile, err := os.Open(src)
	if err != nil {
		return err
	}
	defer srcFile.Close()

	if err := safeMoveFrom(src, dst, &progressReader{f: srcFile, t: t, tr: t.tr}, func(w io.Writer) io.Writer {
		return noReadFrom{w} // hide ReadFrom: copy_file_range would bypass counting and cancel
	}); err != nil {
		if errors.Is(err, ErrCanceled) {
			return ErrCanceled
		}
		return err
	}
	t.report()
	// The one landing record: the exact bytes-to-bytes path a file took, so
	// a mislanding (title one level up, empty-title folders) leaves its own
	// evidence instead of being reconstructed from the plan.
	logger.Info("File moved to library", "src", src, "dst", dst)
	return nil
}

// windowsReserved are the Win32 device names, reserved even with an
// extension (CON, NUL.txt); a library share served to Windows must not
// contain them. Keys are lowercased for case-insensitive matching.
var windowsReserved = map[string]bool{
	"con": true, "prn": true, "aux": true, "nul": true,
	"com1": true, "com2": true, "com3": true, "com4": true, "com5": true,
	"com6": true, "com7": true, "com8": true, "com9": true,
	"lpt1": true, "lpt2": true, "lpt3": true, "lpt4": true, "lpt5": true,
	"lpt6": true, "lpt7": true, "lpt8": true, "lpt9": true,
}

// SanitizeName makes s safe for use as a single path element.
func SanitizeName(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '/' || r == '\\' || r == ':' || r == '*' || r == '?' || r == '"' || r == '<' || r == '>' || r == '|':
			b.WriteByte('-')
		case unicode.IsLetter(r) || unicode.IsDigit(r) || r == ' ' || r == '-' || r == '_' || r == '.':
			b.WriteRune(r)
		}
	}
	out := strings.TrimSpace(b.String())
	for strings.Contains(out, "--") {
		out = strings.ReplaceAll(out, "--", "-")
	}
	if out == "" {
		return "Untitled"
	}
	// L5: "." and ".." survive the character filter but are whole path
	// elements — filepath.Join(ripDir, "..") resolves one level above the
	// library root, so an accepted title of literally ".." escaped moviesDir.
	if out == "." || out == ".." {
		return "Untitled"
	}
	// L5: Windows device names are reserved with or without an extension.
	// Prefix the element so it stays human-recognizable and distinct while
	// being inert.
	stem := out
	if i := strings.IndexByte(out, '.'); i >= 0 {
		stem = out[:i]
	}
	if windowsReserved[strings.ToLower(stem)] {
		return "Untitled-" + out
	}
	return out
}

// folderName renders "{Title} ({Year})", or just the title when year is 0/empty.
func folderName(title, year string) string {
	if year == "" || year == "0" {
		return title
	}
	return fmt.Sprintf("%s (%s)", title, year)
}
