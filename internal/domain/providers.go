package domain

import (
	"context"
	"fmt"
	"net/url"
	"sort"

	"github.com/jackc/pgx/v5"

	"github.com/Qatr-io/pacwai/internal/crypto"
	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
)

// ---------- model providers (M2 S1 + hierarchical scopes) ----------

// ProviderContext is the user/project/workspace context in which provider
// definitions and key overrides are resolved. WorkspaceID is derived from the
// project by the API layer; keeping it explicit avoids a cross-tenant join in
// every effective-list query.
type ProviderContext struct {
	UserID      string
	WorkspaceID string
	ProjectID   string
}

// ProviderContextScope returns the most specific anchored scope of a context.
// A user-only context is anchored at user scope; a project context also carries
// its workspace so workspace and instance definitions remain visible.
func (c ProviderContext) Scope() models.ProviderScope {
	if c.ProjectID != "" {
		return models.ProviderScope{ProjectID: &c.ProjectID}
	}
	if c.WorkspaceID != "" {
		return models.ProviderScope{WorkspaceID: &c.WorkspaceID}
	}
	return models.ProviderScope{OwnerUserID: &c.UserID}
}

// CreateModelProviderInput describes a local provider definition. Preset is a
// public catalog ID; custom presets use the caller's name/slug/base_url/type.
type CreateModelProviderInput struct {
	Preset       string
	Name         string
	Slug         string
	BaseURL      string
	ProviderType string
	APIKey       string
	IsDefault    bool
}

var providerPresets = []models.ModelProviderPreset{
	{ID: "anthropic", Name: "Anthropic Claude", Slug: "anthropic", ProviderType: models.ProviderTypeAnthropic, BaseURL: "https://api.anthropic.com"},
	{ID: "openai", Name: "OpenAI", Slug: "openai", ProviderType: models.ProviderTypeOpenAI, BaseURL: "https://api.openai.com/v1"},
	{ID: "openrouter", Name: "OpenRouter", Slug: "openrouter", ProviderType: models.ProviderTypeOpenAICompatible, BaseURL: "https://openrouter.ai/api/v1"},
	{ID: "google_gemini", Name: "Google Gemini", Slug: "google-gemini", ProviderType: models.ProviderTypeOpenAICompatible, BaseURL: "https://generativelanguage.googleapis.com/v1beta/openai/"},
	{ID: "mistral", Name: "Mistral", Slug: "mistral", ProviderType: models.ProviderTypeOpenAICompatible, BaseURL: "https://api.mistral.ai/v1"},
	{ID: "groq", Name: "Groq", Slug: "groq", ProviderType: models.ProviderTypeOpenAICompatible, BaseURL: "https://api.groq.com/openai/v1"},
	// Custom is a catalog entry, not a ready-made endpoint. The create path
	// requires the caller to replace these display placeholders.
	{ID: "custom", Name: "Custom / OpenAI Compatible", Slug: "custom", ProviderType: models.ProviderTypeOpenAICompatible, BaseURL: "https://example.com/v1"},
}

// ProviderPresetByID returns a copy of a public provider preset.
func ProviderPresetByID(id string) (*models.ModelProviderPreset, bool) {
	for _, p := range providerPresets {
		if p.ID == id {
			copy := p
			return &copy, true
		}
	}
	return nil, false
}

// ListProviderPresets returns the public catalog in stable display order.
func ListProviderPresets() []models.ModelProviderPreset {
	out := make([]models.ModelProviderPreset, len(providerPresets))
	copy(out, providerPresets)
	return out
}

func validateProviderType(providerType string) error {
	switch providerType {
	case models.ProviderTypeAnthropic, models.ProviderTypeOpenAI, models.ProviderTypeOpenAICompatible, models.ProviderTypeOther:
		return nil
	default:
		return org.ErrInvalidf("invalid provider_type %q", providerType)
	}
}

