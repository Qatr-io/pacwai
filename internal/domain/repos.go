package domain

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Qatr-io/pacwai/internal/crypto"
	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
)

// ---------- repos (M2 S2, workspace-scoped; M3 Git credentials) ----------

// validateRepoInput checks the mutable fields of a repo reference.
// Provider/owner/name identify the repository (unique together) and are
// immutable after creation; base_url and the token are mutable.
//
// The provider vocabulary is gitea | github | gitlab (migration 0017 added
// gitlab in lockstep with the DB CHECK). GitLab subgroup owners
// (owner="group/subgroup") are first-class: the owner stays one normalized
// path string; the clone-path slice validates the segments it renders.
func validateRepoInput(provider, baseURL, owner, name string) error {
	if provider != models.RepoProviderGitea && provider != models.RepoProviderGitHub &&
		provider != models.RepoProviderGitLab {
		return org.ErrInvalidf("provider must be %q, %q or %q",
			models.RepoProviderGitea, models.RepoProviderGitHub, models.RepoProviderGitLab)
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

// validateTokenAccess checks a declared credential access. Exactly
// "read" or "read_write" — case-sensitive, no defaults, no case folding.
func validateTokenAccess(access string) error {
	if access != models.TokenAccessRead && access != models.TokenAccessReadWrite {
		return org.ErrInvalidf("token_access must be %q or %q", models.TokenAccessRead, models.TokenAccessReadWrite)
	}
	return nil
}

// validateRepoOperation checks an explicit git operation (same vocabulary
// as the credential-access declaration).
func validateRepoOperation(operation string) error {
	if operation != models.RepoOperationRead && operation != models.RepoOperationReadWrite {
		return org.ErrInvalidf("operation must be %q or %q", models.RepoOperationRead, models.RepoOperationReadWrite)
	}
	return nil
}

// stageMaxAccess returns the fixed maximum access of a stage and whether
// the stage is known. ideate/plan/review are read-only by design;
// execute/merge may be read_write (read stays possible there).
func stageMaxAccess(stage string) (string, bool) {
	switch stage {
	case models.StageIdeate, models.StagePlan, models.StageReview:
		return models.TokenAccessRead, true
	case models.StageExecute, models.StageMerge:
		return models.TokenAccessReadWrite, true
	default:
		return "", false
	}
}

// validateStagePermissionValue checks one matrix value.
func validateStagePermissionValue(stage, permission string) error {
	if permission != models.TokenAccessRead && permission != models.TokenAccessReadWrite {
		return org.ErrInvalidf("stage %q permission must be %q or %q", stage, models.TokenAccessRead, models.TokenAccessReadWrite)
	}
	return nil
}

// validateStagePolicy checks a stage_permissions matrix being WRITTEN:
// known stage keys, read|read_write values and the fixed stage caps (the
// API refuses read_write on the read-only stages).
func validateStagePolicy(policy map[string]string) error {
	if policy == nil {
		return org.ErrInvalidf("stage_permissions must be a JSON object")
	}
	for stage, permission := range policy {
		maxAccess, known := stageMaxAccess(stage)
		if !known {
			return org.ErrInvalidf("unknown stage %q (allowed: %s)", stage, strings.Join(models.Stages, ", "))
		}
		if err := validateStagePermissionValue(stage, permission); err != nil {
			return err
		}
		if permission == models.TokenAccessReadWrite && maxAccess == models.TokenAccessRead {
			return org.ErrInvalidf("stage %q is read-only (max %q)", stage, models.TokenAccessRead)
		}
	}
	return nil
}

// validateStagePolicyShape checks a matrix READ from the database. The DB
// constraint only enforces the jsonb object shape, so data written outside
// the API can carry unknown keys/values: one bad entry poisons the whole
// matrix (the caller fails closed). NOTE: a read_write value on a
// read-only stage is NOT shape-invalid — the resolver clamps it to the
// stage cap instead.
func validateStagePolicyShape(policy map[string]string) error {
	if policy == nil {
		return org.ErrInvalidf("stage_permissions must be a JSON object")
	}
	for stage, permission := range policy {
		if _, known := stageMaxAccess(stage); !known {
			return org.ErrInvalidf("stage_permissions contains unknown stage %q", stage)
		}
		if err := validateStagePermissionValue(stage, permission); err != nil {
			return err
		}
	}
	return nil
}

// minTokenAccess returns the lesser of two validated access declarations.
func minTokenAccess(a, b string) string {
	if a == models.TokenAccessRead || b == models.TokenAccessRead {
		return models.TokenAccessRead
	}
	return models.TokenAccessReadWrite
}

// tokenAccessCovers reports whether the granted access covers the
// required operation (read_write covers both; read covers read only).
func tokenAccessCovers(granted, required string) bool {
	if granted == models.TokenAccessReadWrite {
		return true
	}
	return granted == required
}

// scanStagePermissions decodes a stage_permissions jsonb value and validates
// its shape (known stage keys, read|read_write values). A value that does
// not decode (e.g. a non-string permission) OR decodes but violates the
// domain shape (e.g. an unknown stage key written behind the API's back)
// is an error, never a silently trusted or half-decoded policy. NOTE: a
// read_write value on a read-only stage is NOT shape-invalid — the resolver
// clamps it to the stage cap instead.
func scanStagePermissions(raw []byte) (map[string]string, error) {
	policy := map[string]string{}
	if len(raw) == 0 {
		return policy, nil
	}
	if err := json.Unmarshal(raw, &policy); err != nil {
		return nil, fmt.Errorf("decode stage_permissions: %w", err)
	}
	if policy == nil {
		return nil, fmt.Errorf("decode stage_permissions: expected a JSON object")
	}
	if err := validateStagePolicyShape(policy); err != nil {
		return nil, err
	}
	return policy, nil
}

// isForeignKeyViolation reports a pg foreign-key violation (23503).
func isForeignKeyViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23503"
}

// repoColumns is the shared column list for reading repo rows; keep the
// order in sync with scanRepo.
const repoColumns = `id, workspace_id, provider, base_url, owner, name,
	token_access, stage_permissions, secrets_encrypted, created_by, created_at`

// rowScanner abstracts a pgx query row (QueryRow / Query results).
type rowScanner interface {
	Scan(dest ...any) error
}

// scanRepo reads a repo row (repoColumns order) and decodes the
// stage_permissions jsonb. A malformed matrix fails closed instead of
// returning a half-trusted policy.
func scanRepo(row rowScanner, r *models.Repo) error {
	var policy []byte
	if err := row.Scan(&r.ID, &r.WorkspaceID, &r.Provider, &r.BaseURL, &r.Owner, &r.Name,
		&r.TokenAccess, &policy, &r.SecretsEncrypted, &r.CreatedBy, &r.CreatedAt); err != nil {
		return err
	}
	permissions, err := scanStagePermissions(policy)
	if err != nil {
		return err
	}
	r.StagePermissions = permissions
	return nil
}

// CreateRepo registers a workspace repo reference. The token is encrypted
// at rest and write-only: the plaintext travels only in the request, and API
// responses expose metadata, never the credential. Compatibility wrapper:
// the inherited workspace credential declares "read" access and the stage
// matrix starts empty (every stage denied until an admin grants it).
func (s *Service) CreateRepo(ctx context.Context, wsID, provider, baseURL, owner, name, token, creatorID string) (*models.Repo, error) {
	return s.CreateRepoWithAccess(ctx, wsID, provider, baseURL, owner, name, token, models.TokenAccessRead, creatorID)
}

// CreateRepoWithAccess registers a workspace repo reference with an
// explicit declared credential access (read|read_write). Every input is
// validated before any database access.
func (s *Service) CreateRepoWithAccess(ctx context.Context, wsID, provider, baseURL, owner, name, token, tokenAccess, creatorID string) (*models.Repo, error) {
	if err := validateRepoInput(provider, baseURL, owner, name); err != nil {
		return nil, err
	}
	if token == "" {
		return nil, org.ErrInvalidf("token must not be empty")
	}
	if err := validateTokenAccess(tokenAccess); err != nil {
		return nil, err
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
		TokenAccess:      tokenAccess,
		StagePermissions: map[string]string{},
		SecretsEncrypted: enc,
		CreatedBy:        &creatorID,
	}
	err = s.pool.QueryRow(ctx, `
		INSERT INTO repo (id, workspace_id, provider, base_url, owner, name, secrets_encrypted, token_access, stage_permissions, created_by)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9::jsonb,$10) RETURNING created_at`,
		r.ID, wsID, provider, baseURL, owner, name, enc, tokenAccess, json.RawMessage("{}"), creatorID).Scan(&r.CreatedAt)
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
		SELECT `+repoColumns+`
		FROM repo WHERE workspace_id = $1 ORDER BY provider, owner, name`, wsID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []models.Repo
	for rows.Next() {
		var r models.Repo
		if err := scanRepo(rows, &r); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// GetRepo loads one repo by ID (scope checks live in the API layer).
func (s *Service) GetRepo(ctx context.Context, id string) (*models.Repo, error) {
	var r models.Repo
	err := scanRepo(s.pool.QueryRow(ctx, `
		SELECT `+repoColumns+`
		FROM repo WHERE id = $1`, id), &r)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, org.ErrNotFoundf("repo not found")
		}
		return nil, err
	}
	return &r, nil
}

// PatchRepo updates base_url and/or rotates the token. Credential values are
// write-only and the API exposes metadata only. Compatibility wrapper for
// PatchRepoWithAccess without credential-policy fields.
func (s *Service) PatchRepo(ctx context.Context, id string, baseURL, token *string) (*models.Repo, error) {
	return s.PatchRepoWithAccess(ctx, id, baseURL, token, nil, nil)
}

// PatchRepoWithAccess applies a partial update to a workspace repo:
//   - baseURL: new base URL (validated against the immutable identity);
//   - token: rotate the workspace credential (non-empty, encrypted);
//   - tokenAccess: new declared credential access (read|read_write);
//   - stagePermissions: nil = unchanged, otherwise an atomic full
//     replacement of the stage matrix, validated at write time (the five
//     stage keys, read|read_write values, fixed stage caps). A rejected
//     patch never touches the stored matrix.
func (s *Service) PatchRepoWithAccess(ctx context.Context, id string, baseURL, token, tokenAccess *string, stagePermissions *map[string]string) (*models.Repo, error) {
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
	newAccess := r.TokenAccess
	if tokenAccess != nil {
		if err := validateTokenAccess(*tokenAccess); err != nil {
			return nil, err
		}
		newAccess = *tokenAccess
	}
	if stagePermissions != nil {
		if err := validateStagePolicy(*stagePermissions); err != nil {
			return nil, err
		}
	}
	if baseURL == nil && token == nil && tokenAccess == nil && stagePermissions == nil {
		return r, nil
	}
	sets := []string{}
	args := []any{id}
	add := func(set string, v any) {
		args = append(args, v)
		sets = append(sets, fmt.Sprintf("%s=$%d", set, len(args)))
	}
	if baseURL != nil {
		add("base_url", newBase)
	}
	if token != nil {
		add("secrets_encrypted", enc)
	}
	if tokenAccess != nil {
		add("token_access", newAccess)
	}
	if stagePermissions != nil {
		policyJSON, err := json.Marshal(*stagePermissions)
		if err != nil {
			return nil, fmt.Errorf("encode stage_permissions: %w", err)
		}
		args = append(args, json.RawMessage(policyJSON))
		sets = append(sets, fmt.Sprintf("stage_permissions=$%d::jsonb", len(args)))
	}
	// UPDATE...RETURNING: a concurrent delete surfaces as ErrNoRows here
	// (mapped to 404 below), never a raw pgx error on a stale read.
	q := `UPDATE repo SET ` + strings.Join(sets, ", ") + ` WHERE id=$1 RETURNING ` + repoColumns
	if err := scanRepo(s.pool.QueryRow(ctx, q, args...), r); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, org.ErrNotFoundf("repo not found")
		}
		return nil, err
	}
	return r, nil
}

// DeleteRepo removes a repo reference. A repo still linked to a project
// cannot be deleted (409): unlink it explicitly first. Project/workspace
// cascades remove the links atomically at the database level (the FK is
// deferred, so cascades still pass at commit).
func (s *Service) DeleteRepo(ctx context.Context, id string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM repo WHERE id = $1`, id)
	if err != nil {
		if isForeignKeyViolation(err) {
			return org.ErrConflictf("repo is still linked to a project; unlink it first")
		}
		return err
	}
	if tag.RowsAffected() == 0 {
		return org.ErrNotFoundf("repo not found")
	}
	return nil
}

