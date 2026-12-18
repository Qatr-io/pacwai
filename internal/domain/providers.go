package domain

import (
	"context"
	"fmt"
	"net/url"

	"github.com/jackc/pgx/v5"

	"github.com/Qatr-io/pacwai/internal/crypto"
	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
)

// ---------- model providers (M2 S1) ----------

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
	return nil
}

// CreateModelProvider creates a model provider (workspace- or instance-level;
// wsID empty = instance scope). The API key is encrypted at rest and the
// plaintext is returned to the caller once (the API layer shows it once).
func (s *Service) CreateModelProvider(ctx context.Context, wsID, name, slug, baseURL, apiKey string, isDefault bool, creatorID string) (*models.ModelProvider, error) {
	if err := validateProviderInput(name, slug, baseURL); err != nil {
		return nil, err
	}
	if apiKey == "" {
		return nil, org.ErrInvalidf("api_key must not be empty")
	}
	enc, err := crypto.Encrypt(s.encKey, apiKey)
	if err != nil {
		return nil, fmt.Errorf("encrypt api key: %w", err)
	}
	p := &models.ModelProvider{
		ID:              models.NewModelProviderID(),
		Name:            name,
		Slug:            slug,
		IsDefault:       isDefault,
		BaseURL:         baseURL,
		APIKeyEncrypted: enc,
		CreatedBy:       &creatorID,
	}
	var wsPtr *string
	if wsID != "" {
		wsPtr = &wsID
	}
	// Electing a default demotes the previous default in the same scope.
	// Both statements run in one transaction so the partial unique indexes
	// (ux_model_provider_default*) are never violated between the two.
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }() // no-op after commit
	if isDefault {
		if _, err := tx.Exec(ctx, `
			UPDATE model_provider SET is_default=false
			WHERE workspace_id IS NOT DISTINCT FROM $1 AND is_default`,
			wsPtr); err != nil {
			return nil, err
		}
	}
	err = tx.QueryRow(ctx, `
		INSERT INTO model_provider (id, workspace_id, name, slug, is_default, base_url, api_key_encrypted, created_by)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8) RETURNING created_at`,
		p.ID, wsPtr, p.Name, p.Slug, isDefault, p.BaseURL, enc, creatorID).Scan(&p.CreatedAt)
	if err != nil {
		if isUniqueViolation(err) {
			return nil, org.ErrConflictf("model provider slug %q already taken", slug)
		}
		return nil, fmt.Errorf("create model provider: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	p.WorkspaceID = wsPtr
	return p, nil
}

// ListModelProviders lists providers in a scope: wsID set = that workspace's
// providers; wsID empty = instance-level providers.
func (s *Service) ListModelProviders(ctx context.Context, wsID string) ([]models.ModelProvider, error) {
	q := `SELECT id, workspace_id, name, slug, is_default, base_url, api_key_encrypted, created_by, created_at
	      FROM model_provider`
	var rows pgx.Rows
	var err error
	if wsID != "" {
		rows, err = s.pool.Query(ctx, q+` WHERE workspace_id = $1 ORDER BY name`, wsID)
	} else {
		// No placeholder: pgx rejects extra args ("expected 0 arguments").
		rows, err = s.pool.Query(ctx, q+` WHERE workspace_id IS NULL ORDER BY name`)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []models.ModelProvider
	for rows.Next() {
		var p models.ModelProvider
		if err := rows.Scan(&p.ID, &p.WorkspaceID, &p.Name, &p.Slug, &p.IsDefault, &p.BaseURL, &p.APIKeyEncrypted, &p.CreatedBy, &p.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// GetModelProvider loads one provider by ID (scope checks live in the API
// layer, like policy definitions).
func (s *Service) GetModelProvider(ctx context.Context, id string) (*models.ModelProvider, error) {
	var p models.ModelProvider
	err := s.pool.QueryRow(ctx, `
		SELECT id, workspace_id, name, slug, is_default, base_url, api_key_encrypted, created_by, created_at
		FROM model_provider WHERE id = $1`, id).
		Scan(&p.ID, &p.WorkspaceID, &p.Name, &p.Slug, &p.IsDefault, &p.BaseURL, &p.APIKeyEncrypted, &p.CreatedBy, &p.CreatedAt)
	if err != nil {
		if err == pgx.ErrNoRows {
			return nil, org.ErrNotFoundf("model provider not found")
		}
		return nil, err
	}
	return &p, nil
}

// PatchModelProvider updates name / base_url / is_default and rotates the
// API key when apiKey is set. Default election demotes the previous default
// in the same scope inside one transaction.
func (s *Service) PatchModelProvider(ctx context.Context, id string, name, baseURL, apiKey *string, isDefault *bool) (*models.ModelProvider, error) {
	p, err := s.GetModelProvider(ctx, id)
	if err != nil {
		return nil, err
	}
	newName, newBase := p.Name, p.BaseURL
	if name != nil {
		newName = *name
	}
	if baseURL != nil {
		newBase = *baseURL
	}
	if err := validateProviderInput(newName, p.Slug, newBase); err != nil {
		return nil, err
	}
	newDefault := p.IsDefault
	if isDefault != nil {
		newDefault = *isDefault
	}
	var enc []byte
	if apiKey != nil {
		if *apiKey == "" {
			return nil, org.ErrInvalidf("api_key must not be empty")
		}
		enc, err = crypto.Encrypt(s.encKey, *apiKey)
		if err != nil {
			return nil, fmt.Errorf("encrypt api key: %w", err)
		}
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }() // no-op after commit
	if newDefault && !p.IsDefault {
		if _, err := tx.Exec(ctx, `
			UPDATE model_provider SET is_default=false
			WHERE workspace_id IS NOT DISTINCT FROM $1 AND is_default`,
			p.WorkspaceID); err != nil {
			return nil, err
		}
	}
	q := `UPDATE model_provider SET name=$2, base_url=$3, is_default=$4`
	args := []any{id, newName, newBase, newDefault}
	if enc != nil {
		q += `, api_key_encrypted=$5`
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

// DeleteModelProvider removes a provider (nothing references it yet; the M2
// runner will reference defaults, deletion of a referenced default is a M2+
// concern).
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

// ResolveModelProvider picks the effective default for a workspace scope:
// the workspace default first, then the instance default. Used by the M2
// runner when dispatching stage runs; conflicts surface as 409 (no_policy
// parity).
func (s *Service) ResolveModelProvider(ctx context.Context, wsID string) (*models.ModelProvider, error) {
	q := `SELECT id, workspace_id, name, slug, is_default, base_url, api_key_encrypted, created_by, created_at
	      FROM model_provider
	      WHERE is_default AND workspace_id IS NOT DISTINCT FROM $1 LIMIT 1`
	for _, arg := range []any{wsID, nil} {
		var p models.ModelProvider
		err := s.pool.QueryRow(ctx, q, arg).
			Scan(&p.ID, &p.WorkspaceID, &p.Name, &p.Slug, &p.IsDefault, &p.BaseURL, &p.APIKeyEncrypted, &p.CreatedBy, &p.CreatedAt)
		if err == nil {
			return &p, nil
		}
		if err != pgx.ErrNoRows {
			return nil, err
		}
	}
	return nil, org.ErrConflictf("no default model provider in scope")
}
