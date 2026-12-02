package main

import (
	"log"
	"os"
	"strings"
)

// ALLOWED_USERS (optional): comma-separated usernames allowed to register and
// log in, like an OAuth app in testing mode. Unset or empty: anyone can.
// Matching ignores case. It's read at startup; sessions live in memory, so
// the restart that applies a new list also logs out anyone taken off it.
var allowedUsers = parseAllowedUsers(os.Getenv("ALLOWED_USERS"))

func parseAllowedUsers(raw string) map[string]bool {
	users := make(map[string]bool)
	for _, name := range strings.Split(raw, ",") {
		if name = strings.ToLower(strings.TrimSpace(name)); name != "" { users[name] = true }
	}
	if len(users) == 0 { return nil }
	return users
}

// NOTE. userAllowed reports whether username may register or log in.
func userAllowed(username string) bool {
	return allowedUsers == nil || allowedUsers[strings.ToLower(strings.TrimSpace(username))]
}

func logAllowedUsers() {
	if allowedUsers == nil { log.Println("ALLOWED_USERS unset: anyone can register and log in"); return }
	log.Printf("ALLOWED_USERS: %d usernames may register and log in", len(allowedUsers))
}
