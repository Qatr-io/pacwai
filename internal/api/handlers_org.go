package api

import (
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
)

// ListMyWorkspaces returns the actor's workspaces with their role.
func (h *Handler) ListMyWorkspaces(w http.ResponseWriter, r *http.Request) {
	u, _ := actorUser(r)
	ws, err := h.svc.ListWorkspacesForUser(r.Context(), u.ID)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"workspaces": ws})
}

// ---------- workspaces ----------

// GetWorkspace returns the workspace the route is anchored on.
func (h *Handler) GetWorkspace(w http.ResponseWriter, r *http.Request) {
	scope, err := h.resolveScope(r, chi.URLParam(r, "ref"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"workspace": scope.Workspace,
		"role":      scope.WSRole,
	})
}

type patchWSReq struct {
	Name     *string                   `json:"name"`
	Status   *string                   `json:"status"`
	Settings *models.WorkspaceSettings `json:"settings"`
}

// PatchWorkspace renames a workspace, changes its status or settings (admin only).
func (h *Handler) PatchWorkspace(w http.ResponseWriter, r *http.Request) {
	scope, err := h.resolveScope(r, chi.URLParam(r, "ref"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if !scope.IsWSAdmin() {
		writeErr(w, org.ErrForbiddenf("workspace admin required"))
		return
	}
	var req patchWSReq
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	if req.Settings != nil && req.Settings.DefaultPolicyDefinitionID != nil && *req.Settings.DefaultPolicyDefinitionID == "" {
		req.Settings.DefaultPolicyDefinitionID = nil
	}
	if req.Settings != nil && req.Settings.DefaultPolicyDefinitionID != nil {
		d, err := h.dom.GetPolicyDef(r.Context(), *req.Settings.DefaultPolicyDefinitionID)
		if err != nil {
			writeErr(w, err)
			return
		}
		if d.WorkspaceID != nil && *d.WorkspaceID != scope.Workspace.ID {
			writeErr(w, org.ErrNotFoundf("policy definition not found"))
			return
		}
		if d.WorkspaceID == nil && !h.isInstanceAdmin(r) {
			writeErr(w, org.ErrNotFoundf("policy definition not found"))
			return
		}
	}
	ws, err := h.svc.PatchWorkspace(r.Context(), scope.Workspace.ID, req.Name, req.Status, req.Settings)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"workspace": ws})
}

// ---------- workspace members ----------

// ListWSMembers lists the workspace's members.
func (h *Handler) ListWSMembers(w http.ResponseWriter, r *http.Request) {
	scope, err := h.resolveScope(r, chi.URLParam(r, "ref"))
	if err != nil {
		writeErr(w, err)
		return
	}
	members, err := h.svc.ListWorkspaceMembers(r.Context(), scope.Workspace.ID)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"members": members})
}

type memberReq struct {
	Email string `json:"email"`
	Role  string `json:"role"`
}

// AddWSMember adds an existing user to the workspace (admin only).
func (h *Handler) AddWSMember(w http.ResponseWriter, r *http.Request) {
	scope, err := h.resolveScope(r, chi.URLParam(r, "ref"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if !scope.IsWSAdmin() {
		writeErr(w, org.ErrForbiddenf("workspace admin required"))
		return
	}
	var req memberReq
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	req.Email = strings.ToLower(strings.TrimSpace(req.Email))
	m, err := h.svc.AddWorkspaceMember(r.Context(), scope.Workspace.ID, req.Email, req.Role)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"member": m})
}

type patchMemberReq struct {
	Role string `json:"role"`
}

