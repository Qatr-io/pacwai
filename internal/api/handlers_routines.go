package api

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/Qatr-io/pacwai/internal/domain"
	"github.com/Qatr-io/pacwai/internal/org"
)

// routineScope resolves the workspace the route is anchored on and requires
// membership; admin-only checks happen per handler.
func (h *Handler) routineScope(r *http.Request) (*org.Scope, error) {
	return h.resolveScope(r, chi.URLParam(r, "ref"))
}

// ---------- routines ----------

// ListRoutines lists the workspace's routines (any member).
func (h *Handler) ListRoutines(w http.ResponseWriter, r *http.Request) {
	scope, err := h.routineScope(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	rts, err := h.dom.ListRoutines(r.Context(), scope.Workspace.ID)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"routines": rts})
}

type createRoutineReq struct {
	Name           string   `json:"name"`
	Slug           string   `json:"slug"`
	Cron           string   `json:"cron"`
	PromptMD       string   `json:"prompt_md"`
	AgentID        string   `json:"agent_id"`
	ProjectID      *string  `json:"project_id"`
	MaxCostPerRun  *float64 `json:"max_cost_per_run"`
	OverlapPolicy  string   `json:"overlap_policy"`
	MaxAttempts    int      `json:"max_attempts"`
	TimeoutMinutes int      `json:"timeout_minutes"`
	Enabled        *bool    `json:"enabled"`
}

// CreateRoutine creates a workspace routine (ws admin).
func (h *Handler) CreateRoutine(w http.ResponseWriter, r *http.Request) {
	scope, err := h.routineScope(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	if !scope.IsWSAdmin() {
		writeErr(w, org.ErrForbiddenf("workspace admin required"))
		return
	}
	var req createRoutineReq
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	enabled := req.Enabled == nil || *req.Enabled
	rt, err := h.dom.CreateRoutine(r.Context(), scope.Workspace.ID, domain.RoutineCreate{
		Name: req.Name, Slug: req.Slug, Cron: req.Cron, PromptMD: req.PromptMD,
		AgentID: req.AgentID, ProjectID: req.ProjectID, MaxCostPerRun: req.MaxCostPerRun,
		OverlapPolicy: req.OverlapPolicy, MaxAttempts: req.MaxAttempts,
		TimeoutMinutes: req.TimeoutMinutes, Enabled: enabled,
	}, actorID(r))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"routine": rt})
}

// GetRoutine returns one routine (any member of the workspace).
func (h *Handler) GetRoutine(w http.ResponseWriter, r *http.Request) {
	scope, err := h.routineScope(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	rt, err := h.dom.GetRoutine(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if rt.WorkspaceID != scope.Workspace.ID {
		writeErr(w, org.ErrNotFoundf("routine not found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"routine": rt})
}

type patchRoutineReq struct {
	Name           *string  `json:"name"`
	Cron           *string  `json:"cron"`
	PromptMD       *string  `json:"prompt_md"`
	AgentID        *string  `json:"agent_id"`
	ProjectID      *string  `json:"project_id"`
	MaxCostPerRun  *float64 `json:"max_cost_per_run"`
	OverlapPolicy  *string  `json:"overlap_policy"`
	MaxAttempts    *int     `json:"max_attempts"`
	TimeoutMinutes *int     `json:"timeout_minutes"`
	Enabled        *bool    `json:"enabled"`
}

// PatchRoutine updates a routine (ws admin).
func (h *Handler) PatchRoutine(w http.ResponseWriter, r *http.Request) {
	scope, err := h.routineScope(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	if !scope.IsWSAdmin() {
		writeErr(w, org.ErrForbiddenf("workspace admin required"))
		return
	}
	rt, err := h.dom.GetRoutine(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if rt.WorkspaceID != scope.Workspace.ID {
		writeErr(w, org.ErrNotFoundf("routine not found"))
		return
	}
	var req patchRoutineReq
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	u, err := h.dom.PatchRoutine(r.Context(), rt.ID, domain.RoutinePatch{
		Name: req.Name, Cron: req.Cron, PromptMD: req.PromptMD,
		AgentID: req.AgentID, ProjectID: req.ProjectID, MaxCostPerRun: req.MaxCostPerRun,
		OverlapPolicy: req.OverlapPolicy, MaxAttempts: req.MaxAttempts,
		TimeoutMinutes: req.TimeoutMinutes, Enabled: req.Enabled,
	}, actorID(r))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"routine": u})
}

// DeleteRoutine removes a routine (ws admin).
func (h *Handler) DeleteRoutine(w http.ResponseWriter, r *http.Request) {
	scope, err := h.routineScope(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	if !scope.IsWSAdmin() {
		writeErr(w, org.ErrForbiddenf("workspace admin required"))
		return
	}
	rt, err := h.dom.GetRoutine(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if rt.WorkspaceID != scope.Workspace.ID {
		writeErr(w, org.ErrNotFoundf("routine not found"))
		return
	}
	if err := h.dom.DeleteRoutine(r.Context(), rt.ID); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// ListRoutineRuns lists a routine's runs (any member; empty until M2).
func (h *Handler) ListRoutineRuns(w http.ResponseWriter, r *http.Request) {
	scope, err := h.routineScope(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	rt, err := h.dom.GetRoutine(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if rt.WorkspaceID != scope.Workspace.ID {
		writeErr(w, org.ErrNotFoundf("routine not found"))
		return
	}
	runs, err := h.dom.ListRoutineRuns(r.Context(), rt.ID)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"runs": runs})
}
