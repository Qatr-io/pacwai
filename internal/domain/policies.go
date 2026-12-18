package domain

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
)

// ---------- policy definitions ----------

// CreatePolicyDef creates a policy definition (workspace- or instance-level).
func (s *Service) CreatePolicyDef(ctx context.Context, wsID, name, slug string, isDefault bool, creatorID string) (*models.PolicyDefinition, error) {
	if !slugRE.MatchString(slug) {
		return nil, org.ErrInvalidf("invalid policy definition slug %q (^[a-z][a-z0-9-]{1,39}$)", slug)
	}
	if name == "" {
		return nil, org.ErrInvalidf("name must not be empty")
	}
	d := &models.PolicyDefinition{
		ID:        models.NewPolicyDefID(),
		Name:      name,
		Slug:      slug,
		IsDefault: isDefault,
		CreatedBy: &creatorID,
	}
	var wsPtr *string
	if wsID != "" {
		wsPtr = &wsID
	}
	// Electing a default demotes the previous default in the same scope.
	// Both statements run in one transaction so the partial unique index
	// (ux_policy_def_default*) is never violated between the two.
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }() // no-op after commit
	if isDefault {
		if _, err := tx.Exec(ctx, `
			UPDATE policy_definition SET is_default=false
			WHERE workspace_id IS NOT DISTINCT FROM $1 AND is_default`,
			wsPtr); err != nil {
			return nil, err
		}
	}
	err = tx.QueryRow(ctx, `
		INSERT INTO policy_definition (id, workspace_id, name, slug, is_default, created_by)
		VALUES ($1,$2,$3,$4,$5,$6) RETURNING created_at`,
		d.ID, wsPtr, d.Name, d.Slug, isDefault, creatorID).Scan(&d.CreatedAt)
	if err != nil {
		if isUniqueViolation(err) {
			return nil, org.ErrConflictf("policy definition slug %q already taken", slug)
		}
		return nil, fmt.Errorf("create policy definition: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	d.WorkspaceID = wsPtr
	return d, nil
}

// ListPolicyDefs lists definitions in a scope: wsID set = that workspace's
// definitions; wsID empty = instance-level definitions.
func (s *Service) ListPolicyDefs(ctx context.Context, wsID string) ([]models.PolicyDefinition, error) {
	q := `
		SELECT id, workspace_id, name, slug, is_default, created_by, created_at
		FROM policy_definition WHERE workspace_id IS NOT DISTINCT FROM $1 ORDER BY created_at`
	rows, err := s.pool.Query(ctx, q, wsPtrOrNull(wsID))
	if err != nil {
		return nil, err
	}
	return scanPolicyDefs(rows)
}

func scanPolicyDefs(rows pgx.Rows) ([]models.PolicyDefinition, error) {
	defer rows.Close()
	out := []models.PolicyDefinition{}
	for rows.Next() {
		var d models.PolicyDefinition
		if err := rows.Scan(&d.ID, &d.WorkspaceID, &d.Name, &d.Slug, &d.IsDefault, &d.CreatedBy, &d.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// GetPolicyDef loads a definition by ID.
func (s *Service) GetPolicyDef(ctx context.Context, id string) (*models.PolicyDefinition, error) {
	var d models.PolicyDefinition
	err := s.pool.QueryRow(ctx, `
		SELECT id, workspace_id, name, slug, is_default, created_by, created_at
		FROM policy_definition WHERE id=$1`, id).
		Scan(&d.ID, &d.WorkspaceID, &d.Name, &d.Slug, &d.IsDefault, &d.CreatedBy, &d.CreatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, org.ErrNotFoundf("policy definition not found")
		}
		return nil, err
	}
	return &d, nil
}

// PatchPolicyDef updates a definition's name and/or default flag.
func (s *Service) PatchPolicyDef(ctx context.Context, id string, name *string, isDefault *bool) (*models.PolicyDefinition, error) {
	if name != nil && *name == "" {
		return nil, org.ErrInvalidf("name must not be empty")
	}
	sets, args := []string{}, []any{}
	add := func(col string, v any) {
		args = append(args, v)
		sets = append(sets, fmt.Sprintf("%s=$%d", col, len(args)))
	}
	if name != nil {
		add("name", *name)
	}
	if isDefault != nil {
		add("is_default", *isDefault)
	}
	if len(sets) == 0 {
		return s.GetPolicyDef(ctx, id)
	}
	args = append(args, id)
	upd := `UPDATE policy_definition SET ` + joinSets(sets) + ` WHERE id=$` + itoa(len(args)) +
		` RETURNING id, workspace_id, name, slug, is_default, created_by, created_at`
	var d models.PolicyDefinition
	if isDefault != nil && *isDefault {
		// The partial unique index only allows one default per scope, so the
		// current default must be demoted before promoting (one transaction).
		cur, err := s.GetPolicyDef(ctx, id)
		if err != nil {
			return nil, err
		}
		tx, err := s.pool.Begin(ctx)
		if err != nil {
			return nil, err
		}
		defer func() { _ = tx.Rollback(ctx) }() // no-op after commit
		if _, err := tx.Exec(ctx, `
			UPDATE policy_definition SET is_default=false
			WHERE workspace_id IS NOT DISTINCT FROM $1 AND id <> $2 AND is_default`,
			cur.WorkspaceID, id); err != nil {
			return nil, err
		}
		err = tx.QueryRow(ctx, upd, args...).
			Scan(&d.ID, &d.WorkspaceID, &d.Name, &d.Slug, &d.IsDefault, &d.CreatedBy, &d.CreatedAt)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, org.ErrNotFoundf("policy definition not found")
			}
			return nil, err
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}
		return &d, nil
	}
	err := s.pool.QueryRow(ctx, upd, args...).
		Scan(&d.ID, &d.WorkspaceID, &d.Name, &d.Slug, &d.IsDefault, &d.CreatedBy, &d.CreatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, org.ErrNotFoundf("policy definition not found")
		}
		return nil, err
	}
	return &d, nil
}

