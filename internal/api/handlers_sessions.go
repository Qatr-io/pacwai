package api

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/Qatr-io/pacwai/internal/domain"
	"github.com/Qatr-io/pacwai/internal/org"
)

// ---------- agent sessions, user secrets, VS Code profile (M2 S11) ----------
//
// Two scope models live here:
//   - /me/* (secrets, VS Code profile) is the personal domain — always
//     the authenticated user, no project involved.
//   - /projects/{id}/agent-sessions is project-anchored but OWNER-ONLY:
//     projectScope enforces project visibility, then every domain call
//     is scoped by actorID so a session belonging to another user (or
//     another project) 404s — even for a project maintainer. The personal
//     domain follows the user; push-to-seed (S11b) is what surfaces a
//     session's OUTPUT to the project, never the session itself.

// ---------- account preferences ----------

type patchMyPreferencesRequest struct {
	PreferredAgent *string `json:"preferred_agent"`
}

// PatchMyPreferences updates the authenticated account's personal settings.
// It is deliberately owner-only: the user ID always comes from the session,
// never from the request body or a project route.
func (h *Handler) PatchMyPreferences(w http.ResponseWriter, r *http.Request) {
	var req patchMyPreferencesRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	if req.PreferredAgent == nil {
		writeErr(w, org.ErrInvalidf("preferred_agent is required"))
		return
	}
	if err := h.dom.SetPreferredAgent(r.Context(), actorID(r), *req.PreferredAgent); err != nil {
		writeErr(w, err)
		return
	}
	u, err := h.svc.GetUser(r.Context(), actorID(r))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"user": u})
}

// ---------- user secrets ----------

type createSecretRequest struct {
	Kind  string `json:"kind"`
	Token string `json:"token"`
}

// ListMySecrets lists the caller's stored credentials (metadata only —
// the encrypted blob never leaves the domain).
func (h *Handler) ListMySecrets(w http.ResponseWriter, r *http.Request) {
	secrets, err := h.dom.ListUserSecrets(r.Context(), actorID(r))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"secrets": secrets})
}

// CreateMySecret stores one of the caller's credentials. Write-only: the
// token travels only through this request and is stored AES-256-GCM
// encrypted; the response carries the stored secret metadata only — never
// the submitted plaintext.
func (h *Handler) CreateMySecret(w http.ResponseWriter, r *http.Request) {
	var req createSecretRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	sec, err := h.dom.CreateUserSecret(r.Context(), actorID(r), req.Kind, req.Token)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"secret": sec})
}

// DeleteMySecret revokes one credential (by kind).
func (h *Handler) DeleteMySecret(w http.ResponseWriter, r *http.Request) {
	if err := h.dom.DeleteUserSecret(r.Context(), actorID(r), chi.URLParam(r, "kind")); err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---------- VS Code profile ----------

type putVSCodeProfileRequest struct {
	Extensions []string       `json:"extensions"`
	Settings   map[string]any `json:"settings"`
}

// GetMyVSCodeProfile returns the caller's editor profile (lazy-default).
func (h *Handler) GetMyVSCodeProfile(w http.ResponseWriter, r *http.Request) {
	p, err := h.dom.GetVSCodeProfile(r.Context(), actorID(r))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"profile": p})
}

// PutMyVSCodeProfile upserts the caller's extensions + settings.
func (h *Handler) PutMyVSCodeProfile(w http.ResponseWriter, r *http.Request) {
	var req putVSCodeProfileRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	p, err := h.dom.PutVSCodeProfile(r.Context(), actorID(r), req.Extensions, req.Settings)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"profile": p})
}

// ---------- agent sessions (project-anchored, owner-only) ----------

type createAgentSessionRequest struct {
	AgentID *string `json:"agent_id"`
	Ref     *string `json:"ref"`
	Title   *string `json:"title"`
	// PersistentStorage / StorageSize are the optional persistent-storage
	// fields (plan §1): absent or false keeps the historical emptyDir
	// session; storage_size is a Kubernetes quantity, normalized server-side.
	// Both are pointers so an absent field is distinguishable from an
	// explicit false/null. The session PATCH deliberately carries NO
	// storage fields: a size change is an explicit growth at start, never
	// a silent field edit (plan §1).
	PersistentStorage *bool   `json:"persistent_storage"`
	StorageSize       *string `json:"storage_size"`
}

