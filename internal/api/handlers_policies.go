package api

import (
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/Qatr-io/pacwai/internal/domain"
	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
)

// defAccess loads a policy definition and resolves the actor's rights on it.
// Instance-level definitions are invisible to non-instance-admins (404).
// Returns (def, scope, canManage, err) — scope nil for instance defs.
func (h *Handler) defAccess(r *http.Request, defID string) (*models.PolicyDefinition, *org.Scope, bool, error) {
	d, err := h.dom.GetPolicyDef(r.Context(), defID)
	if err != nil {
		return nil, nil, false, err
	}
	if d.WorkspaceID != nil {
		scope, err := h.resolveScope(r, *d.WorkspaceID)
		if err != nil {
			return nil, nil, false, err
		}
		return d, scope, scope.IsWSAdmin(), nil
	}
	if !h.isInstanceAdmin(r) {
		return nil, nil, false, org.ErrNotFoundf("policy definition not found")
	}
	return d, nil, true, nil
}

// ---------- definitions (scope-anchored lists/creates) ----------

// ListWSPolicyDefs lists the workspace's policy definitions (ws admins).
func (h *Handler) ListWSPolicyDefs(w http.ResponseWriter, r *http.Request) {
	scope, err := h.resolveScope(r, chi.URLParam(r, "ref"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if !scope.IsWSAdmin() {
		writeErr(w, org.ErrForbiddenf("workspace admin required"))
		return
	}
	defs, err := h.dom.ListPolicyDefs(r.Context(), scope.Workspace.ID)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"policy_definitions": defs})
}

// InstanceListPolicyDefs lists instance-level definitions (instance admin).
func (h *Handler) InstanceListPolicyDefs(w http.ResponseWriter, r *http.Request) {
	defs, err := h.dom.ListPolicyDefs(r.Context(), "")
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"policy_definitions": defs})
}

type createPolicyDefReq struct {
	Name      string `json:"name"`
	Slug      string `json:"slug"`
	IsDefault bool   `json:"is_default"`
}

func (h *Handler) createPolicyDef(w http.ResponseWriter, r *http.Request, wsID string) {
	var req createPolicyDefReq
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	d, err := h.dom.CreatePolicyDef(r.Context(), wsID, strings.TrimSpace(req.Name), req.Slug, req.IsDefault, actorID(r))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"policy_definition": d})
}

