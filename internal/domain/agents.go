package domain

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
)

// AgentScope is where an agent lives: a workspace OR a personal owner.
type AgentScope struct {
	WorkspaceID string // set for workspace agents
	OwnerUserID string // set for personal agents
}

// ---------- agents ----------

// CreateAgent creates a workspace or personal agent.
func (s *Service) CreateAgent(ctx context.Context, sc AgentScope, name, model, description, systemPrompt string, toolConfig any, creatorID string) (*models.Agent, error) {
	if sc.WorkspaceID != "" && sc.OwnerUserID != "" {
		return nil, org.ErrInvalidf("an agent is either workspace-level or personal")
	}
	if sc.WorkspaceID == "" && sc.OwnerUserID == "" {
		return nil, org.ErrNoContextf("agent needs a workspace or an owner")
	}
	if name == "" {
		return nil, org.ErrInvalidf("agent name must not be empty")
	}
	if model == "" {
		return nil, org.ErrInvalidf("agent model must not be empty")
	}
	cfg := toolConfig
	if cfg == nil {
		cfg = map[string]any{}
	}
	a := &models.Agent{
		ID:           models.NewAgentID(),
		Name:         name,
		Description:  description,
		Model:        model,
		SystemPrompt: systemPrompt,
		ToolConfig:   cfg,
		CreatedBy:    &creatorID,
	}
	var wsID, ownerID *string
	if sc.WorkspaceID != "" {
		wsID = &sc.WorkspaceID
	}
	if sc.OwnerUserID != "" {
		ownerID = &sc.OwnerUserID
	}
	err := s.pool.QueryRow(ctx, `
		INSERT INTO agent (id, workspace_id, name, description, model, system_prompt, tool_config, owner_user_id, created_by)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)
		RETURNING created_at`,
		a.ID, wsID, a.Name, a.Description, a.Model, a.SystemPrompt, cfg, ownerID, creatorID).
		Scan(&a.CreatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, org.ErrNotFoundf("agent not found")
		}
		return nil, fmt.Errorf("create agent: %w", err)
	}
	a.WorkspaceID, a.OwnerUserID = wsID, ownerID
	return a, nil
}

// GetAgent loads an agent by ID.
func (s *Service) GetAgent(ctx context.Context, id string) (*models.Agent, error) {
	var a models.Agent
	err := s.pool.QueryRow(ctx, `
		SELECT id, workspace_id, name, description, model, system_prompt, tool_config,
		       owner_user_id, created_by, created_at
		FROM agent WHERE id=$1`, id).
		Scan(&a.ID, &a.WorkspaceID, &a.Name, &a.Description, &a.Model, &a.SystemPrompt,
			&a.ToolConfig, &a.OwnerUserID, &a.CreatedBy, &a.CreatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, org.ErrNotFoundf("agent not found")
		}
		return nil, err
	}
	return &a, nil
}

// checkAgentUsable verifies the agent can be referenced by actorID within
// wsID: it must exist, belong to that workspace, and if personal, be owned
// by the actor. Every failure maps to the same generic 404 so the check
// cannot be used to probe agent existence, scope, or ownership.
func (s *Service) checkAgentUsable(ctx context.Context, actorID, wsID, agentID string) error {
	a, err := s.GetAgent(ctx, agentID)
	if err != nil {
		if org.IsNotFound(err) {
			return org.ErrNotFoundf("agent not found")
		}
		return err
	}
	if a.OwnerUserID != nil {
		if *a.OwnerUserID != actorID {
			return org.ErrNotFoundf("agent not found")
		}
		return nil
	}
	if a.WorkspaceID == nil || *a.WorkspaceID != wsID {
		return org.ErrNotFoundf("agent not found")
	}
	return nil
}

