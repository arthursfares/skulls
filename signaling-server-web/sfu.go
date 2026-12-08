package main

// sfu.go: a small selective forwarding unit (SFU) for express calls.
//
// In a mesh every participant uploads one copy of each stream per peer. With
// the SFU each participant keeps a single PeerConnection, to the server: it
// uploads every stream once, and the server forwards it to everyone else.
//
// Shape of one participant's connection (the server always makes the offer,
// so there's never an offer collision):
//
//   - 4 upstream m-lines, recvonly on our side, one per slot: mic, media
//     (the music player), camera, screen. Their mids go out with every offer
//     (the "slots" field) so the browser knows which is which. The browser
//     sends on them for the whole call and toggles a source with
//     replaceTrack, which needs no renegotiation.
//   - 4 downstream m-lines per other participant, sendonly on our side,
//     carrying that participant's slots. Each slot is forwarded through one
//     TrackLocalStaticRTP whose stream id is "<peerId>_<slot>". Clients put
//     the same ids in their "state" messages, so remote media is matched to
//     its peer and slot the same way as in the mesh.
//
// Forwarded tracks are created when a participant joins and kept until they
// leave, so renegotiation only happens on join and leave, never when someone
// turns their camera on. Departed participants leave inactive m-lines behind;
// that's fine for small groups, and a reconnect starts from scratch anyway.
//
// Only Opus and VP8 are offered, so every publisher's codec is one every
// subscriber can take as-is.
//
// Configuration (the SFU stays off unless SFU_UDP_PORT is set):
//
//   - SFU_UDP_PORT: the single UDP port all media goes through (e.g. 50000)
//   - SFU_PUBLIC_IP: the address clients reach that port on, when the server
//     sits behind NAT or in a container (its local addresses are replaced
//     with this one in ICE candidates)

import (
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/interceptor"
	"github.com/pion/rtcp"
	"github.com/pion/webrtc/v4"
)

// sfuID is the peer id the SFU uses in signaling: clients address their
// answers and ICE candidates to it, and its offers come from it.
const sfuID = "sfu"

var sfuSlots = []struct {
	name string
	kind webrtc.RTPCodecType
}{
	{"mic", webrtc.RTPCodecTypeAudio},
	{"media", webrtc.RTPCodecTypeAudio},
	{"camera", webrtc.RTPCodecTypeVideo},
	{"screen", webrtc.RTPCodecTypeVideo},
}

var (
	opusCodec = webrtc.RTPCodecCapability{
		MimeType:  webrtc.MimeTypeOpus,
		ClockRate: 48000,
		Channels:  2,
		// stereo for the music player; the mic stays mono in practice
		SDPFmtpLine: "minptime=10;useinbandfec=1;stereo=1;sprop-stereo=1",
	}
	vp8Codec = webrtc.RTPCodecCapability{
		MimeType:  webrtc.MimeTypeVP8,
		ClockRate: 90000,
		RTCPFeedback: []webrtc.RTCPFeedback{
			{Type: "nack"}, {Type: "nack", Parameter: "pli"}, {Type: "ccm", Parameter: "fir"},
		},
	}
)

const (
	// keyframe requests to one publisher's slot, at most this often
	keyframeMinInterval = 500 * time.Millisecond
	// a client asking for a fresh connection, at most this often
	resetMinInterval = 2 * time.Second
)

// sfuAPI builds every SFU PeerConnection; nil while the SFU is off.
var sfuAPI *webrtc.API

// NOTE. initSFU turns the SFU on if SFU_UDP_PORT is set.
func initSFU() error {
	portEnv := os.Getenv("SFU_UDP_PORT")
	if portEnv == "" {
		log.Println("SFU: off (set SFU_UDP_PORT to turn it on); express calls use the mesh")
		return nil
	}
	port, err := strconv.Atoi(portEnv)
	if err != nil || port <= 0 || port > 65535 { return errors.New("SFU_UDP_PORT must be a port number") }

	m := &webrtc.MediaEngine{}
	if err := m.RegisterCodec(webrtc.RTPCodecParameters{RTPCodecCapability: opusCodec, PayloadType: 111}, webrtc.RTPCodecTypeAudio); err != nil { return err }
	if err := m.RegisterCodec(webrtc.RTPCodecParameters{RTPCodecCapability: vp8Codec, PayloadType: 96}, webrtc.RTPCodecTypeVideo); err != nil { return err }
	// NACK, RTCP reports and transport-wide congestion control feedback
	ir := &interceptor.Registry{}
	if err := webrtc.RegisterDefaultInterceptors(m, ir); err != nil { return err }

	se := webrtc.SettingEngine{}
	mux, err := ice.NewMultiUDPMuxFromPort(port)
	if err != nil { return err }
	se.SetICEUDPMux(mux)
	se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4, webrtc.NetworkTypeUDP6})
	if ip := os.Getenv("SFU_PUBLIC_IP"); ip != "" {
		se.SetNAT1To1IPs([]string{ip}, webrtc.ICECandidateTypeHost)
	}

	sfuAPI = webrtc.NewAPI(webrtc.WithMediaEngine(m), webrtc.WithInterceptorRegistry(ir), webrtc.WithSettingEngine(se))
	log.Printf("SFU: on, media on UDP port %d (public IP: %q)", port, os.Getenv("SFU_PUBLIC_IP"))
	return nil
}

