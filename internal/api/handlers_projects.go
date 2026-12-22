package api

import (
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/Qatr-io/pacwai/internal/domain"
	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
)

// projectScope loads the project then resolves its workspace scope.
// The project must be visible to the actor (404 otherwise).
func (h *Handler) projectScope(r *http.Request, projectID string) (*org.Scope, *domain.ProjectWithRole, error) {
	// Resolve the workspace before the visibility check so a workspace admin
	// (not only an instance admin) can administer every project in its
	// workspace, including private ones. Regular members still need either a
	// project role or workspace visibility; non-members get the same 404.
	p, err := h.dom.GetProject(r.Context(), projectID)
	if err != nil {
		return nil, nil, err
	}
	scope, err := h.resolveScope(r, p.WorkspaceID)
	if err != nil {
		return nil, nil, err
	}
	pw, err := h.dom.GetProjectFor(r.Context(), projectID, actorID(r), scope.IsWSAdmin())
	if err != nil {
		return nil, nil, err
	}
	return scope, pw, nil
}

func (h *Handler) isInstanceAdmin(r *http.Request) bool {
	u, _ := actorUser(r)
	return u.OrgRole == models.OrgRoleAdmin
}

// canMaintainProject reports whether the actor may manage the project
// (maintainer or workspace admin).
func canMaintainProject(scope *org.Scope, pw *domain.ProjectWithRole) bool {
	return scope.IsWSAdmin() || pw.Role == models.ProjRoleMaintainer
}

// ---------- projects (workspace-anchored) ----------

// ListProjects lists the projects of the workspace the route is on.
func (h *Handler) ListProjects(w http.ResponseWriter, r *http.Request) {
	scope, err := h.resolveScope(r, chi.URLParam(r, "ref"))
	if err != nil {
		writeErr(w, err)
		return
	}
	projects, err := h.dom.ListProjects(r.Context(), scope.Workspace.ID, actorID(r), scope.IsWSAdmin())
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"projects": projects})
}

type createProjectReq struct {
	TeamID     string  `json:"team_id"`
	Name       string  `json:"name"`
	Slug       string  `json:"slug"`
	Visibility *string `json:"visibility"`
}

// CreateProject creates a project owned by a team (team or ws admin only).
func (h *Handler) CreateProject(w http.ResponseWriter, r *http.Request) {
	scope, err := h.resolveScope(r, chi.URLParam(r, "ref"))
	if err != nil {
		writeErr(w, err)
		return
	}
	var req createProjectReq
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	if !scope.IsWSAdmin() {
		role, err := h.svc.TeamMembership(r.Context(), req.TeamID, actorID(r))
		if err != nil {
			writeErr(w, err)
			return
		}
		if scope.TeamRole(role) != models.WSRoleAdmin {
			writeErr(w, org.ErrForbiddenf("team admin required"))
			return
		}
	}
	visibility := models.ProjectVisibilityPrivate
	if req.Visibility != nil {
		visibility = *req.Visibility
	}
	p, err := h.dom.CreateProject(r.Context(), scope.Workspace.ID, req.TeamID, strings.TrimSpace(req.Name), req.Slug, visibility, actorID(r))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"project": p})
}

// ---------- projects (project-anchored) ----------

// GetProject returns a project the actor may see.
func (h *Handler) GetProject(w http.ResponseWriter, r *http.Request) {
	_, pw, err := h.projectScope(r, chi.URLParam(r, "id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"project": pw.Project, "role": pw.Role})
}

type patchProjectReq struct {
	Name         *string `json:"name"`
	Visibility   *string `json:"visibility"`
	RepoURL      *string `json:"repo_url"`
	RepoProvider *string `json:"repo_provider"`
}

// PatchProject updates project fields (maintainer or ws admin).
func (h *Handler) PatchProject(w http.ResponseWriter, r *http.Request) {
	scope, pw, err := h.projectScope(r, chi.URLParam(r, "id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if !canMaintainProject(scope, pw) {
		writeErr(w, org.ErrForbiddenf("project maintainer required"))
		return
	}
	var req patchProjectReq
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	if req.Name != nil {
		trimmed := strings.TrimSpace(*req.Name)
		req.Name = &trimmed
	}
	if req.RepoURL != nil {
		trimmed := strings.TrimSpace(*req.RepoURL)
		req.RepoURL = &trimmed
	}
	if req.RepoProvider != nil {
		trimmed := strings.TrimSpace(*req.RepoProvider)
		req.RepoProvider = &trimmed
	}
	p, err := h.dom.PatchProject(r.Context(), pw.Project.ID, domain.PatchProject{
		Name: req.Name, Visibility: req.Visibility,
		RepoURL: req.RepoURL, RepoProvider: req.RepoProvider,
	})
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"project": p})
}

// DeleteProject removes a project and its domain data (ws admin only).
func (h *Handler) DeleteProject(w http.ResponseWriter, r *http.Request) {
	scope, pw, err := h.projectScope(r, chi.URLParam(r, "id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if !scope.IsWSAdmin() {
		writeErr(w, org.ErrForbiddenf("workspace admin required"))
		return
	}
	if err := h.dom.DeleteProject(r.Context(), pw.Project.ID); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// ---------- project members ----------

// ListProjectMembers lists a project's members.
func (h *Handler) ListProjectMembers(w http.ResponseWriter, r *http.Request) {
	_, pw, err := h.projectScope(r, chi.URLParam(r, "id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	members, err := h.dom.ListProjectMembers(r.Context(), pw.Project.ID)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"members": members})
}

// AddProjectMember adds a workspace member to the project (maintainer or ws admin).
func (h *Handler) AddProjectMember(w http.ResponseWriter, r *http.Request) {
	scope, pw, err := h.projectScope(r, chi.URLParam(r, "id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if !canMaintainProject(scope, pw) {
		writeErr(w, org.ErrForbiddenf("project maintainer required"))
		return
	}
	var req memberReq
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	req.Email = strings.ToLower(strings.TrimSpace(req.Email))
	m, err := h.dom.AddProjectMember(r.Context(), pw.Project.WorkspaceID, pw.Project.ID, req.Email, req.Role)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"member": m})
}

// PatchProjectMember changes a project member's role (maintainer or ws admin).
func (h *Handler) PatchProjectMember(w http.ResponseWriter, r *http.Request) {
	scope, pw, err := h.projectScope(r, chi.URLParam(r, "id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if !canMaintainProject(scope, pw) {
		writeErr(w, org.ErrForbiddenf("project maintainer required"))
		return
	}
	var req patchMemberReq
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	if err := h.dom.PatchProjectMember(r.Context(), pw.Project.ID, chi.URLParam(r, "userId"), req.Role); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// RemoveProjectMember removes a project member (maintainer or ws admin).
func (h *Handler) RemoveProjectMember(w http.ResponseWriter, r *http.Request) {
	scope, pw, err := h.projectScope(r, chi.URLParam(r, "id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if !canMaintainProject(scope, pw) {
		writeErr(w, org.ErrForbiddenf("project maintainer required"))
		return
	}
	if err := h.dom.RemoveProjectMember(r.Context(), pw.Project.ID, chi.URLParam(r, "userId")); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