// ListAgentsForUser lists the user's personal agents.
func (s *Service) ListAgentsForUser(ctx context.Context, userID string) ([]models.Agent, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, workspace_id, name, description, model, system_prompt, tool_config,
		       owner_user_id, created_by, created_at
		FROM agent WHERE owner_user_id=$1 ORDER BY created_at`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []models.Agent{}
	for rows.Next() {
		var a models.Agent
		if err := rows.Scan(&a.ID, &a.WorkspaceID, &a.Name, &a.Description, &a.Model,
			&a.SystemPrompt, &a.ToolConfig, &a.OwnerUserID, &a.CreatedBy, &a.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// ListAgentsForWorkspace lists the workspace's agents.
func (s *Service) ListAgentsForWorkspace(ctx context.Context, wsID string) ([]models.Agent, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, workspace_id, name, description, model, system_prompt, tool_config,
		       owner_user_id, created_by, created_at
		FROM agent WHERE workspace_id=$1 ORDER BY created_at`, wsID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []models.Agent{}
	for rows.Next() {
		var a models.Agent
		if err := rows.Scan(&a.ID, &a.WorkspaceID, &a.Name, &a.Description, &a.Model,
			&a.SystemPrompt, &a.ToolConfig, &a.OwnerUserID, &a.CreatedBy, &a.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// PatchAgentFields are the updatable agent fields.
type PatchAgent struct {
	Name         *string
	Description  *string
	Model        *string
	SystemPrompt *string
	ToolConfig   any // nil = unchanged
}

// PatchAgent updates agent fields (owner or ws admin — handler).
func (s *Service) PatchAgent(ctx context.Context, id string, f PatchAgent) (*models.Agent, error) {
	if f.Name != nil && *f.Name == "" {
		return nil, org.ErrInvalidf("agent name must not be empty")
	}
	if f.Model != nil && *f.Model == "" {
		return nil, org.ErrInvalidf("agent model must not be empty")
	}
	sets, args := []string{}, []any{}
	add := func(col string, v any) {
		args = append(args, v)
		sets = append(sets, fmt.Sprintf("%s=$%d", col, len(args)))
	}
	if f.Name != nil {
		add("name", *f.Name)
	}
	if f.Description != nil {
		add("description", *f.Description)
	}
	if f.Model != nil {
		add("model", *f.Model)
	}
	if f.SystemPrompt != nil {
		add("system_prompt", *f.SystemPrompt)
	}
	if f.ToolConfig != nil {
		add("tool_config", f.ToolConfig)
	}
	if len(sets) == 0 {
		return s.GetAgent(ctx, id)
	}
	args = append(args, id)
	var a models.Agent
	err := s.pool.QueryRow(ctx,
		`UPDATE agent SET `+joinSets(sets)+` WHERE id=$`+itoa(len(args))+
			` RETURNING id, workspace_id, name, description, model, system_prompt, tool_config,
			           owner_user_id, created_by, created_at`, args...).
		Scan(&a.ID, &a.WorkspaceID, &a.Name, &a.Description, &a.Model, &a.SystemPrompt,
			&a.ToolConfig, &a.OwnerUserID, &a.CreatedBy, &a.CreatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, org.ErrNotFoundf("agent not found")
		}
		return nil, err
	}
	return &a, nil
}

// DeleteAgent removes an agent (owner or ws admin — handler).
func (s *Service) DeleteAgent(ctx context.Context, id string) error {
	// policy.agent_id and routine.agent_id are RESTRICT FKs; surface the
	// conflict as a 409 with a clear message instead of a raw pg error.
	var inUse bool
	err := s.pool.QueryRow(ctx, `
		SELECT EXISTS(SELECT 1 FROM policy WHERE agent_id=$1)
		    OR EXISTS(SELECT 1 FROM routine WHERE agent_id=$1)`, id).Scan(&inUse)
	if err != nil {
		return err
	}
	if inUse {
		return org.ErrConflictf("agent is referenced by policies or routines")
	}
	tag, err := s.pool.Exec(ctx, `DELETE FROM agent WHERE id=$1`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return org.ErrNotFoundf("agent not found")
	}
	return nil
}

// ---------- skills ----------

// CreateSkill creates a workspace or personal skill.
func (s *Service) CreateSkill(ctx context.Context, sc AgentScope, slug, name, description, bodyMD string, creatorID string) (*models.Skill, error) {
	if !slugRE.MatchString(slug) {
		return nil, org.ErrInvalidf("invalid skill slug %q (^[a-z][a-z0-9-]{1,39}$)", slug)
	}
	if name == "" {
		return nil, org.ErrInvalidf("skill name must not be empty")
	}
	sk := &models.Skill{
		ID:          models.NewSkillID(),
		Slug:        slug,
		Name:        name,
		Description: description,
		BodyMD:      bodyMD,
		CreatedBy:   &creatorID,
	}
	var wsID, ownerID *string
	if sc.WorkspaceID != "" {
		wsID = &sc.WorkspaceID
	}
	if sc.OwnerUserID != "" {
		ownerID = &sc.OwnerUserID
	}
	err := s.pool.QueryRow(ctx, `
		INSERT INTO skill (id, workspace_id, slug, name, description, body_md, owner_user_id, created_by)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
		RETURNING created_at`,
		sk.ID, wsID, sk.Slug, sk.Name, sk.Description, sk.BodyMD, ownerID, creatorID).
		Scan(&sk.CreatedAt)
	if err != nil {
		if isUniqueViolation(err) {
			return nil, org.ErrConflictf("skill slug %q already taken", slug)
		}
		return nil, fmt.Errorf("create skill: %w", err)
	}
	sk.WorkspaceID, sk.OwnerUserID = wsID, ownerID
	return sk, nil
}

// GetSkill loads a skill by ID.
func (s *Service) GetSkill(ctx context.Context, id string) (*models.Skill, error) {
	var sk models.Skill
	err := s.pool.QueryRow(ctx, `
		SELECT id, workspace_id, slug, name, description, body_md, owner_user_id,
		       archived_at, created_by, created_at
		FROM skill WHERE id=$1`, id).
		Scan(&sk.ID, &sk.WorkspaceID, &sk.Slug, &sk.Name, &sk.Description, &sk.BodyMD,
			&sk.OwnerUserID, &sk.ArchivedAt, &sk.CreatedBy, &sk.CreatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, org.ErrNotFoundf("skill not found")
		}
		return nil, err
	}
	return &sk, nil
}

// ListSkillsForUser lists the user's personal skills (active only).
func (s *Service) ListSkillsForUser(ctx context.Context, userID string) ([]models.Skill, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, workspace_id, slug, name, description, body_md, owner_user_id,
		       archived_at, created_by, created_at
		FROM skill WHERE owner_user_id=$1 AND archived_at IS NULL ORDER BY created_at`, userID)
	if err != nil {
		return nil, err
	}
	return scanSkills(rows)
}

// ListSkillsForWorkspace lists the workspace's skills (active only).
func (s *Service) ListSkillsForWorkspace(ctx context.Context, wsID string) ([]models.Skill, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, workspace_id, slug, name, description, body_md, owner_user_id,
		       archived_at, created_by, created_at
		FROM skill WHERE workspace_id=$1 AND archived_at IS NULL ORDER BY created_at`, wsID)
	if err != nil {
		return nil, err
	}
	return scanSkills(rows)
}

