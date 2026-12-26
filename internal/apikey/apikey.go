// Package apikey generates and hashes Bawaba API keys.
package apikey

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
)

// prefix makes a leaked key easy to recognise in code or logs.
const prefix = "bwb_"

// New returns a random key made from 32 random bytes (256 bits).
func New() string {
	b := make([]byte, 32)
	rand.Read(b) // never returns an error: Go stops the program if it fails
	return prefix + base64.RawURLEncoding.EncodeToString(b)
}

// Hash returns the SHA-256 of a key, the only form we store.
func Hash(key string) []byte {
	sum := sha256.Sum256([]byte(key))
	return sum[:]
}
