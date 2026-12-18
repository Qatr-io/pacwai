package crypto

import (
	"bytes"
	"strings"
	"testing"
)

func TestRoundTrip(t *testing.T) {
	key, err := KeyFromSecret("0123456789abcdef0123456789abcdef-extra")
	if err != nil {
		t.Fatal(err)
	}
	blob, err := Encrypt(key, "sk-secret-value")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(blob, []byte("sk-secret-value")) {
		t.Fatal("ciphertext leaks plaintext")
	}
	got, err := Decrypt(key, blob)
	if err != nil {
		t.Fatal(err)
	}
	if got != "sk-secret-value" {
		t.Fatalf("roundtrip = %q", got)
	}
}

func TestWrongKeyFails(t *testing.T) {
	k1, _ := KeyFromSecret("0123456789abcdef0123456789abcdef-extra")
	k2, _ := KeyFromSecret("ffffffffffffffffffffffffffffffff-extra")
	blob, err := Encrypt(k1, "sk-secret-value")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Decrypt(k2, blob); err == nil {
		t.Fatal("expected failure with wrong key")
	}
}

func TestTamperFails(t *testing.T) {
	key, _ := KeyFromSecret("0123456789abcdef0123456789abcdef-extra")
	blob, err := Encrypt(key, "sk-secret-value")
	if err != nil {
		t.Fatal(err)
	}
	blob[len(blob)-1] ^= 0x01
	if _, err := Decrypt(key, blob); err == nil {
		t.Fatal("expected failure on tampered ciphertext")
	}
	if _, err := Decrypt(key, blob[:3]); err == nil {
		t.Fatal("expected failure on truncated blob")
	}
}

func TestShortSecretRejected(t *testing.T) {
	if _, err := KeyFromSecret(strings.Repeat("x", 31)); err == nil {
		t.Fatal("expected failure for short secret")
	}
	if _, err := KeyFromSecret(strings.Repeat("x", 32)); err != nil {
		t.Fatal(err)
	}
}