// ---- rooms -----------------------------------------------------------------

type sfuRoom struct {
	id    string
	mu    sync.Mutex
	peers map[string]*sfuPeer
}

var sfuRooms = struct {
	sync.Mutex
	m map[string]*sfuRoom
}{m: make(map[string]*sfuRoom)}

func getSFURoom(roomID string) *sfuRoom {
	sfuRooms.Lock()
	defer sfuRooms.Unlock()
	r, ok := sfuRooms.m[roomID]
	if !ok {
		r = &sfuRoom{id: roomID, peers: make(map[string]*sfuPeer)}
		sfuRooms.m[roomID] = r
	}
	return r
}

// forwardedTrack is one publisher's slot, as sent to every subscriber.
type forwardedTrack struct {
	local *webrtc.TrackLocalStaticRTP
	owner *sfuPeer
	slot  int
}

// sfuPeer is one participant's connection to the SFU.
//
// Lock order: a room's mu before a peer's mu, and never two peers' mu at
// once.
type sfuPeer struct {
	id     string
	client *Client
	room   *sfuRoom
	// what this participant publishes, by slot; outlives connection rebuilds
	published []*forwardedTrack
	// the PeerConnection callbacks belong to; stale ones go quiet
	current atomic.Pointer[webrtc.PeerConnection]
	// last keyframe request per slot (unix nanos)
	lastPLI [4]atomic.Int64

	mu          sync.Mutex
	pc          *webrtc.PeerConnection
	upstream    []*webrtc.RTPTransceiver           // by slot
	remoteSSRC  [4]uint32                          // what each slot's upstream is arriving on
	subs        map[*forwardedTrack]*webrtc.RTPSender // others' tracks we forward to this peer
	pending     []webrtc.ICECandidateInit          // candidates that arrived before the answer
	renegotiate bool                               // something changed while an offer was out
	lastReset   time.Time
}

// NOTE. sfuJoin adds client to roomID's SFU session, makes everyone else
// forward their media to it and it to them, and sends it its first offer.
func sfuJoin(roomID string, client *Client) (*sfuPeer, error) {
	p := &sfuPeer{id: client.id, client: client, subs: make(map[*forwardedTrack]*webrtc.RTPSender)}
	for i, s := range sfuSlots {
		codec := opusCodec
		if s.kind == webrtc.RTPCodecTypeVideo { codec = vp8Codec }
		streamID := client.id + "_" + s.name
		local, err := webrtc.NewTrackLocalStaticRTP(codec, streamID, streamID)
		if err != nil { return nil, err }
		p.published = append(p.published, &forwardedTrack{local: local, owner: p, slot: i})
	}

	room := getSFURoom(roomID)
	p.room = room
	var others []*sfuPeer
	room.mu.Lock()
	for _, o := range room.peers {
		others = append(others, o)
		for _, ft := range o.published { p.subs[ft] = nil }
		o.subscribe(p.published)
	}
	room.peers[p.id] = p
	room.mu.Unlock()

	p.mu.Lock()
	err := p.buildPC()
	p.mu.Unlock()
	if err != nil {
		p.leave()
		return nil, err
	}
	p.negotiate()
	for _, o := range others { o.negotiate() }
	return p, nil
}

// NOTE. leave tears down this participant's connection and stops forwarding
// its media to everyone else.
func (p *sfuPeer) leave() {
	room := p.room
	var others []*sfuPeer
	room.mu.Lock()
	delete(room.peers, p.id)
	for _, o := range room.peers { others = append(others, o) }
	empty := len(room.peers) == 0
	room.mu.Unlock()

	for _, o := range others {
		o.unsubscribe(p.published)
		o.negotiate()
	}

	p.mu.Lock()
	pc := p.pc
	p.pc = nil
	p.current.Store(nil)
	p.mu.Unlock()
	if pc != nil { _ = pc.Close() }

	if empty {
		sfuRooms.Lock()
		room.mu.Lock()
		if len(room.peers) == 0 && sfuRooms.m[room.id] == room { delete(sfuRooms.m, room.id) }
		room.mu.Unlock()
		sfuRooms.Unlock()
	}
}

