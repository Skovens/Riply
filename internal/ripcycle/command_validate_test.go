package ripcycle

import (
	"errors"
	"testing"

	"riply/internal/accept"
)

// TestCommandValidationBehindApply pins the request rules living on the
// Command interface (validated by construction, ADR-0009): apply refuses
// an out-of-bounds season/episode before any verb runs, pre-classified as
// KindBadRequest. One Apply-level table test replaces the former
// per-endpoint HTTP validation tests; the 400 status itself is pinned at
// the mapper (TestRespondErrorTaxonomy).
func TestCommandValidationBehindApply(t *testing.T) {
	tc := newTestCycle(t, &instantRipper{outName: "movie.mkv"})
	c := tc.cycle

	cases := []struct {
		name string
		cmd  Command
	}{
		{"drive accept", AcceptDrive{DrivePath: "/dev/sr0", Req: accept.Request{Title: "KLOVN", IsTV: true, TvSeason: -1}}},
		{"drive accept over max", AcceptDrive{DrivePath: "/dev/sr0", Req: accept.Request{Title: "KLOVN", IsTV: true, TvSeason: accept.MaxPosition + 1}}},
		{"rip accept", Accept{Rip: 1, Req: accept.Request{Title: "KLOVN", TvSeason: -1}}},
		{"accept title", AcceptTitle{Rip: 1, Req: accept.TitleRequest{TitleName: "ep.mkv", TvSeason: -1, TvEpisode: 1}}},
	}
	for _, tc2 := range cases {
		t.Run(tc2.name, func(t *testing.T) {
			_, err := c.Apply(t.Context(), tc2.cmd)
			var te *Error
			if !errors.As(err, &te) {
				t.Fatalf("err = %v, want a classified Error", err)
			}
			if te.Kind != KindBadRequest {
				t.Errorf("kind = %q, want %q (err: %v)", te.Kind, KindBadRequest, err)
			}
		})
	}
}