func scanSkills(rows pgx.Rows) ([]models.Skill, error) {
	defer rows.Close()
	out := []models.Skill{}
	for rows.Next() {
		var sk models.Skill
		if err := rows.Scan(&sk.ID, &sk.WorkspaceID, &sk.Slug, &sk.Name, &sk.Description,
			&sk.BodyMD, &sk.OwnerUserID, &sk.ArchivedAt, &sk.CreatedBy, &sk.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, sk)
	}
	return out, rows.Err()
}

// PatchSkillFields are the updatable skill fields.
type PatchSkill struct {
	Name        *string
	Description *string
	BodyMD      *string
}

// PatchSkill updates skill fields (owner or ws admin — handler).
func (s *Service) PatchSkill(ctx context.Context, id string, f PatchSkill) (*models.Skill, error) {
	if f.Name != nil && *f.Name == "" {
		return nil, org.ErrInvalidf("skill name must not be empty")
	}
	sets, args := []string{}, []any{}
	add := func(col string, v any) {
		args = append(args, v)
		sets = append(sets, fmt.Sprintf("%s=$%d", col, len(args)))
	}
	if f.Name != nil {
		add("name", *f.Name)
	}
	if f.Description != nil {
		add("description", *f.Description)
	}
	if f.BodyMD != nil {
		add("body_md", *f.BodyMD)
	}
	if len(sets) == 0 {
		return s.GetSkill(ctx, id)
	}
	args = append(args, id)
	var sk models.Skill
	err := s.pool.QueryRow(ctx,
		`UPDATE skill SET `+joinSets(sets)+` WHERE id=$`+itoa(len(args))+
			` RETURNING id, workspace_id, slug, name, description, body_md, owner_user_id,
			           archived_at, created_by, created_at`, args...).
		Scan(&sk.ID, &sk.WorkspaceID, &sk.Slug, &sk.Name, &sk.Description, &sk.BodyMD,
			&sk.OwnerUserID, &sk.ArchivedAt, &sk.CreatedBy, &sk.CreatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, org.ErrNotFoundf("skill not found")
		}
		return nil, err
	}
	return &sk, nil
}

