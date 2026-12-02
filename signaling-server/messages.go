package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"
)

// Room chat, stored on the server so it works without joining the call and
// keeps its history. Message bodies (text, roll results, image bytes) are
// encrypted at rest (see chatcrypto.go). Who wrote what, when, and to whom
// stays in plaintext, because queries and delivery need it.

const (
	MaxMessageRunes = 4000
	MaxImageBytes   = 4 << 20
	// how many messages one history page or replay batch returns, at most
	MaxMessagePage = 200
)

var ErrMessageNotFound = errors.New("message not found")

// dbMessage is one chat line. Kind is "chat", "private", "image", "gif" or "roll".
type dbMessage struct {
	ID         uint64 `gorm:"primaryKey;autoIncrement"`
	RoomID     string `gorm:"not null;column:room_id"`
	Author     string `gorm:"not null"`
	Recipient  string `gorm:"not null;default:''"` // private messages only
	Kind       string `gorm:"not null"`
	KeyID      string `gorm:"not null;column:key_id"`
	Nonce      []byte `gorm:"not null"`
	Ciphertext []byte `gorm:"not null"` // encrypted JSON messagePayload
	HasImage   bool   `gorm:"not null;default:false"`
	CreatedAt  time.Time
	// only so AutoMigrate emits message_images.message_id ON DELETE CASCADE
	Image *dbMessageImage `gorm:"foreignKey:MessageID;references:ID;constraint:OnDelete:CASCADE"`
	// same, for message_reactions.message_id
	Reactions []dbReaction `gorm:"foreignKey:MessageID;references:ID;constraint:OnDelete:CASCADE"`
}

func (dbMessage) TableName() string { return "messages" }

// dbMessageImage holds an image message's bytes apart from the message, so
// loading history doesn't drag every image along.
type dbMessageImage struct {
	MessageID  uint64 `gorm:"primaryKey;column:message_id"`
	Mime       string `gorm:"not null"`
	KeyID      string `gorm:"not null;column:key_id"`
	Nonce      []byte `gorm:"not null"`
	Ciphertext []byte `gorm:"not null"`
}

func (dbMessageImage) TableName() string { return "message_images" }

// messagePayload is the encrypted part of a message.
type messagePayload struct {
	Text     string `json:"text,omitempty"` // chat/private text, or image caption
	Gif      *GifMedia `json:"gif,omitempty"`
	Notation string `json:"notation,omitempty"`
	Results  []int  `json:"results,omitempty"`
	Total    int    `json:"total"`
}

// NOTE. messageAAD ties a ciphertext to its room, author, recipient and kind.
func messageAAD(roomID, author, recipient, kind string) []byte {
	return []byte(strings.Join([]string{"msg", roomID, author, recipient, kind}, "\x00"))
}

func imageAAD(roomID string, messageID uint64) []byte {
	return []byte(strings.Join([]string{"img", roomID, strconv.FormatUint(messageID, 10)}, "\x00"))
}

// publishMu makes "insert, then publish" atomic across messages, so
// subscribers always see message ids in increasing order (the event stream
// relies on that to skip what it already replayed).
var publishMu sync.Mutex

// NOTE. postMessage stores a message and pushes it to the room's event
// stream subscribers. image is nil unless kind == "image".
func postMessage(roomID, author, kind, recipient string, p messagePayload, image []byte, mime string) (ChatMessage, error) {
	publishMu.Lock()
	defer publishMu.Unlock()
	msg, err := store.AddMessage(roomID, author, kind, recipient, p, image, mime)
	if err != nil { return ChatMessage{}, err }
	publishMessage(roomID, msg)
	return msg, nil
}

func (s *Store) AddMessage(roomID, author, kind, recipient string, p messagePayload, image []byte, mime string) (ChatMessage, error) {
	plaintext, err := json.Marshal(p)
	if err != nil { return ChatMessage{}, err }
	keyID, nonce, ciphertext, err := s.chat.seal(plaintext, messageAAD(roomID, author, recipient, kind))
	if err != nil { return ChatMessage{}, err }
	row := dbMessage{
		RoomID:     roomID,
		Author:     author,
		Recipient:  recipient,
		Kind:       kind,
		KeyID:      keyID,
		Nonce:      nonce,
		Ciphertext: ciphertext,
		HasImage:   image != nil,
		CreatedAt:  time.Now().UTC(),
	}
	err = s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Omit("Image").Create(&row).Error; err != nil { return err }
		// a new message reopens a DM for whoever closed it
		if err := tx.Model(&dbRoomMember{}).Where("room_id = ? AND hidden", roomID).Update("hidden", false).Error; err != nil { return err }
		if image == nil { return nil }
		imgKeyID, imgNonce, imgCiphertext, err := s.chat.seal(image, imageAAD(roomID, row.ID))
		if err != nil { return err }
		return tx.Create(&dbMessageImage{
			MessageID:  row.ID,
			Mime:       mime,
			KeyID:      imgKeyID,
			Nonce:      imgNonce,
			Ciphertext: imgCiphertext,
		}).Error
	})
	if err != nil { return ChatMessage{}, err }
	return toChatMessage(row, p), nil
}

