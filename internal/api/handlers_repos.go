package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
)

// repoView adds token_set to the repo serialization. The encrypted blob is
// json:"-" on the model and the plaintext never reaches a response: the
// registry is write-only (the token travels only through create/rotate
// requests) and reports its presence with the token_set flag.
type repoView struct {
	models.Repo
	TokenSet bool `json:"token_set"`
}

func newRepoView(r *models.Repo) repoView {
	return repoView{Repo: *r, TokenSet: len(r.SecretsEncrypted) > 0}
}

// repoAccess loads a repo and resolves the actor's rights on it (ws admin
// of its workspace; everyone else gets 404 — no cross-workspace leaks).
func (h *Handler) repoAccess(r *http.Request, id string) (*models.Repo, bool, error) {
	repo, err := h.dom.GetRepo(r.Context(), id)
	if err != nil {
		return nil, false, err
	}
	scope, err := h.resolveScope(r, repo.WorkspaceID)
	if err != nil {
		// A repo in an inaccessible workspace is indistinguishable from a
		// missing repo. Keep other errors (including database failures) intact.
		if org.IsNotFound(err) {
			return nil, false, org.ErrNotFoundf("repo not found")
		}
		return nil, false, err
	}
	return repo, scope.IsWSAdmin(), nil
}

// ListWSRepos lists the workspace's repo references (ws admin).
func (h *Handler) ListWSRepos(w http.ResponseWriter, r *http.Request) {
	scope, err := h.resolveScope(r, chi.URLParam(r, "ref"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if !scope.IsWSAdmin() {
		writeErr(w, org.ErrForbiddenf("workspace admin required"))
		return
	}
	repos, err := h.dom.ListRepos(r.Context(), scope.Workspace.ID)
	if err != nil {
		writeErr(w, err)
		return
	}
	views := make([]repoView, 0, len(repos))
	for i := range repos {
		views = append(views, newRepoView(&repos[i]))
	}
	writeJSON(w, http.StatusOK, map[string]any{"repos": views})
}

type createRepoReq struct {
	Provider    string `json:"provider"`
	BaseURL     string `json:"base_url"`
	Owner       string `json:"owner"`
	Name        string `json:"name"`
	Token       string `json:"token"`
	TokenAccess string `json:"token_access"`
}

// CreateWSRepo registers a workspace repo reference (ws admin). The declared
// credential access is optional and defaults to "read" (the domain rejects
// anything else). Write-only: the token travels only through this request
// and is stored AES-256-GCM encrypted; the response carries the repo
// metadata only (token_set), never the submitted plaintext.
func (h *Handler) CreateWSRepo(w http.ResponseWriter, r *http.Request) {
	scope, err := h.resolveScope(r, chi.URLParam(r, "ref"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if !scope.IsWSAdmin() {
		writeErr(w, org.ErrForbiddenf("workspace admin required"))
		return
	}
	var req createRepoReq
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	tokenAccess := req.TokenAccess
	if tokenAccess == "" {
		tokenAccess = models.TokenAccessRead
	}
	repo, err := h.dom.CreateRepoWithAccess(r.Context(), scope.Workspace.ID,
		req.Provider, strings.TrimSpace(req.BaseURL), strings.TrimSpace(req.Owner),
		strings.TrimSpace(req.Name), req.Token, tokenAccess, actorID(r))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"repo": newRepoView(repo)})
}

// GetRepo returns a repo the actor may administer (never the token). The
// registry is workspace-admin-only — GET is aligned with the rest of the
// registry: a project maintainer or plain member gets 403, a foreign actor
// never gets here (repoAccess 404s on the workspace scope).
func (h *Handler) GetRepo(w http.ResponseWriter, r *http.Request) {
	repo, can, err := h.repoAccess(r, chi.URLParam(r, "id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if !can {
		writeErr(w, org.ErrForbiddenf("workspace admin required"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"repo": newRepoView(repo)})
}

type patchRepoReq struct {
	BaseURL *string `json:"base_url"`
	Token   *string `json:"token"`
	// TokenAccess is the new declared credential access (read|read_write);
	// absent/null leave it unchanged.
	TokenAccess *string `json:"token_access"`
	// StagePermissions is decoded tri-state (see decodeStagePermissions):
	// a json.RawMessage keeps absent, null and {} apart — a plain
	// *map[string]string would collapse absent and null into one value.
	StagePermissions json.RawMessage `json:"stage_permissions"`
}

// decodeStagePermissions applies the tri-state contract of
// stage_permissions on PATCH: absent = unchanged (nil pointer), explicit
// null = 422 (the matrix is never "cleared" by null), present object =
// atomic full replacement of the five-stage matrix — {} included. The
// domain re-validates keys, values and the read-only stage caps.
func decodeStagePermissions(raw json.RawMessage) (*map[string]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if string(bytes.TrimSpace(raw)) == "null" {
		return nil, org.ErrInvalidf("stage_permissions must be a JSON object (omit the field to keep the current matrix)")
	}
	perms := map[string]string{}
	if err := json.Unmarshal(raw, &perms); err != nil {
		return nil, org.ErrInvalidf("stage_permissions must be a JSON object of stage: %q|%q",
			models.TokenAccessRead, models.TokenAccessReadWrite)
	}
	return &perms, nil
}

// PatchRepo updates base_url and/or rotates the token, the declared
// token_access and the stage matrix (ws admin of the workspace). Write-only:
// a rotated token travels only through this request and is never echoed
// back — the response carries the repo metadata only. stage_permissions
// follows the tri-state contract: absent = unchanged, null = 422, present
// map = full replacement.
func (h *Handler) PatchRepo(w http.ResponseWriter, r *http.Request) {
	repo, can, err := h.repoAccess(r, chi.URLParam(r, "id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if !can {
		writeErr(w, org.ErrForbiddenf("workspace admin required"))
		return
	}
	var req patchRepoReq
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	stagePerms, err := decodeStagePermissions(req.StagePermissions)
	if err != nil {
		writeErr(w, err)
		return
	}
	if req.BaseURL != nil {
		trimmed := strings.TrimSpace(*req.BaseURL)
		req.BaseURL = &trimmed
	}
	updated, err := h.dom.PatchRepoWithAccess(r.Context(), repo.ID, req.BaseURL, req.Token, req.TokenAccess, stagePerms)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"repo": newRepoView(updated)})
}

// DeleteRepo removes a repo reference (ws admin of the workspace).
func (h *Handler) DeleteRepo(w http.ResponseWriter, r *http.Request) {
	repo, can, err := h.repoAccess(r, chi.URLParam(r, "id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if !can {
		writeErr(w, org.ErrForbiddenf("workspace admin required"))
		return
	}
	if err := h.dom.DeleteRepo(r.Context(), repo.ID); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