// ArchiveSkill soft-deletes a skill (owner or ws admin — handler).
func (s *Service) ArchiveSkill(ctx context.Context, id string) error {
	tag, err := s.pool.Exec(ctx, `UPDATE skill SET archived_at=now() WHERE id=$1 AND archived_at IS NULL`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return org.ErrNotFoundf("skill not found")
	}
	return nil
}

// DeleteSkill removes a skill (owner or ws admin — handler).
func (s *Service) DeleteSkill(ctx context.Context, id string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM skill WHERE id=$1`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return org.ErrNotFoundf("skill not found")
	}
	return nil
}

// ---------- agent <-> skill links ----------

// canAttachSkill reports whether a skill may be attached to an agent:
// same workspace, or both personal to the same owner.
func canAttachSkill(a *models.Agent, sk *models.Skill) bool {
	if a.WorkspaceID != nil && sk.WorkspaceID != nil {
		return *a.WorkspaceID == *sk.WorkspaceID
	}
	if a.WorkspaceID == nil && sk.WorkspaceID == nil {
		return a.OwnerUserID != nil && sk.OwnerUserID != nil &&
			*a.OwnerUserID == *sk.OwnerUserID
	}
	return false
}

// AttachSkill links a skill to an agent.
func (s *Service) AttachSkill(ctx context.Context, agentID, skillID string) error {
	a, err := s.GetAgent(ctx, agentID)
	if err != nil {
		return err
	}
	sk, err := s.GetSkill(ctx, skillID)
	if err != nil {
		return err
	}
	if !canAttachSkill(a, sk) {
		return org.ErrInvalidf("skill is not usable by this agent")
	}
	_, err = s.pool.Exec(ctx, `
		INSERT INTO agent_skill (agent_id, skill_id) VALUES ($1,$2)
		ON CONFLICT (agent_id, skill_id) DO NOTHING`, agentID, skillID)
	return err
}

// DetachSkill unlinks a skill from an agent.
func (s *Service) DetachSkill(ctx context.Context, agentID, skillID string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM agent_skill WHERE agent_id=$1 AND skill_id=$2`, agentID, skillID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return org.ErrNotFoundf("skill not attached to this agent")
	}
	return nil
}

// ListAgentSkills lists the skills attached to an agent.
func (s *Service) ListAgentSkills(ctx context.Context, agentID string) ([]models.Skill, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT sk.id, sk.workspace_id, sk.slug, sk.name, sk.description, sk.body_md,
		       sk.owner_user_id, sk.archived_at, sk.created_by, sk.created_at
		FROM skill sk JOIN agent_skill a ON a.skill_id = sk.id
		WHERE a.agent_id=$1 ORDER BY sk.created_at`, agentID)
	if err != nil {
		return nil, err
	}
	return scanSkills(rows)
}
