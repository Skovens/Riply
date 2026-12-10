package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"riply/internal/accept"
	"riply/internal/move"
	"riply/internal/naming"
	"riply/internal/ripcycle"
	"riply/internal/ripressession"
)

// TestRespondErrorTaxonomy pins the one error→status mapping (ADR-0006):
// every seam sentinel answers its status wrapped and unwrapped, and the
// two former blanket-409 handlers' drift is dead — an internal failure
// answers 500, never a state conflict.
func TestRespondErrorTaxonomy(t *testing.T) {
	wrap := func(err error) error { return fmt.Errorf("context: %w", err) }
	cases := []struct {
		name string
		err  error
		want int
	}{
		{"cycle not found", ripcycle.ErrNotFound, http.StatusNotFound},
		{"title index out of range", ripressession.ErrTitleIndex, http.StatusNotFound},
		{"title not found", ripressession.ErrTitleNotFound, http.StatusNotFound},
		{"no disc ready", ripcycle.ErrNoDiscReady, http.StatusConflict},
		{"rip active", ripcycle.ErrRipActive, http.StatusConflict},
		{"rip not active", ripcycle.ErrRipNotActive, http.StatusConflict},
		{"shutting down", ripcycle.ErrShuttingDown, http.StatusConflict},
		{"already accepted", accept.ErrAlreadyAccepted, http.StatusConflict},
		{"rip failed", accept.ErrRipFailed, http.StatusConflict},
		{"no collision held", accept.ErrNoCollision, http.StatusConflict},
		{"no queued accept", accept.ErrNoQueuedAccept, http.StatusConflict},
		{"transfer canceled", move.ErrCanceled, http.StatusConflict},
		{"no drive suggestion", ripcycle.ErrNoSuggestion, http.StatusBadRequest},
		{"no naming suggestion", accept.ErrNoNamingSuggestion, http.StatusBadRequest},
		{"fill limit", accept.FillLimitError{Err: errors.New("disk full")}, http.StatusInsufficientStorage},
		{"internal failure", errors.New("boom"), http.StatusInternalServerError},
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
// frontend's isCollisionErr branches on.
func TestRespondCollisionBody(t *testing.T) {
	w := httptest.NewRecorder()
	err := fmt.Errorf("move: %w", move.CollisionError{Paths: []string{"/lib/a.mkv", "/lib/b.mkv"}})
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
	if body.Message == "" {
		t.Error("collision message missing")
	}
}

// TestRespondSuccessBodies pins each command's success body at the seam;
// app.js reads these shapes verbatim.
func TestRespondSuccessBodies(t *testing.T) {
	result := &move.MoveResult{Source: "/tmp/x", Destination: "/lib/x", MainFile: "x.mkv", Success: true}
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
		{"set name", ripcycle.SetName{DrivePath: "/dev/sr0", Match: naming.Result{Title: "Foo"}}, ripcycle.Done{}, 200,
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
		{"accept collided", ripcycle.Accept{Rip: 7}, ripcycle.Collided{Paths: []string{"/lib/x"}}, 409, nil},
		{"accept title", ripcycle.AcceptTitle{Rip: 7}, ripcycle.Moved{Dest: "/lib/x"}, 200,
			map[string]any{"status": "ok", "destination": "/lib/x"}},
		{"undo accept", ripcycle.UndoAccept{Rip: 7}, ripcycle.Done{}, 200,
			map[string]any{"status": "ok", "message": "Accept cancelled, rip will continue"}},
		{"resolve declined", ripcycle.ResolveCollision{Rip: 7, Override: false}, ripcycle.Moved{Result: nil}, 200,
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

// TestRespondAcceptCollidedBody pins the plural Accept collision message —
// distinct from the singular one the error path renders for AcceptTitle.
func TestRespondAcceptCollidedBody(t *testing.T) {
	w := httptest.NewRecorder()
	respond(w, ripcycle.Accept{Rip: 7}, ripcycle.Collided{Paths: []string{"/lib/x"}}, nil)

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
	if msg != "Destination file(s) already exist — override?" {
		t.Errorf("message = %q, want the Accept collision question", msg)
	}
}