// PatchWSMember changes a member's role (admin only, last-admin guarded).
func (h *Handler) PatchWSMember(w http.ResponseWriter, r *http.Request) {
	scope, err := h.resolveScope(r, chi.URLParam(r, "ref"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if !scope.IsWSAdmin() {
		writeErr(w, org.ErrForbiddenf("workspace admin required"))
		return
	}
	var req patchMemberReq
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	if err := h.svc.PatchWorkspaceMember(r.Context(), scope.Workspace.ID, chi.URLParam(r, "userId"), req.Role); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// RemoveWSMember removes a member (admin only, last-admin guarded).
func (h *Handler) RemoveWSMember(w http.ResponseWriter, r *http.Request) {
	scope, err := h.resolveScope(r, chi.URLParam(r, "ref"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if !scope.IsWSAdmin() {
		writeErr(w, org.ErrForbiddenf("workspace admin required"))
		return
	}
	if err := h.svc.RemoveWorkspaceMember(r.Context(), scope.Workspace.ID, chi.URLParam(r, "userId")); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// ---------- teams ----------

// ListTeams lists the workspace's teams.
func (h *Handler) ListTeams(w http.ResponseWriter, r *http.Request) {
	scope, err := h.resolveScope(r, chi.URLParam(r, "ref"))
	if err != nil {
		writeErr(w, err)
		return
	}
	teams, err := h.svc.ListTeams(r.Context(), scope.Workspace.ID)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"teams": teams})
}

type createTeamReq struct {
	Slug string `json:"slug"`
	Name string `json:"name"`
}

// CreateTeam creates a team; the actor becomes its admin.
func (h *Handler) CreateTeam(w http.ResponseWriter, r *http.Request) {
	scope, err := h.resolveScope(r, chi.URLParam(r, "ref"))
	if err != nil {
		writeErr(w, err)
		return
	}
	u, _ := actorUser(r)
	var req createTeamReq
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	t, err := h.svc.CreateTeam(r.Context(), scope.Workspace.ID, req.Slug, strings.TrimSpace(req.Name), u.ID)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"team": t})
}

// GetTeam returns a team (route anchored on the team ID).
func (h *Handler) GetTeam(w http.ResponseWriter, r *http.Request) {
	scope, t, err := h.teamScope(r, chi.URLParam(r, "id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	role, err := h.svc.TeamMembership(r.Context(), t.ID, actorID(r))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"team": t, "role": scope.TeamRole(role)})
}

type patchTeamReq struct {
	Name string `json:"name"`
}

// canAdminTeam reports whether the actor can administer the team.
func (h *Handler) canAdminTeam(r *http.Request, scope *org.Scope, t *org.Team) (bool, error) {
	if scope.IsWSAdmin() {
		return true, nil
	}
	role, err := h.svc.TeamMembership(r.Context(), t.ID, actorID(r))
	if err != nil {
		return false, err
	}
	return role == models.WSRoleAdmin, nil
}

// PatchTeam renames a team (team admin or workspace admin).
func (h *Handler) PatchTeam(w http.ResponseWriter, r *http.Request) {
	scope, t, err := h.teamScope(r, chi.URLParam(r, "id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	ok, err := h.canAdminTeam(r, scope, t)
	if err != nil {
		writeErr(w, err)
		return
	}
	if !ok {
		writeErr(w, org.ErrForbiddenf("team admin required"))
		return
	}
	var req patchTeamReq
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	team, err := h.svc.PatchTeam(r.Context(), t.ID, strings.TrimSpace(req.Name))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"team": team})
}

// DeleteTeam removes a team if empty (team admin or workspace admin).
func (h *Handler) DeleteTeam(w http.ResponseWriter, r *http.Request) {
	scope, t, err := h.teamScope(r, chi.URLParam(r, "id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	ok, err := h.canAdminTeam(r, scope, t)
	if err != nil {
		writeErr(w, err)
		return
	}
	if !ok {
		writeErr(w, org.ErrForbiddenf("team admin required"))
		return
	}
	if err := h.svc.DeleteTeam(r.Context(), t.ID); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// ---------- team members ----------

// ListTeamMembers lists a team's members.
func (h *Handler) ListTeamMembers(w http.ResponseWriter, r *http.Request) {
	_, t, err := h.teamScope(r, chi.URLParam(r, "id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	members, err := h.svc.ListTeamMembers(r.Context(), t.ID)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"members": members})
}

// AddTeamMember adds a workspace member to the team (team/ws admin only).
func (h *Handler) AddTeamMember(w http.ResponseWriter, r *http.Request) {
	scope, t, err := h.teamScope(r, chi.URLParam(r, "id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	ok, err := h.canAdminTeam(r, scope, t)
	if err != nil {
		writeErr(w, err)
		return
	}
	if !ok {
		writeErr(w, org.ErrForbiddenf("team admin required"))
		return
	}
	var req memberReq
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	req.Email = strings.ToLower(strings.TrimSpace(req.Email))
	m, err := h.svc.AddTeamMember(r.Context(), t.ID, req.Email, req.Role)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"member": m})
}

// PatchTeamMember changes a team member's role (team/ws admin only).
func (h *Handler) PatchTeamMember(w http.ResponseWriter, r *http.Request) {
	scope, t, err := h.teamScope(r, chi.URLParam(r, "id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	ok, err := h.canAdminTeam(r, scope, t)
	if err != nil {
		writeErr(w, err)
		return
	}
	if !ok {
		writeErr(w, org.ErrForbiddenf("team admin required"))
		return
	}
	var req patchMemberReq
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	if err := h.svc.PatchTeamMember(r.Context(), t.ID, chi.URLParam(r, "userId"), req.Role); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// RemoveTeamMember removes a team member (team/ws admin only).
func (h *Handler) RemoveTeamMember(w http.ResponseWriter, r *http.Request) {
	scope, t, err := h.teamScope(r, chi.URLParam(r, "id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	ok, err := h.canAdminTeam(r, scope, t)
	if err != nil {
		writeErr(w, err)
		return
	}
	if !ok {
		writeErr(w, org.ErrForbiddenf("team admin required"))
		return
	}
	if err := h.svc.RemoveTeamMember(r.Context(), t.ID, chi.URLParam(r, "userId")); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// ---------- SSO group bindings ----------

// ListSsoBindings lists the workspace's group bindings.
func (h *Handler) ListSsoBindings(w http.ResponseWriter, r *http.Request) {
	scope, err := h.resolveScope(r, chi.URLParam(r, "ref"))
	if err != nil {
		writeErr(w, err)
		return
	}
	bindings, err := h.svc.ListSsoBindings(r.Context(), scope.Workspace.ID)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"bindings": bindings})
}

type ssoBindingReq struct {
	GroupClaim string  `json:"group_claim"`
	TeamID     *string `json:"team_id"`
	Role       string  `json:"role"`
}

// AddSsoBinding maps a group claim to a role (admin only).
func (h *Handler) AddSsoBinding(w http.ResponseWriter, r *http.Request) {
	scope, err := h.resolveScope(r, chi.URLParam(r, "ref"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if !scope.IsWSAdmin() {
		writeErr(w, org.ErrForbiddenf("workspace admin required"))
		return
	}
	var req ssoBindingReq
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	b, err := h.svc.AddSsoBinding(r.Context(), scope.Workspace.ID, req.GroupClaim, req.Role, req.TeamID)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"binding": b})
}

// DeleteSsoBinding removes a binding (admin only).
func (h *Handler) DeleteSsoBinding(w http.ResponseWriter, r *http.Request) {
	scope, err := h.resolveScope(r, chi.URLParam(r, "ref"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if !scope.IsWSAdmin() {
		writeErr(w, org.ErrForbiddenf("workspace admin required"))
		return
	}
	if err := h.svc.DeleteSsoBinding(r.Context(), scope.Workspace.ID, chi.URLParam(r, "id")); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// ---------- instance admin ----------

// InstanceListWorkspaces lists every workspace.
func (h *Handler) InstanceListWorkspaces(w http.ResponseWriter, r *http.Request) {
	ws, err := h.svc.ListAllWorkspaces(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"workspaces": ws})
}

type createWSReq struct {
	Slug string `json:"slug"`
	Name string `json:"name"`
}

// InstanceCreateWorkspace creates a workspace (admin only).
func (h *Handler) InstanceCreateWorkspace(w http.ResponseWriter, r *http.Request) {
	u, _ := actorUser(r)
	var req createWSReq
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	ws, err := h.svc.CreateWorkspace(r.Context(), req.Slug, strings.TrimSpace(req.Name), u.ID)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"workspace": ws})
}

// InstanceListUsers lists every user.
func (h *Handler) InstanceListUsers(w http.ResponseWriter, r *http.Request) {
	users, err := h.svc.ListUsers(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"users": users})
}

type createUserReq struct {
	Email       string `json:"email"`
	Password    string `json:"password"`
	DisplayName string `json:"display_name"`
	OrgRole     string `json:"org_role"`
}

// InstanceCreateUser creates an account with a preset password (admin only).
func (h *Handler) InstanceCreateUser(w http.ResponseWriter, r *http.Request) {
	u, _ := actorUser(r)
	var req createUserReq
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
	if req.OrgRole == "" {
		req.OrgRole = models.OrgRoleMember
	}
	if req.OrgRole != models.OrgRoleMember && req.OrgRole != models.OrgRoleAdmin {
		writeErr(w, org.ErrInvalidf("invalid org_role %q (admin|member)", req.OrgRole))
		return
	}
	hash, err := hashPassword(req.Password)
	if err != nil {
		writeErr(w, err)
		return
	}
	created, err := h.svc.CreateUser(r.Context(), req.Email, hash, strings.TrimSpace(req.DisplayName), req.OrgRole, &u.ID)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"user": created})
}

type patchUserReq struct {
	OrgRole *string `json:"org_role"`
	Status  *string `json:"status"`
}

// InstancePatchUser changes a user's org role and/or status (admin only).
func (h *Handler) InstancePatchUser(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var req patchUserReq
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	if req.OrgRole != nil {
		if err := h.svc.SetUserRole(r.Context(), id, *req.OrgRole); err != nil {
			writeErr(w, err)
			return
		}
	}
	if req.Status != nil {
		if err := h.svc.SetUserStatus(r.Context(), actorID(r), id, *req.Status); err != nil {
			writeErr(w, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
