package api

import (
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Qatr-io/pacwai/internal/auth"
	"github.com/Qatr-io/pacwai/internal/org"
)

var emailRE = regexp.MustCompile(`^[^@\s]+@[^@\s]+\.[^@\s]+$`)

const minPasswordLen = 8

type registerReq struct {
	Email       string `json:"email"`
	Password    string `json:"password"`
	DisplayName string `json:"display_name"`
}

// Register creates an account. The first user ever becomes instance admin.
func (h *Handler) Register(w http.ResponseWriter, r *http.Request) {
	var req registerReq
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	req.Email = strings.ToLower(strings.TrimSpace(req.Email))
	if !emailRE.MatchString(req.Email) {
		writeErr(w, org.ErrInvalidf("invalid email address"))
		return
	}
	if len(req.Password) < minPasswordLen {
		writeErr(w, org.ErrInvalidf("password must be at least %d characters", minPasswordLen))
		return
	}
	empty, err := h.svc.IsInstanceEmpty(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	if !empty && !h.cfg.OpenRegister {
		writeJSON(w, http.StatusForbidden, map[string]any{
			"error": map[string]string{"code": "registration_closed", "message": "self-registration is disabled on this instance"},
		})
		return
	}
	role := "member"
	if empty {
		role = "admin"
	}
	hash, err := auth.HashPassword(req.Password)
	if err != nil {
		writeErr(w, err)
		return
	}
	u, err := h.svc.CreateUser(r.Context(), req.Email, hash, strings.TrimSpace(req.DisplayName), role, nil)
	if err != nil {
		writeErr(w, err)
		return
	}
	tok, exp, err := h.sessions.Issue(u.ID)
	if err != nil {
		writeErr(w, err)
		return
	}
	auth.SetSessionCookie(w, tok, time.Until(exp), h.cfg.CookieSecure)
	writeJSON(w, http.StatusCreated, map[string]any{"user": u})
}

type loginReq struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

// Login authenticates with email + password.
func (h *Handler) Login(w http.ResponseWriter, r *http.Request) {
	var req loginReq
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	req.Email = strings.ToLower(strings.TrimSpace(req.Email))
	u, err := h.svc.GetUserByEmail(r.Context(), req.Email)
	if err != nil {
		// Uniform error: do not reveal which part failed.
		writeJSON(w, http.StatusUnauthorized, map[string]any{
			"error": map[string]string{"code": "bad_credentials", "message": "invalid email or password"},
		})
		return
	}
	if !auth.VerifyPassword(u.PasswordHash, req.Password) {
		writeJSON(w, http.StatusUnauthorized, map[string]any{
			"error": map[string]string{"code": "bad_credentials", "message": "invalid email or password"},
		})
		return
	}
	if u.Status != "active" {
		writeJSON(w, http.StatusForbidden, map[string]any{
			"error": map[string]string{"code": "suspended", "message": "account suspended"},
		})
		return
	}
	tok, exp, err := h.sessions.Issue(u.ID)
	if err != nil {
		writeErr(w, err)
		return
	}
	auth.SetSessionCookie(w, tok, time.Until(exp), h.cfg.CookieSecure)
	writeJSON(w, http.StatusOK, map[string]any{"user": u})
}

// Logout clears the login cookie, expires the actor's path-scoped IDE cookies
// using the server-side session inventory, and closes this replica's IDE
// sockets. Other replicas still enforce current user/workspace/project/session
// access at their periodic socket validation; logout is not a distributed
// login-session revocation mechanism.
func (h *Handler) Logout(w http.ResponseWriter, r *http.Request) {
	userID := actorID(r)
	sessionIDs, err := h.dom.ListAgentSessionIDs(r.Context(), userID)
	if err != nil {
		// Logging out must still succeed locally if the inventory is unavailable.
		// The login cookie is cleared and every IDE request also requires it.
		slog.Error("logout: list IDE sessions for cookie cleanup", "err", err)
	} else {
		expireIDECookiesForSessions(w, sessionIDs, h.cfg.CookieSecure)
	}
	clearIDECookies(w, r, h.cfg.CookieSecure)
	h.ideSockets.closeUser(userID)
	auth.ClearSessionCookie(w, h.cfg.CookieSecure)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// Me returns the actor plus their workspace/team memberships.
func (h *Handler) Me(w http.ResponseWriter, r *http.Request) {
	u, _ := actorUser(r)
	ws, err := h.svc.ListWorkspacesForUser(r.Context(), u.ID)
	if err != nil {
		writeErr(w, err)
		return
	}
	teams, err := h.svc.ListTeamsForUser(r.Context(), u.ID)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"user":       u,
		"workspaces": ws,
		"teams":      teams,
	})
}

// ---------- PATs (personal domain) ----------

// patCreationDisabledMessage is the stable message of the PAT-creation stub
// (contractually pinned by the API tests).
const patCreationDisabledMessage = "PAT creation is disabled; existing tokens remain valid and provisioning is handled out of band"

// CreatePat is a 409-only stub: PAT creation is disabled in the MVP. The
// route is kept so the endpoint keeps answering, but the refusal happens
// BEFORE any body decoding or validation — a valid, empty, malformed or
// unknown-field body all get the same conflict, no pat row is inserted, and
// no token is generated or returned. New PATs will be provisioned out of
// band; existing tokens keep authenticating and remain listable (ListPats)
// and revocable (DeletePat).
func (h *Handler) CreatePat(w http.ResponseWriter, _ *http.Request) {
	writeErr(w, org.ErrConflictf("%s", patCreationDisabledMessage))
}

// ListPats lists the actor's tokens.
func (h *Handler) ListPats(w http.ResponseWriter, r *http.Request) {
	u, _ := actorUser(r)
	pats, err := h.svc.ListPats(r.Context(), u.ID)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"pats": pats})
}

// DeletePat revokes a token.
func (h *Handler) DeletePat(w http.ResponseWriter, r *http.Request) {
	u, _ := actorUser(r)
	if err := h.svc.DeletePAT(r.Context(), u.ID, chi.URLParam(r, "id")); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
