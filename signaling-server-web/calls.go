package main

import (
	"crypto/rand"
	"errors"
	"log"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Express calls, Google Meet style: a signed-in user opens a call and gets a
// link (a code like "abc-defg-hij"), sends it through whatever channel they
// like, and anyone signed in who opens it joins. There's no invite step.
//
// Under the hood a call is a normal room with Express set (so chat, history,
// /ws and the event stream all work unchanged), whose id is the code. Opening
// the link makes you a member. The call ends, and the room is deleted with its
// chat, once nobody has had it open (in the call, or just its page) for
// ExpressGrace. Express rooms aren't listed by GET /api/rooms and don't count
// toward MaxRoomsPerUser, so the TUI never sees them.
//
//   - POST /api/calls               open a call: {id, owner}
//   - POST /api/calls/{id}/join     join one by its code: {id, owner}
//   - DELETE /api/rooms/{id}        the owner ends it for everyone

const (
	// MaxExpressPerUser caps how many open calls one user can have created.
	MaxExpressPerUser = 5
	// ExpressGrace is how long an empty call survives, so reloading the page
	// or a dropped connection doesn't end it.
	ExpressGrace = 60 * time.Second
	expressSweepEvery = 15 * time.Second
)

var (
	ErrTooManyCalls = errors.New("you have too many open calls; end one first")
	ErrExpressRoom  = errors.New("not possible in a call; share its link instead")
	errCodeTaken    = errors.New("call code taken")
)

// per user: opening calls, and joining them (which also slows down guessing codes)
var (
	createCallLimiter = newIPLimiter(5*time.Second, 5)
	joinCallLimiter   = newIPLimiter(2*time.Second, 10)
)

// NOTE. newCallCode returns a random code like "abc-defg-hij": 10 letters,
// about 47 bits. Joining is rate-limited per user, so it can't be guessed.
func newCallCode() (string, error) {
	const letters = "abcdefghijklmnopqrstuvwxyz"
	var b strings.Builder
	for i := 0; i < 10; i++ {
		if i == 3 || i == 7 { b.WriteByte('-') }
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(letters))))
		if err != nil { return "", err }
		b.WriteByte(letters[n.Int64()])
	}
	return b.String(), nil
}

// NOTE. CreateExpress opens a call owned by owner, who becomes its first member.
func (s *Store) CreateExpress(owner string) (CallSummary, error) {
	for attempt := 0; attempt < 5; attempt++ {
		code, err := newCallCode()
		if err != nil { return CallSummary{}, err }
		err = s.db.Transaction(func(tx *gorm.DB) error {
			var count int64
			if err := tx.Model(&dbRoom{}).Where("owner = ? AND express", owner).Count(&count).Error; err != nil { return err }
			if count >= MaxExpressPerUser { return ErrTooManyCalls }
			// the code is also the name, which keeps idx_rooms_owner_name happy
			r := dbRoom{ID: code, Name: code, Owner: owner, Express: true, CreatedAt: time.Now()}
			if err := tx.Create(&r).Error; err != nil {
				if isUniqueConstraintErr(err) { return errCodeTaken }
				return err
			}
			return tx.Create(&dbRoomMember{RoomID: code, Username: owner}).Error
		})
		if err == errCodeTaken { continue }
		if err != nil { return CallSummary{}, err }
		return CallSummary{ID: code, Owner: owner}, nil
	}
	return CallSummary{}, errors.New("couldn't pick a free call code")
}

// NOTE. JoinExpress makes username a member of the call with this code.
// Joining again is fine.
func (s *Store) JoinExpress(code string, username string) (CallSummary, error) {
	var r dbRoom
	res := s.db.Where("id = ? AND express", code).Limit(1).Find(&r)
	if res.Error != nil { return CallSummary{}, res.Error }
	if res.RowsAffected == 0 { return CallSummary{}, ErrRoomNotFound }
	err := s.db.Clauses(clause.OnConflict{DoNothing: true}).
		Create(&dbRoomMember{RoomID: code, Username: username}).Error
	if err != nil { return CallSummary{}, err }
	return CallSummary{ID: r.ID, Owner: r.Owner}, nil
}

// NOTE. IsExpress reports whether roomID is an express call.
func (s *Store) IsExpress(roomID string) (bool, error) {
	var n int64
	err := s.db.Model(&dbRoom{}).Where("id = ? AND express", roomID).Count(&n).Error
	return n > 0, err
}

func (s *Store) ExpressRoomIDs() ([]string, error) {
	var ids []string
	err := s.db.Model(&dbRoom{}).Where("express").Pluck("id", &ids).Error
	return ids, err
}

