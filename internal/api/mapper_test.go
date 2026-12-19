package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"riply/internal/move"
	"riply/internal/ripcycle"
)

// TestRespondErrorTaxonomy pins the one error→status mapping (ADR-0006):
// every closed taxonomy Kind answers its status wrapped and unwrapped, and
// the two former blanket-409 handlers' drift is dead — an internal failure
// answers 500, never a state conflict. The sentinel→Kind folding itself is
// pinned in ripcycle's taxonomy_test.
func TestRespondErrorTaxonomy(t *testing.T) {
	wrap := func(err error) error { return fmt.Errorf("context: %w", err) }
	cases := []struct {
		name string
		err  error
		want int
	}{
		{"not found", &ripcycle.Error{Kind: ripcycle.KindNotFound, Err: errors.New("gone")}, http.StatusNotFound},
		{"conflict", &ripcycle.Error{Kind: ripcycle.KindConflict, Err: errors.New("state")}, http.StatusConflict},
		{"no suggestion", &ripcycle.Error{Kind: ripcycle.KindNoSuggestion, Err: errors.New("nameless")}, http.StatusBadRequest},
		{"bad request", &ripcycle.Error{Kind: ripcycle.KindBadRequest, Err: errors.New("season")}, http.StatusBadRequest},
		{"fill limit", &ripcycle.Error{Kind: ripcycle.KindFillLimit, Err: errors.New("disk full")}, http.StatusInsufficientStorage},
		{"makemkv unavailable", &ripcycle.Error{Kind: ripcycle.KindUnavailable, Err: errors.New(ripcycle.ErrRipperUnavailable.Error())}, http.StatusServiceUnavailable},
		{"internal failure", &ripcycle.Error{Kind: ripcycle.KindInternal, Err: errors.New("boom")}, http.StatusInternalServerError},
		{"unclassified fallback", errors.New("raw"), http.StatusInternalServerError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, err := range []error{tc.err, wrap(tc.err)} {
				w := httptest.NewRecorder()
				respond(w, ripcycle.CancelRip{Rip: 1}, nil, err)
				if w.Code != tc.want {
					t.Errorf("status = %d, want %d (body: %s)", w.Code, tc.want, w.Body.String())
				}
			}
		})
	}
}

