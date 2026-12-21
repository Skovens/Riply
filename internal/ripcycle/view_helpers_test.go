package ripcycle

import (
	"testing"

	"riply/internal/drive"
	"riply/internal/naming"
)

func TestApplyEstimateGate(t *testing.T) {
	row := DriveRow{MediaType: "movie"}
	applyEstimate(&row, 1, true, "movie", "/dev/sr0")
	if row.MediaType != "movie" || row.EpisodeEstimate != 0 {
		t.Errorf("cluster 1: row = %+v, want movie/0", row)
	}
	applyEstimate(&row, 3, true, "movie", "/dev/sr0")
	if row.MediaType != "tv" || row.EpisodeEstimate != 3 {
		t.Errorf("cluster 3: row = %+v, want tv/3", row)
	}
}

func TestBuildDiscInfoNamedFallback(t *testing.T) {
	d := drive.Drive{HasDisc: true, DiscName: "RAW"}
	info := buildDiscInfo(d, naming.Result{}, &ActiveRip{Title: "Active", Year: 2000, Poster: "p"}, "")
	if info.Kind != "named" || info.Title != "Active" || info.Action != "accept" {
		t.Errorf("info = %+v, want named/Active/accept", info)
	}
}
