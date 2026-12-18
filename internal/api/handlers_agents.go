package api

import (
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/Qatr-io/pacwai/internal/domain"
	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
)

// personalAccess reports whether the actor may see a personal (owner-scoped)
// resource: exactly the owner. Instance admins get no extra privilege here,
// so personal items stay private.
func personalAccess(ownerID *string, actorID string) bool {
	return ownerID != nil && *ownerID == actorID
}

// agentAccess loads an agent and resolves the actor's rights on it.
// For workspace agents it also resolves the workspace scope (404 for
// non-members). For personal agents, only the owner gets access (404).
// Returns (agent, scope, canManage, err) — scope is nil for personal agents.
func (h *Handler) agentAccess(r *http.Request, agentID string) (*models.Agent, *org.Scope, bool, error) {
	a, err := h.dom.GetAgent(r.Context(), agentID)
	if err != nil {
		return nil, nil, false, err
	}
	if a.WorkspaceID != nil {
		scope, err := h.resolveScope(r, *a.WorkspaceID)
		if err != nil {
			return nil, nil, false, err
		}
		return a, scope, scope.IsWSAdmin(), nil
	}
	if !personalAccess(a.OwnerUserID, actorID(r)) {
		return nil, nil, false, org.ErrNotFoundf("agent not found")
	}
	return a, nil, true, nil
}

// skillAccess is the same for skills.
func (h *Handler) skillAccess(r *http.Request, skillID string) (*models.Skill, *org.Scope, bool, error) {
	sk, err := h.dom.GetSkill(r.Context(), skillID)
	if err != nil {
		return nil, nil, false, err
	}
	if sk.WorkspaceID != nil {
		scope, err := h.resolveScope(r, *sk.WorkspaceID)
		if err != nil {
			return nil, nil, false, err
		}
		return sk, scope, scope.IsWSAdmin(), nil
	}
	if !personalAccess(sk.OwnerUserID, actorID(r)) {
		return nil, nil, false, org.ErrNotFoundf("skill not found")
	}
	return sk, nil, true, nil
}

// ---------- agents (workspace-anchored) ----------

// ListWSAgents lists the workspace's agents.
func (h *Handler) ListWSAgents(w http.ResponseWriter, r *http.Request) {
	scope, err := h.resolveScope(r, chi.URLParam(r, "ref"))
	if err != nil {
		writeErr(w, err)
		return
	}
	agents, err := h.dom.ListAgentsForWorkspace(r.Context(), scope.Workspace.ID)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"agents": agents})
}

type createAgentReq struct {
	Name         string `json:"name"`
	Model        string `json:"model"`
	Description  string `json:"description"`
	SystemPrompt string `json:"system_prompt"`
	ToolConfig   any    `json:"tool_config"`
}

// CreateWSAgent creates a workspace agent (ws admin only).
func (h *Handler) CreateWSAgent(w http.ResponseWriter, r *http.Request) {
	scope, err := h.resolveScope(r, chi.URLParam(r, "ref"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if !scope.IsWSAdmin() {
		writeErr(w, org.ErrForbiddenf("workspace admin required"))
		return
	}
	var req createAgentReq
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	a, err := h.dom.CreateAgent(r.Context(), domain.AgentScope{WorkspaceID: scope.Workspace.ID},
		strings.TrimSpace(req.Name), strings.TrimSpace(req.Model), req.Description, req.SystemPrompt, req.ToolConfig, actorID(r))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"agent": a})
}

// CreatePersonalAgent creates a personal agent (the actor).
func (h *Handler) CreatePersonalAgent(w http.ResponseWriter, r *http.Request) {
	var req createAgentReq
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	a, err := h.dom.CreateAgent(r.Context(), domain.AgentScope{OwnerUserID: actorID(r)},
		strings.TrimSpace(req.Name), strings.TrimSpace(req.Model), req.Description, req.SystemPrompt, req.ToolConfig, actorID(r))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"agent": a})
}

// ListPersonalAgents lists the actor's personal agents.
func (h *Handler) ListPersonalAgents(w http.ResponseWriter, r *http.Request) {
	agents, err := h.dom.ListAgentsForUser(r.Context(), actorID(r))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"agents": agents})
}

// ---------- agents (agent-anchored) ----------