// CreateWSPolicyDef creates a workspace-level definition (ws admin).
func (h *Handler) CreateWSPolicyDef(w http.ResponseWriter, r *http.Request) {
	scope, err := h.resolveScope(r, chi.URLParam(r, "ref"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if !scope.IsWSAdmin() {
		writeErr(w, org.ErrForbiddenf("workspace admin required"))
		return
	}
	h.createPolicyDef(w, r, scope.Workspace.ID)
}

// InstanceCreatePolicyDef creates an instance-level definition (instance admin).
func (h *Handler) InstanceCreatePolicyDef(w http.ResponseWriter, r *http.Request) {
	h.createPolicyDef(w, r, "")
}

// ---------- definitions (def-anchored) ----------

// GetPolicyDef returns a definition the actor may see.
func (h *Handler) GetPolicyDef(w http.ResponseWriter, r *http.Request) {
	d, _, _, err := h.defAccess(r, chi.URLParam(r, "id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"policy_definition": d})
}

type patchPolicyDefReq struct {
	Name      *string `json:"name"`
	IsDefault *bool   `json:"is_default"`
}

// PatchPolicyDef updates a definition (admin of its scope).
func (h *Handler) PatchPolicyDef(w http.ResponseWriter, r *http.Request) {
	d, _, can, err := h.defAccess(r, chi.URLParam(r, "id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if !can {
		writeErr(w, org.ErrForbiddenf("policy definition admin required"))
		return
	}
	var req patchPolicyDefReq
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	if req.Name != nil {
		trimmed := strings.TrimSpace(*req.Name)
		req.Name = &trimmed
	}
	updated, err := h.dom.PatchPolicyDef(r.Context(), d.ID, req.Name, req.IsDefault)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"policy_definition": updated})
}

// DeletePolicyDef removes a definition and its rules (admin of its scope).
func (h *Handler) DeletePolicyDef(w http.ResponseWriter, r *http.Request) {
	d, _, can, err := h.defAccess(r, chi.URLParam(r, "id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if !can {
		writeErr(w, org.ErrForbiddenf("policy definition admin required"))
		return
	}
	if err := h.dom.DeletePolicyDef(r.Context(), d.ID); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// ---------- bundle stage rules ----------

// UpsertBundleStageRule upserts a definition's bundle rule for a stage.
func (h *Handler) UpsertBundleStageRule(w http.ResponseWriter, r *http.Request) {
	d, _, can, err := h.defAccess(r, chi.URLParam(r, "id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if !can {
		writeErr(w, org.ErrForbiddenf("policy definition admin required"))
		return
	}
	var f domain.StageRulePatch
	if err := decodeJSON(r, &f); err != nil {
		writeErr(w, err)
		return
	}
	p, err := h.dom.UpsertStageRule(r.Context(), d.ID, nil, chi.URLParam(r, "stage"), f, actorID(r))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"policy": p})
}

// ListDefBundleStages returns the definition's five bundle stage rules
// (ws admin of its workspace, or instance admin for instance defs).
func (h *Handler) ListDefBundleStages(w http.ResponseWriter, r *http.Request) {
	d, _, _, err := h.defAccess(r, chi.URLParam(r, "id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	stages, err := h.dom.ListBundleStages(r.Context(), d.ID)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"stages": stages})
}

// DeleteBundleStageRule removes a definition's bundle rule for a stage.
func (h *Handler) DeleteBundleStageRule(w http.ResponseWriter, r *http.Request) {
	d, _, can, err := h.defAccess(r, chi.URLParam(r, "id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if !can {
		writeErr(w, org.ErrForbiddenf("policy definition admin required"))
		return
	}
	if err := h.dom.DeleteStageRule(r.Context(), d.ID, nil, chi.URLParam(r, "stage")); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// ---------- project overrides & resolution ----------

// projectDefStage resolves the scope trio for a project/def/stage route.
func (h *Handler) projectDefStage(r *http.Request) (*org.Scope, *domain.ProjectWithRole, *models.PolicyDefinition, bool, error) {
	pw, err := h.dom.GetProjectFor(r.Context(), chi.URLParam(r, "id"), actorID(r), h.isInstanceAdmin(r))
	if err != nil {
		return nil, nil, nil, false, err
	}
	scope, err := h.resolveScope(r, pw.Project.WorkspaceID)
	if err != nil {
		return nil, nil, nil, false, err
	}
	d, err := h.dom.GetPolicyDef(r.Context(), chi.URLParam(r, "pldId"))
	if err != nil {
		return nil, nil, nil, false, err
	}
	// The definition must live in the project's workspace (or be instance-level).
	if d.WorkspaceID != nil && *d.WorkspaceID != pw.Project.WorkspaceID {
		return nil, nil, nil, false, org.ErrNotFoundf("policy definition not found")
	}
	can := scope.IsWSAdmin() || pw.Role == models.ProjRoleMaintainer
	return scope, pw, d, can, nil
}

// ListResolvedStages returns the project's effective stage rules for a definition.
func (h *Handler) ListResolvedStages(w http.ResponseWriter, r *http.Request) {
	_, pw, d, _, err := h.projectDefStage(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	stages, err := h.dom.ResolveStages(r.Context(), d.ID, &pw.Project.ID)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"stages": stages})
}

// UpsertProjectStageRule upserts a project override for a stage.
func (h *Handler) UpsertProjectStageRule(w http.ResponseWriter, r *http.Request) {
	_, pw, d, can, err := h.projectDefStage(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	if !can {
		writeErr(w, org.ErrForbiddenf("project maintainer required"))
		return
	}
	var f domain.StageRulePatch
	if err := decodeJSON(r, &f); err != nil {
		writeErr(w, err)
		return
	}
	p, err := h.dom.UpsertStageRule(r.Context(), d.ID, &pw.Project.ID, chi.URLParam(r, "stage"), f, actorID(r))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"policy": p})
}

// DeleteProjectStageRule removes a project override for a stage.
func (h *Handler) DeleteProjectStageRule(w http.ResponseWriter, r *http.Request) {
	_, pw, d, can, err := h.projectDefStage(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	if !can {
		writeErr(w, org.ErrForbiddenf("project maintainer required"))
		return
	}
	if err := h.dom.DeleteStageRule(r.Context(), d.ID, &pw.Project.ID, chi.URLParam(r, "stage")); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
