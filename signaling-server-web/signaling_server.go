package main

import (
	"encoding/json"
	"log"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
)


func mustJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}


var store *Store


// one flat registry for the whole server
var clients = struct {
	mu sync.Mutex
	registry map[string]*Client
}{registry: make(map[string]*Client)}



func registerClient(client *Client) {
	clients.mu.Lock()
	defer clients.mu.Unlock()
	clients.registry[client.id] = client
}

func unregisterClient(id string) {
	clients.mu.Lock()
	defer clients.mu.Unlock()
	delete(clients.registry, id)
}

func lookupClient(id string) (*Client, bool) {
	clients.mu.Lock()
	defer clients.mu.Unlock()
	c, ok := clients.registry[id]
	return c, ok
}

// NOTE. sendError tells the client something it asked for failed.
func (client *Client) sendError(reason string) {
	client.out.push(SignalMessage{Type: "error", From: "server", Data: mustJSON(map[string]string{"reason": reason})})
}


func handleWS(w http.ResponseWriter, r *http.Request) {
	// authenticate via session token
	token := r.URL.Query().Get("token")
	if token == "" { http.Error(w, "missing token param", http.StatusUnauthorized); return }
	name, ok := store.LookupSession(token)
	if !ok { http.Error(w, "invalid or expired session", http.StatusUnauthorized); return }
	// read the room and client name from the query string
	roomID := r.URL.Query().Get("room")
	if roomID == "" { http.Error(w, "missing room param", http.StatusBadRequest); return }
	isMember, err := store.IsMember(roomID, name)
	if err != nil { http.Error(w, "internal error", http.StatusInternalServerError); return }
	if !isMember { http.Error(w, "not a member of this room", http.StatusForbidden); return }
	// express calls go through the SFU when it's on; everything else (and
	// so the TUI, which never sees express calls) stays a mesh
	mode := "mesh"
	if sfuAPI != nil {
		express, err := store.IsExpress(roomID)
		if err != nil { http.Error(w, "internal error", http.StatusInternalServerError); return }
		if express { mode = "sfu" }
	}
	// ---
	upgrader := websocket.Upgrader{ CheckOrigin: func(r *http.Request) bool { return true } }
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil { log.Println("upgrade error:", err); return }
	defer conn.Close()
	// create and register client
	client := &Client{
		id:			uuid.NewString(),
		name:		name,
		conn:		conn,
		out:		newOutbox(conn),
	}
	registerClient(client)
	// writer goroutine: owns every write so writes never race with the reader
	go client.out.writeLoop() // <- !!! important - writes happen here
	keepReading(conn)
	// ---
	room := getOrCreateRoom(roomID)
	existingPeers := room.join(client)
	// ---
	// tell the client its own assigned ID (it needs this to give out to peers via invite
	client.out.push(SignalMessage{
		Type:	"welcome",
		From:	"server",
		Data:	mustJSON(map[string]any{
			"id": client.id, "name": client.name, "peers": existingPeers, "mode": mode,
			"iceServers": iceServersFor(client.name), // STUN, plus TURN when configured (turn.go)
		}),
	})
	// tell the existing room members someone new arrived
	room.broadcast(client.id, SignalMessage{ 
		Type: 	"peer-joined", 
		From: 	client.id,
		Data:	mustJSON(PeerInfo{ID: client.id, Name: client.name}),
	})
	// in an SFU call, the server is the only WebRTC peer: connect to it. After
	// the peer-joined above, so everyone knows who the new tracks belong to
	// before the offers carrying them arrive.
	var sfuConn *sfuPeer
	if mode == "sfu" {
		sfuConn, err = sfuJoin(roomID, client)
		if err != nil {
			log.Println("SFU: join:", err)
			client.sendError("couldn't set up call media")
		}
	}
	// ---
	defer func() {
		if sfuConn != nil { sfuConn.leave() }
		despawnAllOwnedSynthetics(client, room, roomID)
		unregisterClient(client.id)
		room.leave(client.id)
		room.broadcast(client.id, SignalMessage{ Type: "peer-left", From: client.id })
		deleteRoomIfEmpty(roomID, room)
		client.out.close()
	}()
	// --- relay message
	for {
		var msg SignalMessage
		if err := conn.ReadJSON(&msg); err != nil { break }
		_ = conn.SetReadDeadline(time.Now().Add(readWait))
		msg.From = client.id // never trust a client-claimed sender ID...
		if msg.As != "" {
			// ...unless it's signing as a synthetic identity it actually owns
			synth, ok := lookupClient(msg.As)
			if !ok || synth.ownerID != client.id {
				client.sendError("not authorized to act as: " + msg.As)
				continue
			}
			msg.From = msg.As
		}
		switch msg.Type {
		case "offer", "answer", "ice-candidate":
			if msg.To == sfuID {
				if sfuConn != nil { sfuConn.handleSignal(msg) }
				continue
			}
			target, ok := lookupClient(msg.To)
			if !ok {
				client.sendError("peer not found: " + msg.To)
				continue
			}
			// never blocks; if they've just left, it's ignored (see outbox.go)
			target.out.push(msg)
		case "sfu-reset":
			// the client's connection to the SFU failed: build a fresh one
			if sfuConn != nil { sfuConn.reset() }
		case "peer-data":
			// call state and music player messages, to one peer or the whole
			// room (in an SFU call there's no peer-to-peer data channel)
			relayPeerData(room, msg)
		case "spawn-synthetic":
			if mode == "sfu" {
				client.sendError("synthetic peers aren't supported in this call")
				continue
			}
			var payload struct{ Name string `json:"name"` }
			json.Unmarshal(msg.Data, &payload)
			name := payload.Name
			if name == "" { name = "media" }
			synth, existingPeers := spawnSynthetic(client, room, name)
			client.out.push(SignalMessage{
				Type:	"synthetic-welcome",
				From:	"server",
				Data:	mustJSON(map[string]any{"id": synth.id, "name": synth.name, "peers": existingPeers}),
			})
			room.broadcast(synth.id, SignalMessage{
				Type: "peer-joined",
				From: synth.id,
				Data: mustJSON(PeerInfo{ID: synth.id, Name: synth.name, Synthetic: true}),
			})
		case "despawn-synthetic":
			var payload struct{ ID string `json:"id"` }
			json.Unmarshal(msg.Data, &payload)
			if !despawnSynthetic(client, room, roomID, payload.ID) {
				client.sendError("not found or not owned: " + payload.ID)
			}
		case "roll-request":
			var payload struct{ Notation string `json:"notation"` }
			json.Unmarshal(msg.Data, &payload)
			if _, _, err := performRoll(roomID, client.name, payload.Notation); err != nil {
				client.sendError("bad roll: " + err.Error())
			}
		default:
			log.Println("unknown message type:", msg.Type)
		}
	}
}


