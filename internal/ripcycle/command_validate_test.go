package ripcycle

import (
	"errors"
	"reflect"
	"testing"

	"riply/internal/accept"
	"riply/internal/naming"
)

// TestCommandValidationBehindApply pins the request rules living on the
// Command interface (validated by construction, ADR-0009): apply refuses
// an out-of-bounds season/episode before any verb runs, pre-classified as
// KindBadRequest. One Apply-level table test replaces the former
// per-endpoint HTTP validation tests; the 400 status itself is pinned at
// the mapper (TestRespondErrorTaxonomy).

// TestSetNameRequestShape pins the manual escape's normalization (ADR-0024,
// identity-light) and the name/year rules riding the SetName command: the
// title fallback, the trailing-year split ("Yakari 3 (1988)" keeps its
// "3"), and an explicit Year beating the split. Valid commands apply
// through the real seam and store their match on the drive's position.
func TestSetNameRequestShape(t *testing.T) {
	tc := newTestCycle(t, &instantRipper{outName: "movie.mkv"})
	c := tc.cycle

	cases := []struct {
		name string
		cmd  SetName
		want naming.Result
	}{
		{"canonical name only", SetName{DrivePath: "/dev/sr0", CanonicalName: "Dune", Provider: "tmdb", ExtID: "movie/411"},
			naming.Result{Provider: "tmdb", ExtID: "movie/411", Title: "Dune"}},
		{"title fallback", SetName{DrivePath: "/dev/sr1", Title: "KLOVN", Provider: "tmdb", ExtID: "movie/51544"},
			naming.Result{Provider: "tmdb", ExtID: "movie/51544", Title: "KLOVN"}},
		{"manual escape keeps inner 3", SetName{DrivePath: "/dev/sr2", Manual: true, CanonicalName: "Yakari 3 (1988)"},
			naming.Result{Provider: "manual", Title: "Yakari 3", Year: 1988}},
		{"explicit year beats the split", SetName{DrivePath: "/dev/sr3", Manual: true, CanonicalName: "Dune (1984)", Year: 2021},
			naming.Result{Provider: "manual", Title: "Dune", Year: 2021}},
		{"is_tv rides along", SetName{DrivePath: "/dev/sr4", Manual: true, Title: "Yakari", IsTV: true},
			naming.Result{Provider: "manual", Title: "Yakari", IsTV: true}},
		{"full match with manual stores unchanged", SetName{DrivePath: "/dev/sr5", Manual: true, CanonicalName: "The Mask", Provider: "tmdb", ExtID: "27205", Year: 1994},
			naming.Result{Provider: "tmdb", ExtID: "27205", Title: "The Mask", Year: 1994}},
	}
	for _, tc2 := range cases {
		t.Run(tc2.name, func(t *testing.T) {
			rep, err := c.Apply(t.Context(), tc2.cmd)
			if err != nil {
				t.Fatalf("apply: %v", err)
			}
			if _, ok := rep.(Accepted); !ok {
				t.Fatalf("reply = %T, want Accepted", rep)
			}
			got, ok := c.positions.Match(tc2.cmd.DrivePath)
			if !ok {
				t.Fatal("no match stored on the drive position")
			}
			if !reflect.DeepEqual(got, tc2.want) {
				t.Errorf("match = %+v, want %+v", got, tc2.want)
			}
		})
	}
}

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
		{"set name without a name", SetName{DrivePath: "/dev/sr0", Provider: "tmdb", ExtID: "27205"}},
		{"set name without a full match", SetName{DrivePath: "/dev/sr0", CanonicalName: "Sneaky Bare Name"}},
		{"set name provider without ext_id", SetName{DrivePath: "/dev/sr0", CanonicalName: "Dune", Provider: "tmdb"}},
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