// DeletePolicyDef removes a definition (cascades to its stage rules).
func (s *Service) DeletePolicyDef(ctx context.Context, id string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	tag, err := tx.Exec(ctx, `DELETE FROM policy_definition WHERE id=$1`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return org.ErrNotFoundf("policy definition not found")
	}
	// Clear any workspace pointer to the definition so settings never dangle
	// (policy rows cascade with the definition).
	if _, err := tx.Exec(ctx, `
		UPDATE workspace SET settings = settings - 'default_policy_definition_id'
		WHERE settings->>'default_policy_definition_id' = $1`, id); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ---------- stage rules ----------

// StageRulePatch carries the updatable rule fields (nil = keep current).
type StageRulePatch struct {
	AgentID           *string `json:"agent_id"`
	Enabled           *bool   `json:"enabled"`
	RequiresApproval  *bool   `json:"requires_approval"`
	MinApprovers      *int    `json:"min_approvers"`
	MinApproverRole   *string `json:"min_approver_role"`
	AllowAutoApprove  *bool   `json:"allow_auto_approve"`
	AllowSelfApproval *bool   `json:"allow_self_approval"`
	MaxAttempts       *int    `json:"max_attempts"`
	TimeoutMinutes    *int    `json:"timeout_minutes"`
}

func validateStageRule(stage string, f StageRulePatch) error {
	if !validStage(stage) {
		return org.ErrInvalidf("invalid stage %q (ideate|plan|execute|review|merge)", stage)
	}
	if f.MinApproverRole != nil && *f.MinApproverRole != models.ProjRoleMaintainer && *f.MinApproverRole != models.ProjRoleDeveloper {
		return org.ErrInvalidf("invalid min_approver_role %q (maintainer|developer)", *f.MinApproverRole)
	}
	if f.MinApprovers != nil && (*f.MinApprovers < 1 || *f.MinApprovers > 5) {
		return org.ErrInvalidf("min_approvers must be between 1 and 5")
	}
	if f.MaxAttempts != nil && (*f.MaxAttempts < 1 || *f.MaxAttempts > 10) {
		return org.ErrInvalidf("max_attempts must be between 1 and 10")
	}
	if f.TimeoutMinutes != nil && (*f.TimeoutMinutes < 1 || *f.TimeoutMinutes > 1440) {
		return org.ErrInvalidf("timeout_minutes must be between 1 and 1440")
	}
	if f.Enabled != nil && !*f.Enabled && (stage == models.StageExecute || stage == models.StageMerge) {
		return org.ErrInvalidf("the %s stage cannot be disabled", stage)
	}
	return nil
}

func validStage(stage string) bool {
	for _, st := range models.Stages {
		if st == stage {
			return true
		}
	}
	return false
}

// UpsertStageRule upserts the stage rule of a definition (bundle level,
// projectID nil) or a project override (projectID set). actorID scopes
// personal-agent checks.
func (s *Service) UpsertStageRule(ctx context.Context, defID string, projectID *string, stage string, f StageRulePatch, actorID string) (*models.Policy, error) {
	if err := validateStageRule(stage, f); err != nil {
		return nil, err
	}
	d, err := s.GetPolicyDef(ctx, defID)
	if err != nil {
		return nil, err
	}
	// A project override must target the definition's workspace (instance
	// definitions apply to every workspace).
	wsID := ""
	if projectID != nil {
		var pWSID string
		err := s.pool.QueryRow(ctx, `SELECT workspace_id FROM project WHERE id=$1`, *projectID).Scan(&pWSID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, org.ErrNotFoundf("project not found")
			}
			return nil, err
		}
		if d.WorkspaceID != nil && pWSID != *d.WorkspaceID {
			return nil, org.ErrNotFoundf("project not found")
		}
		wsID = pWSID
	} else if d.WorkspaceID != nil {
		wsID = *d.WorkspaceID
	}
	if f.AgentID != nil {
		if *f.AgentID == "" {
			return nil, org.ErrInvalidf("agent_id must not be empty")
		}
		if wsID == "" {
			// Instance definition at bundle level: agents are scoped to a
			// workspace, so no agent can be bound here. Generic 404 keeps
			// the reason unprobeable.
			return nil, org.ErrNotFoundf("agent not found")
		}
		if err := s.checkAgentUsable(ctx, actorID, wsID, *f.AgentID); err != nil {
			return nil, err
		}
	}
	sets := []string{"agent_id=COALESCE(EXCLUDED.agent_id, policy.agent_id)",
		"enabled=COALESCE(EXCLUDED.enabled, policy.enabled)",
		"requires_approval=COALESCE(EXCLUDED.requires_approval, policy.requires_approval)",
		"min_approvers=COALESCE(EXCLUDED.min_approvers, policy.min_approvers)",
		"min_approver_role=COALESCE(EXCLUDED.min_approver_role, policy.min_approver_role)",
		"allow_auto_approve=COALESCE(EXCLUDED.allow_auto_approve, policy.allow_auto_approve)",
		"allow_self_approval=COALESCE(EXCLUDED.allow_self_approval, policy.allow_self_approval)",
		"max_attempts=COALESCE(EXCLUDED.max_attempts, policy.max_attempts)",
		"timeout_minutes=COALESCE(EXCLUDED.timeout_minutes, policy.timeout_minutes)"}
	var p models.Policy
	err = s.pool.QueryRow(ctx, `
		INSERT INTO policy (id, policy_definition_id, project_id, stage,
			agent_id, enabled, requires_approval, min_approvers, min_approver_role,
			allow_auto_approve, allow_self_approval, max_attempts, timeout_minutes)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)
		ON CONFLICT (project_id, policy_definition_id, stage)
		DO UPDATE SET `+joinSets(sets)+`
		RETURNING id, policy_definition_id, project_id, stage,
			agent_id, enabled, requires_approval, min_approvers, min_approver_role,
			allow_auto_approve, allow_self_approval, max_attempts, timeout_minutes`,
		models.NewPolicyID(), defID, projectID, stage,
		f.AgentID, f.Enabled, f.RequiresApproval, f.MinApprovers, f.MinApproverRole,
		f.AllowAutoApprove, f.AllowSelfApproval, f.MaxAttempts, f.TimeoutMinutes).
		Scan(&p.ID, &p.PolicyDefinitionID, &p.ProjectID, &p.Stage, &p.AgentID, &p.Enabled,
			&p.RequiresApproval, &p.MinApprovers, &p.MinApproverRole, &p.AllowAutoApprove,
			&p.AllowSelfApproval, &p.MaxAttempts, &p.TimeoutMinutes)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, org.ErrNotFoundf("stage rule not found")
		}
		return nil, fmt.Errorf("upsert stage rule: %w", err)
	}
	return &p, nil
}

