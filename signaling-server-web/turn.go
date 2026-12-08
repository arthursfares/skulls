package main

// turn.go: the ICE servers handed to web clients in "welcome".
//
// STUN alone can't connect peers behind strict NATs or firewalls that block
// UDP. A TURN server relays for them. Credentials are short-lived and made
// here from a secret shared with the TURN server (the "TURN REST API" scheme
// coturn supports with use-auth-secret), so no long-lived TURN password ever
// reaches a browser:
//
//   username   = "<expiry unix time>:<skulls username>"
//   credential = base64(HMAC-SHA1(TURN_SECRET, username))
//
// Configuration:
//
//   - TURN_URLS: comma-separated TURN URLs, e.g.
//     "turn:turn.example.com:3478?transport=udp,turn:turn.example.com:3478?transport=tcp"
//   - TURN_SECRET: coturn's static-auth-secret
//   - STUN_URLS: optional, comma-separated; defaults to Google's public STUN

import (
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"log"
	"os"
	"strconv"
	"strings"
	"time"
)

// turnCredentialTTL is how long a TURN credential works. A reconnect gets a
// fresh one; allocations made before expiry keep working until they close.
const turnCredentialTTL = 12 * time.Hour

type ICEServer struct {
	URLs       []string `json:"urls"`
	Username   string   `json:"username,omitempty"`
	Credential string   `json:"credential,omitempty"`
}

var (
	stunURLs   = []string{"stun:stun.l.google.com:19302"}
	turnURLs   []string
	turnSecret string
)

func splitList(v string) []string {
	var out []string
	for _, s := range strings.Split(v, ",") {
		if s = strings.TrimSpace(s); s != "" { out = append(out, s) }
	}
	return out
}

// NOTE. loadICEConfig reads STUN_URLS, TURN_URLS and TURN_SECRET.
func loadICEConfig() {
	if v := splitList(os.Getenv("STUN_URLS")); len(v) > 0 { stunURLs = v }
	turnURLs = splitList(os.Getenv("TURN_URLS"))
	turnSecret = os.Getenv("TURN_SECRET")
	switch {
	case len(turnURLs) > 0 && turnSecret != "":
		log.Println("TURN:", strings.Join(turnURLs, ", "))
	case len(turnURLs) > 0 || turnSecret != "":
		log.Println("TURN: off (set both TURN_URLS and TURN_SECRET)")
		turnURLs = nil
	default:
		log.Println("TURN: off (STUN only)")
	}
}

// NOTE. iceServersFor returns the ICE servers for username's WebRTC
// connections, with fresh TURN credentials when TURN is configured.
func iceServersFor(username string) []ICEServer {
	servers := []ICEServer{{URLs: stunURLs}}
	if len(turnURLs) == 0 { return servers }
	user := strconv.FormatInt(time.Now().Add(turnCredentialTTL).Unix(), 10) + ":" + username
	mac := hmac.New(sha1.New, []byte(turnSecret))
	mac.Write([]byte(user))
	return append(servers, ICEServer{
		URLs:       turnURLs,
		Username:   user,
		Credential: base64.StdEncoding.EncodeToString(mac.Sum(nil)),
	})
}
