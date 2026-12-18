package auth

import (
	"fmt"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// GSAPrefix marks a run-scoped agent token (GSA) on the wire. The prefix
// keeps Bearer routing unambiguous — pac_ → PAT, gsa_ → GSA, bare JWT →
// session — and is the first gate GSA validation applies, so session JWTs
// and PATs can never reach the GSA parser.
const GSAPrefix = "gsa_"

// GSAClaims is the payload of a run-scoped GSA token (design §6): the
// sandboxed agent pod (S5-c K8s runner) holds no credentials beyond this
// token, scoped to exactly one run/seed/project/stage so a token for one
// run can never write to another.
type GSAClaims struct {
	jwt.RegisteredClaims
	Type      string `json:"typ"`
	RunID     string `json:"run_id"`
	SeedID    string `json:"seed_id"`
	ProjectID string `json:"project_id"`
	Stage     string `json:"stage"`
}

// GSAMinter issues and verifies run-scoped GSA tokens.
type GSAMinter struct {
	secret []byte
}

// NewGSAMinter builds a GSA token minter.
func NewGSAMinter(secret string) *GSAMinter {
	return &GSAMinter{secret: []byte(secret)}
}

// Mint creates a GSA token scoped to one run. The S5-c runner mints with
// TTL = run deadline + 5m margin: the design's "1 h" assumed the 30m
// default run timeout, and aligning the TTL with the actual deadline keeps
// a long PACWAI_RUN_TIMEOUT reporting-capable (design §6: the token must
// outlive the run, no longer). A negative ttl is deliberately NOT rejected
// here — it yields a token whose exp is in the past, which Parse then
// refuses.
func (m *GSAMinter) Mint(runID, seedID, projectID, stage string, ttl time.Duration) (string, error) {
	now := time.Now()
	claims := GSAClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(ttl)),
			Issuer:    "pacwai",
		},
		Type:      "gsa",
		RunID:     runID,
		SeedID:    seedID,
		ProjectID: projectID,
		Stage:     stage,
	}
	tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(m.secret)
	if err != nil {
		return "", fmt.Errorf("sign: %w", err)
	}
	return GSAPrefix + tok, nil
}

// Parse validates a GSA token. The prefix guard comes first (see
// GSAPrefix); the exp claim is REQUIRED — a token without an expiry is
// rejected (design §6: the token is ephemeral) — and expiry is enforced.
func (m *GSAMinter) Parse(token string) (*GSAClaims, error) {
	if !strings.HasPrefix(token, GSAPrefix) {
		return nil, fmt.Errorf("not a gsa token")
	}
	claims := &GSAClaims{}
	tok, err := jwt.ParseWithClaims(strings.TrimPrefix(token, GSAPrefix), claims, func(t *jwt.Token) (any, error) {
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("unexpected signing method %v", t.Header["alg"])
		}
		return m.secret, nil
	}, jwt.WithIssuer("pacwai"), jwt.WithExpirationRequired())
	if err != nil {
		return nil, fmt.Errorf("parse: %w", err)
	}
	if !tok.Valid {
		return nil, fmt.Errorf("invalid token")
	}
	if claims.Type != "gsa" {
		return nil, fmt.Errorf("not a gsa token")
	}
	return claims, nil
}