// visibleTo limits a query to messages viewer may read: everything except
// private messages they neither sent nor received.
func visibleTo(q *gorm.DB, viewer string) *gorm.DB {
	return q.Where("(kind <> 'private' OR author = ? OR recipient = ?)", viewer, viewer)
}

// NOTE. MessagesBefore returns up to limit messages older than before (0 =
// the newest), oldest first, and whether there are older ones still.
func (s *Store) MessagesBefore(roomID, viewer string, before uint64, limit int) ([]ChatMessage, bool, error) {
	q := visibleTo(s.db.Omit("Image").Where("room_id = ?", roomID), viewer)
	if before > 0 { q = q.Where("id < ?", before) }
	var rows []dbMessage
	if err := q.Order("id DESC").Limit(limit + 1).Find(&rows).Error; err != nil { return nil, false, err }
	hasMore := len(rows) > limit
	if hasMore { rows = rows[:limit] }
	out := make([]ChatMessage, len(rows))
	for i, row := range rows { out[len(rows)-1-i] = s.decrypt(row) }
	if err := s.attachReactions(out); err != nil { return nil, false, err }
	return out, hasMore, nil
}

// NOTE. MessagesAfter returns up to limit messages newer than after, oldest first.
func (s *Store) MessagesAfter(roomID, viewer string, after uint64, limit int) ([]ChatMessage, error) {
	q := visibleTo(s.db.Omit("Image").Where("room_id = ? AND id > ?", roomID, after), viewer)
	var rows []dbMessage
	if err := q.Order("id ASC").Limit(limit).Find(&rows).Error; err != nil { return nil, err }
	out := make([]ChatMessage, len(rows))
	for i, row := range rows { out[i] = s.decrypt(row) }
	if err := s.attachReactions(out); err != nil { return nil, err }
	return out, nil
}

// NOTE. MessageImage returns the decrypted bytes of an image message, if
// viewer is allowed to see it.
func (s *Store) MessageImage(roomID, viewer string, messageID uint64) ([]byte, string, error) {
	// Find+Limit rather than First: a miss is expected here, and First logs it
	var count int64
	q := visibleTo(s.db.Model(&dbMessage{}).Where("id = ? AND room_id = ? AND has_image", messageID, roomID), viewer)
	if err := q.Count(&count).Error; err != nil { return nil, "", err }
	if count == 0 { return nil, "", ErrMessageNotFound }
	var img dbMessageImage
	res := s.db.Where("message_id = ?", messageID).Limit(1).Find(&img)
	if res.Error != nil { return nil, "", res.Error }
	if res.RowsAffected == 0 { return nil, "", ErrMessageNotFound }
	data, err := s.chat.open(img.KeyID, img.Nonce, img.Ciphertext, imageAAD(roomID, messageID))
	if err != nil { return nil, "", fmt.Errorf("decrypting image %d: %w", messageID, err) }
	return data, img.Mime, nil
}

// NOTE. MemberNamed resolves a username case-insensitively among roomID's
// members, returning it as stored.
func (s *Store) MemberNamed(roomID, name string) (string, error) {
	var m dbRoomMember
	res := s.db.Where("room_id = ? AND username = ? COLLATE NOCASE", roomID, name).Limit(1).Find(&m)
	if res.Error != nil { return "", res.Error }
	if res.RowsAffected == 0 { return "", ErrUserNotFound }
	return m.Username, nil
}

// decrypt turns a row into its API form. A row that can't be decrypted (key
// missing or data tampered with) comes back as kind "undecryptable" instead
// of failing the whole page.
func (s *Store) decrypt(row dbMessage) ChatMessage {
	plaintext, err := s.chat.open(row.KeyID, row.Nonce, row.Ciphertext, messageAAD(row.RoomID, row.Author, row.Recipient, row.Kind))
	var p messagePayload
	if err == nil { err = json.Unmarshal(plaintext, &p) }
	if err != nil {
		log.Printf("message %d: %v", row.ID, err)
		return ChatMessage{ID: row.ID, Kind: "undecryptable", Author: row.Author, Time: row.CreatedAt}
	}
	return toChatMessage(row, p)
}

func toChatMessage(row dbMessage, p messagePayload) ChatMessage {
	m := ChatMessage{
		ID:     row.ID,
		Kind:   row.Kind,
		Author: row.Author,
		To:     row.Recipient,
		Time:   row.CreatedAt,
		Text:   p.Text,
		Image:  row.HasImage,
		Gif:    p.Gif,
	}
	if row.Kind == "roll" {
		total := p.Total
		m.Notation, m.Results, m.Total = p.Notation, p.Results, &total
	}
	return m
}
