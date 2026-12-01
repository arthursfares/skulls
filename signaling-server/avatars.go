package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"

	"gorm.io/gorm/clause"
)

// Profile pictures for users and icons for rooms. Clients crop and shrink
// them before upload, so they're small and stored as-is (not encrypted, unlike
// chat). Each has a version (its last change, unix ms) that GET /api/rooms
// reports: "icon" on every room, and "avatars" for every user the caller can
// see, so clients notice changes on their next poll and cache by version.
//
//	POST   /api/account/avatar      {image: base64}  set ours   -> {version}
//	DELETE /api/account/avatar                       remove ours
//	GET    /api/users/{name}/avatar                  anyone's (signed-in callers)
//	POST   /api/rooms/{id}/icon     {image: base64}  owner only -> {version}
//	DELETE /api/rooms/{id}/icon                      owner only
//	GET    /api/rooms/{id}/icon                      members only
//
// GETs answer 404 when there's no picture. With ?v=<version> the response is
// cached for good, since a new picture gets a new version (and URL).

const MaxAvatarBytes = 512 << 10

var ErrNoPicture = errors.New("no picture set")

// per user: a change every 3 seconds, bursts of 5
var avatarLimiter = newIPLimiter(3*time.Second, 5)

type dbUserAvatar struct {
	Username  string `gorm:"primaryKey"`
	Mime      string `gorm:"not null"`
	Data      []byte `gorm:"not null"`
	UpdatedAt time.Time
}

func (dbUserAvatar) TableName() string { return "user_avatars" }

type dbRoomIcon struct {
	RoomID    string `gorm:"primaryKey;column:room_id"`
	Mime      string `gorm:"not null"`
	Data      []byte `gorm:"not null"`
	UpdatedAt time.Time
}

func (dbRoomIcon) TableName() string { return "room_icons" }

func pictureVersion(t time.Time) int64 { return t.UnixMilli() }

// ---- store ------------------------------------------------------------

func (s *Store) SetUserAvatar(username string, data []byte, mime string) (int64, error) {
	row := dbUserAvatar{Username: username, Mime: mime, Data: data, UpdatedAt: time.Now().UTC()}
	if err := s.db.Clauses(clause.OnConflict{UpdateAll: true}).Create(&row).Error; err != nil { return 0, err }
	return pictureVersion(row.UpdatedAt), nil
}

func (s *Store) DeleteUserAvatar(username string) error {
	return s.db.Where("username = ?", username).Delete(&dbUserAvatar{}).Error
}

func (s *Store) UserAvatar(username string) ([]byte, string, error) {
	var row dbUserAvatar
	res := s.db.Where("username = ?", username).Limit(1).Find(&row)
	if res.Error != nil { return nil, "", res.Error }
	if res.RowsAffected == 0 { return nil, "", ErrNoPicture }
	return row.Data, row.Mime, nil
}

// ownedRoom loads a normal (non-DM) room that requester owns.
func (s *Store) ownedRoom(roomID, requester string) error {
	var room dbRoom
	res := s.db.Omit("Members", "Invites", "Messages", "Icon").Where("id = ?", roomID).Limit(1).Find(&room)
	if res.Error != nil { return res.Error }
	if res.RowsAffected == 0 { return ErrRoomNotFound }
	if room.Direct { return ErrDirectRoom }
	if room.Owner != requester { return ErrNotOwner }
	return nil
}

func (s *Store) SetRoomIcon(roomID, requester string, data []byte, mime string) (int64, error) {
	if err := s.ownedRoom(roomID, requester); err != nil { return 0, err }
	row := dbRoomIcon{RoomID: roomID, Mime: mime, Data: data, UpdatedAt: time.Now().UTC()}
	if err := s.db.Clauses(clause.OnConflict{UpdateAll: true}).Create(&row).Error; err != nil { return 0, err }
	return pictureVersion(row.UpdatedAt), nil
}

func (s *Store) DeleteRoomIcon(roomID, requester string) error {
	if err := s.ownedRoom(roomID, requester); err != nil { return err }
	return s.db.Where("room_id = ?", roomID).Delete(&dbRoomIcon{}).Error
}

func (s *Store) RoomIcon(roomID, requester string) ([]byte, string, error) {
	isMember, err := s.IsMember(roomID, requester)
	if err != nil { return nil, "", err }
	if !isMember { return nil, "", ErrNotMember }
	var row dbRoomIcon
	res := s.db.Where("room_id = ?", roomID).Limit(1).Find(&row)
	if res.Error != nil { return nil, "", res.Error }
	if res.RowsAffected == 0 { return nil, "", ErrNoPicture }
	return row.Data, row.Mime, nil
}

type pictureVersionRow struct {
	Key       string
	UpdatedAt time.Time
}

func versionMap(rows []pictureVersionRow) map[string]int64 {
	out := make(map[string]int64, len(rows))
	for _, r := range rows { out[r.Key] = pictureVersion(r.UpdatedAt) }
	return out
}

// RoomIconVersions maps the id of each room username is in to its icon's
// version, for rooms that have one.
func (s *Store) RoomIconVersions(username string) (map[string]int64, error) {
	var rows []pictureVersionRow
	err := s.db.Raw(
		`SELECT i.room_id AS key, i.updated_at FROM room_icons i
		 JOIN room_members m ON m.room_id = i.room_id WHERE m.username = ?`, username,
	).Scan(&rows).Error
	if err != nil { return nil, err }
	return versionMap(rows), nil
}