// NOTE. DeleteExpress removes a call. Members and messages go with it (FK cascade).
func (s *Store) DeleteExpress(code string) error {
	return s.db.Where("id = ? AND express", code).Delete(&dbRoom{}).Error
}

// ---- ending calls nobody is in -----------------------------------------

// expressSeen remembers when each call last had someone in it. Its lock is
// held while a call is checked and deleted, and while someone joins one, so a
// join can't land on a call that's being deleted: the join either counts as
// activity (and saves the call) or finds the call gone.
var expressSeen = struct {
	sync.Mutex
	last map[string]time.Time
}{last: make(map[string]time.Time)}

func markExpressActive(code string) {
	expressSeen.last[code] = time.Now()
}

// NOTE. roomOccupied reports whether anyone has roomID open: connected to
// its call (/ws), or watching its page (the event stream).
func roomOccupied(roomID string) bool {
	if room, ok := lookupRoom(roomID); ok {
		room.mu.Lock()
		n := len(room.clients)
		room.mu.Unlock()
		if n > 0 { return true }
	}
	hub.mu.Lock()
	defer hub.mu.Unlock()
	return len(hub.subs[roomID]) > 0
}

// NOTE. sweepExpress deletes every call that has been empty for ExpressGrace.
// Calls it hasn't seen yet (e.g. after a restart) get the full grace period.
func sweepExpress() {
	ids, err := store.ExpressRoomIDs()
	if err != nil { log.Println("listing calls:", err); return }
	expressSeen.Lock()
	defer expressSeen.Unlock()
	now := time.Now()
	alive := make(map[string]bool, len(ids))
	for _, id := range ids {
		alive[id] = true
		last, seen := expressSeen.last[id]
		if !seen || roomOccupied(id) { expressSeen.last[id] = now; continue }
		if now.Sub(last) < ExpressGrace { continue }
		if err := store.DeleteExpress(id); err != nil { log.Println("ending call", id+":", err); continue }
		delete(alive, id)
		log.Println("call ended (empty):", id)
		notifyRoomDeleted(id) // nobody should be there, but just in case
	}
	for id := range expressSeen.last {
		if !alive[id] { delete(expressSeen.last, id) } // ended, or deleted by its owner
	}
}

func runExpressReaper() {
	for range time.Tick(expressSweepEvery) {
		sweepExpress()
	}
}

// ---- HTTP ----------------------------------------------------------------

// NOTE. handleCalls serves POST /api/calls (open a call) and
// POST /api/calls/{id}/join.
func handleCalls(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost { writeError(w, http.StatusMethodNotAllowed, "method not allowed"); return }
	username, ok := authenticate(r)
	if !ok { writeError(w, http.StatusUnauthorized, "invalid or missing session"); return }

	path := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/calls"), "/")
	if path == "" {
		if !createCallLimiter.getLimiter(username).Allow() { writeError(w, http.StatusTooManyRequests, "slow down"); return }
		call, err := store.CreateExpress(username)
		if err == ErrTooManyCalls { writeError(w, http.StatusConflict, err.Error()); return }
		if err != nil { log.Println("opening call:", err); writeError(w, http.StatusInternalServerError, "failed to open a call"); return }
		expressSeen.Lock()
		markExpressActive(call.ID)
		expressSeen.Unlock()
		writeJSON(w, http.StatusCreated, call)
		return
	}

	code, rest, _ := strings.Cut(path, "/")
	if rest != "join" || code == "" { writeError(w, http.StatusNotFound, "not found"); return }
	if !joinCallLimiter.getLimiter(username).Allow() { writeError(w, http.StatusTooManyRequests, "slow down"); return }
	expressSeen.Lock()
	defer expressSeen.Unlock()
	call, err := store.JoinExpress(strings.ToLower(code), username)
	if err == ErrRoomNotFound { writeError(w, http.StatusNotFound, "this call doesn't exist or has ended"); return }
	if err != nil { log.Println("joining call:", err); writeError(w, http.StatusInternalServerError, "failed to join the call"); return }
	markExpressActive(call.ID)
	writeJSON(w, http.StatusOK, call)
}

// NOTE. handleMe serves GET /api/me, so a client can check its stored session.
func handleMe(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet { writeError(w, http.StatusMethodNotAllowed, "method not allowed"); return }
	username, ok := authenticate(r)
	if !ok { writeError(w, http.StatusUnauthorized, "invalid or missing session"); return }
	writeJSON(w, http.StatusOK, map[string]string{"username": username})
}
