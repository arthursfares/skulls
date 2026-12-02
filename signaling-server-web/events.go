package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Room event streams (server-sent events) for room members, in the call or not:
//
//   - GET /api/rooms/{roomID}/events?token=...[&after=<message id>]
//     "presence" events (who's in the call), "message" events (room chat),
//     "reaction" events (a message's emoji reactions changed: the full list) and
//     "ended" (the room was deleted: the stream closes, and reconnecting fails).
//   - GET /api/rooms/{roomID}/presence?token=...
//     the older presence-only stream: unnamed events, each the JSON []PeerInfo.
//
// The token is a query param because EventSource can't set headers (same as /ws).

// roomSub is one open stream.
type roomSub struct {
	username string
	poke     chan struct{}    // presence changed; pokes coalesce
	msgs     chan ChatMessage // new messages, in id order
	reacts   chan ReactionEvent // reaction changes, in order
	lagged   chan struct{}    // closed if msgs overflowed: the stream ends and the client catches up on reconnect
	lagOnce  sync.Once
	ended    chan struct{}    // closed when the room is deleted
	endOnce  sync.Once
}

var hub = struct {
	mu   sync.Mutex
	subs map[string]map[*roomSub]struct{} // roomID -> subscribers
}{subs: make(map[string]map[*roomSub]struct{})}

func subscribeRoom(roomID, username string) *roomSub {
	sub := &roomSub{
		username: username,
		poke:     make(chan struct{}, 1),
		msgs:     make(chan ChatMessage, 64),
		reacts:   make(chan ReactionEvent, 64),
		lagged:   make(chan struct{}),
		ended:    make(chan struct{}),
	}
	hub.mu.Lock()
	defer hub.mu.Unlock()
	if hub.subs[roomID] == nil { hub.subs[roomID] = make(map[*roomSub]struct{}) }
	hub.subs[roomID][sub] = struct{}{}
	return sub
}

func unsubscribeRoom(roomID string, sub *roomSub) {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	delete(hub.subs[roomID], sub)
	if len(hub.subs[roomID]) == 0 { delete(hub.subs, roomID) }
}

// NOTE. notifyPresence pokes every watcher of roomID. Pokes coalesce: a
// subscriber that already has one pending just re-reads the latest list once.
func notifyPresence(roomID string) {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	for sub := range hub.subs[roomID] {
		select {
		case sub.poke <- struct{}{}:
		default:
		}
	}
}

// NOTE. endStreams tells every watcher of roomID that it's gone.
func endStreams(roomID string) {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	for sub := range hub.subs[roomID] {
		sub.endOnce.Do(func() { close(sub.ended) })
	}
}

// NOTE. publishMessage pushes msg to every watcher of roomID allowed to see
// it. Never blocks: a subscriber too far behind is cut off instead, and
// catches up from history when its EventSource reconnects.
func publishMessage(roomID string, msg ChatMessage) {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	for sub := range hub.subs[roomID] {
		if msg.Kind == "private" && sub.username != msg.Author && sub.username != msg.To { continue }
		select {
		case sub.msgs <- msg:
		default:
			sub.lagOnce.Do(func() { close(sub.lagged) })
		}
	}
}

// NOTE. publishReaction pushes a message's new reaction list to every
// watcher of roomID allowed to see the message, cut off like publishMessage
// when too far behind.
func publishReaction(roomID string, msg dbMessage, ev ReactionEvent) {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	for sub := range hub.subs[roomID] {
		if msg.Kind == "private" && sub.username != msg.Author && sub.username != msg.Recipient { continue }
		select {
		case sub.reacts <- ev:
		default:
			sub.lagOnce.Do(func() { close(sub.lagged) })
		}
	}
}

