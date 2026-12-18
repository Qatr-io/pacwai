package api

import (
	"context"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/Qatr-io/pacwai/internal/domain"
	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
)

// canEditProject reports whether the actor may edit project content
// (create seeds/tasks): maintainer, developer, or ws admin.
func canEditProject(scope *org.Scope, pw *domain.ProjectWithRole) bool {
	return scope.IsWSAdmin() || pw.Role == models.ProjRoleMaintainer || pw.Role == models.ProjRoleDeveloper
}

// seedScope resolves the project + seed from the URL, enforcing project
// visibility and seed ownership.
func (h *Handler) seedScope(r *http.Request) (*org.Scope, *domain.ProjectWithRole, *models.Seed, error) {
	scope, pw, err := h.projectScope(r, chi.URLParam(r, "id"))
	if err != nil {
		return nil, nil, nil, err
	}
	sd, err := h.dom.LoadSeedForProject(r.Context(), chi.URLParam(r, "seedId"), pw.Project.ID)
	if err != nil {
		return nil, nil, nil, err
	}
	return scope, pw, sd, nil
}

// ---------- seeds ----------

// ListSeeds lists a project's seeds.
func (h *Handler) ListSeeds(w http.ResponseWriter, r *http.Request) {
	_, pw, err := h.projectScope(r, chi.URLParam(r, "id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	seeds, err := h.dom.ListSeeds(r.Context(), pw.Project.ID)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"seeds": seeds})
}

type createSeedReq struct {
	Title              string  `json:"title"`
	BodyMD             string  `json:"body_md"`
	Specification      *string `json:"specification"`
	PolicyDefinitionID *string `json:"policy_definition_id"`
}

// CreateSeed creates a staged seed (project role >= developer).
func (h *Handler) CreateSeed(w http.ResponseWriter, r *http.Request) {
	scope, pw, err := h.projectScope(r, chi.URLParam(r, "id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if !canEditProject(scope, pw) {
		writeErr(w, org.ErrForbiddenf("project developer required"))
		return
	}
	var req createSeedReq
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	req.Title = strings.TrimSpace(req.Title)
	var pldID *string
	if req.PolicyDefinitionID != nil && *req.PolicyDefinitionID != "" {
		pldID = req.PolicyDefinitionID
	}
	sd, err := h.dom.CreateSeed(r.Context(), pw.Project.ID, req.Title, req.BodyMD, req.Specification, pldID, actorID(r))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"seed": sd})
}

// GetSeed returns a seed of the project.
func (h *Handler) GetSeed(w http.ResponseWriter, r *http.Request) {
	_, _, sd, err := h.seedScope(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"seed": sd})
}

type patchSeedReq struct {
	Title         *string `json:"title"`
	BodyMD        *string `json:"body_md"`
	Specification *string `json:"specification"`
}

// PatchSeed edits a seed (developer+; only while staged).
func (h *Handler) PatchSeed(w http.ResponseWriter, r *http.Request) {
	scope, pw, _, err := h.seedScope(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	if !canEditProject(scope, pw) {
		writeErr(w, org.ErrForbiddenf("project developer required"))
		return
	}
	var req patchSeedReq
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	if req.Title != nil {
		trimmed := strings.TrimSpace(*req.Title)
		req.Title = &trimmed
	}
	sd, err := h.dom.PatchSeed(r.Context(), chi.URLParam(r, "seedId"), chi.URLParam(r, "id"),
		domain.PatchSeed{Title: req.Title, BodyMD: req.BodyMD, Specification: req.Specification})
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"seed": sd})
}