// TestRespondCollisionBody pins the 409 + {collision, message} shape the
// frontend's isCollisionErr branches on — the one collision body both
// accept verbs cross (ADR-0009), so the message is pinned verbatim.
func TestRespondCollisionBody(t *testing.T) {
	w := httptest.NewRecorder()
	err := fmt.Errorf("move: %w", &ripcycle.Error{
		Kind:  ripcycle.KindCollision,
		Err:   errors.New("destination file(s) already exist"),
		Paths: []string{"/lib/a.mkv", "/lib/b.mkv"},
	})
	respond(w, ripcycle.AcceptTitle{Rip: 1}, nil, err)

	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409", w.Code)
	}
	var body struct {
		Collision []string `json:"collision"`
		Message   string   `json:"message"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("body is not JSON: %v (%s)", err, w.Body.String())
	}
	if len(body.Collision) != 2 || body.Collision[0] != "/lib/a.mkv" {
		t.Errorf("collision paths = %v, want the two held paths", body.Collision)
	}
	if body.Message != "Destination file already exists — override?" {
		t.Errorf("message = %q, want the unified collision question", body.Message)
	}
}

// TestRespondSuccessBodies pins each command's success body at the seam;
// app.js reads these shapes verbatim.
func TestRespondSuccessBodies(t *testing.T) {
	result := &move.MoveResult{Source: "/tmp/x", Destination: "/lib/x", MainFile: "x.mkv"}
	cases := []struct {
		name     string
		cmd      ripcycle.Command
		rep      ripcycle.Reply
		wantCode int
		want     map[string]any
	}{
		{"start rip", ripcycle.StartRip{DrivePath: "/dev/sr0"}, ripcycle.Started{Rip: 7}, 200,
			map[string]any{"rip_id": float64(7)}},
		{"cancel rip", ripcycle.CancelRip{Rip: 7}, ripcycle.Done{}, 200,
			map[string]any{"status": "cancelled"}},
		{"eject", ripcycle.Eject{DrivePath: "/dev/sr0"}, ripcycle.Done{}, 200,
			map[string]any{"status": "ok"}},
		{"retract", ripcycle.Retract{DrivePath: "/dev/sr0"}, ripcycle.Done{}, 200,
			map[string]any{"status": "ok"}},
		{"set name", ripcycle.SetName{DrivePath: "/dev/sr0", CanonicalName: "Foo", Provider: "tmdb", ExtID: "1"}, ripcycle.Accepted{Title: "Foo"}, 200,
			map[string]any{"status": "ok", "canonical_name": "Foo"}},
		{"drive accept", ripcycle.AcceptDrive{DrivePath: "/dev/sr0"}, ripcycle.Accepted{Title: "Foo"}, 200,
			map[string]any{"status": "accepted", "title": "Foo"}},
		{"drive undo accept", ripcycle.UndoDriveAccept{DrivePath: "/dev/sr0"}, ripcycle.Done{}, 200,
			map[string]any{"status": "ok", "message": "Accept cancelled"}},
		{"accept queued", ripcycle.Accept{Rip: 7}, ripcycle.Queued{Updated: false}, 202,
			map[string]any{"status": "queued", "message": "Accept queued, will execute when rip completes"}},
		{"accept queue updated", ripcycle.Accept{Rip: 7}, ripcycle.Queued{Updated: true}, 202,
			map[string]any{"status": "queued", "message": "Accept updated, will execute when rip completes"}},
		{"accept moved", ripcycle.Accept{Rip: 7}, ripcycle.Moved{Result: result}, 200, nil},
		{"accept title", ripcycle.AcceptTitle{Rip: 7}, ripcycle.MovedTitle{Dest: "/lib/x"}, 200,
			map[string]any{"status": "ok", "destination": "/lib/x"}},
		{"undo accept", ripcycle.UndoAccept{Rip: 7}, ripcycle.Done{}, 200,
			map[string]any{"status": "ok", "message": "Accept cancelled, rip will continue"}},
		{"resolve declined", ripcycle.ResolveCollision{Rip: 7, Override: false}, ripcycle.Declined{}, 200,
			map[string]any{"status": "declined", "message": "Accept dropped, files untouched"}},
		{"resolve moved", ripcycle.ResolveCollision{Rip: 7, Override: true}, ripcycle.Moved{Result: result}, 200, nil},
		{"cancel transfer", ripcycle.CancelTransfer{Rip: 7}, ripcycle.Done{}, 202,
			map[string]any{"status": "canceling", "message": "Transfer cancel requested"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			respond(w, tc.cmd, tc.rep, nil)
			if w.Code != tc.wantCode {
				t.Errorf("status = %d, want %d", w.Code, tc.wantCode)
			}
			if tc.want == nil {
				return // raw result / collided bodies checked elsewhere
			}
			var got map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
				t.Fatalf("body is not JSON: %v (%s)", err, w.Body.String())
			}
			for k, v := range tc.want {
				if got[k] != v {
					t.Errorf("body[%q] = %v, want %v (full: %s)", k, got[k], v, w.Body.String())
				}
			}
		})
	}
}

// TestRespondAcceptCollisionBody pins the whole-rip accept crossing the one
// collision body (ADR-0009): the collision arrives as an error, classify
// folds it to KindCollision, and respondError renders the same
// 409 + {collision, message} shape the per-title path already used.
func TestRespondAcceptCollisionBody(t *testing.T) {
	w := httptest.NewRecorder()
	err := fmt.Errorf("move: %w", &ripcycle.Error{
		Kind:  ripcycle.KindCollision,
		Err:   errors.New("destination file(s) already exist"),
		Paths: []string{"/lib/x"},
	})
	respond(w, ripcycle.Accept{Rip: 7}, nil, err)

	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409", w.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("body is not JSON: %v (%s)", err, w.Body.String())
	}
	paths, ok := body["collision"].([]any)
	if !ok || len(paths) != 1 || paths[0] != "/lib/x" {
		t.Errorf("collision = %v, want [/lib/x]", body["collision"])
	}
	msg, _ := body["message"].(string)
	if msg != "Destination file already exists — override?" {
		t.Errorf("message = %q, want the unified collision question", msg)
	}
}
