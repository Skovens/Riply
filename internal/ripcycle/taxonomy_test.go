package ripcycle

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"riply/internal/accept"
	"riply/internal/move"
	"riply/internal/rip"
	rs "riply/internal/ripressession"
)

// unavailableRipper always reports unavailable (missing MakeMKV); the
// base covers the rest of the interface, which the guard never reaches.
type unavailableRipper struct{ baseRipper }

// Rip satisfies the interface; the availability guard refuses the command
// before any verb runs, so the channel is never consumed.
func (unavailableRipper) Rip(context.Context, string, string, int64) <-chan rip.Event {
	ch := make(chan rip.Event)
	close(ch)
	return ch
}

func (unavailableRipper) IsAvailable() bool { return false }

// TestApplyUnavailableRipper pins availability crossing the command
// seam once: the three backend-touching verbs classify an unavailable
// MakeMKV at Apply, with nil and with a failed probe.
func TestApplyUnavailableRipper(t *testing.T) {
	for _, kind := range []struct {
		name   string
		ripper rip.Ripper
	}{
		{"nil ripper", nil},
		{"unavailable ripper", &unavailableRipper{}},
	} {
		t.Run(kind.name, func(t *testing.T) {
			cyc := newTestCycle(t, kind.ripper)
			for _, cmd := range []Command{StartRip{DrivePath: "/dev/sr0"}, Eject{DrivePath: "/dev/sr0"}, Retract{DrivePath: "/dev/sr0"}} {
				_, err := cyc.cycle.Apply(t.Context(), cmd)
				te, ok := err.(*Error)
				if !ok || te.Kind != KindUnavailable {
					t.Fatalf("Apply(%T) = %v, want KindUnavailable", cmd, err)
				}
			}
		})
	}
}

// TestClassifyTaxonomy pins the closed error taxonomy at the command seam
// (ADR-0007): every underlying sentinel classifies to its Kind wrapped and
// unwrapped, the collision payload carries the held paths, and the detail
// chain survives for errors.Is. (rs aliases rippressession deliberately —
// see the note in taxonomy.go.)
func TestClassifyTaxonomy(t *testing.T) {
	wrap := func(err error) error { return fmt.Errorf("context: %w", err) }
	cases := []struct {
		name      string
		err       error
		want      ErrorKind
		wantPaths []string
	}{
		{"nil", nil, "", nil},
		{"cycle not found", ErrNotFound, KindNotFound, nil},
		{"title index out of range", rs.ErrTitleIndex, KindNotFound, nil},
		{"title not found", rs.ErrTitleNotFound, KindNotFound, nil},
		{"no disc ready", ErrNoDiscReady, KindConflict, nil},
		{"rip not active", ErrRipNotActive, KindConflict, nil},
		{"shutting down", ErrShuttingDown, KindConflict, nil},
		{"already accepted", accept.ErrAlreadyAccepted, KindConflict, nil},
		{"rip failed", accept.ErrRipFailed, KindConflict, nil},
		{"no collision held", accept.ErrNoCollision, KindConflict, nil},
		{"no queued accept", accept.ErrNoQueuedAccept, KindConflict, nil},
		{"question pending", rs.ErrQuestionPending, KindConflict, nil},
		{"transfer canceled", move.ErrCanceled, KindConflict, nil},
		{"no drive suggestion", ErrNoSuggestion, KindNoSuggestion, nil},
		{"no naming suggestion", accept.ErrNoNamingSuggestion, KindNoSuggestion, nil},
		{
			"collision", move.CollisionError{Paths: []string{"/lib/a.mkv", "/lib/b.mkv"}},
			KindCollision, []string{"/lib/a.mkv", "/lib/b.mkv"},
		},
		{"fill limit", accept.FillLimitError{Err: errors.New("disk full")}, KindFillLimit, nil},
		{"makemkv unavailable", ErrRipperUnavailable, KindUnavailable, nil},
		{"internal failure", errors.New("boom"), KindInternal, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.err == nil {
				if got := classify(nil); got != nil {
					t.Fatalf("classify(nil) = %v, want nil", got)
				}
				return
			}
			for _, in := range []error{tc.err, wrap(tc.err)} {
				te, ok := classify(in).(*Error)
				if !ok {
					t.Fatalf("classify(%v) is not *Error", in)
				}
				if te.Kind != tc.want {
					t.Errorf("kind = %q, want %q", te.Kind, tc.want)
				}
				if tc.wantPaths != nil {
					if got, want := len(te.Paths), len(tc.wantPaths); got != want {
						t.Fatalf("paths = %v, want %v", te.Paths, tc.wantPaths)
					}
					for i, p := range tc.wantPaths {
						if te.Paths[i] != p {
							t.Errorf("paths[%d] = %q, want %q", i, te.Paths[i], p)
						}
					}
				}
				// CollisionError carries a slice (Paths), so it is not
				// comparable and errors.Is cannot match it by equality —
				// assert its presence through the chain with errors.As.
				if tc.want == KindCollision {
					var got move.CollisionError
					if !errors.As(in, &got) || len(got.Paths) != len(tc.wantPaths) {
						t.Errorf("chain broken: errors.As(%v) lost the collision payload", in)
					}
				} else if !errors.Is(in, tc.err) {
					t.Errorf("chain broken: errors.Is(classify(wrap(%v))) failed", tc.err)
				}
				if te.Error() != in.Error() {
					t.Errorf("detail message = %q, want the wrapped %q", te.Error(), in.Error())
				}
			}
		})
	}
}

// TestClassifyPassesPreclassifiedThrough pins the passthrough rule: an
// already-classified Error (built at the seam's own construction sites,
// e.g. apply's command validation, ADR-0009) crosses classify unchanged,
// wrapped or not.
func TestClassifyPassesPreclassifiedThrough(t *testing.T) {
	in := &Error{Kind: KindBadRequest, Err: errors.New("tv_season out of bounds")}
	for _, err := range []error{in, fmt.Errorf("wrap: %w", in)} {
		out := classify(err)
		te, ok := out.(*Error)
		if !ok || te != in {
			t.Errorf("classify(%v) = %v, want the same pre-classified Error", err, out)
		}
	}
}

// TestClassifyConflictBeforePayload pins the classification order: a
// conflict sentinel wins over the typed payload checks, mirroring the
// pre-taxonomy respond order (a canceled Transfer answers 409 plain, not
// with a collision body).
func TestClassifyConflictBeforePayload(t *testing.T) {
	detail := fmt.Errorf("move: %w", move.ErrCanceled)
	te := classify(detail).(*Error)
	if te.Kind != KindConflict {
		t.Errorf("kind = %q, want conflict for a canceled transfer", te.Kind)
	}
}