// GetAgent returns an agent the actor may see.
func (h *Handler) GetAgent(w http.ResponseWriter, r *http.Request) {
	a, _, _, err := h.agentAccess(r, chi.URLParam(r, "id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"agent": a})
}

type patchAgentReq struct {
	Name         *string `json:"name"`
	Description  *string `json:"description"`
	Model        *string `json:"model"`
	SystemPrompt *string `json:"system_prompt"`
	ToolConfig   any     `json:"tool_config"`
}

// PatchAgent updates agent fields (owner or ws admin).
func (h *Handler) PatchAgent(w http.ResponseWriter, r *http.Request) {
	a, _, can, err := h.agentAccess(r, chi.URLParam(r, "id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if !can {
		writeErr(w, org.ErrForbiddenf("agent owner or workspace admin required"))
		return
	}
	var req patchAgentReq
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	if req.Name != nil {
		trimmed := strings.TrimSpace(*req.Name)
		req.Name = &trimmed
	}
	if req.Model != nil {
		trimmed := strings.TrimSpace(*req.Model)
		req.Model = &trimmed
	}
	updated, err := h.dom.PatchAgent(r.Context(), a.ID, domain.PatchAgent{
		Name: req.Name, Description: req.Description, Model: req.Model,
		SystemPrompt: req.SystemPrompt, ToolConfig: req.ToolConfig,
	})
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"agent": updated})
}

// DeleteAgent removes an agent (owner or ws admin).
func (h *Handler) DeleteAgent(w http.ResponseWriter, r *http.Request) {
	a, _, can, err := h.agentAccess(r, chi.URLParam(r, "id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if !can {
		writeErr(w, org.ErrForbiddenf("agent owner or workspace admin required"))
		return
	}
	if err := h.dom.DeleteAgent(r.Context(), a.ID); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// ---------- agent skills ----------

// ListAgentSkills lists the skills attached to an agent.
func (h *Handler) ListAgentSkills(w http.ResponseWriter, r *http.Request) {
	a, _, _, err := h.agentAccess(r, chi.URLParam(r, "id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	skills, err := h.dom.ListAgentSkills(r.Context(), a.ID)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"skills": skills})
}

type attachSkillReq struct {
	SkillID string `json:"skill_id"`
}

// AttachSkill links a skill to an agent (owner or ws admin of the agent).
func (h *Handler) AttachSkill(w http.ResponseWriter, r *http.Request) {
	a, _, can, err := h.agentAccess(r, chi.URLParam(r, "id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if !can {
		writeErr(w, org.ErrForbiddenf("agent owner or workspace admin required"))
		return
	}
	var req attachSkillReq
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	if err := h.dom.AttachSkill(r.Context(), a.ID, req.SkillID); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// DetachSkill unlinks a skill from an agent (owner or ws admin of the agent).
func (h *Handler) DetachSkill(w http.ResponseWriter, r *http.Request) {
	a, _, can, err := h.agentAccess(r, chi.URLParam(r, "id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if !can {
		writeErr(w, org.ErrForbiddenf("agent owner or workspace admin required"))
		return
	}
	if err := h.dom.DetachSkill(r.Context(), a.ID, chi.URLParam(r, "skillId")); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// ---------- skills (workspace-anchored) ----------

// ListWSSkills lists the workspace's skills.
func (h *Handler) ListWSSkills(w http.ResponseWriter, r *http.Request) {
	scope, err := h.resolveScope(r, chi.URLParam(r, "ref"))
	if err != nil {
		writeErr(w, err)
		return
	}
	skills, err := h.dom.ListSkillsForWorkspace(r.Context(), scope.Workspace.ID)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"skills": skills})
}

type createSkillReq struct {
	Slug        string `json:"slug"`
	Name        string `json:"name"`
	Description string `json:"description"`
	BodyMD      string `json:"body_md"`
}

// CreateWSSkill creates a workspace skill (ws admin only).
func (h *Handler) CreateWSSkill(w http.ResponseWriter, r *http.Request) {
	scope, err := h.resolveScope(r, chi.URLParam(r, "ref"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if !scope.IsWSAdmin() {
		writeErr(w, org.ErrForbiddenf("workspace admin required"))
		return
	}
	var req createSkillReq
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	sk, err := h.dom.CreateSkill(r.Context(), domain.AgentScope{WorkspaceID: scope.Workspace.ID},
		req.Slug, strings.TrimSpace(req.Name), req.Description, req.BodyMD, actorID(r))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"skill": sk})
}

// CreatePersonalSkill creates a personal skill (the actor).
func (h *Handler) CreatePersonalSkill(w http.ResponseWriter, r *http.Request) {
	var req createSkillReq
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	sk, err := h.dom.CreateSkill(r.Context(), domain.AgentScope{OwnerUserID: actorID(r)},
		req.Slug, strings.TrimSpace(req.Name), req.Description, req.BodyMD, actorID(r))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"skill": sk})
}

// ListPersonalSkills lists the actor's personal skills.
func (h *Handler) ListPersonalSkills(w http.ResponseWriter, r *http.Request) {
	skills, err := h.dom.ListSkillsForUser(r.Context(), actorID(r))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"skills": skills})
}

// ---------- skills (skill-anchored) ----------

// GetSkill returns a skill the actor may see.
func (h *Handler) GetSkill(w http.ResponseWriter, r *http.Request) {
	sk, _, _, err := h.skillAccess(r, chi.URLParam(r, "id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"skill": sk})
}

type patchSkillReq struct {
	Name        *string `json:"name"`
	Description *string `json:"description"`
	BodyMD      *string `json:"body_md"`
}

// PatchSkill updates skill fields (owner or ws admin).
func (h *Handler) PatchSkill(w http.ResponseWriter, r *http.Request) {
	sk, _, can, err := h.skillAccess(r, chi.URLParam(r, "id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if !can {
		writeErr(w, org.ErrForbiddenf("skill owner or workspace admin required"))
		return
	}
	var req patchSkillReq
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	if req.Name != nil {
		trimmed := strings.TrimSpace(*req.Name)
		req.Name = &trimmed
	}
	updated, err := h.dom.PatchSkill(r.Context(), sk.ID, domain.PatchSkill{
		Name: req.Name, Description: req.Description, BodyMD: req.BodyMD,
	})
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"skill": updated})
}

// ArchiveSkill soft-deletes a skill (owner or ws admin).
func (h *Handler) ArchiveSkill(w http.ResponseWriter, r *http.Request) {
	sk, _, can, err := h.skillAccess(r, chi.URLParam(r, "id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if !can {
		writeErr(w, org.ErrForbiddenf("skill owner or workspace admin required"))
		return
	}
	if err := h.dom.ArchiveSkill(r.Context(), sk.ID); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// DeleteSkill removes a skill (owner or ws admin).
func (h *Handler) DeleteSkill(w http.ResponseWriter, r *http.Request) {
	sk, _, can, err := h.skillAccess(r, chi.URLParam(r, "id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if !can {
		writeErr(w, org.ErrForbiddenf("skill owner or workspace admin required"))
		return
	}
	if err := h.dom.DeleteSkill(r.Context(), sk.ID); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
