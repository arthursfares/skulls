package main

import (
	"errors"
	"log"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// outbox.go: the queue of messages waiting to go out on one websocket.
//
// Anything can push to it from any goroutine (relays, broadcasts, the SFU),
// and a push never blocks and never panics:
//
//   - after the socket's handler has finished, pushes are ignored (sending
//     on the closed channel used to crash the whole server);
//   - when the queue is full, the client isn't keeping up (or its connection
//     is dead and nothing drains the queue). Dropping the message would
//     silently break a WebRTC negotiation, so the connection is closed
//     instead: the client reconnects and starts from a clean state.
//
// A synthetic client shares its owner's outbox, so it reaches the owner's
// socket.

const (
	// a join in a big call sends a burst of offers, answers and ICE
	// candidates; this leaves plenty of room for it
	outboxSize = 256
	// a write taking longer than this means the connection is gone
	writeWait = 10 * time.Second
	// we ping this often; browsers answer pings on their own
	pingEvery = 25 * time.Second
	// no message or pong for this long: the connection is dead
	readWait = 60 * time.Second
)

type outbox struct {
	conn   *websocket.Conn
	ch     chan SignalMessage
	done   chan struct{} // closed once the writer has stopped
	mu     sync.Mutex
	closed bool
}

func newOutbox(conn *websocket.Conn) *outbox {
	return &outbox{conn: conn, ch: make(chan SignalMessage, outboxSize), done: make(chan struct{})}
}

// NOTE. push queues msg for the socket; false if it's closed or full (a full
// queue closes the connection, see above).
func (o *outbox) push(msg SignalMessage) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed { return false }
	select {
	case o.ch <- msg:
		return true
	default:
		log.Println("outbox full, dropping the connection; was sending:", msg.Type)
		_ = o.conn.Close() // the reader fails, and the handler cleans up
		return false
	}
}

// NOTE. close stops taking messages and waits for the writer to finish what's
// queued (or give up on a dead connection).
func (o *outbox) close() {
	o.mu.Lock()
	if !o.closed {
		o.closed = true
		close(o.ch)
	}
	o.mu.Unlock()
	<-o.done
}

// NOTE. writeLoop owns every write to the connection: queued messages and
// keepalive pings. On a failed write it closes the connection, so the reader
// notices too, and drains the queue until close().
func (o *outbox) writeLoop() {
	defer close(o.done)
	ping := time.NewTicker(pingEvery)
	defer ping.Stop()
	for {
		select {
		case msg, ok := <-o.ch:
			if !ok {
				_ = o.conn.SetWriteDeadline(time.Now().Add(time.Second))
				_ = o.conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
				return
			}
			_ = o.conn.SetWriteDeadline(time.Now().Add(writeWait))
			if err := o.conn.WriteJSON(msg); err != nil {
				// ErrCloseSent: the client hung up, and its close was answered
				if !errors.Is(err, websocket.ErrCloseSent) { log.Println("write error:", err) }
				o.fail()
				return
			}
		case <-ping.C:
			_ = o.conn.SetWriteDeadline(time.Now().Add(writeWait))
			if err := o.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				o.fail()
				return
			}
		}
	}
}

// fail closes a connection the writer can't use, and keeps draining the queue
// so pushes don't trip the "full" path while the handler cleans up.
func (o *outbox) fail() {
	_ = o.conn.Close()
	for range o.ch {}
}

// NOTE. keepReading makes conn's reads fail once the client has been silent
// (no message, no pong) for readWait, so a vanished client leaves the room
// instead of lingering in it.
func keepReading(conn *websocket.Conn) {
	_ = conn.SetReadDeadline(time.Now().Add(readWait))
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(readWait))
	})
}