type patchAgentSessionRequest struct {
	Title   *string `json:"title"`
	Saved   *bool   `json:"saved"`
	AgentID *string `json:"agent_id"`
}

// sessionScope resolves the project scope for an agent-session route. The
// actor id is read separately with actorID(r); sessions are owner-only, so
// every domain call on top of this scope is additionally scoped by it.
func (h *Handler) sessionScope(r *http.Request) (*domain.ProjectWithRole, error) {
	_, pw, err := h.projectScope(r, chi.URLParam(r, "id"))
	if err != nil {
		return nil, err
	}
	return pw, nil
}

// ListAgentSessions lists the caller's own sessions in the project.
func (h *Handler) ListAgentSessions(w http.ResponseWriter, r *http.Request) {
	pw, err := h.sessionScope(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	q := r.URL.Query()
	savedOnly := q.Get("saved_only") == "true" || q.Get("saved_only") == "1"
	limit, err := queryInt64(q, "limit", defaultSessionListLimit)
	if err != nil {
		writeErr(w, err)
		return
	}
	if limit < 1 || limit > maxSessionListLimit {
		writeErr(w, org.ErrInvalidf("limit must be between 1 and %d", maxSessionListLimit))
		return
	}
	sessions, err := h.dom.ListAgentSessions(r.Context(), actorID(r), pw.Project.ID, savedOnly, int(limit))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"sessions": sessions})
}

// List bounds (the handler validates 1..max and supplies the default;
// the domain trusts the argument, per the ListRunEvents convention).
const (
	defaultSessionListLimit = 50
	maxSessionListLimit     = 100
)

// CreateAgentSession opens a new session owned by the caller.
func (h *Handler) CreateAgentSession(w http.ResponseWriter, r *http.Request) {
	pw, err := h.sessionScope(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	var req createAgentSessionRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	sess, err := h.dom.CreateAgentSessionWithOptions(r.Context(), actorID(r), pw.Project.ID, req.AgentID, req.Ref, req.Title,
		domain.AgentSessionStorageOptions{
			PersistentStorage: req.PersistentStorage != nil && *req.PersistentStorage,
			StorageSize:       req.StorageSize,
		})
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"session": sess})
}

// GetAgentSession returns one of the caller's sessions (404 otherwise).
func (h *Handler) GetAgentSession(w http.ResponseWriter, r *http.Request) {
	pw, err := h.sessionScope(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	sess, err := h.dom.GetAgentSession(r.Context(), actorID(r), pw.Project.ID, chi.URLParam(r, "sessionId"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"session": sess})
}

// PatchAgentSession updates one of the caller's sessions.
func (h *Handler) PatchAgentSession(w http.ResponseWriter, r *http.Request) {
	pw, err := h.sessionScope(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	var req patchAgentSessionRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	sess, err := h.dom.PatchAgentSession(r.Context(), actorID(r), pw.Project.ID,
		chi.URLParam(r, "sessionId"),
		domain.PatchAgentSessionFields{Title: req.Title, Saved: req.Saved, AgentID: req.AgentID})
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"session": sess})
}

// StartAgentSession launches one of the caller's sessions (workspace pod).
func (h *Handler) StartAgentSession(w http.ResponseWriter, r *http.Request) {
	pw, err := h.sessionScope(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	sess, err := h.dom.StartAgentSession(r.Context(), actorID(r), pw.Project.ID, chi.URLParam(r, "sessionId"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"session": sess})
}

// StopAgentSession tears one of the caller's sessions down.
func (h *Handler) StopAgentSession(w http.ResponseWriter, r *http.Request) {
	pw, err := h.sessionScope(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	sessionID := chi.URLParam(r, "sessionId")
	sess, err := h.dom.StopAgentSession(r.Context(), actorID(r), pw.Project.ID, sessionID)
	if err != nil {
		writeErr(w, err)
		return
	}
	h.ideSockets.closeSession(sessionID)
	writeJSON(w, http.StatusOK, map[string]any{"session": sess})
}

// DeleteAgentSession removes one of the caller's sessions.
func (h *Handler) DeleteAgentSession(w http.ResponseWriter, r *http.Request) {
	pw, err := h.sessionScope(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	sessionID := chi.URLParam(r, "sessionId")
	if err := h.dom.DeleteAgentSession(r.Context(), actorID(r), pw.Project.ID, sessionID); err != nil {
		writeErr(w, err)
		return
	}
	h.ideSockets.closeSession(sessionID)
	w.WriteHeader(http.StatusNoContent)
}
