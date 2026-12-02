package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// per user: 5 messages a second sustained, bursts of 10
var chatLimiter = newIPLimiter(200*time.Millisecond, 10)

// a base64 image of MaxImageBytes plus caption and JSON overhead
const maxMessageBody = MaxImageBytes*4/3 + 64<<10

// NOTE. handleMessages serves
//
//	GET  /api/rooms/{roomID}/messages?before=<id>&limit=<n>  history, oldest first
//	POST /api/rooms/{roomID}/messages                        send one
//
// POST bodies, by kind:
//
//	{"kind":"chat",    "text":"..."}
//	{"kind":"private", "to":"<username>", "text":"..."}
//	{"kind":"image",   "image":"<base64 JPEG/PNG/GIF/WebP>", "text":"<optional caption>"}
//	{"kind":"gif",     "gif":{"url":"https://static.klipy.com/...","width":220,"height":180}}
//	{"kind":"roll",    "notation":"3d6+2"}
func handleMessages(w http.ResponseWriter, r *http.Request, roomID string) {
	username, ok := authenticate(r)
	if !ok { writeError(w, http.StatusUnauthorized, "invalid or missing session"); return }
	isMember, err := store.IsMember(roomID, username)
	if err != nil { writeError(w, http.StatusInternalServerError, "internal error"); return }
	if !isMember { writeError(w, http.StatusForbidden, "not a member of this room"); return }

	switch r.Method {
	case http.MethodGet:
		q := r.URL.Query()
		before, _ := strconv.ParseUint(q.Get("before"), 10, 64)
		limit, _ := strconv.Atoi(q.Get("limit"))
		if limit <= 0 || limit > MaxMessagePage { limit = 50 }
		msgs, hasMore, err := store.MessagesBefore(roomID, username, before, limit)
		if err != nil { writeError(w, http.StatusInternalServerError, "failed to load messages"); return }
		writeJSON(w, http.StatusOK, map[string]any{"messages": msgs, "hasMore": hasMore})

	case http.MethodPost:
		if !chatLimiter.getLimiter(username).Allow() { writeError(w, http.StatusTooManyRequests, "slow down"); return }
		r.Body = http.MaxBytesReader(w, r.Body, maxMessageBody)
		var req struct {
			Kind     string
			Text     string
			To       string
			Image    string
			Gif      GifMedia
			Notation string
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			var tooBig *http.MaxBytesError
			if errors.As(err, &tooBig) { writeError(w, http.StatusRequestEntityTooLarge, "message too large"); return }
			writeError(w, http.StatusBadRequest, "invalid request body")
			return
		}
		text := strings.TrimSpace(req.Text)
		if utf8.RuneCountInString(text) > MaxMessageRunes {
			writeError(w, http.StatusBadRequest, "message is too long (max "+strconv.Itoa(MaxMessageRunes)+" characters)")
			return
		}

		var msg ChatMessage
		switch req.Kind {
		case "chat":
			if text == "" { writeError(w, http.StatusBadRequest, "message is empty"); return }
			msg, err = postMessage(roomID, username, "chat", "", messagePayload{Text: text}, nil, "")

		case "private":
			if text == "" { writeError(w, http.StatusBadRequest, "message is empty"); return }
			to, lookupErr := store.MemberNamed(roomID, strings.TrimSpace(req.To))
			if errors.Is(lookupErr, ErrUserNotFound) { writeError(w, http.StatusNotFound, "no such member in this room: "+req.To); return }
			if lookupErr != nil { writeError(w, http.StatusInternalServerError, "internal error"); return }
			if to == username { writeError(w, http.StatusBadRequest, "you can't send a private message to yourself"); return }
			msg, err = postMessage(roomID, username, "private", to, messagePayload{Text: text}, nil, "")

		case "image":
			data, decodeErr := base64.StdEncoding.DecodeString(req.Image)
			if decodeErr != nil || len(data) == 0 { writeError(w, http.StatusBadRequest, "image must be base64"); return }
			if len(data) > MaxImageBytes { writeError(w, http.StatusRequestEntityTooLarge, "image is too large"); return }
			mime := sniffImage(data)
			if mime == "" { writeError(w, http.StatusBadRequest, "only JPEG, PNG, GIF and WebP images are accepted"); return }
			msg, err = postMessage(roomID, username, "image", "", messagePayload{Text: text}, data, mime)

		case "gif":
			g := req.Gif
			if !isGifURL(g.URL) || len(g.URL) > 1024 { writeError(w, http.StatusBadRequest, "not a KLIPY GIF link"); return }
			if g.Width < 1 || g.Height < 1 || g.Width > 4096 || g.Height > 4096 { writeError(w, http.StatusBadRequest, "bad GIF size"); return }
			msg, err = postMessage(roomID, username, "gif", "", messagePayload{Gif: &GifMedia{g.URL, g.Width, g.Height}}, nil, "")

		case "roll":
			var saved bool
			var rollErr error
			msg, saved, rollErr = performRoll(roomID, username, strings.TrimSpace(req.Notation))
			if rollErr != nil { writeError(w, http.StatusBadRequest, "bad roll: "+rollErr.Error()); return }
			if !saved { err = errors.New("roll not saved") }

		default:
			writeError(w, http.StatusBadRequest, "unknown message kind")
			return
		}
		if err != nil {
			log.Println("posting message:", err)
			writeError(w, http.StatusInternalServerError, "failed to save message")
			return
		}
		writeJSON(w, http.StatusCreated, msg)

	default:
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// NOTE. handleMessageImage serves GET /api/rooms/{roomID}/messages/{id}/image.
func handleMessageImage(w http.ResponseWriter, r *http.Request, roomID, rawID string) {
	if r.Method != http.MethodGet { writeError(w, http.StatusMethodNotAllowed, "method not allowed"); return }
	username, ok := authenticate(r)
	if !ok { writeError(w, http.StatusUnauthorized, "invalid or missing session"); return }
	id, err := strconv.ParseUint(rawID, 10, 64)
	if err != nil { writeError(w, http.StatusNotFound, "not found"); return }
	isMember, err := store.IsMember(roomID, username)
	if err != nil { writeError(w, http.StatusInternalServerError, "internal error"); return }
	if !isMember { writeError(w, http.StatusForbidden, "not a member of this room"); return }
	data, mime, err := store.MessageImage(roomID, username, id)
	if errors.Is(err, ErrMessageNotFound) { writeError(w, http.StatusNotFound, "not found"); return }
	if err != nil {
		log.Println("loading image:", err)
		writeError(w, http.StatusInternalServerError, "failed to load image")
		return
	}
	h := w.Header()
	h.Set("Content-Type", mime)
	h.Set("X-Content-Type-Options", "nosniff")
	// images never change once posted; only this browser should keep them
	h.Set("Cache-Control", "private, max-age=31536000, immutable")
	w.Write(data)
}

// sniffImage returns the MIME type of a JPEG, PNG, GIF or WebP, else "".
func sniffImage(b []byte) string {
	switch {
	case len(b) >= 3 && b[0] == 0xff && b[1] == 0xd8 && b[2] == 0xff:
		return "image/jpeg"
	case len(b) >= 8 && string(b[:8]) == "\x89PNG\r\n\x1a\n":
		return "image/png"
	case len(b) >= 4 && string(b[:4]) == "GIF8":
		return "image/gif"
	case len(b) >= 12 && string(b[:4]) == "RIFF" && string(b[8:12]) == "WEBP":
		return "image/webp"
	}
	return ""
}
