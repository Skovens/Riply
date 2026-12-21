package api

import (
	"errors"
	"net/http"
	"strconv"

	"riply/internal/ripcycle"
)

// respond answers one Apply outcome at the HTTP seam: the whole
// (Command, Reply, error) → response mapping lives here (ADR-0006), so a
// handler's job is decode → Apply → respond. Handlers keep only the
// pre-Apply request-shape work: path parsing, body decoding, req.Validate,
// resolveDrive.
//
// The error vocabulary is ripcycle's closed taxonomy (ADR-0007): Apply
// classifies, respond maps Kind → status. The success body is per command
// because Reply variants are shared across commands (Moved by Accept/
// AcceptTitle/ResolveCollision, Done by cancel/undo/eject/cancel-transfer)
// and the frontend contract pins their shapes.
func respond(w http.ResponseWriter, cmd ripcycle.Command, rep ripcycle.Reply, err error) {
	if err != nil {
		respondError(w, err)
		return
	}
	respondReply(w, cmd, rep)
}

// respondError maps one classified Apply error to its HTTP response: 404
// for unknown rip/title, 400 for naming-suggestion gaps and for a command
// whose own validation refused the request (ADR-0009), 409 for state
// conflicts, the 409 + {collision, message} body for a refused move (the
// frontend's Override question — the one collision body, for both accept
// verbs), 503 when MakeMKV is unavailable (classified at the Apply seam),
// 507 when a fill limit blocked the move, and 500 for anything
// else (KindInternal, or the unreachable case of an unclassified error
// reaching the mapper).
func respondError(w http.ResponseWriter, err error) {
	var te *ripcycle.Error
	if !errors.As(err, &te) {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	switch te.Kind {
	case ripcycle.KindNotFound:
		http.Error(w, err.Error(), http.StatusNotFound)

	case ripcycle.KindConflict:
		http.Error(w, err.Error(), http.StatusConflict)

	case ripcycle.KindNoSuggestion:
		http.Error(w, err.Error(), http.StatusBadRequest)

	case ripcycle.KindBadRequest:
		// The command's own validation refused the request (validated at
		// the Apply seam, ADR-0009).
		http.Error(w, err.Error(), http.StatusBadRequest)

	case ripcycle.KindCollision:
		// Nothing moved; the frontend asks whether to override.
		w.WriteHeader(http.StatusConflict)
		writeJSON(w, map[string]any{
			"collision": te.Paths,
			"message":   "Destination file already exists — override?",
		})

	case ripcycle.KindFillLimit:
		http.Error(w, err.Error(), http.StatusInsufficientStorage)

	case ripcycle.KindUnavailable:
		http.Error(w, err.Error(), http.StatusServiceUnavailable)

	default:
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

// respondReply renders the success body for the command that was applied.
// Bodies are byte-compatible with the pre-mapper handlers: the frontend
// reads {status}, {rip_id}, {destination}, {canonical_name} and the raw
// MoveResult; {collision} lives on the error side, in respondError's one
// collision body.
func respondReply(w http.ResponseWriter, cmd ripcycle.Command, rep ripcycle.Reply) {
	switch cmd := cmd.(type) {
	case ripcycle.StartRip:
		writeJSON(w, map[string]int{"rip_id": rep.(ripcycle.Started).Rip})

	case ripcycle.CancelRip:
		writeJSON(w, map[string]string{"status": "cancelled"})

	case ripcycle.Eject:
		writeJSON(w, map[string]string{"status": "ok"})

	case ripcycle.Retract:
		writeJSON(w, map[string]string{"status": "ok"})

	case ripcycle.SetName:
		writeJSON(w, map[string]string{"status": "ok", "canonical_name": rep.(ripcycle.Accepted).Title})

	case ripcycle.AcceptDrive:
		writeJSON(w, map[string]string{"status": "accepted", "title": rep.(ripcycle.Accepted).Title})

	case ripcycle.UndoDriveAccept:
		writeJSON(w, map[string]string{"status": "ok", "message": "Accept cancelled"})

	case ripcycle.Accept:
		// A refused move no longer reaches the success side: the collision
		// error crosses classify and respondError renders the one 409 +
		// {collision, message} body (ADR-0009).
		switch rep := rep.(type) {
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
		writeJSON(w, map[string]string{"status": "ok", "destination": rep.(ripcycle.MovedTitle).Dest})

	case ripcycle.UndoAccept:
		writeJSON(w, map[string]string{"status": "ok", "message": "Accept cancelled, rip will continue"})

	case ripcycle.ResolveCollision:
		// The declined override is its own arm (ADR-0017), not a nil inside
		// Moved — no runtime nil check on the reply.
		switch rep := rep.(type) {
		case ripcycle.Declined:
			writeJSON(w, map[string]string{"status": "declined", "message": "Accept dropped, files untouched"})
		case ripcycle.Moved:
			writeJSON(w, rep.Result)
		}

	case ripcycle.DisarmRip:
		writeJSON(w, map[string]string{"status": "ok", "message": "Auto-rip aborted"})

	case ripcycle.EstimateDrive:
		// The scan runs in a background goroutine; the command answers
		// immediately, so the reply is a plain ok (contract: any 2xx).
		writeJSON(w, map[string]string{"status": "ok", "message": "Episode estimate started"})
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