// ---------- project repo links (M3 Git credentials) ----------

// LinkProjectRepo links an existing workspace repo to an existing project.
// The project and the repo must live in the same workspace: the INSERT
// checks it atomically with a join (foreign keys cannot express this
// cross-table invariant), so a cross-workspace link can never land even
// under concurrent mutation.
func (s *Service) LinkProjectRepo(ctx context.Context, projectID, repoID string) error {
	if projectID == "" || repoID == "" {
		return org.ErrInvalidf("project_id and repo_id must not be empty")
	}
	tag, err := s.pool.Exec(ctx, `
		INSERT INTO project_repo (project_id, repo_id)
		SELECT p.id, r.id
		FROM project p CROSS JOIN repo r
		WHERE p.id=$1 AND r.id=$2 AND p.workspace_id=r.workspace_id
		ON CONFLICT DO NOTHING`, projectID, repoID)
	if err != nil {
		if isForeignKeyViolation(err) {
			return org.ErrNotFoundf("project or repo not found")
		}
		return err
	}
	if tag.RowsAffected() > 0 {
		return nil
	}
	// Nothing inserted: diagnose for an actionable error. The link may
	// simply already exist (idempotent relink), which is not an error —
	// but a workspace mismatch must never slip through as success.
	var repoExists, projectExists, sameWorkspace, linked bool
	err = s.pool.QueryRow(ctx, `
		SELECT (SELECT count(*) FROM repo WHERE id=$1) > 0,
		       (SELECT count(*) FROM project WHERE id=$2) > 0,
		       (SELECT count(*) FROM project p CROSS JOIN repo r
		        WHERE p.id=$2 AND r.id=$1 AND p.workspace_id=r.workspace_id) > 0,
		       (SELECT count(*) FROM project_repo WHERE project_id=$2 AND repo_id=$1) > 0`,
		repoID, projectID).Scan(&repoExists, &projectExists, &sameWorkspace, &linked)
	if err != nil {
		return err
	}
	if !repoExists {
		return org.ErrNotFoundf("repo not found")
	}
	if !projectExists {
		return org.ErrNotFoundf("project not found")
	}
	if !sameWorkspace {
		// Do not reveal that the foreign repo exists: the refusal is exactly
		// the missing-repo not-found (same kind AND same message).
		return org.ErrNotFoundf("repo not found")
	}
	if linked {
		return nil
	}
	// Same workspace and no link, yet the insert matched nothing: the link
	// was removed between the insert and the diagnosis. Do not claim
	// success — let the caller retry.
	return org.ErrConflictf("could not link repo %s to project %s; retry", repoID, projectID)
}

