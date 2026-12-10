package api

import (
	"errors"
	"net/http"
	"strconv"

	"riply/internal/accept"
	"riply/internal/move"
	"riply/internal/ripcycle"
	"riply/internal/ripressession"
)

// respond answers one Apply outcome at the HTTP seam: the whole
// (Command, Reply, error) → response mapping lives here (ADR-0006), so a
// handler's job is decode → Apply → respond. Handlers keep only the
// pre-Apply request-shape work: path parsing, body decoding, req.Validate,
// resolveDrive, the MakeMKV 503 precheck.
//
// The error mapping is command-independent: one switch over the sentinels
// the ripcycle/accept/move/ripressession seams return, defaulting to 500
// for anything unmapped (the two former blanket-409 handlers answered 409
// for internal failures; that drift is now impossible). The success body
// is per command because Reply variants are shared across commands
// (Moved by Accept/AcceptTitle/ResolveCollision, Done by cancel/undo/
// eject/cancel-transfer) and the frontend contract pins their shapes.
func respond(w http.ResponseWriter, cmd ripcycle.Command, rep ripcycle.Reply, err error) {
	if err != nil {
		respondError(w, err)
		return
	}
	respondReply(w, cmd, rep)
}

// respondError maps one Apply error to its HTTP response: 404 for unknown
// rip/title, 400 for naming-suggestion gaps, 409 for state conflicts, the
// 409 + {collision, message} body for a refused move (the frontend's
// Override question), 507 when a fill limit blocked the move, and 500 for
// anything else. Wrapping is irrelevant: sentinels are matched with
// errors.Is, the typed payloads with errors.As.
func respondError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ripcycle.ErrNotFound),
		errors.Is(err, ripressession.ErrTitleIndex),
		errors.Is(err, ripressession.ErrTitleNotFound):
		http.Error(w, err.Error(), http.StatusNotFound)

	case errors.Is(err, ripcycle.ErrNoDiscReady),
		errors.Is(err, ripcycle.ErrRipActive),
		errors.Is(err, ripcycle.ErrRipNotActive),
		errors.Is(err, ripcycle.ErrShuttingDown),
		errors.Is(err, accept.ErrAlreadyAccepted),
		errors.Is(err, accept.ErrRipFailed),
		errors.Is(err, accept.ErrNoCollision),
		errors.Is(err, accept.ErrNoQueuedAccept),
		errors.Is(err, accept.ErrQuestionPending),
		errors.Is(err, move.ErrCanceled):
		http.Error(w, err.Error(), http.StatusConflict)

	case errors.Is(err, ripcycle.ErrNoSuggestion),
		errors.Is(err, accept.ErrNoNamingSuggestion):
		http.Error(w, err.Error(), http.StatusBadRequest)

	default:
		var ce move.CollisionError
		if errors.As(err, &ce) {
			// Nothing moved; the frontend asks whether to override.
			w.WriteHeader(http.StatusConflict)
			writeJSON(w, map[string]any{
				"collision": ce.Paths,
				"message":   "Destination file already exists — override?",
			})
			return
		}
		var fle accept.FillLimitError
		if errors.As(err, &fle) {
			http.Error(w, err.Error(), http.StatusInsufficientStorage)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

// respondReply renders the success body for the command that was applied.
// Bodies are byte-compatible with the pre-mapper handlers: app.js reads
// {status}, {rip_id}, {destination}, {canonical_name}, {collision} and the
// raw MoveResult without any status-code branching beyond the 409-with-
// collision contract above.
func respondReply(w http.ResponseWriter, cmd ripcycle.Command, rep ripcycle.Reply) {
	switch cmd := cmd.(type) {
	case ripcycle.StartRip:
		writeJSON(w, map[string]int{"rip_id": rep.(ripcycle.Started).Rip})

	case ripcycle.CancelRip:
		writeJSON(w, map[string]string{"status": "cancelled"})

	case ripcycle.Eject:
		writeJSON(w, map[string]string{"status": "ok"})

	case ripcycle.SetName:
		writeJSON(w, map[string]string{"status": "ok", "canonical_name": cmd.Match.Title})

	case ripcycle.AcceptDrive:
		writeJSON(w, map[string]string{"status": "accepted", "title": rep.(ripcycle.Accepted).Title})

	case ripcycle.UndoDriveAccept:
		writeJSON(w, map[string]string{"status": "ok", "message": "Accept cancelled"})

	case ripcycle.Accept:
		switch rep := rep.(type) {
		case ripcycle.Collided:
			// The rip row now holds the Override question; the frontend
			// re-renders it from the session's collision field.
			w.WriteHeader(http.StatusConflict)
			writeJSON(w, map[string]any{
				"collision": rep.Paths,
				"message":   "Destination file(s) already exist — override?",
			})
		case ripcycle.Queued:
			w.WriteHeader(http.StatusAccepted)
			msg := "Accept queued, will execute when rip completes"
			if rep.Updated {
				msg = "Accept updated, will execute when rip completes"
			}
			writeJSON(w, map[string]string{"status": "queued", "message": msg})
		case ripcycle.Moved:
			writeJSON(w, rep.Result)
		}

	case ripcycle.AcceptTitle:
		writeJSON(w, map[string]string{"status": "ok", "destination": rep.(ripcycle.Moved).Dest})

	case ripcycle.UndoAccept:
		writeJSON(w, map[string]string{"status": "ok", "message": "Accept cancelled, rip will continue"})

	case ripcycle.ResolveCollision:
		// result == nil: the Override was declined; nothing moved.
		result := rep.(ripcycle.Moved).Result
		if result == nil {
			writeJSON(w, map[string]string{"status": "declined", "message": "Accept dropped, files untouched"})
			return
		}
		writeJSON(w, result)

	case ripcycle.CancelTransfer:
		w.WriteHeader(http.StatusAccepted)
		writeJSON(w, map[string]string{"status": "canceling", "message": "Transfer cancel requested"})

	case ripcycle.ToggleDrivePlan:
		// Byte-compatible with the pre-command handlers: one key per
		// toggled field, the bool as a string.
		body := map[string]string{"status": "ok"}
		if cmd.AutoNaming != nil {
			body["auto_naming"] = strconv.FormatBool(*cmd.AutoNaming)
		}
		if cmd.AutoSequence != nil {
			body["auto_sequence"] = strconv.FormatBool(*cmd.AutoSequence)
		}
		if cmd.AutoRip != nil {
			body["autorip"] = strconv.FormatBool(*cmd.AutoRip)
		}
		writeJSON(w, body)
	}
}
