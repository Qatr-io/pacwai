package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/Qatr-io/pacwai/internal/domain"
	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
)

// providerView adds api_key_set to the local provider serialization. The
// encrypted blob itself is json:"-" on the model, and plaintext keys are
// accepted only in write requests: they are never serialized in responses.
type providerView struct {
	models.ModelProvider
	APIKeySet bool `json:"api_key_set"`
}

func newProviderView(p *models.ModelProvider) providerView {
	modelProvider := *p
	if modelProvider.Models == nil {
		modelProvider.Models = []models.ProviderModel{}
	}
	return providerView{ModelProvider: modelProvider, APIKeySet: len(p.APIKeyEncrypted) > 0}
}

func writeProviderList(w http.ResponseWriter, providers []models.ModelProvider) {
	views := make([]providerView, 0, len(providers))
	for i := range providers {
		views = append(views, newProviderView(&providers[i]))
	}
	writeJSON(w, http.StatusOK, map[string]any{"model_providers": views})
}

func writeEffectiveProviderList(w http.ResponseWriter, providers []models.EffectiveModelProvider) {
	views := make([]models.EffectiveModelProvider, 0, len(providers))
	for i := range providers {
		provider := providers[i]
		if provider.Models == nil {
			provider.Models = []models.ProviderModel{}
		}
		views = append(views, provider)
	}
	writeJSON(w, http.StatusOK, map[string]any{"model_providers": views})
}

// providerRouteContext resolves a route's local scope and the context used for
// inherited reads/overrides. canManageScope is deliberately separate from
// context readability: a workspace member may read effective providers but
// only a workspace admin may create or edit local workspace definitions.
type providerRouteContext struct {
	scope          models.ProviderScope
	context        domain.ProviderContext
	canManageScope bool
}

func (h *Handler) instanceProviderRouteContext(r *http.Request) providerRouteContext {
	return providerRouteContext{
		scope:          models.ProviderScope{},
		context:        domain.ProviderContext{UserID: actorID(r)},
		canManageScope: h.isInstanceAdmin(r),
	}
}

func (h *Handler) workspaceProviderRouteContext(r *http.Request, ref string) (providerRouteContext, error) {
	scope, err := h.resolveScope(r, ref)
	if err != nil {
		return providerRouteContext{}, err
	}
	id := scope.Workspace.ID
	return providerRouteContext{
		scope:          models.ProviderScope{WorkspaceID: &id},
		context:        domain.ProviderContext{UserID: actorID(r), WorkspaceID: id},
		canManageScope: scope.IsWSAdmin(),
	}, nil
}

func (h *Handler) projectProviderRouteContext(r *http.Request, projectID string) (providerRouteContext, error) {
	scope, pw, err := h.projectScope(r, projectID)
	if err != nil {
		return providerRouteContext{}, err
	}
	id := pw.Project.ID
	return providerRouteContext{
		scope: models.ProviderScope{ProjectID: &id},
		context: domain.ProviderContext{
			UserID: actorID(r), WorkspaceID: pw.Project.WorkspaceID, ProjectID: id,
		},
		canManageScope: canMaintainProject(scope, pw),
	}, nil
}

// personalProviderRouteContext always targets the caller's user scope. Optional
// workspace/project query parameters select the context in which inherited
// definitions and personal key overrides are resolved.
func (h *Handler) personalProviderRouteContext(r *http.Request) (providerRouteContext, error) {
	userID := actorID(r)
	route := providerRouteContext{
		scope:          models.ProviderScope{OwnerUserID: &userID},
		context:        domain.ProviderContext{UserID: userID},
		canManageScope: true,
	}
	query := r.URL.Query()
	if projectID := query.Get("project_id"); projectID != "" {
		project, err := h.projectProviderRouteContext(r, projectID)
		if err != nil {
			return providerRouteContext{}, err
		}
		route.context = project.context
		return route, nil
	}
	if ref := query.Get("workspace"); ref != "" {
		workspace, err := h.workspaceProviderRouteContext(r, ref)
		if err != nil {
			return providerRouteContext{}, err
		}
		route.context = workspace.context
	}
	return route, nil
}

func (h *Handler) providerRouteContextFor(r *http.Request, scopeName string) (providerRouteContext, error) {
	switch scopeName {
	case models.ProviderScopeInstance:
		return h.instanceProviderRouteContext(r), nil
	case models.ProviderScopeWorkspace:
		return h.workspaceProviderRouteContext(r, chi.URLParam(r, "ref"))
	case models.ProviderScopeProject:
		return h.projectProviderRouteContext(r, chi.URLParam(r, "id"))
	case models.ProviderScopeUser:
		return h.personalProviderRouteContext(r)
	default:
		return providerRouteContext{}, org.ErrInvalidf("invalid provider scope")
	}
}

