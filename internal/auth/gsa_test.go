package auth

import (
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// gsaTestSecret is a 32-byte key, matching the shape used by the session
// tests in auth_test.go.
const gsaTestSecret = "0123456789abcdef0123456789abcdef"

func TestGSAMintParseRoundtrip(t *testing.T) {
	m := NewGSAMinter(gsaTestSecret)
	t0 := time.Now()
	tok, err := m.Mint("run_x", "sd_x", "prj_x", "ideate", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(tok, "gsa_") {
		t.Fatalf("wire format: token must start with %q, got %q", "gsa_", tok)
	}
	claims, err := m.Parse(tok)
	if err != nil {
		t.Fatal(err)
	}
	if claims.Type != "gsa" {
		t.Errorf("Type = %q, want %q", claims.Type, "gsa")
	}
	if claims.RunID != "run_x" {
		t.Errorf("RunID = %q, want %q", claims.RunID, "run_x")
	}
	if claims.SeedID != "sd_x" {
		t.Errorf("SeedID = %q, want %q", claims.SeedID, "sd_x")
	}
	if claims.ProjectID != "prj_x" {
		t.Errorf("ProjectID = %q, want %q", claims.ProjectID, "prj_x")
	}
	if claims.Stage != "ideate" {
		t.Errorf("Stage = %q, want %q", claims.Stage, "ideate")
	}
	if claims.Issuer != "pacwai" {
		t.Errorf("Issuer = %q, want %q", claims.Issuer, "pacwai")
	}
	if claims.ExpiresAt == nil {
		t.Fatal("ExpiresAt must be set")
	}
	// exp must be ≈ mint time + ttl (NumericDate truncates to the second,
	// hence the few-seconds tolerance).
	if d := claims.ExpiresAt.Time.Sub(t0) - time.Hour; d < -5*time.Second || d > 5*time.Second {
		t.Errorf("ExpiresAt = %v, want ≈ %v (drift %v)", claims.ExpiresAt.Time, t0.Add(time.Hour), d)
	}
}

func TestGSARejectsForeignTokens(t *testing.T) {
	m := NewGSAMinter(gsaTestSecret)

	// A bare session-style JWT (RegisteredClaims only) signed with the same
	// secret and issuer: perfectly valid as a session token, but it has no
	// gsa_ prefix and no typ="gsa", so GSA Parse must refuse it.
	sessionJWT, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.RegisteredClaims{
		Subject:   "usr_x",
		Issuer:    "pacwai",
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
	}).SignedString([]byte(gsaTestSecret))
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		tok  string
	}{
		{"empty", ""},
		{"garbage", "garbage"},
		{"session JWT without prefix", sessionJWT},
		{"pat-prefixed", "pac_notajwt"},
		{"prefix only", "gsa_"},
		{"gsa_ garbage", "gsa_notajwt"},
		{"gsa_ + session JWT (composite attack)", "gsa_" + sessionJWT},
	}
	for _, tc := range cases {
		if claims, err := m.Parse(tc.tok); err == nil {
			t.Errorf("%s: Parse(%q) must fail, got claims %+v", tc.name, tc.tok, claims)
		}
	}
}

func TestGSAExpired(t *testing.T) {
	m := NewGSAMinter(gsaTestSecret)
	tok, err := m.Mint("run_x", "sd_x", "prj_x", "ideate", -time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Parse(tok); err == nil {
		t.Fatal("token with past expiry must be rejected")
	}
}

func TestGSARejectsMissingExp(t *testing.T) {
	m := NewGSAMinter(gsaTestSecret)
	// A GSA token without an exp claim: design §6 says the token is
	// ephemeral, so Parse requires exp and rejects this even though the
	// signature and typ are valid.
	tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, GSAClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer: "pacwai",
			// no ExpiresAt — exp is required
		},
		Type:      "gsa",
		RunID:     "run_x",
		SeedID:    "sd_x",
		ProjectID: "prj_x",
		Stage:     "ideate",
	}).SignedString([]byte(gsaTestSecret))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Parse("gsa_" + tok); err == nil {
		t.Fatal("token without exp must be rejected (exp is required)")
	}
}

func TestGSABadSignature(t *testing.T) {
	a := NewGSAMinter("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	b := NewGSAMinter("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	tok, err := a.Mint("run_x", "sd_x", "prj_x", "ideate", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Parse(tok); err == nil {
		t.Fatal("token signed with a different secret must be rejected")
	}

	// Tamper with the payload segment of a token minted by a: the signature
	// no longer matches, so even a (the correct minter) must reject it.
	parts := strings.Split(strings.TrimPrefix(tok, "gsa_"), ".")
	if len(parts) != 3 || parts[1] == "" {
		t.Fatalf("expected compact JWT with non-empty payload, got %q", tok)
	}
	payload := []byte(parts[1])
	if payload[0] == 'A' {
		payload[0] = 'B'
	} else {
		payload[0] = 'A'
	}
	tampered := "gsa_" + parts[0] + "." + string(payload) + "." + parts[2]
	if _, err := a.Parse(tampered); err == nil {
		t.Fatal("tampered payload must be rejected")
	}
}

func TestGSATypMismatch(t *testing.T) {
	m := NewGSAMinter(gsaTestSecret)
	for _, typ := range []string{"session", ""} {
		tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, GSAClaims{
			RegisteredClaims: jwt.RegisteredClaims{
				Issuer:    "pacwai",
				ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
			},
			Type:      typ,
			RunID:     "run_x",
			SeedID:    "sd_x",
			ProjectID: "prj_x",
			Stage:     "ideate",
		}).SignedString([]byte(gsaTestSecret))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := m.Parse("gsa_" + tok); err == nil {
			t.Errorf("typ=%q: token with typ != %q must be rejected even with a valid signature", typ, "gsa")
		}
	}
}

func TestGSAPrefixConstant(t *testing.T) {
	if GSAPrefix != "gsa_" {
		t.Errorf("GSAPrefix = %q, want %q", GSAPrefix, "gsa_")
	}
	m := NewGSAMinter(gsaTestSecret)
	tok, err := m.Mint("run_x", "sd_x", "prj_x", "ideate", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(tok, GSAPrefix) {
		t.Fatalf("Mint output must start with GSAPrefix %q", GSAPrefix)
	}
}
