package auth

import (
	"strings"
	"testing"

	"github.com/golang-jwt/jwt/v5"
)

const ideTestSecret = "0123456789abcdef0123456789abcdef"

// ideTestClaims defines the expected IDE token payload independently of the
// production claims type so invalid-token fixtures remain explicit.
type ideTestClaims struct {
	jwt.RegisteredClaims
	Type      string `json:"typ"`
	SessionID string `json:"session_id"`
	ProjectID string `json:"project_id"`
	UserID    string `json:"user_id"`
}

func TestIDEMintParseRoundtrip(t *testing.T) {
	m := NewIDEMinter(ideTestSecret)
	tok, err := m.Mint("ses_123", "prj_456", "usr_789")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(tok, "ide_") {
		t.Fatalf("token must start with %q, got %q", "ide_", tok)
	}

	claims, err := m.Parse(tok)
	if err != nil {
		t.Fatal(err)
	}
	if claims.Type != "ide" {
		t.Errorf("Type = %q, want %q", claims.Type, "ide")
	}
	if claims.SessionID != "ses_123" {
		t.Errorf("SessionID = %q, want %q", claims.SessionID, "ses_123")
	}
	if claims.ProjectID != "prj_456" {
		t.Errorf("ProjectID = %q, want %q", claims.ProjectID, "prj_456")
	}
	if claims.UserID != "usr_789" {
		t.Errorf("UserID = %q, want %q", claims.UserID, "usr_789")
	}
}

func TestIDEParseDoesNotRequireExpiration(t *testing.T) {
	m := NewIDEMinter(ideTestSecret)
	tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, ideTestClaims{
		RegisteredClaims: jwt.RegisteredClaims{Issuer: "pacwai"},
		Type:             "ide",
		SessionID:        "ses_123",
		ProjectID:        "prj_456",
		UserID:           "usr_789",
	}).SignedString([]byte(ideTestSecret))
	if err != nil {
		t.Fatal(err)
	}

	claims, err := m.Parse("ide_" + tok)
	if err != nil {
		t.Fatalf("token without a fixed exp must be parseable: %v", err)
	}
	if claims.SessionID != "ses_123" || claims.ProjectID != "prj_456" || claims.UserID != "usr_789" {
		t.Fatalf("unexpected claims: %+v", claims)
	}
}

func TestIDEParseRejectsWrongPrefix(t *testing.T) {
	m := NewIDEMinter(ideTestSecret)
	tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, ideTestClaims{
		RegisteredClaims: jwt.RegisteredClaims{Issuer: "pacwai"},
		Type:             "ide",
		SessionID:        "ses_123",
		ProjectID:        "prj_456",
		UserID:           "usr_789",
	}).SignedString([]byte(ideTestSecret))
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		tok  string
	}{
		{"bare JWT", tok},
		{"gsa prefix", "gsa_" + tok},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if claims, err := m.Parse(tc.tok); err == nil {
				t.Fatalf("Parse accepted token without ide_ prefix, got claims %+v", claims)
			}
		})
	}
}

func TestIDEParseRejectsWrongType(t *testing.T) {
	m := NewIDEMinter(ideTestSecret)
	for _, typ := range []string{"session", "gsa", ""} {
		t.Run("typ="+typ, func(t *testing.T) {
			tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, ideTestClaims{
				RegisteredClaims: jwt.RegisteredClaims{Issuer: "pacwai"},
				Type:             typ,
				SessionID:        "ses_123",
				ProjectID:        "prj_456",
				UserID:           "usr_789",
			}).SignedString([]byte(ideTestSecret))
			if err != nil {
				t.Fatal(err)
			}
			if claims, err := m.Parse("ide_" + tok); err == nil {
				t.Fatalf("token with typ=%q must be rejected, got claims %+v", typ, claims)
			}
		})
	}
}

func TestIDEParseRejectsMissingClaims(t *testing.T) {
	m := NewIDEMinter(ideTestSecret)
	cases := []struct {
		name   string
		claims ideTestClaims
	}{
		{
			name: "session ID",
			claims: ideTestClaims{
				RegisteredClaims: jwt.RegisteredClaims{Issuer: "pacwai"},
				Type:             "ide",
				ProjectID:        "prj_456",
				UserID:           "usr_789",
			},
		},
		{
			name: "project ID",
			claims: ideTestClaims{
				RegisteredClaims: jwt.RegisteredClaims{Issuer: "pacwai"},
				Type:             "ide",
				SessionID:        "ses_123",
				UserID:           "usr_789",
			},
		},
		{
			name: "user ID",
			claims: ideTestClaims{
				RegisteredClaims: jwt.RegisteredClaims{Issuer: "pacwai"},
				Type:             "ide",
				SessionID:        "ses_123",
				ProjectID:        "prj_456",
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, tc.claims).SignedString([]byte(ideTestSecret))
			if err != nil {
				t.Fatal(err)
			}
			if claims, err := m.Parse("ide_" + tok); err == nil {
				t.Fatalf("token with missing %s must be rejected, got claims %+v", tc.name, claims)
			}
		})
	}
}

func TestIDEParseRejectsBadSignature(t *testing.T) {
	a := NewIDEMinter("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	b := NewIDEMinter("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	tok, err := a.Mint("ses_123", "prj_456", "usr_789")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Parse(tok); err == nil {
		t.Fatal("token signed with a different secret must be rejected")
	}

	parts := strings.Split(strings.TrimPrefix(tok, "ide_"), ".")
	if len(parts) != 3 || parts[2] == "" {
		t.Fatalf("expected compact JWT with non-empty signature, got %q", tok)
	}
	signature := []byte(parts[2])
	if signature[0] == 'A' {
		signature[0] = 'B'
	} else {
		signature[0] = 'A'
	}
	tampered := "ide_" + parts[0] + "." + parts[1] + "." + string(signature)
	if _, err := a.Parse(tampered); err == nil {
		t.Fatal("tampered signature must be rejected")
	}
}
