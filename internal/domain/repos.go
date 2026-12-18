package domain

import (
	"context"
	"errors"
	"fmt"
	"net/url"

	"github.com/jackc/pgx/v5"

	"github.com/Qatr-io/pacwai/internal/crypto"
	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
)

// ---------- repos (M2 S2, workspace-scoped) ----------

// validateRepoInput checks the mutable fields of a repo reference.
// Provider/owner/name identify the repository (unique together) and are
// immutable after creation; base_url and the token are mutable.
func validateRepoInput(provider, baseURL, owner, name string) error {
	if provider != models.RepoProviderGitea && provider != models.RepoProviderGitHub {
		return org.ErrInvalidf("provider must be %q or %q", models.RepoProviderGitea, models.RepoProviderGitHub)
	}
	u, err := url.Parse(baseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return org.ErrInvalidf("base_url must be an http(s) URL with a host")
	}
	// Embedded credentials would be displayed broadly in listings — the
	// token field exists for secrets.
	if u.User != nil {
		return org.ErrInvalidf("base_url must not contain credentials")
	}
	if owner == "" || name == "" {
		return org.ErrInvalidf("owner and name must not be empty")
	}
	return nil
}

// CreateRepo registers a workspace repo reference. The token is encrypted
// at rest; the plaintext is returned to the caller once (API shows it once).
func (s *Service) CreateRepo(ctx context.Context, wsID, provider, baseURL, owner, name, token, creatorID string) (*models.Repo, error) {
	if err := validateRepoInput(provider, baseURL, owner, name); err != nil {
		return nil, err
	}
	if token == "" {
		return nil, org.ErrInvalidf("token must not be empty")
	}
	enc, err := crypto.Encrypt(s.encKey, token)
	if err != nil {
		return nil, fmt.Errorf("encrypt repo token: %w", err)
	}
	r := &models.Repo{
		ID:               models.NewRepoID(),
		WorkspaceID:      wsID,
		Provider:         provider,
		BaseURL:          baseURL,
		Owner:            owner,
		Name:             name,
		SecretsEncrypted: enc,
		CreatedBy:        &creatorID,
	}
	err = s.pool.QueryRow(ctx, `
		INSERT INTO repo (id, workspace_id, provider, base_url, owner, name, secrets_encrypted, created_by)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8) RETURNING created_at`,
		r.ID, wsID, provider, baseURL, owner, name, enc, creatorID).Scan(&r.CreatedAt)
	if err != nil {
		if isUniqueViolation(err) {
			return nil, org.ErrConflictf("repo %s/%s/%s already registered in this workspace", provider, owner, name)
		}
		return nil, fmt.Errorf("create repo: %w", err)
	}
	return r, nil
}

// ListRepos lists the workspace's repo references.
func (s *Service) ListRepos(ctx context.Context, wsID string) ([]models.Repo, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, workspace_id, provider, base_url, owner, name, secrets_encrypted, created_by, created_at
		FROM repo WHERE workspace_id = $1 ORDER BY provider, owner, name`, wsID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []models.Repo
	for rows.Next() {
		var r models.Repo
		if err := rows.Scan(&r.ID, &r.WorkspaceID, &r.Provider, &r.BaseURL, &r.Owner, &r.Name, &r.SecretsEncrypted, &r.CreatedBy, &r.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// GetRepo loads one repo by ID (scope checks live in the API layer).
func (s *Service) GetRepo(ctx context.Context, id string) (*models.Repo, error) {
	var r models.Repo
	err := s.pool.QueryRow(ctx, `
		SELECT id, workspace_id, provider, base_url, owner, name, secrets_encrypted, created_by, created_at
		FROM repo WHERE id = $1`, id).
		Scan(&r.ID, &r.WorkspaceID, &r.Provider, &r.BaseURL, &r.Owner, &r.Name, &r.SecretsEncrypted, &r.CreatedBy, &r.CreatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, org.ErrNotFoundf("repo not found")
		}
		return nil, err
	}
	return &r, nil
}

// PatchRepo updates base_url and/or rotates the token (both returned as
// given; the API shows a rotated token once).
func (s *Service) PatchRepo(ctx context.Context, id string, baseURL, token *string) (*models.Repo, error) {
	r, err := s.GetRepo(ctx, id)
	if err != nil {
		return nil, err
	}
	newBase := r.BaseURL
	if baseURL != nil {
		newBase = *baseURL
	}
	if err := validateRepoInput(r.Provider, newBase, r.Owner, r.Name); err != nil {
		return nil, err
	}
	var enc []byte
	if token != nil {
		if *token == "" {
			return nil, org.ErrInvalidf("token must not be empty")
		}
		enc, err = crypto.Encrypt(s.encKey, *token)
		if err != nil {
			return nil, fmt.Errorf("encrypt repo token: %w", err)
		}
	}
	q := `UPDATE repo SET base_url=$2`
	args := []any{id, newBase}
	if enc != nil {
		q += `, secrets_encrypted=$3`
		args = append(args, enc)
	}
	q += ` WHERE id=$1 RETURNING created_at`
	// UPDATE...RETURNING: a concurrent delete surfaces as ErrNoRows here
	// (mapped to 404 below), never a raw pgx error on a stale read.
	err = s.pool.QueryRow(ctx, q, args...).Scan(&r.CreatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, org.ErrNotFoundf("repo not found")
		}
		return nil, err
	}
	r.BaseURL = newBase
	return r, nil
}

// DeleteRepo removes a repo reference. Projects referencing it keep their
// repo_url string (no FK by design); unlink via PATCH project.
func (s *Service) DeleteRepo(ctx context.Context, id string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM repo WHERE id = $1`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return org.ErrNotFoundf("repo not found")
	}
	return nil
}
