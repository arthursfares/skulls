package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
)

// chatCipher encrypts chat messages at rest with AES-256-GCM.
//
// The key comes from CHAT_ENCRYPTION_KEY (32 random bytes, base64). Each row
// stores the id of the key that sealed it (a short hash of the key), so the key
// can be rotated: set the new one as CHAT_ENCRYPTION_KEY and list the previous
// ones in CHAT_ENCRYPTION_OLD_KEYS (comma-separated) to keep old messages
// readable. New messages always use the current key.
//
// This protects the database file (and its backups) on its own. It does not
// protect against someone who can read the server's environment.
type chatCipher struct {
	currentID string
	keys      map[string]cipher.AEAD // key id -> AEAD
}

func loadChatCipher() (*chatCipher, error) {
	raw := strings.TrimSpace(os.Getenv("CHAT_ENCRYPTION_KEY"))
	if raw == "" {
		return nil, errors.New("CHAT_ENCRYPTION_KEY is not set; generate one with: openssl rand -base64 32")
	}
	c := &chatCipher{keys: make(map[string]cipher.AEAD)}
	id, err := c.add(raw)
	if err != nil { return nil, fmt.Errorf("CHAT_ENCRYPTION_KEY: %w", err) }
	c.currentID = id
	for _, old := range strings.Split(os.Getenv("CHAT_ENCRYPTION_OLD_KEYS"), ",") {
		old = strings.TrimSpace(old)
		if old == "" { continue }
		if _, err := c.add(old); err != nil { return nil, fmt.Errorf("CHAT_ENCRYPTION_OLD_KEYS: %w", err) }
	}
	return c, nil
}

func (c *chatCipher) add(encoded string) (string, error) {
	key, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil { return "", errors.New("not valid base64") }
	if len(key) != 32 { return "", fmt.Errorf("must decode to 32 bytes, got %d", len(key)) }
	block, err := aes.NewCipher(key)
	if err != nil { return "", err }
	aead, err := cipher.NewGCM(block)
	if err != nil { return "", err }
	sum := sha256.Sum256(key)
	id := hex.EncodeToString(sum[:8])
	c.keys[id] = aead
	return id, nil
}

// NOTE. seal encrypts plaintext with the current key. aad (additional
// authenticated data) isn't stored in the ciphertext, but the same bytes must
// be given to open: it binds a ciphertext to its row, so it can't be copied
// into another room or attributed to someone else.
func (c *chatCipher) seal(plaintext, aad []byte) (keyID string, nonce, ciphertext []byte, err error) {
	aead := c.keys[c.currentID]
	nonce = make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil { return "", nil, nil, err }
	return c.currentID, nonce, aead.Seal(nil, nonce, plaintext, aad), nil
}

func (c *chatCipher) open(keyID string, nonce, ciphertext, aad []byte) ([]byte, error) {
	aead, ok := c.keys[keyID]
	if !ok { return nil, fmt.Errorf("unknown encryption key %s (missing from CHAT_ENCRYPTION_OLD_KEYS?)", keyID) }
	if len(nonce) != aead.NonceSize() { return nil, errors.New("bad nonce") }
	return aead.Open(nil, nonce, ciphertext, aad)
}