// validateProviderInput checks the mutable fields of a model provider.
// Slugs are immutable once created (they anchor project references later).
func validateProviderInput(name, slug, baseURL string) error {
	if !slugRE.MatchString(slug) {
		return org.ErrInvalidf("invalid provider slug %q (^[a-z][a-z0-9-]{1,39}$)", slug)
	}
	if name == "" {
		return org.ErrInvalidf("name must not be empty")
	}
	u, err := url.Parse(baseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return org.ErrInvalidf("base_url must be an http(s) URL with a host")
	}
	// Embedded credentials (https://user:pass@host) would be displayed
	// broadly in provider listings — the api_key field exists for secrets.
	if u.User != nil {
		return org.ErrInvalidf("base_url must not contain credentials")
	}
	// HTTP and private/loopback hosts are intentional: self-hosted gateways and
	// local development use them. The MVP only stores the URL and never fetches
	// it, so this is not an SSRF surface in the current runtime.
	return nil
}

const modelProviderColumns = `id, workspace_id, project_id, owner_user_id, name, slug, provider_type, is_default, base_url, api_key_encrypted, created_by, created_at`

type providerScanner interface {
	Scan(dest ...any) error
}

func scanModelProvider(row providerScanner) (*models.ModelProvider, error) {
	var p models.ModelProvider
	if err := row.Scan(&p.ID, &p.WorkspaceID, &p.ProjectID, &p.OwnerUserID, &p.Name, &p.Slug, &p.ProviderType, &p.IsDefault, &p.BaseURL, &p.APIKeyEncrypted, &p.CreatedBy, &p.CreatedAt); err != nil {
		return nil, err
	}
	return &p, nil
}

func scopeArgs(scope models.ProviderScope) []any {
	return []any{scope.WorkspaceID, scope.ProjectID, scope.OwnerUserID}
}

// lockProviderMutation serializes endpoint and credential changes for one
// provider across transactions and application replicas. It deliberately does
// not lock the other providers in the scope, avoiding deadlocks between two
// default promotions.
func lockProviderMutation(ctx context.Context, tx pgx.Tx, providerID string) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, providerID)
	return err
}

const scopePredicate = `workspace_id IS NOT DISTINCT FROM $1 AND project_id IS NOT DISTINCT FROM $2 AND owner_user_id IS NOT DISTINCT FROM $3`

// providerVisibilityPredicate is shared by effective lists and targeted
// provider lookup. Its parameters are user, project and workspace IDs in that
// order; the instance clause intentionally remains visible to every context.
const providerVisibilityPredicate = `(
  owner_user_id=$1
   OR (project_id=$2 AND $2<>'' AND EXISTS (
    SELECT 1 FROM project p WHERE p.id=model_provider.project_id AND p.workspace_id=$3
   ))
   OR (workspace_id=$3 AND project_id IS NULL AND owner_user_id IS NULL AND $3<>'')
   OR (workspace_id IS NULL AND project_id IS NULL AND owner_user_id IS NULL)
)`

