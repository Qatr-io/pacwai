package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
)

const (
	// AIPrefix marks a generated AI token.
	AIPrefix = "ai_"
	aiBytes  = 32
)

// GenerateAIToken returns the plaintext token (returned once) and its sha256
// hash (stored).
func GenerateAIToken() (plaintext, hash string, err error) {
	b := make([]byte, aiBytes)
	if _, err := rand.Read(b); err != nil {
		return "", "", fmt.Errorf("rand: %w", err)
	}
	plaintext = AIPrefix + hex.EncodeToString(b)
	sum := sha256.Sum256([]byte(plaintext))
	return plaintext, hex.EncodeToString(sum[:]), nil
}

// HashAIToken hashes a presented plaintext token for lookup.
func HashAIToken(plaintext string) string {
	sum := sha256.Sum256([]byte(plaintext))
	return hex.EncodeToString(sum[:])
}