// UnlinkProjectRepo removes one project↔repo link. Other projects' links
// to the same repo are untouched; resolution through the removed link
// fails closed.
func (s *Service) UnlinkProjectRepo(ctx context.Context, projectID, repoID string) error {
	tag, err := s.pool.Exec(ctx, `
		DELETE FROM project_repo pr
		USING project p, repo r
		WHERE pr.project_id=$1 AND pr.repo_id=$2
		  AND p.id=pr.project_id AND r.id=pr.repo_id
		  AND p.workspace_id=r.workspace_id`, projectID, repoID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return org.ErrNotFoundf("repo is not linked to this project")
	}
	return nil
}

// ListProjectRepoLinks lists the project's repo links with repository and
// credential metadata — never a token or encrypted blob. The join
// re-checks workspace isolation, so a link row that bypassed the domain
// (cross-workspace) is never listed.
func (s *Service) ListProjectRepoLinks(ctx context.Context, projectID string) ([]models.ProjectRepoLink, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT pr.repo_id, r.workspace_id, r.provider, r.base_url, r.owner, r.name,
		       r.token_access, r.stage_permissions,
		       (COALESCE(length(r.secrets_encrypted), 0) > 0),
		       (pr.token_encrypted IS NOT NULL), pr.token_access,
		       r.created_by, r.created_at, pr.created_at
		FROM project_repo pr
		JOIN repo r ON r.id = pr.repo_id
		JOIN project p ON p.id = pr.project_id AND p.workspace_id = r.workspace_id
		WHERE pr.project_id = $1
		ORDER BY r.provider, r.owner, r.name`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []models.ProjectRepoLink{}
	for rows.Next() {
		var (
			l      models.ProjectRepoLink
			policy []byte
		)
		l.ProjectID = projectID
		if err := rows.Scan(&l.RepoID, &l.WorkspaceID, &l.Provider, &l.BaseURL, &l.Owner, &l.Name,
			&l.TokenAccess, &policy, &l.TokenSet, &l.OverrideTokenSet, &l.OverrideTokenAccess,
			&l.CreatedBy, &l.CreatedAt, &l.LinkedAt); err != nil {
			return nil, err
		}
		// A partially populated override is corrupt even if the DB CHECK was
		// bypassed. Never present it as a valid inheritance or override row.
		if l.OverrideTokenSet != (l.OverrideTokenAccess != nil) {
			return nil, fmt.Errorf("project_repo override of repo %s is malformed (blob/access pair)", l.RepoID)
		}
		if l.OverrideTokenAccess != nil {
			if err := validateTokenAccess(*l.OverrideTokenAccess); err != nil {
				return nil, fmt.Errorf("project_repo override of repo %s is malformed: %w", l.RepoID, err)
			}
		}
		permissions, err := scanStagePermissions(policy)
		if err != nil {
			return nil, err
		}
		l.ID = l.RepoID
		l.Source = models.RepoAccessSourceWorkspace
		if l.OverrideTokenSet {
			l.Source = models.RepoAccessSourceProject
		}
		l.StagePermissions = permissions
		out = append(out, l)
	}
	return out, rows.Err()
}

// SetProjectRepoToken creates or replaces the encrypted per-project token
// override on an existing link (PAT pattern: the plaintext travels only
// through the write request). The override declares its own token_access
// and is NOT capped by the workspace credential's declaration — the
// workspace stage policy still applies. Inputs are validated before any
// database access.
func (s *Service) SetProjectRepoToken(ctx context.Context, projectID, repoID, token, tokenAccess string) error {
	if token == "" {
		return org.ErrInvalidf("token must not be empty")
	}
	if err := validateTokenAccess(tokenAccess); err != nil {
		return err
	}
	enc, err := crypto.Encrypt(s.encKey, token)
	if err != nil {
		return fmt.Errorf("encrypt project repo token: %w", err)
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE project_repo pr SET token_encrypted=$3, token_access=$4
		FROM project p, repo r
		WHERE pr.project_id=$1 AND pr.repo_id=$2
		  AND p.id=pr.project_id AND r.id=pr.repo_id
		  AND p.workspace_id=r.workspace_id`, projectID, repoID, enc, tokenAccess)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return org.ErrNotFoundf("repo is not linked to this project")
	}
	return nil
}

