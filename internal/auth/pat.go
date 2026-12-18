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

// GeneratePAT returns the plaintext token (returned once) and its sha256
// hash (stored).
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