// DeleteSeed removes a seed (maintainer or ws admin).
func (h *Handler) DeleteSeed(w http.ResponseWriter, r *http.Request) {
	scope, pw, _, err := h.seedScope(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	if !canMaintainProject(scope, pw) {
		writeErr(w, org.ErrForbiddenf("project maintainer required"))
		return
	}
	if err := h.dom.DeleteSeed(r.Context(), chi.URLParam(r, "seedId"), chi.URLParam(r, "id")); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// stageTransition handles the /stage, /stop, /close actions (maintainer+).
func (h *Handler) stageTransition(w http.ResponseWriter, r *http.Request, fn func(ctx context.Context, seedID, projectID, actor string) (*models.Seed, error)) {
	scope, pw, _, err := h.seedScope(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	if !canMaintainProject(scope, pw) {
		writeErr(w, org.ErrForbiddenf("project maintainer required"))
		return
	}
	sd, err := fn(r.Context(), chi.URLParam(r, "seedId"), chi.URLParam(r, "id"), actorID(r))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"seed": sd})
}

// StageSeed queues a staged seed (starts the flow at ideate).
func (h *Handler) StageSeed(w http.ResponseWriter, r *http.Request) {
	h.stageTransition(w, r, func(ctx context.Context, seedID, projectID, actor string) (*models.Seed, error) {
		return h.dom.StageSeed(ctx, seedID, projectID, actor)
	})
}

// StopSeed stops a queued seed.
func (h *Handler) StopSeed(w http.ResponseWriter, r *http.Request) {
	h.stageTransition(w, r, func(ctx context.Context, seedID, projectID, _ string) (*models.Seed, error) {
		return h.dom.StopSeed(ctx, seedID, projectID)
	})
}

// CloseSeed closes a staged or stopped seed.
func (h *Handler) CloseSeed(w http.ResponseWriter, r *http.Request) {
	h.stageTransition(w, r, func(ctx context.Context, seedID, projectID, _ string) (*models.Seed, error) {
		return h.dom.CloseSeed(ctx, seedID, projectID)
	})
}

// RetrySeed resumes a blocked seed at its current stage (maintainer or ws
// admin); the attempt budget restarts.
func (h *Handler) RetrySeed(w http.ResponseWriter, r *http.Request) {
	scope, pw, _, err := h.seedScope(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	if !canMaintainProject(scope, pw) {
		writeErr(w, org.ErrForbiddenf("project maintainer required"))
		return
	}
	sd, err := h.dom.RetrySeed(r.Context(), chi.URLParam(r, "seedId"), pw.Project.ID)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"seed": sd})
}

// ---------- seed tasks ----------

// ListSeedTasks lists a seed's tasks.
func (h *Handler) ListSeedTasks(w http.ResponseWriter, r *http.Request) {
	_, _, sd, err := h.seedScope(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	tasks, err := h.dom.ListSeedTasks(r.Context(), sd.ID, chi.URLParam(r, "id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"tasks": tasks})
}

type createSeedTaskReq struct {
	Title       string  `json:"title"`
	Description string  `json:"description"`
	Status      string  `json:"status"`
	AgentID     *string `json:"agent_id"`
}

// CreateSeedTask adds a task to a seed (developer+).
func (h *Handler) CreateSeedTask(w http.ResponseWriter, r *http.Request) {
	scope, pw, sd, err := h.seedScope(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	if !canEditProject(scope, pw) {
		writeErr(w, org.ErrForbiddenf("project developer required"))
		return
	}
	var req createSeedTaskReq
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	req.Title = strings.TrimSpace(req.Title)
	t, err := h.dom.CreateSeedTask(r.Context(), sd.ID, pw.Project.ID, req.Title, req.Description, req.Status, req.AgentID, actorID(r))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"task": t})
}

type patchSeedTaskReq struct {
	Title       *string `json:"title"`
	Description *string `json:"description"`
	Status      *string `json:"status"`
	AgentID     *string `json:"agent_id"`
	Position    *int    `json:"position"`
}

// PatchSeedTask updates a seed task (developer+).
func (h *Handler) PatchSeedTask(w http.ResponseWriter, r *http.Request) {
	scope, pw, sd, err := h.seedScope(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	if !canEditProject(scope, pw) {
		writeErr(w, org.ErrForbiddenf("project developer required"))
		return
	}
	var req patchSeedTaskReq
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	if req.Title != nil {
		trimmed := strings.TrimSpace(*req.Title)
		req.Title = &trimmed
	}
	t, err := h.dom.PatchSeedTask(r.Context(), chi.URLParam(r, "taskId"), sd.ID, pw.Project.ID, actorID(r),
		domain.PatchSeedTask{Title: req.Title, Description: req.Description, Status: req.Status,
			AgentID: req.AgentID, Position: req.Position})
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"task": t})
}

// DeleteSeedTask removes a seed task (developer+).
func (h *Handler) DeleteSeedTask(w http.ResponseWriter, r *http.Request) {
	scope, pw, sd, err := h.seedScope(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	if !canEditProject(scope, pw) {
		writeErr(w, org.ErrForbiddenf("project developer required"))
		return
	}
	if err := h.dom.DeleteSeedTask(r.Context(), chi.URLParam(r, "taskId"), sd.ID, pw.Project.ID); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
