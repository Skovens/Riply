package api

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"riply/internal/drive"
	"riply/internal/naming"
	"riply/internal/ripcycle"
	rs "riply/internal/ripressession"
	"riply/internal/sse"
)

// The Go↔JS wire contract: a committed golden file both sides test against.
// A Go test renders the fixture shapes (one representative SSE event, one
// composite view, the full event-type vocabulary) into
// web/static/riply/test/wire.json; a Node test asserts the frontend Store
// (frontend) parses exactly those keys. Drift fails CI in either language.
//
// Regenerate with: RIPLY_UPDATE_WIRE_GOLDEN=1 go test ./internal/api -run TestWireContract
const wireGoldenPath = "../../web/static/riply/test/wire.json"

func TestWireContract(t *testing.T) {
	// One SSE event carrying every field the frontend may consume.
	progress := sse.Progress{
		Title:          3,
		Percent:        42.5,
		SpeedMBPS:      6.1,
		TotalBytes:     1048576000,
		EstimatedTotal: 2411724, // 0 gets omitempty'd; keep a real value
		Phase:          "saving",
		TitleIndex:     3,
		TitleTotal:     12,
		RipPhase:       "saving",
		Detail:         "waiting_info",
		PhaseStarted:   1734336000,
	}
	event := sse.Event{
		Type:       "rip_progress",
		Drive:      "/dev/sr0",
		RipID:      12,
		TitleIndex: 3,
		TitleName:  "SHOW_t03",
		Message:    "Saving title 3 of 12",
		Progress:   &progress,
	}
	// The MakeMKV activity event (ADR-0026): one info-class run's liveness,
	// patched per drive card. Waiting carries the holder's path.
	activity := sse.Activity{State: "waiting", Detail: "waiting_info", Holder: "/dev/sr1"}
	activityEvent := sse.Event{
		Type:     "makemkv_activity",
		Drive:    "/dev/sr0",
		Activity: &activity,
		Views:    []string{"main"}, // transitions re-render the card (ADR-0026)
	}

	// One composite view response with every field the frontend renders.
	match := naming.Result{Provider: "tmdb", ExtID: "27205", Title: "Inception", Year: 2010, Poster: "http://p/1.jpg"}
	// Progress rides the active rip so the frontend's reload path is pinned
	// too (ADR-0023: snapshot-carried progress) — the fixture is a shape,
	// not a realistic moment.
	// Transfer rides the rip row (ADR-0023's pattern for the copy phase) and
	// the drive row's per-drive mirror list (ADR-0028): a shape, not a
	// realistic moment.
	transferProgress := sse.Progress{
		Percent:        64.0,
		SpeedMBPS:      11.2,
		TotalBytes:     536870912,
		EstimatedTotal: 858993459,
		Phase:          "transfer",
		Name:           "Inception",
	}
	// The mirror line's slot copy strips the name: the moving title rides
	// the line once, at the top level (View's TransferLine shape).
	mirrorProgress := transferProgress
	mirrorProgress.Name = ""
	active := ripcycle.ActiveRip{ID: 12, State: "ripping", Title: "Inception", Year: 2010, Poster: "http://p/1.jpg", Provider: "tmdb", ExtID: "27205", Progress: &progress}
	driveRow := ripcycle.DriveRow{
		Drive: drive.Drive{
			Name: "BD-RE", Path: "/dev/sr0", State: "complete",
			DiscName:          "SHOW",
			AutoNamingEnabled: true, AutoSequenceEnabled: true, AutoRipEnabled: false,
			HasDisc: true,
			// A shape, not a realistic moment: the retractable flag's wire
			// name is pinned here (Retract (a tray)).
			Retractable: true,
		},
		CanonicalName: "Show", CanonicalYear: 2020,
		CanonicalProvider: "tmdb", CanonicalExtID: "7",
		AcceptedName: "Show",
		// The auto-rip gate's wire name is pinned here (Armed (auto-rip)).
		AutoripArmed: true,
		// The slot-one verb's wire name is pinned here (the driveAction
		// disposition): the armed ripping drive's primary cancels its rip.
		Primary:    "cancel_rip",
		Suggestion: &ripcycle.SuggestionInfo{Kind: "up_next", Season: 2, Episode: 1},
		ActiveRip:  &active,
		MediaType:  "tv",
		DiscInfo: &ripcycle.DiscInfo{
			Kind: "named", Title: "Show", Year: 2020, Raw: "SHOW",
			Action: "undo_accept", Poster: "http://p/1.jpg",
		},
		SearchSeed: &ripcycle.SearchSeed{
			Title:   "Show",
			Results: []ripcycle.SearchMatch{{Provider: "tmdb", ExtID: "7", Title: "Show", Year: 2020, Poster: "http://p/1.jpg"}},
		},
		// Activity rides the drive row so the reload path is pinned too
		// (ADR-0026: snapshot-carried) — again a shape, not a realistic moment.
		Activity: &sse.Activity{State: "reading", Detail: "asking_makemkv"},
		// The card's transfer mirror lines ride the drive row (ADR-0028):
		// the per-drive list, not the Active link — a new disc ripping
		// mid-transfer coexists with the old transfer's line.
		Transfers: []*ripcycle.TransferLine{{ID: 12, Title: "Inception", Progress: &mirrorProgress}},
	}
	// The title row's disposition rides the title (the View's
	// titleAction), with the accept button's accepting disable beside it
	// — a shape, not a realistic moment.
	title := &rs.Title{
		SourceFile: "SHOW_t03.mkv", SizeMB: 4200.5, IsMainFile: true,
		AcceptedName: "Show", Year: 2020, Match: &match,
		ProposedDestination: "/lib/Show (2020)/Season 2/Show S02E01.mkv",
		TvSeason:            2, TvEpisode: 1, State: "pending",
		Action: "accept", Accepting: true,
	}
	view := viewResponse{
		Drives: []ripcycle.DriveRow{driveRow},
		Rips: []ripcycle.RipRow{{
			Snapshot: rs.Snapshot{ID: 12, DrivePath: "/dev/sr0", DiscName: "SHOW", State: "complete", MediaType: "tv", Match: &match, Transfer: &transferProgress, Titles: []*rs.Title{title}},
			// The rip row's disposition rides the row (one decision, no
			// re-derivation): a transferring row cancels its transfer.
			Action: "cancel_transfer",

			SearchSeed: &ripcycle.SearchSeed{Title: "Inception", Results: []ripcycle.SearchMatch{{Provider: "tmdb", ExtID: "27205", Title: "Inception", Year: 2010, Poster: "http://p/1.jpg"}}},
		}},
		Status: statusResponse{Version: "0.0.1-dev", MakemkvAvailable: true, MakemkvVersion: "17.0", AssetsHash: "abc123def456ab12", MakemkvBackend: "flatpak run --command=makemkvcon com.makemkv.MakeMKV"},
	}

	golden := map[string]interface{}{
		"event_types":    sse.AllTypes(),
		"event":          event,
		"activity_event": activityEvent,
		"view":           view,
	}

	b, err := json.MarshalIndent(golden, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	b = append(b, '\n')

	if os.Getenv("RIPLY_UPDATE_WIRE_GOLDEN") == "1" {
		if err := os.WriteFile(wireGoldenPath, b, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}

	want, err := os.ReadFile(filepath.Clean(wireGoldenPath))
	if err != nil {
		t.Fatalf("wire golden missing (run RIPLY_UPDATE_WIRE_GOLDEN=1 go test ./internal/api -run TestWireContract): %v", err)
	}
	if string(want) != string(b) {
		t.Fatalf("wire contract drifted from web/static/riply/test/wire.json — regenerate with RIPLY_UPDATE_WIRE_GOLDEN=1 and update the frontend tests")
	}
}
