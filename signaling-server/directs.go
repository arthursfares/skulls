package main

import (
	"errors"
	"strconv"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Direct messages: a private room for exactly two users, opened by a request
// the other user accepts (or quietly declines). Under the hood it's a normal
// room with Direct set, so chat, history and calls work the same as in any
// room. DMs are listed apart from rooms (GET /api/rooms "directs"), which keeps
// them out of the TUI client, and they don't count toward MaxRoomsPerUser.
//
// Closing a DM only hides it for the one who closed it. It comes back when the
// other person posts in it, or when the closer starts a DM with them again.

// MaxPendingDirects caps how many unanswered DM requests one user can have out.
const MaxPendingDirects = 20

var (
	ErrDirectSelf     = errors.New("you can't message yourself")
	ErrDirectRoom     = errors.New("not possible in a direct message")
	ErrTooManyPending = errors.New("too many unanswered requests; wait for some to be answered")
	ErrNoSuchRequest  = errors.New("no pending request from that user")
)

// dbDirectRequest is a pending DM request from FromUser to ToUser.
type dbDirectRequest struct {
	FromUser  string `gorm:"primaryKey;column:from_user"`
	ToUser    string `gorm:"primaryKey;column:to_user"`
	CreatedAt time.Time
}

func (dbDirectRequest) TableName() string { return "direct_requests" }

// directKey identifies the DM between two users, whichever way round.
func directKey(a, b string) string {
	if b < a { a, b = b, a }
	return strconv.Quote(a) + "," + strconv.Quote(b)
}

// lookupUser resolves a username case-insensitively, returning it as stored.
func lookupUser(tx *gorm.DB, name string) (string, error) {
	var u dbUser
	res := tx.Where("username = ? COLLATE NOCASE", name).Limit(1).Find(&u)
	if res.Error != nil { return "", res.Error }
	if res.RowsAffected == 0 { return "", ErrUserNotFound }
	return u.Username, nil
}

func directRoomFor(tx *gorm.DB, a, b string) (*dbRoom, error) {
	var r dbRoom
	res := tx.Omit("Members", "Invites", "Messages").Where("direct_key = ?", directKey(a, b)).Limit(1).Find(&r)
	if res.Error != nil { return nil, res.Error }
	if res.RowsAffected == 0 { return nil, nil }
	return &r, nil
}

// createDirectRoom opens the DM between requester (its owner) and other.
func createDirectRoom(tx *gorm.DB, requester, other string) (string, error) {
	key := directKey(requester, other)
	r := dbRoom{
		ID:        uuid.NewString(),
		Name:      "dm-" + uuid.NewString(), // never shown; unique so it can't clash with a room name
		Owner:     requester,
		Direct:    true,
		DirectKey: &key,
		CreatedAt: time.Now(),
	}
	if err := tx.Omit("Members", "Invites", "Messages").Create(&r).Error; err != nil { return "", err }
	for _, u := range []string{requester, other} {
		if err := tx.Create(&dbRoomMember{RoomID: r.ID, Username: u}).Error; err != nil { return "", err }
	}
	return r.ID, nil
}

func setHidden(tx *gorm.DB, roomID, username string, hidden bool) error {
	return tx.Model(&dbRoomMember{}).Where("room_id = ? AND username = ?", roomID, username).Update("hidden", hidden).Error
}

// NOTE. RequestDirect asks `to` for a DM with `from`. If the DM already
// exists, it's reopened for `from`; if `to` had already asked `from`, this
// accepts that request. Either way the room comes back as a DirectSummary.
// Otherwise a request is left pending and the summary is nil.
func (s *Store) RequestDirect(from, toName string) (*DirectSummary, error) {
	var out *DirectSummary
	err := s.db.Transaction(func(tx *gorm.DB) error {
		to, err := lookupUser(tx, toName)
		if err != nil { return err }
		if to == from { return ErrDirectSelf }
		room, err := directRoomFor(tx, from, to)
		if err != nil { return err }
		if room != nil {
			out = &DirectSummary{ID: room.ID, With: to}
			return setHidden(tx, room.ID, from, false)
		}
		// they already asked us: that's a yes
		res := tx.Where("from_user = ? AND to_user = ?", to, from).Delete(&dbDirectRequest{})
		if res.Error != nil { return res.Error }
		if res.RowsAffected > 0 {
			id, err := createDirectRoom(tx, to, from)
			if err != nil { return err }
			out = &DirectSummary{ID: id, With: to}
			return nil
		}
		var exists, pending int64
		if err := tx.Model(&dbDirectRequest{}).Where("from_user = ? AND to_user = ?", from, to).Count(&exists).Error; err != nil { return err }
		if exists > 0 { return nil } // already asked
		if err := tx.Model(&dbDirectRequest{}).Where("from_user = ?", from).Count(&pending).Error; err != nil { return err }
		if pending >= MaxPendingDirects { return ErrTooManyPending }
		return tx.Create(&dbDirectRequest{FromUser: from, ToUser: to, CreatedAt: time.Now()}).Error
	})
	return out, err
}

// NOTE. AcceptDirect accepts `from`'s request to `me` and opens the DM.
func (s *Store) AcceptDirect(me, from string) (DirectSummary, error) {
	var out DirectSummary
	err := s.db.Transaction(func(tx *gorm.DB) error {
		res := tx.Where("from_user = ? AND to_user = ?", from, me).Delete(&dbDirectRequest{})
		if res.Error != nil { return res.Error }
		if res.RowsAffected == 0 { return ErrNoSuchRequest }
		room, err := directRoomFor(tx, from, me)
		if err != nil { return err }
		if room != nil {
			out = DirectSummary{ID: room.ID, With: from}
			return setHidden(tx, room.ID, me, false)
		}
		id, err := createDirectRoom(tx, from, me)
		if err != nil { return err }
		out = DirectSummary{ID: id, With: from}
		return nil
	})
	return out, err
}

// NOTE. DropDirectRequest removes the pending request from `from` to `to`:
// the recipient declining it (the sender isn't told) or the sender cancelling.
func (s *Store) DropDirectRequest(from, to string) error {
	res := s.db.Where("from_user = ? AND to_user = ?", from, to).Delete(&dbDirectRequest{})
	if res.Error != nil { return res.Error }
	if res.RowsAffected == 0 { return ErrNoSuchRequest }
	return nil
}

// NOTE. HideDirect closes a DM for username only.
func (s *Store) HideDirect(roomID, username string) error {
	res := s.db.Model(&dbRoomMember{}).
		Where("room_id = ? AND username = ? AND room_id IN (SELECT id FROM rooms WHERE direct)", roomID, username).
		Update("hidden", true)
	if res.Error != nil { return res.Error }
	if res.RowsAffected == 0 { return ErrRoomNotFound }
	return nil
}

// NOTE. DirectsFor lists username's open (not hidden) DMs, most recently
// active first.
func (s *Store) DirectsFor(username string) ([]DirectSummary, error) {
	out := []DirectSummary{}
	err := s.db.Table("rooms AS r").
		Select("r.id AS id, o.username AS other_user").
		Joins("JOIN room_members m ON m.room_id = r.id AND m.username = ? AND NOT m.hidden", username).
		Joins("JOIN room_members o ON o.room_id = r.id AND o.username <> ?", username).
		Where("r.direct").
		Order("COALESCE((SELECT MAX(id) FROM messages WHERE room_id = r.id), 0) DESC, r.created_at DESC").
		Scan(&out).Error
	return out, err
}

// NOTE. DirectRequestsFor returns who asked username for a DM (incoming) and
// who username is still waiting on (outgoing).
func (s *Store) DirectRequestsFor(username string) (incoming, outgoing []string, err error) {
	incoming, outgoing = []string{}, []string{}
	if err = s.db.Model(&dbDirectRequest{}).Where("to_user = ?", username).Order("created_at").Pluck("from_user", &incoming).Error; err != nil { return }
	err = s.db.Model(&dbDirectRequest{}).Where("from_user = ?", username).Order("created_at").Pluck("to_user", &outgoing).Error
	return
}

// NOTE. DirectRoomIDsOf returns the DMs username is in, hidden or not.
func (s *Store) DirectRoomIDsOf(username string) ([]string, error) {
	var ids []string
	err := s.db.Model(&dbRoomMember{}).
		Where("username = ? AND room_id IN (SELECT id FROM rooms WHERE direct)", username).
		Pluck("room_id", &ids).Error
	return ids, err
}
