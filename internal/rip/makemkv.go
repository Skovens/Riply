package rip

import (
	"context"
)

// DiscInfo holds information about a disc in a drive.
type DiscInfo struct {
	Title string
	// Hash is a deterministic fingerprint of the disc's title metadata
	// (SHA-256 of the sorted TINFO code/value pairs). Identically-named
	// discs with different contents produce different hashes. Empty when
	// the info output carried no TINFO metadata.
	Hash string
}

// RipPhase is the closed set of stages a running rip reports. The strings
// are the SSE wire vocabulary (see sse.Progress.RipPhase); the frontend
// holds the progress overlay indeterminate through "preparing" and
// "analyzing" and shows real percent only for "saving" (ADR-0023).
type RipPhase string

const (
	// RipPreparing: the drive is being made ready for MakeMKV — the
	// device→index mapping, which can queue behind another drive's
	// info-class run (ADR-0018). Detail marks the honest waiting sub-state.
	RipPreparing RipPhase = "preparing"
	// RipAnalyzing: MakeMKV is reading the disc's structure. Can take
	// minutes with no bytes written; percent stays 0 by design.
	RipAnalyzing RipPhase = "analyzing"
	RipSaving    RipPhase = "saving"
)

// DetailWaitingInfo marks a Preparing rip queued behind another drive's
// info-class makemkvcon run (ADR-0018): the stage line says so instead of
// a bare "Preparing…".
const DetailWaitingInfo = "waiting_info"

// Progress is the rip's running progress: everything a caller needs to
// render the rip row, and nothing from MakeMKV's wire format. MakeMKV's
// status vocabulary ("prgv", "saving", "title_saved", …) and its raw
// counters stay inside the implementation — parsed events feed the tracker,
// and only this shape leaves the module.
type Progress struct {
	Title          int     // completed .mkv file count at emit time
	Percent        float64 // byte-driven when total known; PRGV fallback otherwise
	SpeedMBPS      float64 // MB/s, smoothed over a ~30s window
	TotalBytes     int64   // bytes written so far across all .mkv files (0 when unknown)
	EstimatedTotal int64   // estimated total bytes to write (0 when unknown); drives ETA
	Phase          string  // human-readable MakeMKV phase label
	RipPhase       RipPhase
	Detail         string // Preparing sub-state hint, e.g. DetailWaitingInfo
	PhaseStarted   int64  // unix seconds when the current RipPhase began; drives the stage line's elapsed readout
	TitleIndex     int    // MSG:5017: 1-based index of the just-saved title (0 when unknown)
	TitleTotal     int    // MSG:5017: total titles in this rip (0 when unknown)
}

// Event is the closed union a rip's progress channel carries. A channel
// close without a Failed event means the rip process ended — the session's
// completion bookkeeping (in ripcycle) decides the outcome from files
// written and its own state, as before.
type Event interface{ isEvent() }

// Progress is a running progress emission.
func (Progress) isEvent() {}

// Failed reports the rip stopping with an error: a MakeMKV failure (with
// its own reason extracted from the output tail when one is readable), a
// start failure, or a rip that produced nothing usable.
type Failed struct{ Message string }

func (Failed) isEvent() {}

// Ripper is the interface that MakeMKV implementations must satisfy.
// Drive addressing uses the OS device path (e.g. /dev/sr0); the
// implementation maps it to its own drive numbering (MakeMKV enumerates
// drives itself and the order need not match /dev/srN).
type Ripper interface {
	// Rip starts a rip operation on the drive at devPath and returns a channel
	// of Events (Progress emissions and, on failure, one Failed). The channel
	// closes when the rip process ends. The context can be used to cancel the
	// operation. totalBytes is the estimated total bytes to write (media
	// capacity × rip factor); 0 means "unknown" and the ripper falls back to a
	// sysfs read, then to PRGV.
	Rip(ctx context.Context, devPath string, outDir string, totalBytes int64) <-chan Event

	// Eject ejects the disc from the drive at devPath.
	Eject(ctx context.Context, devPath string) error

	// Version returns the MakeMKV version string.
	Version() string

	// IsAvailable checks if MakeMKV is installed and accessible.
	IsAvailable() bool
}

// DiscResolver answers "what is in this drive": the info-class reads that
// only need an enumeration or a title scan, never a rip process. Split
// from Ripper (ADR-0020) because the two halves change for different
// reasons — disc resolution is where the cross-drive bugs live — and so
// the availability/probe and rip-pump halves keep one home.
type DiscResolver interface {
	// GetDiscName resolves the disc's raw name for the drive at devPath from
	// one drive enumeration (~1.6s, no title scan). Empty when the drive
	// holds no media or MakeMKV printed no disc name.
	GetDiscName(ctx context.Context, devPath string) (string, error)

	// GetDiscHash computes the disc fingerprint (SHA-256 over the disc's
	// title metadata) with one full `info` run. The title scan is slow —
	// tens of seconds to minutes on a disc — so callers run it off the
	// disc-name path. Empty when the scan yields no title metadata.
	GetDiscHash(ctx context.Context, devPath string) (string, error)
}

// MinLengthSetter is implemented by rippers that can change the minimum
// title length at runtime; the API asserts this optional interface rather
// than widening Ripper, so simple test doubles stay simple.
type MinLengthSetter interface {
	SetMinTitleLength(seconds int)
}
