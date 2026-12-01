package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
)

// per user: a DM request every 6 seconds, bursts of 5
var directLimiter = newIPLimiter(6*time.Second, 5)

// NOTE. handleDirects serves the direct-message actions. Every body is JSON;
// `username` is the other person.
//
//	POST /api/directs          {username}  ask for a DM (or reopen / accept one)
//	                                        -> {"status":"open","room":{id,with}} or {"status":"pending"}
//	POST /api/directs/accept   {username}  accept their request  -> {id,with}
//	POST /api/directs/decline  {username}  decline it (they aren't told)
//	POST /api/directs/cancel   {username}  withdraw our request
//	POST /api/directs/close    {roomId}    hide a DM for us only
func handleDirects(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost { writeError(w, http.StatusMethodNotAllowed, "method not allowed"); return }
	username, ok := authenticate(r)
	if !ok { writeError(w, http.StatusUnauthorized, "invalid or missing session"); return }
	var req struct {
		Username string
		RoomID   string
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil { writeError(w, http.StatusBadRequest, "invalid request body"); return }
	other := strings.TrimSpace(req.Username)
	action := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/api/directs"), "/")
	if action != "close" && other == "" { writeError(w, http.StatusBadRequest, "username is required"); return }

	switch action {
	case "":
		if !directLimiter.getLimiter(username).Allow() { writeError(w, http.StatusTooManyRequests, "slow down"); return }
		room, err := store.RequestDirect(username, other)
		if err != nil { writeDirectError(w, err); return }
		if room == nil { writeJSON(w, http.StatusOK, map[string]string{"status": "pending"}); return }
		writeJSON(w, http.StatusOK, map[string]any{"status": "open", "room": room})
	case "accept":
		room, err := store.AcceptDirect(username, other)
		if err != nil { writeDirectError(w, err); return }
		writeJSON(w, http.StatusOK, room)
	case "decline":
		if err := store.DropDirectRequest(other, username); err != nil { writeDirectError(w, err); return }
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	case "cancel":
		if err := store.DropDirectRequest(username, other); err != nil { writeDirectError(w, err); return }
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	case "close":
		if err := store.HideDirect(req.RoomID, username); err != nil { writeDirectError(w, err); return }
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	default:
		writeError(w, http.StatusNotFound, "not found")
	}
}

func writeDirectError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrUserNotFound), errors.Is(err, ErrNoSuchRequest), errors.Is(err, ErrRoomNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, ErrDirectSelf):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, ErrTooManyPending):
		writeError(w, http.StatusTooManyRequests, err.Error())
	default:
		writeError(w, http.StatusInternalServerError, "internal error")
	}
}
