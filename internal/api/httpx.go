// Package api exposes the pacwai REST API (chi router, JSON handlers).
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/Qatr-io/pacwai/internal/auth"
	"github.com/Qatr-io/pacwai/internal/config"
	"github.com/Qatr-io/pacwai/internal/domain"
	"github.com/Qatr-io/pacwai/internal/org"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

type ctxKey int

const (
	ctxKeyActorUser ctxKey = iota
)

// Handler bundles dependencies for the HTTP handlers.
type Handler struct {
	pool     *pgxpool.Pool
	svc      *org.Service
	dom      *domain.Service
	auth     *auth.Authenticator
	sessions *auth.Sessions
	// gsa mints and verifies run-scoped agent tokens for the internal
	// report endpoints (S5-b').
	gsa *auth.GSAMinter
	// IDE session credentials, target cache, and replica-local socket
	// registry for the S10a/B2 openvscode-server proxy.
	ide                  *auth.IDEMinter
	ideTargets           *ideTargetCache
	ideSockets           *ideSocketRegistry
	ideStartupTimeout    time.Duration
	ideValidatorInterval time.Duration
	// modelDiscovery is the only outbound client allowed to receive a decrypted
	// provider credential for dynamic model catalog discovery.
	modelDiscovery *modelDiscoveryClient
	// AI proxy dependencies are injected at setup. A nil resolver or transport
	// is fail-closed; neither is a fallback to the legacy direct provider path.
	aiProxyResolver  func(*http.Request, string) (*aiProxyUpstreamState, error)
	aiProxyTransport http.RoundTripper
	cfg              *config.Config
}

// New builds the handler set.
func New(pool *pgxpool.Pool, svc *org.Service, dom *domain.Service, a *auth.Authenticator, sessions *auth.Sessions, cfg *config.Config) *Handler {
	validatorInterval := ideWSDefaultValidateInterval
	if cfg.SchedulerInterval > 0 && cfg.SchedulerInterval < validatorInterval {
		validatorInterval = cfg.SchedulerInterval
	}
	// Each open socket performs a multi-join access query. Do not let a 1s
	// scheduler tick turn every IDE into a heavy per-second database poller.
	if validatorInterval < 5*time.Second {
		validatorInterval = 5 * time.Second
	}
	return &Handler{
		pool: pool, svc: svc, dom: dom, auth: a, sessions: sessions,
		gsa:                  auth.NewGSAMinter(cfg.SecretKey),
		ide:                  auth.NewIDEMinter(cfg.SecretKey),
		ideTargets:           newIDETargetCache(10 * time.Second),
		ideSockets:           newIDESocketRegistry(),
		ideStartupTimeout:    30 * time.Second,
		ideValidatorInterval: validatorInterval,
		modelDiscovery:       newModelDiscoveryClient(cfg),
		cfg:                  cfg,
	}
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
	var fieldErr *json.UnmarshalFieldError
	if errors.As(err, &fieldErr) {
		status = http.StatusUnprocessableEntity
		code = "invalid"
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		status = http.StatusRequestEntityTooLarge
		code = "too_large"
	}
	// Last-resort mapping for raw pg errors that escaped domain handling:
	// keep status codes meaningful and never leak constraint names.
	var pgErr *pgconn.PgError
	if dErr == nil && errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "23503", "23505": // foreign_key_violation, unique_violation
			status, code = http.StatusConflict, "conflict"
		case "23514": // check_violation
			status, code = http.StatusUnprocessableEntity, "invalid"
		}
	}
	// Credential unavailability is infrastructure, not a client or database
	// error. Its sentinel classification wins over every mapping above, and the
	// response and the log carry only the fixed generic message — never the
	// wrapped cause, which can carry credential material.
	credentialUnavailable := errors.Is(err, domain.ErrCredentialUnavailable)
	if credentialUnavailable {
		code, status = "unavailable", http.StatusServiceUnavailable
	}
	message := err.Error()
	switch {
	case credentialUnavailable:
		slog.Error("model provider credential unavailable")
		message = domain.ErrCredentialUnavailable.Error()
	case status == http.StatusInternalServerError:
		// Unexpected error: log the details server-side and return a
		// generic message (raw errors can carry SQL / constraint names).
		slog.Error("request failed", "err", err)
		message = "internal server error"
	case jsonErr != nil || fieldErr != nil:
		message = "invalid request body" // don't leak struct/field names
	case pgErr != nil:
		if code == "conflict" {
			message = "resource conflict"
		} else {
			message = "invalid value"
		}
	}
	writeJSON(w, status, map[string]any{"error": map[string]string{"code": code, "message": message}})
}

// decodeJSONBytes decodes a JSON body, mapping unknown-field and syntax
// errors to 422 domain errors. The single home of the Go >=1.24
// unknown-field quirk (a plain errorString, matched on the message) —
// decodeJSON and the optional-body endpoints share it.
func decodeJSONBytes(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		if strings.HasPrefix(err.Error(), "json: unknown field") {
			return org.ErrInvalidf("invalid request body: %s", err.Error())
		}
		var syntaxErr *json.SyntaxError
		if errors.As(err, &syntaxErr) {
			return org.ErrInvalidf("invalid request body: %s", err.Error())
		}
		if errors.Is(err, io.EOF) {
			return org.ErrInvalidf("invalid request body: empty")
		}
		if errors.Is(err, io.ErrUnexpectedEOF) {
			return org.ErrInvalidf("invalid request body: %s", err.Error())
		}
		return err
	}
	// A decoder accepts the first JSON value and silently ignores the rest.
	// Request bodies are single documents: reject another value or trailing
	// garbage instead of letting a proxy/API caller smuggle a second payload.
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return org.ErrInvalidf("invalid request body: multiple JSON values")
		}
		return org.ErrInvalidf("invalid request body: %s", err.Error())
	}
	return nil
}

func decodeJSON(r *http.Request, v any) error {
	body, err := io.ReadAll(http.MaxBytesReader(nil, r.Body, 1<<20))
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return org.ErrInvalidf("invalid request body: empty")
	}
	return decodeJSONBytes(body, v)
}

// decodeJSONOptional is decodeJSON with an empty body allowed (the target
// stays zero) — for endpoints whose body is an optional note.
func decodeJSONOptional(r *http.Request, v any) error {
	body, err := io.ReadAll(http.MaxBytesReader(nil, r.Body, 1<<20))
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return nil
	}
	return decodeJSONBytes(body, v)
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