// NOTE. reset replaces this participant's connection with a fresh one, which
// the client asks for when its side failed. What it publishes keeps flowing
// to the same forwarded tracks, so nobody else renegotiates.
func (p *sfuPeer) reset() {
	p.mu.Lock()
	if time.Since(p.lastReset) < resetMinInterval {
		p.mu.Unlock()
		return
	}
	p.lastReset = time.Now()
	old := p.pc
	p.renegotiate = false
	p.pending = nil
	err := p.buildPC()
	p.mu.Unlock()
	if old != nil { _ = old.Close() }
	if err != nil {
		log.Println("SFU: rebuilding connection for", p.id+":", err)
		return
	}
	p.negotiate()
}

// ---- connection ------------------------------------------------------------

// buildPC makes a fresh PeerConnection with every upstream slot and every
// current subscription. Called with p.mu held.
func (p *sfuPeer) buildPC() error {
	pc, err := sfuAPI.NewPeerConnection(webrtc.Configuration{})
	if err != nil { return err }
	upstream := make([]*webrtc.RTPTransceiver, len(sfuSlots))
	for i, s := range sfuSlots {
		t, err := pc.AddTransceiverFromKind(s.kind, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})
		if err != nil {
			_ = pc.Close()
			return err
		}
		upstream[i] = t
	}
	p.pc = pc
	p.upstream = upstream
	p.remoteSSRC = [4]uint32{}
	p.current.Store(pc)
	for ft := range p.subs { p.subs[ft] = p.addSender(ft) }

	pc.OnICECandidate(func(c *webrtc.ICECandidate) {
		if c == nil || p.current.Load() != pc { return }
		p.send(SignalMessage{Type: "ice-candidate", From: sfuID, Data: mustJSON(c.ToJSON())})
	})
	pc.OnTrack(func(remote *webrtc.TrackRemote, receiver *webrtc.RTPReceiver) {
		go p.forward(pc, remote, receiver)
	})
	pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		if p.current.Load() != pc { return }
		log.Println("SFU:", p.client.name, state)
		if state == webrtc.PeerConnectionStateConnected { p.requestSubscribedKeyframes() }
	})
	return nil
}

// addSender starts forwarding ft on this peer's connection; nil if it
// couldn't. Called with p.mu held.
func (p *sfuPeer) addSender(ft *forwardedTrack) *webrtc.RTPSender {
	if p.pc == nil { return nil }
	// always a new m-line: AddTrack could take over one of the upstream slots
	t, err := p.pc.AddTransceiverFromTrack(ft.local, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionSendonly})
	if err != nil {
		log.Println("SFU: forwarding a track to", p.id+":", err)
		return nil
	}
	sender := t.Sender()
	go readSenderRTCP(sender, ft)
	return sender
}

// NOTE. subscribe starts forwarding tracks to this peer. The caller
// renegotiates.
func (p *sfuPeer) subscribe(tracks []*forwardedTrack) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, ft := range tracks { p.subs[ft] = p.addSender(ft) }
}

// NOTE. unsubscribe stops forwarding tracks to this peer. The caller
// renegotiates.
func (p *sfuPeer) unsubscribe(tracks []*forwardedTrack) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, ft := range tracks {
		sender, ok := p.subs[ft]
		if !ok { continue }
		delete(p.subs, ft)
		if sender != nil && p.pc != nil { _ = p.pc.RemoveTrack(sender) }
	}
}

// NOTE. negotiate sends the client a new offer, or, if one is already out,
// sends another once it's answered.
func (p *sfuPeer) negotiate() {
	p.mu.Lock()
	defer p.mu.Unlock()
	pc := p.pc
	if pc == nil { return }
	if pc.SignalingState() != webrtc.SignalingStateStable {
		p.renegotiate = true
		return
	}
	offer, err := pc.CreateOffer(nil)
	if err == nil { err = pc.SetLocalDescription(offer) }
	if err != nil {
		log.Println("SFU: offer for", p.id+":", err)
		return
	}
	slots := make(map[string]string, len(sfuSlots))
	for i, s := range sfuSlots { slots[s.name] = p.upstream[i].Mid() }
	desc := pc.LocalDescription()
	p.send(SignalMessage{Type: "offer", From: sfuID, Data: mustJSON(map[string]any{
		"type": desc.Type.String(), "sdp": desc.SDP, "slots": slots,
	})})
}

