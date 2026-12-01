package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

// presence lets room members who aren't in the call watch who is, pushed as
// server-sent events whenever someone joins or leaves (instead of polling).
var presence = struct {
	mu   sync.Mutex
	subs map[string]map[chan struct{}]struct{} // roomID -> subscribers
}{subs: make(map[string]map[chan struct{}]struct{})}

func subscribePresence(roomID string) chan struct{} {
	ch := make(chan struct{}, 1)
	presence.mu.Lock()
	defer presence.mu.Unlock()
	if presence.subs[roomID] == nil { presence.subs[roomID] = make(map[chan struct{}]struct{}) }
	presence.subs[roomID][ch] = struct{}{}
	return ch
}

func unsubscribePresence(roomID string, ch chan struct{}) {
	presence.mu.Lock()
	defer presence.mu.Unlock()
	delete(presence.subs[roomID], ch)
	if len(presence.subs[roomID]) == 0 { delete(presence.subs, roomID) }
}

// NOTE. notifyPresence pokes every watcher of roomID. Pokes coalesce: a
// subscriber that already has one pending just re-reads the latest list once.
func notifyPresence(roomID string) {
	presence.mu.Lock()
	defer presence.mu.Unlock()
	for ch := range presence.subs[roomID] {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// NOTE. handlePresence serves GET /api/rooms/{roomID}/presence?token=... as an
// event stream. The token is a query param because EventSource can't set
// headers (same as /ws). Each "data:" line is the full JSON []PeerInfo.
func handlePresence(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet { writeError(w, http.StatusMethodNotAllowed, "method not allowed"); return }
	username, ok := store.LookupSession(r.URL.Query().Get("token"))
	if !ok { writeError(w, http.StatusUnauthorized, "invalid or missing session"); return }
	path := strings.TrimPrefix(r.URL.Path, "/api/rooms/")
	roomID := strings.TrimSuffix(path, "/presence")
	if roomID == "" || roomID == path { writeError(w, http.StatusNotFound, "not found"); return }
	isMember, err := store.IsMember(roomID, username)
	if err != nil { writeError(w, http.StatusInternalServerError, "internal error"); return }
	if !isMember { writeError(w, http.StatusForbidden, "not a member of this room"); return }
	flusher, ok := w.(http.Flusher)
	if !ok { writeError(w, http.StatusInternalServerError, "streaming unsupported"); return }

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache, no-transform")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	ch := subscribePresence(roomID)
	defer unsubscribePresence(roomID, ch)
	send := func() bool {
		b, _ := json.Marshal(callParticipants(roomID))
		if _, err := fmt.Fprintf(w, "data: %s\n\n", b); err != nil { return false }
		flusher.Flush()
		return true
	}
	if !send() { return }
	// keep idle proxies from closing the stream
	ping := time.NewTicker(25 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ch:
			if !send() { return }
		case <-ping.C:
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil { return }
			flusher.Flush()
		}
	}
}
