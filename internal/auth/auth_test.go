package auth

import (
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func TestPasswordRoundtrip(t *testing.T) {
	hash, err := HashPassword("correct horse battery staple")
	if err != nil {
		t.Fatal(err)
	}
	if !VerifyPassword(hash, "correct horse battery staple") {
		t.Fatal("verify: expected match")
	}
	if VerifyPassword(hash, "correct horse battery stapel") {
		t.Fatal("verify: expected mismatch")
	}
	if VerifyPassword("garbage", "correct horse battery staple") {
		t.Fatal("verify: malformed hash must fail, not panic")
	}
}

func TestGeneratePAT(t *testing.T) {
	plaintext, hash, err := GeneratePAT()
	if err != nil {
		t.Fatal(err)
	}
	if len(plaintext) < len(PATPrefix)+64 || plaintext[:len(PATPrefix)] != PATPrefix {
		t.Fatalf("unexpected plaintext shape %q", plaintext[:min(len(plaintext), 10)]+"…")
	}
	if HashPAT(plaintext) != hash {
		t.Fatal("HashPAT(plaintext) must equal stored hash")
	}
	other, otherHash, _ := GeneratePAT()
	if other == plaintext || otherHash == hash {
		t.Fatal("tokens must be unique")
	}
}

func TestSessionsRoundtrip(t *testing.T) {
	s := NewSessions("0123456789abcdef0123456789abcdef", 30*24*time.Hour)
	tok, exp, err := s.Issue("usr_1234567890ab")
	if err != nil {
		t.Fatal(err)
	}
	if !exp.After(time.Now()) {
		t.Fatal("expiry must be in the future")
	}
	id, err := s.Verify(tok)
	if err != nil {
		t.Fatal(err)
	}
	if id != "usr_1234567890ab" {
		t.Fatalf("subject = %q", id)
	}
}

func TestSessionsRejectsBadTokens(t *testing.T) {
	s := NewSessions("0123456789abcdef0123456789abcdef", time.Hour)
	if _, err := s.Verify("not.a.token"); err == nil {
		t.Fatal("expected error for garbage token")
	}
	tok, _, _ := s.Issue("usr_1234567890ab")
	other := NewSessions("ffffffffffffffffffffffffffffffff", time.Hour)
	if _, err := other.Verify(tok); err == nil {
		t.Fatal("token signed with a different secret must be rejected")
	}
}

func TestSessionsAcceptsOnlySessionTokenTypes(t *testing.T) {
	const secret = "0123456789abcdef0123456789abcdef"
	s := NewSessions(secret, time.Hour)

	cases := []struct {
		name    string
		typ     string
		wantErr bool
	}{
		{name: "legacy token without typ"},
		{name: "session", typ: "session"},
		{name: "ide", typ: "ide", wantErr: true},
		{name: "gsa", typ: "gsa", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			claims := jwt.MapClaims{
				"sub": "usr_1234567890ab",
				"iss": "pacwai",
			}
			if tc.typ != "" {
				claims["typ"] = tc.typ
			}
			tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(secret))
			if err != nil {
				t.Fatal(err)
			}

			got, err := s.Verify(tok)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("Verify accepted token with typ=%q, subject=%q", tc.typ, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("Verify rejected accepted session token: %v", err)
			}
			if got != "usr_1234567890ab" {
				t.Fatalf("subject = %q, want %q", got, "usr_1234567890ab")
			}
		})
	}
}
