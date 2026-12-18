package api

import (
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
)

// repoView adds token_set to the repo serialization. The encrypted blob
// is json:"-" on the model; the plaintext token travels as a separate
// top-level "token" field, only at creation and rotation (PAT pattern).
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
	Provider string `json:"provider"`
	BaseURL  string `json:"base_url"`
	Owner    string `json:"owner"`
	Name     string `json:"name"`
	Token    string `json:"token"`
}

// CreateWSRepo registers a workspace repo reference (ws admin). The token
// is shown exactly once, here (PAT pattern).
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
	repo, err := h.dom.CreateRepo(r.Context(), scope.Workspace.ID,
		req.Provider, strings.TrimSpace(req.BaseURL), strings.TrimSpace(req.Owner),
		strings.TrimSpace(req.Name), req.Token, actorID(r))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"repo":  newRepoView(repo),
		"token": req.Token,
	})
}

// GetRepo returns a repo the actor may administer (never the token).
func (h *Handler) GetRepo(w http.ResponseWriter, r *http.Request) {
	repo, _, err := h.repoAccess(r, chi.URLParam(r, "id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"repo": newRepoView(repo)})
}

type patchRepoReq struct {
	BaseURL *string `json:"base_url"`
	Token   *string `json:"token"`
}

// PatchRepo updates base_url and/or rotates the token (ws admin of the
// workspace); a rotated token is shown once.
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
	if req.BaseURL != nil {
		trimmed := strings.TrimSpace(*req.BaseURL)
		req.BaseURL = &trimmed
	}
	updated, err := h.dom.PatchRepo(r.Context(), repo.ID, req.BaseURL, req.Token)
	if err != nil {
		writeErr(w, err)
		return
	}
	resp := map[string]any{"repo": newRepoView(updated)}
	if req.Token != nil {
		resp["token"] = *req.Token
	}
	writeJSON(w, http.StatusOK, resp)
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