// openStream checks the token and room membership, then starts an event
// stream response. ok is false if it already wrote an error.
func openStream(w http.ResponseWriter, r *http.Request, suffix string) (username, roomID string, flusher http.Flusher, ok bool) {
	if r.Method != http.MethodGet { writeError(w, http.StatusMethodNotAllowed, "method not allowed"); return }
	username, authed := store.LookupSession(r.URL.Query().Get("token"))
	if !authed { writeError(w, http.StatusUnauthorized, "invalid or missing session"); return }
	path := strings.TrimPrefix(r.URL.Path, "/api/rooms/")
	roomID = strings.TrimSuffix(path, suffix)
	if roomID == "" || roomID == path || strings.Contains(roomID, "/") { writeError(w, http.StatusNotFound, "not found"); return }
	isMember, err := store.IsMember(roomID, username)
	if err != nil { writeError(w, http.StatusInternalServerError, "internal error"); return }
	if !isMember { writeError(w, http.StatusForbidden, "not a member of this room"); return }
	flusher, canFlush := w.(http.Flusher)
	if !canFlush { writeError(w, http.StatusInternalServerError, "streaming unsupported"); return }

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache, no-transform")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	return username, roomID, flusher, true
}

// NOTE. handleEvents serves GET /api/rooms/{roomID}/events. It starts with a
// "presence" event, then replays the messages after the given id: the
// Last-Event-ID header when EventSource reconnects on its own, else the
// "after" query param. Without either, only new messages are sent.
func handleEvents(w http.ResponseWriter, r *http.Request) {
	username, roomID, flusher, ok := openStream(w, r, "/events")
	if !ok { return }
	// subscribe before reading history, so nothing falls between the two
	sub := subscribeRoom(roomID, username)
	defer unsubscribeRoom(roomID, sub)

	write := func(format string, args ...any) bool {
		if _, err := fmt.Fprintf(w, format, args...); err != nil { return false }
		flusher.Flush()
		return true
	}
	sendPresence := func() bool {
		b, _ := json.Marshal(callParticipants(roomID))
		return write("event: presence\ndata: %s\n\n", b)
	}
	var lastSent uint64
	sendMessage := func(m ChatMessage) bool {
		if m.ID <= lastSent { return true } // already replayed
		lastSent = m.ID
		b, _ := json.Marshal(m)
		return write("id: %d\nevent: message\ndata: %s\n\n", m.ID, b)
	}

	if !sendPresence() { return }
	after := r.Header.Get("Last-Event-ID")
	if after == "" { after = r.URL.Query().Get("after") }
	if id, err := strconv.ParseUint(after, 10, 64); err == nil {
		lastSent = id
		for {
			batch, err := store.MessagesAfter(roomID, username, lastSent, MaxMessagePage)
			if err != nil { return }
			for _, m := range batch {
				if !sendMessage(m) { return }
			}
			if len(batch) < MaxMessagePage { break }
		}
	}

	// keep idle proxies from closing the stream
	ping := time.NewTicker(25 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-sub.lagged:
			return
		case <-sub.ended:
			write("event: ended\ndata: {}\n\n")
			return
		case <-sub.poke:
			if !sendPresence() { return }
		case m := <-sub.msgs:
			if !sendMessage(m) { return }
		case ev := <-sub.reacts:
			// no id: Last-Event-ID keeps tracking messages only
			b, _ := json.Marshal(ev)
			if !write("event: reaction\ndata: %s\n\n", b) { return }
		case <-ping.C:
			if !write(": ping\n\n") { return }
		}
	}
}

// NOTE. handlePresence serves GET /api/rooms/{roomID}/presence. Each "data:"
// line is the full JSON []PeerInfo.
func handlePresence(w http.ResponseWriter, r *http.Request) {
	username, roomID, flusher, ok := openStream(w, r, "/presence")
	if !ok { return }
	sub := subscribeRoom(roomID, username)
	defer unsubscribeRoom(roomID, sub)

	send := func() bool {
		b, _ := json.Marshal(callParticipants(roomID))
		if _, err := fmt.Fprintf(w, "data: %s\n\n", b); err != nil { return false }
		flusher.Flush()
		return true
	}
	if !send() { return }
	ping := time.NewTicker(25 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-sub.ended:
			return
		case <-sub.poke:
			if !send() { return }
		case <-sub.msgs: // presence only: discard
		case <-sub.reacts:
		case <-ping.C:
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil { return }
			flusher.Flush()
		}
	}
}