// NOTE. relayPeerData forwards a "peer-data" message to msg.To, if they're in
// the same room, or to everyone else in the room when To is empty.
func relayPeerData(room *Room, msg SignalMessage) {
	if msg.To == "" {
		room.broadcast(msg.From, msg)
		return
	}
	room.mu.Lock()
	target, ok := room.clients[msg.To]
	room.mu.Unlock()
	if ok { target.out.push(msg) } // not ok: they just left
}


func main() {
	// DB_PATH: SQLite file to use; relative paths resolve against the working dir
	dbPath := os.Getenv("DB_PATH")
	if dbPath == "" { dbPath = "skulls.db" }
	// CHAT_ENCRYPTION_KEY (required): encrypts stored chat messages, see chatcrypto.go
	chat, err := loadChatCipher()
	if err != nil { log.Fatal("chat encryption: ", err) }
	s, err := NewStore(dbPath, chat)
	if err != nil { log.Fatal("store init error:", err) }
	log.Println("database:", dbPath)
	logAllowedUsers()
	loadICEConfig()
	store = s
	go runExpressReaper()
	if err := initSFU(); err != nil { log.Fatal("SFU init: ", err) }

	http.HandleFunc("/api/register", 	rateLimited(handleRegister))
	http.HandleFunc("/api/login", 		rateLimited(handleLogin))
	http.HandleFunc("/api/rooms", 		handleRooms)
	http.HandleFunc("/api/rooms/",		handleRoomsSubroutes)
	http.HandleFunc("/api/invites/", 	handleAcceptInvite)
	http.HandleFunc("/api/account", 	handleDeleteAccount)
	http.HandleFunc("/api/directs", 	handleDirects)
	http.HandleFunc("/api/directs/", 	handleDirects)
	http.HandleFunc("/api/calls", 		handleCalls)
	http.HandleFunc("/api/calls/", 		handleCalls)
	http.HandleFunc("/api/me", 			handleMe)
	http.HandleFunc("/api/gifs", 		handleGifs)
	http.HandleFunc("/ws", 				handleWS)
	
	log.Println("signaling server on :8080")
	if len(allowedOrigins) > 0 { log.Println("CORS allowed origins:", os.Getenv("ALLOWED_ORIGINS")) }
	log.Fatal(http.ListenAndServe(":8080", cors(http.DefaultServeMux)))
}