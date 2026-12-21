package auth

import (
	"fmt"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// IDEPrefix marks an IDE session token on the wire. As with GSAPrefix, the
// prefix keeps Bearer routing unambiguous — pac_ → PAT, gsa_ → GSA,
// ide_ → IDE session, bare JWT → login session — and is the first gate IDE
// validation applies, so login-session JWTs, GSAs and PATs can never reach
// the IDE parser.
const IDEPrefix = "ide_"

// IDEClaims is the payload of an IDE session token (design §S10): the
// HttpOnly cookie guarding the openvscode-server proxy for one interactive
// session, scoped to exactly one session/project/user so a token minted for
// one IDE session can never reach another workspace.
type IDEClaims struct {
	jwt.RegisteredClaims
	Type      string `json:"typ"`
	SessionID string `json:"session_id"`
	ProjectID string `json:"project_id"`
	UserID    string `json:"user_id"`
}

// IDEMinter issues and verifies IDE session tokens.
type IDEMinter struct {
	secret []byte
}

// NewIDEMinter builds an IDE token minter.
func NewIDEMinter(secret string) *IDEMinter {
	return &IDEMinter{secret: []byte(secret)}
}

// Mint creates an IDE token scoped to one IDE session. It deliberately sets
// no exp: revocation is per-request session reload (stop/delete removes the
// row, and the next request stops resolving), so a fixed expiry would only
// add a window where a stopped session's token still validates — or force a
// TTL long enough to outlive the session it guards. Parse therefore requires
// no expiry, unlike GSAMinter.
func (m *IDEMinter) Mint(sessionID, projectID, userID string) (string, error) {
	claims := IDEClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			IssuedAt: jwt.NewNumericDate(time.Now()),
			Issuer:   "pacwai",
		},
		Type:      "ide",
		SessionID: sessionID,
		ProjectID: projectID,
		UserID:    userID,
	}
	tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(m.secret)
	if err != nil {
		return "", fmt.Errorf("sign: %w", err)
	}
	return IDEPrefix + tok, nil
}

// Parse validates an IDE token. The prefix guard comes first (see IDEPrefix);
// the key function is HMAC-only; the issuer must be "pacwai"; typ must be
// "ide"; and every scoped claim must be non-empty — a token missing one of
// them cannot be scoped to a session, so it is refused rather than treated as
// wildcard. No exp is required or enforced (see Mint).
func (m *IDEMinter) Parse(token string) (*IDEClaims, error) {
	if !strings.HasPrefix(token, IDEPrefix) {
		return nil, fmt.Errorf("not an ide token")
	}
	claims := &IDEClaims{}
	tok, err := jwt.ParseWithClaims(strings.TrimPrefix(token, IDEPrefix), claims, func(t *jwt.Token) (any, error) {
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("unexpected signing method %v", t.Header["alg"])
		}
		return m.secret, nil
	}, jwt.WithIssuer("pacwai"))
	if err != nil {
		return nil, fmt.Errorf("parse: %w", err)
	}
	if !tok.Valid {
		return nil, fmt.Errorf("invalid token")
	}
	if claims.Type != "ide" {
		return nil, fmt.Errorf("not an ide token")
	}
	if claims.SessionID == "" || claims.ProjectID == "" || claims.UserID == "" {
		return nil, fmt.Errorf("missing ide scope")
	}
	return claims, nil
}