// DeleteStageRule removes a stage rule (bundle or project override).
func (s *Service) DeleteStageRule(ctx context.Context, defID string, projectID *string, stage string) error {
	if !validStage(stage) {
		return org.ErrInvalidf("invalid stage %q", stage)
	}
	tag, err := s.pool.Exec(ctx, `
		DELETE FROM policy WHERE policy_definition_id=$1 AND project_id IS NOT DISTINCT FROM $2 AND stage=$3`,
		defID, projectID, stage)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return org.ErrNotFoundf("stage rule not found")
	}
	return nil
}

// BundleStage is one of the five stages of a definition with its bundle rule
// (nil when the stage has no rule).
type BundleStage struct {
	Stage string         `json:"stage"`
	Rule  *models.Policy `json:"rule"`
}

// ListBundleStages returns the definition's bundle rule for each of the five
// stages (nil rule when the stage has no rule).
func (s *Service) ListBundleStages(ctx context.Context, defID string) ([]BundleStage, error) {
	if _, err := s.GetPolicyDef(ctx, defID); err != nil {
		return nil, err
	}
	out := make([]BundleStage, 0, len(models.Stages))
	for _, stage := range models.Stages {
		var (
			p   models.Policy
			err = s.pool.QueryRow(ctx, `
				SELECT id, policy_definition_id, project_id, stage,
					agent_id, enabled, requires_approval, min_approvers, min_approver_role,
					allow_auto_approve, allow_self_approval, max_attempts, timeout_minutes
				FROM policy WHERE policy_definition_id=$1 AND project_id IS NULL AND stage=$2`,
				defID, stage).
				Scan(&p.ID, &p.PolicyDefinitionID, &p.ProjectID, &p.Stage, &p.AgentID, &p.Enabled,
					&p.RequiresApproval, &p.MinApprovers, &p.MinApproverRole, &p.AllowAutoApprove,
					&p.AllowSelfApproval, &p.MaxAttempts, &p.TimeoutMinutes)
		)
		if errors.Is(err, pgx.ErrNoRows) {
			out = append(out, BundleStage{Stage: stage})
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, BundleStage{Stage: stage, Rule: &p})
	}
	return out, nil
}

