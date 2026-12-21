package auth

import (
	"fmt"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// sessionType is the typ claim of a login-session token. The claim is the
// kind discriminator that keeps tokens sharing the JWT secret from being
// swapped for one another: Verify accepts only "session" (and "" for tokens
// issued before the claim existed) and refuses "ide"/"gsa" tokens even when
// their signature and subject are valid.
const sessionType = "session"

// sessionClaims is the payload of a login-session token: the registered
// claims plus the token-kind discriminator.
type sessionClaims struct {
	jwt.RegisteredClaims
	Type string `json:"typ"`
}

// Sessions issues and verifies stateless JWT session tokens.
type Sessions struct {
	secret []byte
	ttl    time.Duration
}

// NewSessions builds a JWT signer.
func NewSessions(secret string, ttl time.Duration) *Sessions {
	return &Sessions{secret: []byte(secret), ttl: ttl}
}

// Issue creates a session token for a user, returning it with its expiry.
func (s *Sessions) Issue(userID string) (string, time.Time, error) {
	now := time.Now()
	exp := now.Add(s.ttl)
	claims := sessionClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			Subject:   userID,
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(exp),
			Issuer:    "pacwai",
		},
		Type: sessionType,
	}
	tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(s.secret)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("sign: %w", err)
	}
	return tok, exp, nil
}

// Verify validates a token and returns the user ID. Tokens of any other kind
// (typ "ide", "gsa", …) are refused even with a valid signature and subject:
// a scope-limited token must never authenticate as a login session.
func (s *Sessions) Verify(token string) (string, error) {
	claims := &sessionClaims{}
	tok, err := jwt.ParseWithClaims(token, claims, func(t *jwt.Token) (any, error) {
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("unexpected signing method %v", t.Header["alg"])
		}
		return s.secret, nil
	}, jwt.WithIssuer("pacwai"))
	if err != nil {
		return "", fmt.Errorf("parse: %w", err)
	}
	if !tok.Valid {
		return "", fmt.Errorf("invalid token")
	}
	if claims.Type != "" && claims.Type != sessionType {
		return "", fmt.Errorf("not a session token")
	}
	if claims.Subject == "" {
		return "", fmt.Errorf("missing subject")
	}
	return claims.Subject, nil
}