// AvatarVersionsFor maps every user that username can come across (themself,
// people in their rooms and DMs, DM requests and room invites either way) to
// their avatar's version, for users that have one.
func (s *Store) AvatarVersionsFor(username string) (map[string]int64, error) {
	var rows []pictureVersionRow
	err := s.db.Raw(
		`SELECT username AS key, updated_at FROM user_avatars WHERE username = @u
		 OR username IN (SELECT o.username FROM room_members m JOIN room_members o ON o.room_id = m.room_id WHERE m.username = @u)
		 OR username IN (SELECT to_user FROM direct_requests WHERE from_user = @u)
		 OR username IN (SELECT from_user FROM direct_requests WHERE to_user = @u)
		 OR username IN (SELECT from_user FROM invites WHERE username = @u)
		 OR username IN (SELECT i.username FROM invites i JOIN rooms r ON r.id = i.room_id WHERE r.owner = @u)`,
		map[string]any{"u": username},
	).Scan(&rows).Error
	if err != nil { return nil, err }
	return versionMap(rows), nil
}

// ---- http -------------------------------------------------------------

// readPicture decodes an upload body {image: base64} into checked image bytes.
// On failure it has already written the error response.
func readPicture(w http.ResponseWriter, r *http.Request, username string) ([]byte, string, bool) {
	if !avatarLimiter.getLimiter(username).Allow() { writeError(w, http.StatusTooManyRequests, "slow down"); return nil, "", false }
	r.Body = http.MaxBytesReader(w, r.Body, MaxAvatarBytes*4/3+4<<10)
	var req struct{ Image string }
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) { writeError(w, http.StatusRequestEntityTooLarge, "image is too large"); return nil, "", false }
		writeError(w, http.StatusBadRequest, "invalid request body")
		return nil, "", false
	}
	data, err := base64.StdEncoding.DecodeString(req.Image)
	if err != nil || len(data) == 0 { writeError(w, http.StatusBadRequest, "image must be base64"); return nil, "", false }
	if len(data) > MaxAvatarBytes { writeError(w, http.StatusRequestEntityTooLarge, "image is too large"); return nil, "", false }
	mime := sniffImage(data)
	if mime == "" { writeError(w, http.StatusBadRequest, "only JPEG, PNG, GIF and WebP images are accepted"); return nil, "", false }
	return data, mime, true
}

func writePicture(w http.ResponseWriter, r *http.Request, data []byte, mime string) {
	h := w.Header()
	h.Set("Content-Type", mime)
	h.Set("X-Content-Type-Options", "nosniff")
	if r.URL.Query().Get("v") != "" {
		// versioned URL: a new picture gets a new URL
		h.Set("Cache-Control", "private, max-age=31536000, immutable")
	} else {
		h.Set("Cache-Control", "private, no-cache")
	}
	w.Write(data)
}

func writePictureError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrNoPicture), errors.Is(err, ErrRoomNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, ErrNotOwner), errors.Is(err, ErrDirectRoom), errors.Is(err, ErrNotMember):
		writeError(w, http.StatusForbidden, err.Error())
	default:
		log.Println("picture:", err)
		writeError(w, http.StatusInternalServerError, "internal error")
	}
}

// NOTE. handleAccountAvatar serves POST/DELETE /api/account/avatar.
func handleAccountAvatar(w http.ResponseWriter, r *http.Request) {
	username, ok := authenticate(r)
	if !ok { writeError(w, http.StatusUnauthorized, "invalid or missing session"); return }
	switch r.Method {
	case http.MethodPost:
		data, mime, ok := readPicture(w, r, username)
		if !ok { return }
		version, err := store.SetUserAvatar(username, data, mime)
		if err != nil { writePictureError(w, err); return }
		writeJSON(w, http.StatusOK, map[string]int64{"version": version})
	case http.MethodDelete:
		if err := store.DeleteUserAvatar(username); err != nil { writePictureError(w, err); return }
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	default:
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// NOTE. handleUserAvatar serves GET /api/users/{name}/avatar.
func handleUserAvatar(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet { writeError(w, http.StatusMethodNotAllowed, "method not allowed"); return }
	if _, ok := authenticate(r); !ok { writeError(w, http.StatusUnauthorized, "invalid or missing session"); return }
	path := strings.TrimPrefix(r.URL.Path, "/api/users/")
	name := strings.TrimSuffix(path, "/avatar")
	if name == "" || name == path || strings.Contains(name, "/") { writeError(w, http.StatusNotFound, "not found"); return }
	data, mime, err := store.UserAvatar(name)
	if err != nil { writePictureError(w, err); return }
	writePicture(w, r, data, mime)
}

// NOTE. handleRoomIcon serves GET/POST/DELETE /api/rooms/{roomID}/icon.
func handleRoomIcon(w http.ResponseWriter, r *http.Request, roomID string) {
	username, ok := authenticate(r)
	if !ok { writeError(w, http.StatusUnauthorized, "invalid or missing session"); return }
	switch r.Method {
	case http.MethodGet:
		data, mime, err := store.RoomIcon(roomID, username)
		if err != nil { writePictureError(w, err); return }
		writePicture(w, r, data, mime)
	case http.MethodPost:
		data, mime, ok := readPicture(w, r, username)
		if !ok { return }
		version, err := store.SetRoomIcon(roomID, username, data, mime)
		if err != nil { writePictureError(w, err); return }
		writeJSON(w, http.StatusOK, map[string]int64{"version": version})
	case http.MethodDelete:
		if err := store.DeleteRoomIcon(roomID, username); err != nil { writePictureError(w, err); return }
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	default:
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}