// ClearProjectRepoToken removes the project token override, returning the
// link to workspace-token inheritance. Succeeds when the link already
// inherits (idempotent), including after a corrupt override was stored.
func (s *Service) ClearProjectRepoToken(ctx context.Context, projectID, repoID string) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE project_repo pr SET token_encrypted=NULL, token_access=NULL
		FROM project p, repo r
		WHERE pr.project_id=$1 AND pr.repo_id=$2
		  AND p.id=pr.project_id AND r.id=pr.repo_id
		  AND p.workspace_id=r.workspace_id`, projectID, repoID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return org.ErrNotFoundf("repo is not linked to this project")
	}
	return nil
}

// ResolveRepoAccess resolves the git credential for one explicit
// (project, repo, stage, operation) request — never "the first repo of
// the project". Resolution is fail-closed at every step:
//
//   - the link must exist and keep project and repo in the same workspace
//     (re-checked here even for rows inserted behind the domain's back);
//   - the workspace stage matrix must grant the stage (absent = denied)
//     and pass shape validation — one corrupt entry poisons the matrix;
//   - the effective permission is the minimum of the stage matrix entry,
//     the fixed stage cap and the token_access of the SELECTED credential
//     (the project override when present, otherwise the workspace
//     credential). The workspace credential's declaration never caps a
//     project override, which carries its own;
//   - the selected credential must decrypt. A corrupt blob fails closed
//     and is never substituted by the other credential tier nor by the
//     owner's personal user_secret.git.
func (s *Service) ResolveRepoAccess(ctx context.Context, projectID, repoID, stage, operation string) (*models.RepoAccess, error) {
	if _, known := stageMaxAccess(stage); !known {
		return nil, org.ErrInvalidf("unknown stage %q", stage)
	}
	if err := validateRepoOperation(operation); err != nil {
		return nil, err
	}
	var (
		r              models.Repo
		rawPolicy      []byte
		overrideEnc    []byte
		overrideAccess *string
	)
	err := s.pool.QueryRow(ctx, `
		SELECT r.id, r.workspace_id, r.provider, r.base_url, r.owner, r.name,
		       r.token_access, r.stage_permissions, r.secrets_encrypted,
		       pr.token_encrypted, pr.token_access
		FROM repo r
		JOIN project_repo pr ON pr.repo_id = r.id
		JOIN project p ON p.id = pr.project_id AND p.workspace_id = r.workspace_id
		WHERE r.id = $1 AND pr.project_id = $2`, repoID, projectID).
		Scan(&r.ID, &r.WorkspaceID, &r.Provider, &r.BaseURL, &r.Owner, &r.Name,
			&r.TokenAccess, &rawPolicy, &r.SecretsEncrypted, &overrideEnc, &overrideAccess)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			// Missing repo, cross-workspace link row, or missing link: the
			// join above already enforced workspace isolation, so every miss
			// gets the same generic not-found — no extra existence query and
			// no hint about which of the three it was.
			return nil, org.ErrNotFoundf("repo not found")
		}
		return nil, err
	}
	// scanStagePermissions decodes AND shape-validates the matrix; one
	// corrupt entry fails closed instead of yielding a half-trusted policy.
	policy, err := scanStagePermissions(rawPolicy)
	if err != nil {
		return nil, fmt.Errorf("repo %s stage_permissions is malformed: %w", repoID, err)
	}
	stagePermission, granted := policy[stage]
	if !granted {
		return nil, org.ErrForbiddenf("stage %q is not permitted for this project", stage)
	}
	maxAccess, _ := stageMaxAccess(stage) // stage validated above
	// The database CHECK normally makes these two values a pair. Re-check
	// both directions so a bypassed/corrupt row can never silently fall back
	// to the workspace credential (blob NULL with access set is just as bad
	// as blob set with access NULL).
	if (overrideEnc == nil) != (overrideAccess == nil) {
		return nil, fmt.Errorf("project_repo override of repo %s is malformed (blob/access pair)", repoID)
	}
	if err := validateTokenAccess(r.TokenAccess); err != nil {
		return nil, fmt.Errorf("repo %s workspace credential access declaration is invalid: %w", repoID, err)
	}
	credentialAccess := r.TokenAccess
	source := models.RepoAccessSourceWorkspace
	secret := r.SecretsEncrypted
	if overrideEnc != nil {
		// Project override: its own declaration, not capped by the
		// workspace credential's token_access.
		credentialAccess = *overrideAccess
		source = models.RepoAccessSourceProject
		secret = overrideEnc
	}
	if err := validateTokenAccess(credentialAccess); err != nil {
		return nil, fmt.Errorf("repo %s credential access declaration is invalid: %w", repoID, err)
	}
	permission := minTokenAccess(minTokenAccess(stagePermission, maxAccess), credentialAccess)
	if !tokenAccessCovers(permission, operation) {
		return nil, org.ErrForbiddenf("operation %q exceeds the resolved %q permission for stage %q", operation, permission, stage)
	}
	// Decrypt only after the operation has been authorized. There is still
	// no fallback to the other tier or to the owner's personal secret.
	token, err := crypto.Decrypt(s.encKey, secret)
	if err != nil {
		return nil, fmt.Errorf("decrypt %s repo credential: %w", source, err)
	}
	return &models.RepoAccess{
		RepoID:     repoID,
		ProjectID:  projectID,
		Stage:      stage,
		Source:     source,
		Permission: permission,
		Provider:   r.Provider,
		BaseURL:    r.BaseURL,
		Owner:      r.Owner,
		Name:       r.Name,
		Token:      token,
	}, nil
}
