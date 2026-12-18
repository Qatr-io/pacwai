package auth

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"
)

const (
	// SessionCookie is the name of the httpOnly session cookie.
	SessionCookie = "pacwai_session"
)

type ctxKeyType int

const ctxKeyActor ctxKeyType = iota

// ErrUnauthenticated is returned by the middleware when no valid
// credential is presented.
var ErrUnauthenticated = errors.New("unauthenticated")

// PATLookup resolves a sha256 token hash to a user ID.
type PATLookup func(ctx context.Context, hash string) (string, error)

// Authenticator resolves the acting user from a Bearer token (JWT or PAT)
// or the session cookie.
type Authenticator struct {
	sessions  *Sessions
	patLookup PATLookup
}

// NewAuthenticator builds the request authenticator.
func NewAuthenticator(sessions *Sessions, patLookup PATLookup) *Authenticator {
	return &Authenticator{sessions: sessions, patLookup: patLookup}
}

// UserID extracts the acting user from the context (set by Middleware).
func UserID(ctx context.Context) (string, error) {
	id, ok := ctx.Value(ctxKeyActor).(string)
	if !ok || id == "" {
		return "", ErrUnauthenticated
	}
	return id, nil
}

func (a *Authenticator) resolve(ctx context.Context, r *http.Request) (string, error) {
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		token := strings.TrimSpace(strings.TrimPrefix(h, "Bearer "))
		if strings.HasPrefix(token, PATPrefix) {
			return a.patLookup(ctx, HashPAT(token))
		}
		if id, err := a.sessions.Verify(token); err == nil {
			return id, nil
		}
		return "", ErrUnauthenticated
	}
	if c, err := r.Cookie(SessionCookie); err == nil && c.Value != "" {
		if id, err := a.sessions.Verify(c.Value); err == nil {
			return id, nil
		}
	}
	return "", ErrUnauthenticated
}

// Middleware enforces authentication and injects the actor into context.
func (a *Authenticator) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, err := a.resolve(r.Context(), r)
		if err != nil {
			http.Error(w, `{"error":{"code":"unauthenticated","message":"missing or invalid credentials"}}`, http.StatusUnauthorized)
			return
		}
		ctx := context.WithValue(r.Context(), ctxKeyActor, id)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// SetSessionCookie writes the session cookie.
func SetSessionCookie(w http.ResponseWriter, token string, ttl time.Duration, secure bool) {
	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookie,
		Value:    token,
		Path:     "/",
		MaxAge:   int(ttl.Seconds()),
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
	})
}

// ClearSessionCookie expires the session cookie.
func ClearSessionCookie(w http.ResponseWriter, secure bool) {
	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookie,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
	})
}
