package auth

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
)

func TestGenerateAIToken(t *testing.T) {
	if AIPrefix != "ai_" {
		t.Fatalf("AIPrefix = %q, want %q", AIPrefix, "ai_")
	}

	plaintext, hash, err := GenerateAIToken()
	if err != nil {
		t.Fatalf("GenerateAIToken: %v", err)
	}
	if len(plaintext) != len(AIPrefix)+64 {
		t.Fatalf("plaintext length = %d, want %d", len(plaintext), len(AIPrefix)+64)
	}
	if !strings.HasPrefix(plaintext, AIPrefix) {
		t.Fatalf("plaintext prefix = %q, want %q", plaintext[:len(AIPrefix)], AIPrefix)
	}

	body := plaintext[len(AIPrefix):]
	decoded, err := hex.DecodeString(body)
	if err != nil {
		t.Fatalf("token body is not lowercase hex %q: %v", body, err)
	}
	if len(decoded) != 32 {
		t.Fatalf("decoded token body length = %d, want 32", len(decoded))
	}

	sum := sha256.Sum256([]byte(plaintext))
	wantHash := hex.EncodeToString(sum[:])
	if hash != wantHash {
		t.Fatalf("GenerateAIToken hash = %q, want %q", hash, wantHash)
	}
	if got := HashAIToken(plaintext); got != hash {
		t.Fatalf("HashAIToken(plaintext) = %q, want generated hash %q", got, hash)
	}

	otherPlaintext, otherHash, err := GenerateAIToken()
	if err != nil {
		t.Fatalf("second GenerateAIToken: %v", err)
	}
	if otherPlaintext == plaintext {
		t.Fatal("GenerateAIToken returned duplicate plaintext")
	}
	if otherHash == hash {
		t.Fatal("GenerateAIToken returned duplicate hash")
	}
}

func TestHashAIToken(t *testing.T) {
	const plaintext = "ai_0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	sum := sha256.Sum256([]byte(plaintext))
	want := hex.EncodeToString(sum[:])

	got := HashAIToken(plaintext)
	if got != want {
		t.Fatalf("HashAIToken(%q) = %q, want %q", plaintext, got, want)
	}
	if repeated := HashAIToken(plaintext); repeated != got {
		t.Fatalf("HashAIToken is not deterministic: first=%q, second=%q", got, repeated)
	}
}
