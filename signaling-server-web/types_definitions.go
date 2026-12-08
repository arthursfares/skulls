package main

import (
	"encoding/json"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"golang.org/x/time/rate"
	"gorm.io/gorm"
)

// SignalMessage is the envelope for everything sent over the socket.
type SignalMessage struct {
	Type 			string          		`json:"type"`           // "offer", "answer", "ice-candidate", "welcome", "error", "peer-data", "sfu-reset", "roll-request", "roll-result", "spawn-synthetic", "synthetic-welcome", "despawn-synthetic".
	From 			string         			`json:"from,omitempty"` // sender's peer ID (server fills this in)
	To   			string          		`json:"to,omitempty"`   // target peer ID (required for offer/answer/ice-candidate)
	As   			string          		`json:"as,omitempty"`   // sign this message as a synthetic identity the sender owns, instead of their own ID
	Data 			json.RawMessage 		`json:"data,omitempty"` // SDP or ICE candidate payload
}

type Client struct {
	id				string
	name			string
	conn			*websocket.Conn 		// nil for synthetic clients - out is shared with the owner's real connection instead
	out				*outbox					// messages waiting to go out on the socket (see outbox.go)
	ownerID			string 					// empty for real clients; owning client's id for synthetic ones
}

type PeerInfo struct {
	ID				string					`json:"id"`
	Name			string					`json:"name"`
	Synthetic		bool					`json:"synthetic,omitempty"`
}

type Room struct {
	id				string
	mu				sync.Mutex
	clients			map[string]*Client
}

type RoomSummary struct {
	ID    			string 					`json:"id"`
	Name  			string 					`json:"name"`
	Owner 			string 					`json:"owner"`
}
 
// DirectSummary is one of the user's direct messages (GET /api/rooms "directs").
type DirectSummary struct {
	ID				string					`json:"id" gorm:"column:id"`
	With			string					`json:"with" gorm:"column:other_user"` // the other person
}

// CallSummary is an express call, opened from a link (POST /api/calls, see calls.go).
type CallSummary struct {
	ID				string					`json:"id"`		// also the code in the link
	Owner			string					`json:"owner"`
}

type InviteSummary struct {
	RoomID   		string 					`json:"roomId"`
	RoomName 		string 					`json:"roomName"`
	From     		string					`json:"from"`
}

// RoomMembersResponse is served by GET /api/rooms/{roomID}/members
type RoomMembersResponse struct {
	Owner          	string   				`json:"owner"`
	Members        	[]string 				`json:"members"`
	PendingInvites 	[]string 				`json:"pendingInvites,omitempty"`
	InCall			[]PeerInfo				`json:"inCall"`				// who's connected to the room's call right now
}

type Store struct {
	db				*gorm.DB
	chat			*chatCipher				// encrypts chat messages at rest
	sessions 		map[string]string 		// token -> username
	sessionsMu      sync.Mutex
}
 
type RoomRecord struct {
	ID        		string    				`json:"id"`
	Name      		string    				`json:"name"`
	Owner     		string    				`json:"owner"`
	Members   		[]string  				`json:"members"` 		 // owner + everyone who accepted an invite
	CreatedAt 		time.Time 				`json:"createdAt"`
}
 
type InviteRecord struct {
	RoomID    		string    				`json:"roomId"`
	RoomName  		string    				`json:"roomName"`
	From      		string    				`json:"from"`
	To        		string    				`json:"to"`
	CreatedAt 		time.Time 				`json:"createdAt"`
}

// ChatMessage is a stored room chat message, as served by
// /api/rooms/{roomID}/messages and pushed on /api/rooms/{roomID}/events.
type ChatMessage struct {
	ID				uint64					`json:"id"`
	Kind			string					`json:"kind"`				// "chat" | "private" | "image" | "gif" | "roll" | "undecryptable"
	Author			string					`json:"author"`
	To				string					`json:"to,omitempty"`		// recipient, for "private"
	Time			time.Time				`json:"time"`
	Text			string					`json:"text,omitempty"`		// message text, or image caption
	Image			bool					`json:"image,omitempty"`	// fetch from /api/rooms/{roomID}/messages/{id}/image
	Gif				*GifMedia				`json:"gif,omitempty"`		// "gif": a link to KLIPY's CDN
	Notation		string					`json:"notation,omitempty"`	// "roll" only, like the three below
	Results			[]int					`json:"results,omitempty"`
	Total			*int					`json:"total,omitempty"`
	Reactions		[]Reaction				`json:"reactions,omitempty"`	// emoji reactions, in the order first used
}

// ipLimiter is a set of rate limiters keyed by client IP (or, for chat, by username).
type ipLimiter struct {
	mu				sync.Mutex
	limiters		map[string]*rate.Limiter
	every			time.Duration
	burst			int
}