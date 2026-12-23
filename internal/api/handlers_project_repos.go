package api

import (
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
)

// ---------- project repo links (M3 Git credentials) ----------
//
// Project-anchored routes over the workspace repo registry:
//
//   - GET    /projects/{id}/repos                  visible project (read)
//   - GET    /projects/{id}/repos/options          maintainer or ws admin
//   - POST   /projects/{id}/repos                  maintainer or ws admin
//   - DELETE /projects/{id}/repos/{repoId}         maintainer or ws admin
//   - PUT    /projects/{id}/repos/{repoId}/token   maintainer or ws admin
//   - DELETE /projects/{id}/repos/{repoId}/token   maintainer or ws admin
//
// Link rows are the canonical ProjectRepoLink JSON (id/workspace_id/
// project_id/metadata/token_set/source/override_token_set/
// override_token_access/created_by/created_at) — never a token or the
// encrypted blob. Mutations are write-only: an override token travels only
// through its PUT request, is stored encrypted, and the response then
// re-reads the affected link through ListProjectRepoLinks, which re-checks
// workspace isolation.

// projectRepoGate resolves the project scope for a project-anchored repo
// mutation/options route and enforces the maintainer/ws-admin gate.
// projectScope 404s on invisible projects (foreign workspace existence is
// not revealed), so a foreign ws admin never reaches the gate.
func (h *Handler) projectRepoGate(r *http.Request) (*models.Project, error) {
	scope, pw, err := h.projectScope(r, chi.URLParam(r, "id"))
	if err != nil {
		return nil, err
	}
	if !canMaintainProject(scope, pw) {
		return nil, org.ErrForbiddenf("project maintainer required")
	}
	return &pw.Project, nil
}

// projectRepoLink fetches one link row through ListProjectRepoLinks after
// a mutation. The listing re-checks project/repo workspace isolation, so a
// link row that crosses workspaces is reported exactly like a missing link
// (404 — no cross-tenant existence leak).
func (h *Handler) projectRepoLink(r *http.Request, projectID, repoID string) (*models.ProjectRepoLink, error) {
	links, err := h.dom.ListProjectRepoLinks(r.Context(), projectID)
	if err != nil {
		return nil, err
	}
	for i := range links {
		if links[i].RepoID == repoID {
			return &links[i], nil
		}
	}
	return nil, org.ErrNotFoundf("repo is not linked to this project")
}

// ListProjectRepos lists a project's repo links with credential metadata
// (visible project — no maintainer gate). Never a token or blob.
func (h *Handler) ListProjectRepos(w http.ResponseWriter, r *http.Request) {
	_, pw, err := h.projectScope(r, chi.URLParam(r, "id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	links, err := h.dom.ListProjectRepoLinks(r.Context(), pw.Project.ID)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"repos": links})
}

// ListProjectRepoOptions lists the workspace repos a project may link
// (maintainer or ws admin), limited to the project workspace — the same
// credential-free registry views as the workspace listing.
func (h *Handler) ListProjectRepoOptions(w http.ResponseWriter, r *http.Request) {
	project, err := h.projectRepoGate(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	repos, err := h.dom.ListRepos(r.Context(), project.WorkspaceID)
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

type linkProjectRepoReq struct {
	RepoID string `json:"repo_id"`
}

// LinkProjectRepo links an existing workspace repo to the project
// (maintainer or ws admin). The domain re-verifies project.workspace_id =
// repo.workspace_id atomically, so a cross-workspace repo is reported as
// not found — its existence is never revealed across tenants.
func (h *Handler) LinkProjectRepo(w http.ResponseWriter, r *http.Request) {
	project, err := h.projectRepoGate(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	var req linkProjectRepoReq
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	repoID := strings.TrimSpace(req.RepoID)
	if err := h.dom.LinkProjectRepo(r.Context(), project.ID, repoID); err != nil {
		writeErr(w, err)
		return
	}
	link, err := h.projectRepoLink(r, project.ID, repoID)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"project_repo": link})
}

// UnlinkProjectRepo removes one project↔repo link (maintainer or ws
// admin). Other projects' links to the same repo are untouched.
func (h *Handler) UnlinkProjectRepo(w http.ResponseWriter, r *http.Request) {
	project, err := h.projectRepoGate(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	repoID := chi.URLParam(r, "repoId")
	if err := h.dom.UnlinkProjectRepo(r.Context(), project.ID, repoID); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

type setProjectRepoTokenReq struct {
	Token       string `json:"token"`
	TokenAccess string `json:"token_access"`
}

// SetProjectRepoToken creates or replaces the encrypted per-project token
// override on an existing link (maintainer or ws admin). The override
// declares its own token_access. Write-only: the plaintext travels only
// through this write request and is stored AES-256-GCM encrypted; the
// response carries the link metadata only (override_token_set), never the
// submitted plaintext.
func (h *Handler) SetProjectRepoToken(w http.ResponseWriter, r *http.Request) {
	project, err := h.projectRepoGate(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	var req setProjectRepoTokenReq
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	repoID := chi.URLParam(r, "repoId")
	if err := h.dom.SetProjectRepoToken(r.Context(), project.ID, repoID, req.Token, req.TokenAccess); err != nil {
		writeErr(w, err)
		return
	}
	link, err := h.projectRepoLink(r, project.ID, repoID)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"project_repo": link})
}

// ClearProjectRepoToken removes the project token override, returning the
// link to workspace-token inheritance (maintainer or ws admin). Succeeds
// idempotently when the link already inherits.
func (h *Handler) ClearProjectRepoToken(w http.ResponseWriter, r *http.Request) {
	project, err := h.projectRepoGate(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	repoID := chi.URLParam(r, "repoId")
	if err := h.dom.ClearProjectRepoToken(r.Context(), project.ID, repoID); err != nil {
		writeErr(w, err)
		return
	}
	link, err := h.projectRepoLink(r, project.ID, repoID)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"project_repo": link})
}