// CreateModelProviderInScope creates a local provider definition. An empty
// API key is stored as NULL (a keyless/public or not-yet-configured provider).
func (s *Service) CreateModelProviderInScope(ctx context.Context, scope models.ProviderScope, in CreateModelProviderInput, creatorID string) (*models.ModelProvider, error) {
	if !scope.Valid() {
		return nil, org.ErrInvalidf("invalid provider scope")
	}
	presetID := in.Preset
	if presetID != "" {
		preset, ok := ProviderPresetByID(presetID)
		if !ok {
			return nil, org.ErrInvalidf("unknown provider preset %q", presetID)
		}
		if presetID == "custom" {
			// Custom is a form mode, not a canonical public endpoint. Fill its
			// display defaults, but never accept the catalog placeholder as a
			// real endpoint.
			if in.Name == "" {
				in.Name = preset.Name
			}
			if in.Slug == "" {
				in.Slug = preset.Slug
			}
			if in.ProviderType == "" {
				in.ProviderType = models.ProviderTypeOpenAICompatible
			}
			if in.BaseURL == "" || in.BaseURL == preset.BaseURL {
				return nil, org.ErrInvalidf("custom provider requires a custom base_url")
			}
		} else {
			// A preset supplies defaults, not a replacement for local
			// configuration. Preset-only clients get the canonical values;
			// callers may choose a local name/slug/endpoint (and create more
			// than one configuration from the same catalog entry).
			if in.Name == "" {
				in.Name = preset.Name
			}
			if in.Slug == "" {
				in.Slug = preset.Slug
			}
			if in.BaseURL == "" {
				in.BaseURL = preset.BaseURL
			}
			if in.ProviderType == "" {
				in.ProviderType = preset.ProviderType
			}
		}
	}
	if in.ProviderType == "" {
		in.ProviderType = models.ProviderTypeOther
	}
	if err := validateProviderType(in.ProviderType); err != nil {
		return nil, err
	}
	if err := validateProviderInput(in.Name, in.Slug, in.BaseURL); err != nil {
		return nil, err
	}
	var enc []byte
	var err error
	if in.APIKey != "" {
		enc, err = crypto.Encrypt(s.encKey, in.APIKey)
		if err != nil {
			return nil, fmt.Errorf("encrypt api key: %w", err)
		}
	}
	p := &models.ModelProvider{
		ID:              models.NewModelProviderID(),
		WorkspaceID:     scope.WorkspaceID,
		ProjectID:       scope.ProjectID,
		OwnerUserID:     scope.OwnerUserID,
		Name:            in.Name,
		Slug:            in.Slug,
		ProviderType:    in.ProviderType,
		IsDefault:       in.IsDefault,
		BaseURL:         in.BaseURL,
		APIKeyEncrypted: enc,
		CreatedBy:       &creatorID,
	}
	// Electing a default demotes the previous default in the same scope.
	// Both statements share a transaction so the partial unique indexes are
	// never violated between demote and promote.
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if in.IsDefault {
		args := scopeArgs(scope)
		if _, err := tx.Exec(ctx, `UPDATE model_provider SET is_default=false WHERE `+scopePredicate+` AND is_default`, args...); err != nil {
			return nil, err
		}
	}
	err = tx.QueryRow(ctx, `
		INSERT INTO model_provider (id, workspace_id, project_id, owner_user_id, name, slug, provider_type, is_default, base_url, api_key_encrypted, created_by)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11) RETURNING created_at`,
		p.ID, p.WorkspaceID, p.ProjectID, p.OwnerUserID, p.Name, p.Slug, p.ProviderType, p.IsDefault, p.BaseURL, enc, creatorID).Scan(&p.CreatedAt)
	if err != nil {
		if isUniqueViolation(err) {
			return nil, org.ErrConflictf("model provider slug %q already taken in this scope", in.Slug)
		}
		return nil, fmt.Errorf("create model provider: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return p, nil
}

// ListModelProvidersInScope lists only local definitions at one scope.
func (s *Service) ListModelProvidersInScope(ctx context.Context, scope models.ProviderScope) ([]models.ModelProvider, error) {
	if !scope.Valid() {
		return nil, org.ErrInvalidf("invalid provider scope")
	}
	args := scopeArgs(scope)
	rows, err := s.pool.Query(ctx, `SELECT `+modelProviderColumns+` FROM model_provider WHERE `+scopePredicate+` ORDER BY name, id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.ModelProvider, 0)
	for rows.Next() {
		p, err := scanModelProvider(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	return out, rows.Err()
}

// GetModelProvider loads one provider by ID (scope checks live in the API
// layer, like policy definitions).
func (s *Service) GetModelProvider(ctx context.Context, id string) (*models.ModelProvider, error) {
	// Use the shared scanner so all current and future fields stay in sync.
	p, err := scanModelProvider(s.pool.QueryRow(ctx, `SELECT `+modelProviderColumns+` FROM model_provider WHERE id=$1`, id))
	if err != nil {
		if err == pgx.ErrNoRows {
			return nil, org.ErrNotFoundf("model provider not found")
		}
		return nil, err
	}
	return p, nil
}

// GetModelProviderInContext loads one provider only when it is visible in the
// supplied context. It is deliberately a targeted lookup rather than a full
// effective-list read: override writes must not transfer every encrypted key
// blob in the catalog. Actor membership and roles are enforced by the route.
func (s *Service) GetModelProviderInContext(ctx context.Context, providerID string, context ProviderContext) (*models.ModelProvider, error) {
	if err := s.validateProviderContext(ctx, context); err != nil {
		return nil, err
	}
	p, err := scanModelProvider(s.pool.QueryRow(ctx, `
		SELECT `+modelProviderColumns+` FROM model_provider
		WHERE id=$4 AND `+providerVisibilityPredicate,
		context.UserID, context.ProjectID, context.WorkspaceID, providerID))
	if err != nil {
		if err == pgx.ErrNoRows {
			return nil, org.ErrNotFoundf("model provider not found")
		}
		return nil, err
	}
	return p, nil
}

// PatchModelProviderInScope updates mutable fields of a local definition.
// apiKey absent = keep, apiKey pointing to "" = clear, non-empty = rotate.
func (s *Service) PatchModelProviderInScope(ctx context.Context, id string, name, baseURL, providerType *string, apiKey *string, isDefault *bool) (*models.ModelProvider, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Serialize endpoint changes with override writes. The advisory lock makes
	// the override check race-free without holding row locks while the default
	// promotion updates sibling providers.
	if err := lockProviderMutation(ctx, tx, id); err != nil {
		return nil, err
	}
	p, err := scanModelProvider(tx.QueryRow(ctx, `SELECT `+modelProviderColumns+` FROM model_provider WHERE id=$1`, id))
	if err != nil {
		if err == pgx.ErrNoRows {
			return nil, org.ErrNotFoundf("model provider not found")
		}
		return nil, err
	}
	newName, newBase := p.Name, p.BaseURL
	if name != nil {
		newName = *name
	}
	if baseURL != nil {
		newBase = *baseURL
	}
	newType := p.ProviderType
	if providerType != nil {
		newType = *providerType
	}
	if err := validateProviderType(newType); err != nil {
		return nil, err
	}
	if err := validateProviderInput(newName, p.Slug, newBase); err != nil {
		return nil, err
	}
	if baseURL != nil && *baseURL != p.BaseURL {
		var hasOverrides bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM model_provider_key_override WHERE provider_id=$1)`, id).Scan(&hasOverrides); err != nil {
			return nil, err
		}
		if hasOverrides {
			return nil, org.ErrConflictf("base_url cannot change while key overrides exist")
		}
	}
	newDefault := p.IsDefault
	if isDefault != nil {
		newDefault = *isDefault
	}
	var enc []byte
	keyChanged := apiKey != nil
	if keyChanged && *apiKey != "" {
		enc, err = crypto.Encrypt(s.encKey, *apiKey)
		if err != nil {
			return nil, fmt.Errorf("encrypt api key: %w", err)
		}
	}
	if newDefault && !p.IsDefault {
		args := scopeArgs(p.Scope())
		if _, err := tx.Exec(ctx, `UPDATE model_provider SET is_default=false WHERE `+scopePredicate+` AND is_default`, args...); err != nil {
			return nil, err
		}
	}
	q := `UPDATE model_provider SET name=$2, base_url=$3, provider_type=$4, is_default=$5`
	args := []any{id, newName, newBase, newType, newDefault}
	if keyChanged {
		q += `, api_key_encrypted=$6`
		args = append(args, enc)
	}
	q += ` WHERE id=$1`
	if _, err := tx.Exec(ctx, q, args...); err != nil {
		if isUniqueViolation(err) {
			return nil, org.ErrConflictf("a default model provider already exists in this scope")
		}
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return s.GetModelProvider(ctx, id)
}

// DeleteModelProvider removes a provider; overrides cascade with it.
func (s *Service) DeleteModelProvider(ctx context.Context, id string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM model_provider WHERE id = $1`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return org.ErrNotFoundf("model provider not found")
	}
	return nil
}

// UpsertModelProviderKeyOverride stores or replaces a key override for one
// provider definition and scope. cleared=true explicitly stops inheritance.
func (s *Service) UpsertModelProviderKeyOverride(ctx context.Context, providerID string, scope models.ProviderScope, apiKey *string, cleared bool) (*models.ModelProviderKeyOverride, error) {
	if !scope.Valid() {
		return nil, org.ErrInvalidf("invalid override scope")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Take the same provider advisory lock as PatchModelProviderInScope. This
	// prevents an endpoint change from racing with a new credential binding.
	if err := lockProviderMutation(ctx, tx, providerID); err != nil {
		return nil, err
	}
	p, err := scanModelProvider(tx.QueryRow(ctx, `SELECT `+modelProviderColumns+` FROM model_provider WHERE id=$1`, providerID))
	if err != nil {
		if err == pgx.ErrNoRows {
			return nil, org.ErrNotFoundf("model provider not found")
		}
		return nil, err
	}
	if scope.Rank() < p.Scope().Rank() {
		return nil, org.ErrInvalidf("an override cannot be created above the provider definition scope")
	}
	if p.OwnerUserID != nil && (scope.OwnerUserID == nil || *scope.OwnerUserID != *p.OwnerUserID) {
		return nil, org.ErrInvalidf("a personal provider can only be overridden by its owner")
	}
	if p.ProjectID != nil && scope.ProjectID != nil && *scope.ProjectID != *p.ProjectID {
		return nil, org.ErrInvalidf("a project provider can only be overridden in the same project")
	}
	if p.WorkspaceID != nil && scope.WorkspaceID != nil && *scope.WorkspaceID != *p.WorkspaceID {
		return nil, org.ErrInvalidf("a workspace provider can only be overridden in the same workspace")
	}
	// Every project override must reference an existing project. A project
	// override of a workspace definition must additionally stay in that
	// workspace. The HTTP layer checks membership; this domain guard keeps
	// direct callers from creating a cross-workspace credential binding and
	// avoids leaking a raw foreign-key error for a missing project.
	if scope.ProjectID != nil {
		var workspaceID string
		err = tx.QueryRow(ctx, `SELECT workspace_id FROM project WHERE id=$1`, *scope.ProjectID).Scan(&workspaceID)
		if err == pgx.ErrNoRows {
			return nil, org.ErrNotFoundf("project not found")
		}
		if err != nil {
			return nil, err
		}
		if p.WorkspaceID != nil && workspaceID != *p.WorkspaceID {
			return nil, org.ErrInvalidf("a project override must belong to the provider workspace")
		}
	}
	if apiKey != nil && *apiKey == "" {
		return nil, org.ErrInvalidf("override api_key must be non-empty; use cleared=true to clear it")
	}
	if cleared && apiKey != nil {
		return nil, org.ErrInvalidf("override cannot contain both api_key and cleared=true")
	}
	if !cleared && apiKey == nil {
		return nil, org.ErrInvalidf("override requires api_key or cleared=true")
	}
	var enc []byte
	if apiKey != nil {
		enc, err = crypto.Encrypt(s.encKey, *apiKey)
		if err != nil {
			return nil, fmt.Errorf("encrypt override api key: %w", err)
		}
	}
	o := &models.ModelProviderKeyOverride{
		ProviderID: providerID, WorkspaceID: scope.WorkspaceID, ProjectID: scope.ProjectID, OwnerUserID: scope.OwnerUserID,
		APIKeyEncrypted: enc, Cleared: cleared,
	}
	// Name the complete scope as the conflict target. PostgreSQL does not
	// infer a constraint for ON CONFLICT DO UPDATE without one; explicit
	// columns also work for instance overrides whose three scope columns are
	// NULL under the NULLS NOT DISTINCT unique constraint.
	err = tx.QueryRow(ctx, `
		INSERT INTO model_provider_key_override (provider_id, workspace_id, project_id, owner_user_id, api_key_encrypted, cleared)
		VALUES ($1,$2,$3,$4,$5,$6)
		ON CONFLICT (provider_id, workspace_id, project_id, owner_user_id) DO UPDATE
		SET api_key_encrypted=EXCLUDED.api_key_encrypted, cleared=EXCLUDED.cleared, updated_at=now()
		RETURNING created_at, updated_at`, providerID, scope.WorkspaceID, scope.ProjectID, scope.OwnerUserID, enc, cleared).
		Scan(&o.CreatedAt, &o.UpdatedAt)
	if err != nil {
		return nil, fmt.Errorf("upsert model provider key override: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return o, nil
}

// DeleteModelProviderKeyOverride removes an override and resumes inheritance.
func (s *Service) DeleteModelProviderKeyOverride(ctx context.Context, providerID string, scope models.ProviderScope) error {
	if !scope.Valid() {
		return org.ErrInvalidf("invalid override scope")
	}
	tag, err := s.pool.Exec(ctx, `DELETE FROM model_provider_key_override
		WHERE provider_id=$1
		  AND workspace_id IS NOT DISTINCT FROM $2
		  AND project_id IS NOT DISTINCT FROM $3
		  AND owner_user_id IS NOT DISTINCT FROM $4`,
		providerID, scope.WorkspaceID, scope.ProjectID, scope.OwnerUserID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return org.ErrNotFoundf("model provider key override not found")
	}
	return nil
}

// validateProviderContext checks the context shape and tenant relationship;
// actor membership and roles are enforced by the authorized route.
func (s *Service) validateProviderContext(ctx context.Context, context ProviderContext) error {
	if context.UserID == "" {
		return org.ErrInvalidf("provider context user_id is required")
	}
	if context.ProjectID != "" {
		if context.WorkspaceID == "" {
			return org.ErrInvalidf("provider project context requires a workspace")
		}
		var workspaceID string
		err := s.pool.QueryRow(ctx, `SELECT workspace_id FROM project WHERE id=$1`, context.ProjectID).Scan(&workspaceID)
		if err == pgx.ErrNoRows {
			return org.ErrNotFoundf("project not found")
		}
		if err != nil {
			return err
		}
		if workspaceID != context.WorkspaceID {
			return org.ErrInvalidf("provider project context does not belong to the workspace")
		}
	}
	return nil
}

// ListEffectiveModelProviders returns every definition visible in a context,
// with sanitized effective-key metadata. Overrides are selected by provider ID
// and exact context scope; they never move a key to another endpoint.
func (s *Service) ListEffectiveModelProviders(ctx context.Context, context ProviderContext) ([]models.EffectiveModelProvider, error) {
	if err := s.validateProviderContext(ctx, context); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `
		SELECT `+modelProviderColumns+` FROM model_provider
		WHERE `+providerVisibilityPredicate+`
		ORDER BY name, id`, context.UserID, context.ProjectID, context.WorkspaceID)
	if err != nil {
		return nil, err
	}
	providers := make([]models.ModelProvider, 0)
	for rows.Next() {
		p, err := scanModelProvider(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		providers = append(providers, *p)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	if len(providers) == 0 {
		return []models.EffectiveModelProvider{}, nil
	}
	ids := make([]string, 0, len(providers))
	for _, p := range providers {
		ids = append(ids, p.ID)
	}
	overrideRows, err := s.pool.Query(ctx, `
		SELECT provider_id, workspace_id, project_id, owner_user_id, api_key_encrypted, cleared, created_at, updated_at
		FROM model_provider_key_override WHERE provider_id = ANY($1)`, ids)
	if err != nil {
		return nil, err
	}
	defer overrideRows.Close()
	overrides := make(map[string][]models.ModelProviderKeyOverride)
	for overrideRows.Next() {
		var o models.ModelProviderKeyOverride
		if err := overrideRows.Scan(&o.ProviderID, &o.WorkspaceID, &o.ProjectID, &o.OwnerUserID, &o.APIKeyEncrypted, &o.Cleared, &o.CreatedAt, &o.UpdatedAt); err != nil {
			return nil, err
		}
		overrides[o.ProviderID] = append(overrides[o.ProviderID], o)
	}
	if err := overrideRows.Err(); err != nil {
		return nil, err
	}

	anchorRank := context.Scope().Rank()
	out := make([]models.EffectiveModelProvider, 0, len(providers))
	for _, p := range providers {
		var winning *models.ModelProviderKeyOverride
		for i := range overrides[p.ID] {
			o := &overrides[p.ID][i]
			if !overrideInContext(*o, context) || oScopeRank(o) < p.Scope().Rank() {
				continue
			}
			if winning == nil || oScopeRank(o) > oScopeRank(winning) {
				copy := *o
				winning = &copy
			}
		}
		effective := models.EffectiveModelProvider{ModelProvider: p, OriginScope: p.Scope().Name(), Inherited: p.Scope().Rank() < anchorRank}
		effective.APIKeySet = len(p.APIKeyEncrypted) > 0
		effective.KeySource = "none"
		if len(p.APIKeyEncrypted) > 0 {
			effective.KeySource = "own"
			if effective.Inherited {
				effective.KeySource = "inherited"
			}
		}
		if winning != nil {
			if winning.Cleared {
				effective.APIKeySet = false
				effective.KeySource = "none"
			} else {
				effective.APIKeySet = len(winning.APIKeyEncrypted) > 0
				effective.KeySource = "override"
			}
		}
		out = append(out, effective)
	}
	// The nearest default wins: user > project > workspace > instance.
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].ModelProvider.Scope().Rank() != out[j].ModelProvider.Scope().Rank() {
			return out[i].ModelProvider.Scope().Rank() > out[j].ModelProvider.Scope().Rank()
		}
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].ID < out[j].ID
	})
	for i := range out {
		if !out[i].IsDefault {
			continue
		}
		out[i].IsEffectiveDefault = true
		break
	}
	return out, nil
}

func overrideInContext(o models.ModelProviderKeyOverride, context ProviderContext) bool {
	scope := models.ProviderScope{WorkspaceID: o.WorkspaceID, ProjectID: o.ProjectID, OwnerUserID: o.OwnerUserID}
	if !scope.Valid() {
		return false
	}
	if o.OwnerUserID != nil {
		return *o.OwnerUserID == context.UserID && o.WorkspaceID == nil && o.ProjectID == nil
	}
	if o.ProjectID != nil {
		return *o.ProjectID == context.ProjectID && context.ProjectID != "" && o.WorkspaceID == nil && o.OwnerUserID == nil
	}
	if o.WorkspaceID != nil {
		return *o.WorkspaceID == context.WorkspaceID && context.WorkspaceID != "" && o.ProjectID == nil && o.OwnerUserID == nil
	}
	return true // instance-scope override
}

func oScopeRank(o *models.ModelProviderKeyOverride) int {
	return (models.ProviderScope{WorkspaceID: o.WorkspaceID, ProjectID: o.ProjectID, OwnerUserID: o.OwnerUserID}).Rank()
}

// ResolveModelProviderForContext selects the nearest effective default.
func (s *Service) ResolveModelProviderForContext(ctx context.Context, context ProviderContext) (*models.EffectiveModelProvider, error) {
	providers, err := s.ListEffectiveModelProviders(ctx, context)
	if err != nil {
		return nil, err
	}
	for i := range providers {
		if providers[i].IsEffectiveDefault {
			return &providers[i], nil
		}
	}
	return nil, org.ErrConflictf("no default model provider in scope")
}