// ---------- resolution ----------

// ResolvedStage is a stage's effective rule for a project: the definition's
// bundle rule overlaid with the project's override (if any).
type ResolvedStage struct {
	Stage     string        `json:"stage"`
	Rule      models.Policy `json:"rule"`
	Inherited bool          `json:"inherited"` // true when no project override exists
}

// ResolveStages returns the five effective stage rules of a definition for
// a project (projectID nil = bundle level only). The effective rule is the
// bundle rule overlaid with the project's override (non-nil fields win).
func (s *Service) ResolveStages(ctx context.Context, defID string, projectID *string) ([]ResolvedStage, error) {
	if _, err := s.GetPolicyDef(ctx, defID); err != nil {
		return nil, err
	}
	overlay := func(dst, src models.Policy) models.Policy {
		if src.AgentID != nil {
			dst.AgentID = src.AgentID
		}
		if src.Enabled != nil {
			dst.Enabled = src.Enabled
		}
		if src.RequiresApproval != nil {
			dst.RequiresApproval = src.RequiresApproval
		}
		if src.MinApprovers != nil {
			dst.MinApprovers = src.MinApprovers
		}
		if src.MinApproverRole != nil {
			dst.MinApproverRole = src.MinApproverRole
		}
		if src.AllowAutoApprove != nil {
			dst.AllowAutoApprove = src.AllowAutoApprove
		}
		if src.AllowSelfApproval != nil {
			dst.AllowSelfApproval = src.AllowSelfApproval
		}
		if src.MaxAttempts != nil {
			dst.MaxAttempts = src.MaxAttempts
		}
		if src.TimeoutMinutes != nil {
			dst.TimeoutMinutes = src.TimeoutMinutes
		}
		return dst
	}
	load := func(pid *string) (map[string]models.Policy, error) {
		rows, err := s.pool.Query(ctx, `
			SELECT stage, agent_id, enabled, requires_approval, min_approvers, min_approver_role,
			       allow_auto_approve, allow_self_approval, max_attempts, timeout_minutes
			FROM policy WHERE policy_definition_id=$1 AND project_id IS NOT DISTINCT FROM $2`,
			defID, pid)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := map[string]models.Policy{}
		for rows.Next() {
			var p models.Policy
			if err := rows.Scan(&p.Stage, &p.AgentID, &p.Enabled, &p.RequiresApproval,
				&p.MinApprovers, &p.MinApproverRole, &p.AllowAutoApprove,
				&p.AllowSelfApproval, &p.MaxAttempts, &p.TimeoutMinutes); err != nil {
				return nil, err
			}
			p.PolicyDefinitionID = defID
			if pid != nil {
				p.ProjectID = pid
			}
			out[p.Stage] = p
		}
		return out, rows.Err()
	}
	bundle, err := load(nil)
	if err != nil {
		return nil, err
	}
	overrides := map[string]models.Policy{}
	if projectID != nil {
		overrides, err = load(projectID)
		if err != nil {
			return nil, err
		}
	}
	out := make([]ResolvedStage, 0, len(models.Stages))
	for _, st := range models.Stages {
		rule := models.Policy{Stage: st, PolicyDefinitionID: defID}
		if b, ok := bundle[st]; ok {
			rule = b
		}
		overridden := false
		if o, ok := overrides[st]; ok {
			rule = overlay(rule, o)
			rule.ProjectID = projectID
			overridden = true
		}
		out = append(out, ResolvedStage{
			Stage:     st,
			Rule:      rule,
			Inherited: projectID != nil && !overridden,
		})
	}
	return out, nil
}

func wsPtrOrNull(wsID string) *string {
	if wsID == "" {
		return nil
	}
	return &wsID
}
