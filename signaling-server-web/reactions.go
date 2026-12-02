package main

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strconv"
	"time"
	"unicode"
	"unicode/utf8"

	"gorm.io/gorm/clause"
)

// Emoji reactions on room chat messages, WhatsApp/Discord style: each person
// can add any number of different emoji to a message, once each. Reactions
// are stored in plaintext (an emoji and who chose it, unlike message bodies),
// are deleted with their message, and are pushed to the room's event stream
// as "reaction" events carrying the message's whole reaction list.

// distinct emoji one message can carry
const MaxReactionsPerMessage = 20

var ErrTooManyReactions = errors.New("too many different reactions on this message")

// dbReaction is one person's emoji on one message.
type dbReaction struct {
	MessageID uint64 `gorm:"primaryKey;column:message_id"`
	Username  string `gorm:"primaryKey"`
	Emoji     string `gorm:"primaryKey"`
	CreatedAt time.Time
}

func (dbReaction) TableName() string { return "message_reactions" }

// Reaction is one emoji on a message and who chose it, earliest first.
type Reaction struct {
	Emoji string   `json:"emoji"`
	Users []string `json:"users"`
}

// ReactionEvent is a message's full reaction list after a change, as answered
// by POST .../reactions and pushed as the "reaction" event.
type ReactionEvent struct {
	MessageID uint64     `json:"messageId"`
	Reactions []Reaction `json:"reactions"`
}

// validEmoji accepts a single emoji, ZWJ sequences, skin tones, flags and
// keycaps included, and rejects text: every rune must be a symbol, mark,
// format character or non-ASCII punctuation (plus 0-9 # * for keycaps), and
// at least one must be a symbol or emoji presentation selector.
func validEmoji(s string) bool {
	if s == "" || len(s) > 64 || utf8.RuneCountInString(s) > 16 { return false }
	symbol := false
	for _, r := range s {
		switch {
		case r < 0x80:
			if !(r >= '0' && r <= '9' || r == '#' || r == '*') { return false }
		// FE0F asks for emoji presentation (‼️), 20E3 is the keycap's enclosing mark (1️⃣)
		case unicode.Is(unicode.So, r) || r == 0xFE0F || r == 0x20E3:
			symbol = true
		case unicode.In(r, unicode.S, unicode.M, unicode.Cf, unicode.P):
		default:
			return false
		}
	}
	return symbol
}

// groupReactions turns rows (ordered by time) into per-emoji lists, emoji in
// the order they were first used.
func groupReactions(rows []dbReaction) map[uint64][]Reaction {
	out := make(map[uint64][]Reaction)
	for _, row := range rows {
		list := out[row.MessageID]
		i := 0
		for i < len(list) && list[i].Emoji != row.Emoji { i++ }
		if i == len(list) { list = append(list, Reaction{Emoji: row.Emoji}) }
		list[i].Users = append(list[i].Users, row.Username)
		out[row.MessageID] = list
	}
	return out
}

func (s *Store) reactionsFor(ids []uint64) (map[uint64][]Reaction, error) {
	if len(ids) == 0 { return nil, nil }
	var rows []dbReaction
	if err := s.db.Where("message_id IN ?", ids).Order("created_at ASC").Find(&rows).Error; err != nil { return nil, err }
	return groupReactions(rows), nil
}

// attachReactions fills in Reactions on a page of messages.
func (s *Store) attachReactions(msgs []ChatMessage) error {
	ids := make([]uint64, len(msgs))
	for i, m := range msgs { ids[i] = m.ID }
	byID, err := s.reactionsFor(ids)
	if err != nil { return err }
	for i := range msgs { msgs[i].Reactions = byID[msgs[i].ID] }
	return nil
}

// NOTE. SetReaction adds (on) or removes viewer's emoji on a message they can
// see, returning the message (for delivery) and its reactions afterwards.
func (s *Store) SetReaction(roomID, viewer string, messageID uint64, emoji string, on bool) (dbMessage, []Reaction, error) {
	var msg dbMessage
	q := visibleTo(s.db.Omit("Image").Where("id = ? AND room_id = ?", messageID, roomID), viewer)
	res := q.Limit(1).Find(&msg)
	if res.Error != nil { return msg, nil, res.Error }
	if res.RowsAffected == 0 { return msg, nil, ErrMessageNotFound }

	if on {
		var present, distinct int64
		if err := s.db.Model(&dbReaction{}).Where("message_id = ? AND emoji = ?", messageID, emoji).Count(&present).Error; err != nil { return msg, nil, err }
		if present == 0 {
			if err := s.db.Model(&dbReaction{}).Where("message_id = ?", messageID).Distinct("emoji").Count(&distinct).Error; err != nil { return msg, nil, err }
			if distinct >= MaxReactionsPerMessage { return msg, nil, ErrTooManyReactions }
		}
		row := dbReaction{MessageID: messageID, Username: viewer, Emoji: emoji, CreatedAt: time.Now().UTC()}
		if err := s.db.Clauses(clause.OnConflict{DoNothing: true}).Create(&row).Error; err != nil { return msg, nil, err }
	} else {
		if err := s.db.Where("message_id = ? AND username = ? AND emoji = ?", messageID, viewer, emoji).Delete(&dbReaction{}).Error; err != nil { return msg, nil, err }
	}
	byID, err := s.reactionsFor([]uint64{messageID})
	if err != nil { return msg, nil, err }
	return msg, byID[messageID], nil
}

// NOTE. handleReactions serves POST /api/rooms/{roomID}/messages/{id}/reactions
// with {"emoji":"👍","on":true} to add a reaction, "on":false to remove it.
func handleReactions(w http.ResponseWriter, r *http.Request, roomID, rawID string) {
	if r.Method != http.MethodPost { writeError(w, http.StatusMethodNotAllowed, "method not allowed"); return }
	username, ok := authenticate(r)
	if !ok { writeError(w, http.StatusUnauthorized, "invalid or missing session"); return }
	id, err := strconv.ParseUint(rawID, 10, 64)
	if err != nil { writeError(w, http.StatusNotFound, "not found"); return }
	isMember, err := store.IsMember(roomID, username)
	if err != nil { writeError(w, http.StatusInternalServerError, "internal error"); return }
	if !isMember { writeError(w, http.StatusForbidden, "not a member of this room"); return }
	if !chatLimiter.getLimiter(username).Allow() { writeError(w, http.StatusTooManyRequests, "slow down"); return }

	r.Body = http.MaxBytesReader(w, r.Body, 1<<10)
	var req struct {
		Emoji string
		On    bool
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil { writeError(w, http.StatusBadRequest, "invalid request body"); return }
	if !validEmoji(req.Emoji) { writeError(w, http.StatusBadRequest, "not an emoji"); return }

	// store and publish together, so events go out in the order changes were made
	publishMu.Lock()
	defer publishMu.Unlock()
	msg, reactions, err := store.SetReaction(roomID, username, id, req.Emoji, req.On)
	switch {
	case errors.Is(err, ErrMessageNotFound):
		writeError(w, http.StatusNotFound, "no such message"); return
	case errors.Is(err, ErrTooManyReactions):
		writeError(w, http.StatusBadRequest, err.Error()); return
	case err != nil:
		log.Println("setting reaction:", err)
		writeError(w, http.StatusInternalServerError, "failed to save reaction"); return
	}
	ev := ReactionEvent{MessageID: id, Reactions: reactions}
	if ev.Reactions == nil { ev.Reactions = []Reaction{} }
	publishReaction(roomID, msg, ev)
	writeJSON(w, http.StatusOK, ev)
}
