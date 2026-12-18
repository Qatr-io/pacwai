// Package crypto provides AES-256-GCM encryption for secrets at rest.
// The AES key is derived from the instance secret (PACWAI_SECRET_KEY,
// SHA-256), so rotating the environment key invalidates stored secrets by
// design — same convention as the M2 model_provider / repo tokens.
package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"io"
)

// KeyFromSecret derives the 32-byte AES key from the instance secret.
func KeyFromSecret(secret string) ([]byte, error) {
	if len(secret) < 32 {
		return nil, errors.New("secret key must be at least 32 chars")
	}
	sum := sha256.Sum256([]byte(secret))
	return sum[:], nil
}

// Encrypt returns nonce || ciphertext under key (AES-256-GCM).
func Encrypt(key []byte, plaintext string) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, err
	}
	return gcm.Seal(nonce, nonce, []byte(plaintext), nil), nil
}

// Decrypt reverses Encrypt. A wrong key, a truncated blob or a tampered
// ciphertext all fail with the same generic error (no oracle).
func Decrypt(key []byte, blob []byte) (string, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	if len(blob) < gcm.NonceSize() {
		return "", errors.New("decrypt failed")
	}
	nonce, ct := blob[:gcm.NonceSize()], blob[gcm.NonceSize():]
	plain, err := gcm.Open(nil, nonce, ct, nil)
	if err != nil {
		return "", errors.New("decrypt failed")
	}
	return string(plain), nil
}