// NOTE. handleSignal takes the client's answer or ICE candidate.
func (p *sfuPeer) handleSignal(msg SignalMessage) {
	switch msg.Type {
	case "answer":
		var desc webrtc.SessionDescription
		if err := json.Unmarshal(msg.Data, &desc); err != nil || desc.Type != webrtc.SDPTypeAnswer { return }
		p.mu.Lock()
		if p.pc == nil || p.pc.SignalingState() != webrtc.SignalingStateHaveLocalOffer {
			p.mu.Unlock()
			return // stale: for a connection that's since been replaced
		}
		if err := p.pc.SetRemoteDescription(desc); err != nil {
			p.mu.Unlock()
			log.Println("SFU: answer from", p.id+":", err)
			return
		}
		for _, c := range p.pending { _ = p.pc.AddICECandidate(c) }
		p.pending = nil
		again := p.renegotiate
		p.renegotiate = false
		p.mu.Unlock()
		if again { p.negotiate() }
	case "ice-candidate":
		var c webrtc.ICECandidateInit
		if err := json.Unmarshal(msg.Data, &c); err != nil || c.Candidate == "" { return }
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.pc == nil { return }
		if p.pc.RemoteDescription() == nil {
			p.pending = append(p.pending, c)
			return
		}
		_ = p.pc.AddICECandidate(c)
	}
}

// ---- media -----------------------------------------------------------------

// forward copies one upstream slot into its forwarded track until the
// connection closes.
func (p *sfuPeer) forward(pc *webrtc.PeerConnection, remote *webrtc.TrackRemote, receiver *webrtc.RTPReceiver) {
	p.mu.Lock()
	if p.pc != pc {
		p.mu.Unlock()
		return
	}
	slot := -1
	for i, t := range p.upstream {
		if t.Receiver() == receiver { slot = i }
	}
	if slot >= 0 { p.remoteSSRC[slot] = uint32(remote.SSRC()) }
	p.mu.Unlock()
	if slot < 0 { return }

	local := p.published[slot].local
	if remote.Kind() == webrtc.RTPCodecTypeVideo { p.requestKeyframe(slot) }
	for {
		pkt, _, err := remote.ReadRTP()
		if err != nil { return }
		if err := local.WriteRTP(pkt); err != nil && !errors.Is(err, io.ErrClosedPipe) { return }
	}
}

// requestKeyframe asks this publisher for a keyframe on a video slot, so a
// subscriber that just started (or lost packets) can decode.
func (p *sfuPeer) requestKeyframe(slot int) {
	now := time.Now().UnixNano()
	last := p.lastPLI[slot].Load()
	if now-last < int64(keyframeMinInterval) || !p.lastPLI[slot].CompareAndSwap(last, now) { return }
	p.mu.Lock()
	pc, ssrc := p.pc, p.remoteSSRC[slot]
	p.mu.Unlock()
	if pc == nil || ssrc == 0 { return }
	_ = pc.WriteRTCP([]rtcp.Packet{&rtcp.PictureLossIndication{MediaSSRC: ssrc}})
}

// requestSubscribedKeyframes asks everyone this peer receives video from for
// a keyframe, once its connection is up.
func (p *sfuPeer) requestSubscribedKeyframes() {
	p.mu.Lock()
	var video []*forwardedTrack
	for ft := range p.subs {
		if sfuSlots[ft.slot].kind == webrtc.RTPCodecTypeVideo { video = append(video, ft) }
	}
	p.mu.Unlock()
	for _, ft := range video { ft.owner.requestKeyframe(ft.slot) }
}

// readSenderRTCP passes a subscriber's keyframe requests on to the publisher.
// Reading also keeps the interceptors (NACK, reports) running.
func readSenderRTCP(sender *webrtc.RTPSender, ft *forwardedTrack) {
	for {
		pkts, _, err := sender.ReadRTCP()
		if err != nil { return }
		for _, pkt := range pkts {
			switch pkt.(type) {
			case *rtcp.PictureLossIndication, *rtcp.FullIntraRequest:
				ft.owner.requestKeyframe(ft.slot)
			}
		}
	}
}

// send queues a message for this participant's socket. It never blocks, and
// is ignored once their socket is closed (see outbox.go).
func (p *sfuPeer) send(msg SignalMessage) {
	p.client.out.push(msg)
}
