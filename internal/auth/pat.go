package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
)

const (
	// PATPrefix marks a personal access token.
	PATPrefix = "pac_"
	patBytes  = 32
)

// GeneratePAT returns a fresh plaintext token and its sha256 hash (the only
// value ever stored in pat.token_hash). It is retained as a pure primitive
// for future out-of-band PAT provisioning: no production handler currently
// calls it (the API PAT-creation route is a 409 stub).
func GeneratePAT() (plaintext, hash string, err error) {
	b := make([]byte, patBytes)
	if _, err := rand.Read(b); err != nil {
		return "", "", fmt.Errorf("rand: %w", err)
	}
	plaintext = PATPrefix + hex.EncodeToString(b)
	sum := sha256.Sum256([]byte(plaintext))
	return plaintext, hex.EncodeToString(sum[:]), nil
}

// HashPAT hashes a presented plaintext token for lookup.
func HashPAT(plaintext string) string {
	sum := sha256.Sum256([]byte(plaintext))
	return hex.EncodeToString(sum[:])
}
