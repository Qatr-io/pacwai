// Package api exposes the pacwai REST API (chi router, JSON handlers).
package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/Qatr-io/pacwai/internal/auth"
	"github.com/Qatr-io/pacwai/internal/config"
	"github.com/Qatr-io/pacwai/internal/org"
)

type ctxKey int

const (
	ctxKeyActorUser ctxKey = iota
)

// Handler bundles dependencies for the HTTP handlers.
type Handler struct {
	svc      *org.Service
	auth     *auth.Authenticator
	sessions *auth.Sessions
	cfg      *config.Config
}

// New builds the handler set.
func New(svc *org.Service, a *auth.Authenticator, sessions *auth.Sessions, cfg *config.Config) *Handler {
	return &Handler{svc: svc, auth: a, sessions: sessions, cfg: cfg}
}

// actorUser returns the authenticated user injected by loadActor.
func actorUser(r *http.Request) (*org.User, error) {
	u, ok := r.Context().Value(ctxKeyActorUser).(*org.User)
	if !ok {
		return nil, errors.New("no actor")
	}
	return u, nil
}

// actorID returns the authenticated user's ID.
func actorID(r *http.Request) string {
	u, _ := actorUser(r)
	return u.ID
}

// hashPassword hashes a plaintext password (argon2id).
func hashPassword(password string) (string, error) { return auth.HashPassword(password) }

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, err error) {
	code, status := "internal", http.StatusInternalServerError
	var dErr *org.Error
	if errors.As(err, &dErr) {
		status = dErr.HTTPStatus()
		switch dErr.Kind {
		case org.ErrNotFound:
			code = "not_found"
		case org.ErrNoContext:
			code = "no_context"
		case org.ErrConflict:
			code = "conflict"
		case org.ErrInvalid:
			code = "invalid"
		case org.ErrForbidden:
			code = "forbidden"
		}
	}
	var jsonErr *json.UnmarshalTypeError
	if errors.As(err, &jsonErr) {
		status = http.StatusUnprocessableEntity
		code = "invalid"
	}
	writeJSON(w, status, map[string]any{"error": map[string]string{"code": code, "message": err.Error()}})
}

func decodeJSON(r *http.Request, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}

// loadActor loads the authenticated user into context and enforces status.
func (h *Handler) loadActor(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, err := auth.UserID(r.Context())
		if err != nil {
			writeErr(w, err)
			return
		}
		u, err := h.svc.GetUser(r.Context(), id)
		if err != nil {
			writeErr(w, err)
			return
		}
		if u.Status != "active" {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": map[string]string{"code": "suspended", "message": "account suspended"}})
			return
		}
		ctx := context.WithValue(r.Context(), ctxKeyActorUser, u)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// requireInstanceAdmin restricts a route group to instance admins.
func (h *Handler) requireInstanceAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, _ := actorUser(r)
		if u.OrgRole != "admin" {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": map[string]string{"code": "forbidden", "message": "instance admin required"}})
			return
		}
		next.ServeHTTP(w, r)
	})
}

// resolveScope resolves the workspace context from the path ref.
func (h *Handler) resolveScope(r *http.Request, ref string) (*org.Scope, error) {
	u, err := actorUser(r)
	if err != nil {
		return nil, err
	}
	return h.svc.ResolveWorkspace(r.Context(), u.ID, ref, u.OrgRole)
}

// teamScope resolves the scope of a route anchored on a team ID.
func (h *Handler) teamScope(r *http.Request, teamID string) (*org.Scope, *org.Team, error) {
	t, err := h.svc.GetTeam(r.Context(), teamID)
	if err != nil {
		return nil, nil, err
	}
	scope, err := h.resolveScope(r, t.WorkspaceID)
	if err != nil {
		return nil, nil, err
	}
	return scope, t, nil
}
