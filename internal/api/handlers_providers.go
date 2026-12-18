package api

import (
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
)

// providerView adds api_key_set to the provider serialization. The
// encrypted blob itself is json:"-" on the model, so the plaintext key
// never travels; it is returned once at creation/rotation as a separate
// top-level "api_key" field (PAT pattern).
type providerView struct {
	models.ModelProvider
	APIKeySet bool `json:"api_key_set"`
}

func newProviderView(p *models.ModelProvider) providerView {
	return providerView{ModelProvider: *p, APIKeySet: len(p.APIKeyEncrypted) > 0}
}

// providerAccess loads a provider and resolves the actor's rights on it.
// Instance-level providers are invisible to non-instance-admins (404),
// workspace-level ones to non-admins of the workspace (404).
func (h *Handler) providerAccess(r *http.Request, id string) (*models.ModelProvider, bool, error) {
	p, err := h.dom.GetModelProvider(r.Context(), id)
	if err != nil {
		return nil, false, err
	}
	if p.WorkspaceID != nil {
		scope, err := h.resolveScope(r, *p.WorkspaceID)
		if err != nil {
			return nil, false, err
		}
		return p, scope.IsWSAdmin(), nil
	}
	if !h.isInstanceAdmin(r) {
		return nil, false, org.ErrNotFoundf("model provider not found")
	}
	return p, true, nil
}

// ---------- scope-anchored lists/creates ----------

// ListWSModelProviders lists the workspace's model providers (ws admins).
func (h *Handler) ListWSModelProviders(w http.ResponseWriter, r *http.Request) {
	scope, err := h.resolveScope(r, chi.URLParam(r, "ref"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if !scope.IsWSAdmin() {
		writeErr(w, org.ErrForbiddenf("workspace admin required"))
		return
	}
	providers, err := h.dom.ListModelProviders(r.Context(), scope.Workspace.ID)
	if err != nil {
		writeErr(w, err)
		return
	}
	views := make([]providerView, 0, len(providers))
	for i := range providers {
		views = append(views, newProviderView(&providers[i]))
	}
	writeJSON(w, http.StatusOK, map[string]any{"model_providers": views})
}

// InstanceListModelProviders lists instance-level providers (instance admin).
func (h *Handler) InstanceListModelProviders(w http.ResponseWriter, r *http.Request) {
	providers, err := h.dom.ListModelProviders(r.Context(), "")
	if err != nil {
		writeErr(w, err)
		return
	}
	views := make([]providerView, 0, len(providers))
	for i := range providers {
		views = append(views, newProviderView(&providers[i]))
	}
	writeJSON(w, http.StatusOK, map[string]any{"model_providers": views})
}

type createModelProviderReq struct {
	Name      string `json:"name"`
	Slug      string `json:"slug"`
	BaseURL   string `json:"base_url"`
	APIKey    string `json:"api_key"`
	IsDefault bool   `json:"is_default"`
}

func (h *Handler) createModelProvider(w http.ResponseWriter, r *http.Request, wsID string) {
	var req createModelProviderReq
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	p, err := h.dom.CreateModelProvider(r.Context(), wsID,
		strings.TrimSpace(req.Name), req.Slug, strings.TrimSpace(req.BaseURL),
		req.APIKey, req.IsDefault, actorID(r))
	if err != nil {
		writeErr(w, err)
		return
	}
	// The plaintext key is shown exactly once, here (PAT pattern).
	writeJSON(w, http.StatusCreated, map[string]any{
		"model_provider": newProviderView(p),
		"api_key":        req.APIKey,
	})
}

// CreateWSModelProvider creates a workspace-level provider (ws admin).
func (h *Handler) CreateWSModelProvider(w http.ResponseWriter, r *http.Request) {
	scope, err := h.resolveScope(r, chi.URLParam(r, "ref"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if !scope.IsWSAdmin() {
		writeErr(w, org.ErrForbiddenf("workspace admin required"))
		return
	}
	h.createModelProvider(w, r, scope.Workspace.ID)
}

// InstanceCreateModelProvider creates an instance-level provider (instance admin).
func (h *Handler) InstanceCreateModelProvider(w http.ResponseWriter, r *http.Request) {
	h.createModelProvider(w, r, "")
}

// ---------- provider-anchored ----------

// GetModelProvider returns a provider the actor may see (never the key).
func (h *Handler) GetModelProvider(w http.ResponseWriter, r *http.Request) {
	p, _, err := h.providerAccess(r, chi.URLParam(r, "id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"model_provider": newProviderView(p)})
}

type patchModelProviderReq struct {
	Name      *string `json:"name"`
	BaseURL   *string `json:"base_url"`
	APIKey    *string `json:"api_key"`
	IsDefault *bool   `json:"is_default"`
}

// PatchModelProvider updates a provider; api_key rotation returns the new
// plaintext key once (admin of its scope).
func (h *Handler) PatchModelProvider(w http.ResponseWriter, r *http.Request) {
	p, can, err := h.providerAccess(r, chi.URLParam(r, "id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if !can {
		writeErr(w, org.ErrForbiddenf("model provider admin required"))
		return
	}
	var req patchModelProviderReq
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	if req.Name != nil {
		trimmed := strings.TrimSpace(*req.Name)
		req.Name = &trimmed
	}
	if req.BaseURL != nil {
		trimmed := strings.TrimSpace(*req.BaseURL)
		req.BaseURL = &trimmed
	}
	updated, err := h.dom.PatchModelProvider(r.Context(), p.ID, req.Name, req.BaseURL, req.APIKey, req.IsDefault)
	if err != nil {
		writeErr(w, err)
		return
	}
	resp := map[string]any{"model_provider": newProviderView(updated)}
	if req.APIKey != nil {
		resp["api_key"] = *req.APIKey
	}
	writeJSON(w, http.StatusOK, resp)
}

// DeleteModelProvider removes a provider (admin of its scope).
func (h *Handler) DeleteModelProvider(w http.ResponseWriter, r *http.Request) {
	p, can, err := h.providerAccess(r, chi.URLParam(r, "id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if !can {
		writeErr(w, org.ErrForbiddenf("model provider admin required"))
		return
	}
	if err := h.dom.DeleteModelProvider(r.Context(), p.ID); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