// providerAccess loads a provider and resolves whether the actor may administer
// its exact local scope. Child scopes cannot edit an inherited definition.
func (h *Handler) providerAccess(r *http.Request, id string) (*models.ModelProvider, bool, error) {
	p, err := h.dom.GetModelProvider(r.Context(), id)
	if err != nil {
		return nil, false, err
	}
	switch {
	case p.WorkspaceID != nil:
		scope, err := h.resolveScope(r, *p.WorkspaceID)
		if err != nil {
			return nil, false, err
		}
		return p, scope.IsWSAdmin(), nil
	case p.ProjectID != nil:
		scope, pw, err := h.projectScope(r, *p.ProjectID)
		if err != nil {
			return nil, false, err
		}
		return p, canMaintainProject(scope, pw), nil
	case p.OwnerUserID != nil:
		if *p.OwnerUserID != actorID(r) {
			return nil, false, org.ErrNotFoundf("model provider not found")
		}
		return p, true, nil
	default:
		if !h.isInstanceAdmin(r) {
			return nil, false, org.ErrNotFoundf("model provider not found")
		}
		return p, true, nil
	}
}

// ---------- scope-anchored local lists/creates ----------

func (h *Handler) ListWSModelProviders(w http.ResponseWriter, r *http.Request) {
	route, err := h.workspaceProviderRouteContext(r, chi.URLParam(r, "ref"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if !route.canManageScope {
		writeErr(w, org.ErrForbiddenf("workspace admin required"))
		return
	}
	providers, err := h.dom.ListModelProvidersInScope(r.Context(), route.scope)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeProviderList(w, providers)
}

func (h *Handler) InstanceListModelProviders(w http.ResponseWriter, r *http.Request) {
	route := h.instanceProviderRouteContext(r)
	if !route.canManageScope {
		writeErr(w, org.ErrForbiddenf("instance admin required"))
		return
	}
	providers, err := h.dom.ListModelProvidersInScope(r.Context(), route.scope)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeProviderList(w, providers)
}

func (h *Handler) ListProjectModelProviders(w http.ResponseWriter, r *http.Request) {
	route, err := h.projectProviderRouteContext(r, chi.URLParam(r, "id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if !route.canManageScope {
		writeErr(w, org.ErrForbiddenf("project maintainer required"))
		return
	}
	providers, err := h.dom.ListModelProvidersInScope(r.Context(), route.scope)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeProviderList(w, providers)
}

func (h *Handler) ListMyModelProviders(w http.ResponseWriter, r *http.Request) {
	route, err := h.personalProviderRouteContext(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	providers, err := h.dom.ListModelProvidersInScope(r.Context(), route.scope)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeProviderList(w, providers)
}

// ---------- effective, sanitized views ----------

func (h *Handler) ListWSEffectiveModelProviders(w http.ResponseWriter, r *http.Request) {
	route, err := h.workspaceProviderRouteContext(r, chi.URLParam(r, "ref"))
	if err != nil {
		writeErr(w, err)
		return
	}
	providers, err := h.dom.ListEffectiveModelProviders(r.Context(), route.context)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeEffectiveProviderList(w, providers)
}

func (h *Handler) ListProjectEffectiveModelProviders(w http.ResponseWriter, r *http.Request) {
	route, err := h.projectProviderRouteContext(r, chi.URLParam(r, "id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	providers, err := h.dom.ListEffectiveModelProviders(r.Context(), route.context)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeEffectiveProviderList(w, providers)
}

func (h *Handler) ListMyEffectiveModelProviders(w http.ResponseWriter, r *http.Request) {
	route, err := h.personalProviderRouteContext(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	providers, err := h.dom.ListEffectiveModelProviders(r.Context(), route.context)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeEffectiveProviderList(w, providers)
}

// ListProviderPresets returns public, keyless starting configurations.
func (h *Handler) ListProviderPresets(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"presets": domain.ListProviderPresets()})
}

// ---------- create ----------

type createModelProviderReq struct {
	Preset       string `json:"preset"`
	Name         string `json:"name"`
	Slug         string `json:"slug"`
	BaseURL      string `json:"base_url"`
	ProviderType string `json:"provider_type"`
	APIKey       string `json:"api_key"`
	IsDefault    bool   `json:"is_default"`
}

func (h *Handler) createModelProvider(w http.ResponseWriter, r *http.Request, scope models.ProviderScope) {
	var req createModelProviderReq
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	p, err := h.dom.CreateModelProviderInScope(r.Context(), scope, domain.CreateModelProviderInput{
		Preset: req.Preset, Name: strings.TrimSpace(req.Name), Slug: req.Slug,
		BaseURL: strings.TrimSpace(req.BaseURL), ProviderType: req.ProviderType, APIKey: req.APIKey, IsDefault: req.IsDefault,
	}, actorID(r))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"model_provider": newProviderView(p)})
}

func (h *Handler) CreateWSModelProvider(w http.ResponseWriter, r *http.Request) {
	route, err := h.workspaceProviderRouteContext(r, chi.URLParam(r, "ref"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if !route.canManageScope {
		writeErr(w, org.ErrForbiddenf("workspace admin required"))
		return
	}
	h.createModelProvider(w, r, route.scope)
}

func (h *Handler) InstanceCreateModelProvider(w http.ResponseWriter, r *http.Request) {
	route := h.instanceProviderRouteContext(r)
	if !route.canManageScope {
		writeErr(w, org.ErrForbiddenf("instance admin required"))
		return
	}
	h.createModelProvider(w, r, route.scope)
}

func (h *Handler) CreateProjectModelProvider(w http.ResponseWriter, r *http.Request) {
	route, err := h.projectProviderRouteContext(r, chi.URLParam(r, "id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if !route.canManageScope {
		writeErr(w, org.ErrForbiddenf("project maintainer required"))
		return
	}
	h.createModelProvider(w, r, route.scope)
}

func (h *Handler) CreateMyModelProvider(w http.ResponseWriter, r *http.Request) {
	route, err := h.personalProviderRouteContext(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	h.createModelProvider(w, r, route.scope)
}

// ---------- provider-anchored read/edit/delete ----------

func (h *Handler) GetModelProvider(w http.ResponseWriter, r *http.Request) {
	// Reads share the visibility matrix with writes; only the write handlers
	// enforce the returned can-manage boolean.
	p, _, err := h.providerAccess(r, chi.URLParam(r, "id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"model_provider": newProviderView(p)})
}

type patchModelProviderReq struct {
	Name         *string `json:"name"`
	BaseURL      *string `json:"base_url"`
	ProviderType *string `json:"provider_type"`
	APIKey       *string `json:"api_key"`
	IsDefault    *bool   `json:"is_default"`
}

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
	updated, err := h.dom.PatchModelProviderInScope(r.Context(), p.ID, req.Name, req.BaseURL, req.ProviderType, req.APIKey, req.IsDefault)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"model_provider": newProviderView(updated)})
}

// providerModelWire keeps presence information until after decoding. A bool
// or string decoded into a plain value cannot distinguish an omitted required
// field from its zero value; unknown fields are rejected by decodeJSON.
type providerModelWire struct {
	ID        *string `json:"id"`
	Enabled   *bool   `json:"enabled"`
	IsDefault *bool   `json:"is_default"`
}

type putProviderModelsReq struct {
	Models json.RawMessage `json:"models"`
}

func decodeProviderModelsRequest(req putProviderModelsReq) ([]models.ProviderModel, error) {
	if len(req.Models) == 0 || bytes.Equal(bytes.TrimSpace(req.Models), []byte("null")) {
		return nil, org.ErrInvalidf("models must be a JSON array")
	}
	var wire []providerModelWire
	if err := decodeJSONBytes(req.Models, &wire); err != nil {
		return nil, err
	}
	entries := make([]models.ProviderModel, 0, len(wire))
	for i, entry := range wire {
		if entry.ID == nil || entry.Enabled == nil || entry.IsDefault == nil {
			return nil, org.ErrInvalidf("model entry %d requires id, enabled and is_default", i)
		}
		entries = append(entries, models.ProviderModel{ID: *entry.ID, Enabled: *entry.Enabled, IsDefault: *entry.IsDefault})
	}
	return entries, nil
}

// PutModelProviderModels replaces the manual catalog of one local provider
// definition. providerAccess deliberately makes inherited definitions
// read-only; the response contains metadata and model IDs, never key material.
func (h *Handler) PutModelProviderModels(w http.ResponseWriter, r *http.Request) {
	p, can, err := h.providerAccess(r, chi.URLParam(r, "id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if !can {
		writeErr(w, org.ErrForbiddenf("model provider admin required"))
		return
	}
	var req putProviderModelsReq
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	entries, err := decodeProviderModelsRequest(req)
	if err != nil {
		writeErr(w, err)
		return
	}
	updated, err := h.dom.SetModelProviderModels(r.Context(), p.ID, entries)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"model_provider": newProviderView(updated),
		"models":         updated.Models,
		"default_model":  updated.DefaultModel(),
	})
}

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

// ---------- provider-id-bound key overrides ----------

type keyOverrideView struct {
	ProviderID  string  `json:"provider_id"`
	WorkspaceID *string `json:"workspace_id,omitempty"`
	ProjectID   *string `json:"project_id,omitempty"`
	OwnerUserID *string `json:"owner_user_id,omitempty"`
	Cleared     bool    `json:"cleared"`
	APIKeySet   bool    `json:"api_key_set"`
}

func newKeyOverrideView(o *models.ModelProviderKeyOverride) keyOverrideView {
	return keyOverrideView{
		ProviderID: o.ProviderID, WorkspaceID: o.WorkspaceID, ProjectID: o.ProjectID, OwnerUserID: o.OwnerUserID,
		Cleared: o.Cleared, APIKeySet: len(o.APIKeyEncrypted) > 0,
	}
}

type putKeyOverrideReq struct {
	APIKey  *string `json:"api_key"`
	Cleared bool    `json:"cleared"`
}

// authorizeOverride checks both the route's write gate and that the provider
// is visible in the exact context. The targeted lookup prevents cross-tenant
// overrides and avoids loading every encrypted key blob in the catalog.
func (h *Handler) authorizeOverride(r *http.Request, route providerRouteContext, providerID string) (*models.ModelProvider, error) {
	if !route.canManageScope {
		return nil, org.ErrForbiddenf("provider scope admin required")
	}
	return h.dom.GetModelProviderInContext(r.Context(), providerID, route.context)
}

func (h *Handler) putKeyOverride(w http.ResponseWriter, r *http.Request, scopeName string) {
	route, err := h.providerRouteContextFor(r, scopeName)
	if err != nil {
		writeErr(w, err)
		return
	}
	providerID := chi.URLParam(r, "providerId")
	p, err := h.authorizeOverride(r, route, providerID)
	if err != nil {
		writeErr(w, err)
		return
	}
	var req putKeyOverrideReq
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	o, err := h.dom.UpsertModelProviderKeyOverride(r.Context(), providerID, route.scope, req.APIKey, req.Cleared)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"model_provider": newProviderView(p),
		"override":       newKeyOverrideView(o),
	})
}

func (h *Handler) deleteKeyOverride(w http.ResponseWriter, r *http.Request, scopeName string) {
	route, err := h.providerRouteContextFor(r, scopeName)
	if err != nil {
		writeErr(w, err)
		return
	}
	providerID := chi.URLParam(r, "providerId")
	if _, err := h.authorizeOverride(r, route, providerID); err != nil {
		writeErr(w, err)
		return
	}
	if err := h.dom.DeleteModelProviderKeyOverride(r.Context(), providerID, route.scope); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *Handler) PutInstanceKeyOverride(w http.ResponseWriter, r *http.Request) {
	h.putKeyOverride(w, r, models.ProviderScopeInstance)
}
func (h *Handler) DeleteInstanceKeyOverride(w http.ResponseWriter, r *http.Request) {
	h.deleteKeyOverride(w, r, models.ProviderScopeInstance)
}
func (h *Handler) PutWSKeyOverride(w http.ResponseWriter, r *http.Request) {
	h.putKeyOverride(w, r, models.ProviderScopeWorkspace)
}
func (h *Handler) DeleteWSKeyOverride(w http.ResponseWriter, r *http.Request) {
	h.deleteKeyOverride(w, r, models.ProviderScopeWorkspace)
}
func (h *Handler) PutProjectKeyOverride(w http.ResponseWriter, r *http.Request) {
	h.putKeyOverride(w, r, models.ProviderScopeProject)
}
func (h *Handler) DeleteProjectKeyOverride(w http.ResponseWriter, r *http.Request) {
	h.deleteKeyOverride(w, r, models.ProviderScopeProject)
}
func (h *Handler) PutMyKeyOverride(w http.ResponseWriter, r *http.Request) {
	h.putKeyOverride(w, r, models.ProviderScopeUser)
}
func (h *Handler) DeleteMyKeyOverride(w http.ResponseWriter, r *http.Request) {
	h.deleteKeyOverride(w, r, models.ProviderScopeUser)
}
