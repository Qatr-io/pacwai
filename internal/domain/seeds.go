package domain

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5"

	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
)

// ---------- seeds ----------

// LoadSeedForProject loads a seed and enforces it belongs to the project
// (404 otherwise, so cross-project IDs do not leak).
func (s *Service) LoadSeedForProject(ctx context.Context, seedID, projectID string) (*models.Seed, error) {
	var d models.Seed
	err := s.pool.QueryRow(ctx, `
		SELECT id, project_id, title, body_md, specification, current_stage,
		       status, blocked_reason, policy_definition_id, started_by,
		       created_by, created_at, updated_at
		FROM seed WHERE id=$1 AND project_id=$2`, seedID, projectID).
		Scan(&d.ID, &d.ProjectID, &d.Title, &d.BodyMD, &d.Specification, &d.CurrentStage,
			&d.Status, &d.BlockedReason, &d.PolicyDefinitionID, &d.StartedBy,
			&d.CreatedBy, &d.CreatedAt, &d.UpdatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, org.ErrNotFoundf("seed not found")
		}
		return nil, err
	}
	return &d, nil
}

// seedPolicyResolveError maps a failed definition resolution to the client
// error. A definition the caller named explicitly that cannot be used is a
// 404 (they asked for a specific thing that does not exist); a failed
// fallback (workspace pointer or is_default) is a 409 no_policy (nothing
// resolvable for this workspace).
func seedPolicyResolveError(explicit bool) error {
	if explicit {
		return org.ErrNotFoundf("policy definition not found")
	}
	return org.ErrNoContextf("no resolvable policy definition: set the workspace default or pick one for the seed")
}

// policyDefVisible reports whether a policy definition may be resolved from
// the given workspace: a workspace-scoped def only inside its own workspace,
// an instance def (null workspace) from any workspace.
func policyDefVisible(d *models.PolicyDefinition, wsID string) bool {
	return d.WorkspaceID == nil || *d.WorkspaceID == wsID
}

// resolveSeedPolicyDef resolves the policy definition a new seed runs under:
// the explicit one, the workspace settings pointer, or the workspace's
// is_default definition. Returns 404 for an unusable definition, or 409
// no_policy when nothing is resolvable.
func (s *Service) resolveSeedPolicyDef(ctx context.Context, wsID string, pldID *string) (*string, error) {
	explicit := pldID != nil
	resolved := pldID
	if resolved == nil {
		var defID *string
		err := s.pool.QueryRow(ctx, `
			SELECT settings->>'default_policy_definition_id' FROM workspace WHERE id=$1`, wsID).
			Scan(&defID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, org.ErrNotFoundf("workspace not found")
			}
			return nil, err
		}
		resolved = defID
	}
	if resolved == nil {
		var defID *string
		err := s.pool.QueryRow(ctx, `
			SELECT id FROM policy_definition
			WHERE workspace_id=$1 AND is_default ORDER BY created_at LIMIT 1`, wsID).
			Scan(&defID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		resolved = defID
	}
	if resolved == nil {
		return nil, seedPolicyResolveError(explicit)
	}
	d, err := s.GetPolicyDef(ctx, *resolved)
	if err != nil {
		if org.IsNotFound(err) {
			return nil, seedPolicyResolveError(explicit)
		}
		return nil, err
	}
	if !policyDefVisible(d, wsID) {
		return nil, org.ErrNotFoundf("policy definition not found")
	}
	return resolved, nil
}

// CreateSeed creates a staged seed. The caller must hold a developer-or-
// higher project role (or be a ws admin).
func (s *Service) CreateSeed(ctx context.Context, projectID, title, bodyMD string, specification, pldID *string, creatorID string) (*models.Seed, error) {
	if title == "" {
		return nil, org.ErrInvalidf("title must not be empty")
	}
	var wsID string
	err := s.pool.QueryRow(ctx, `SELECT workspace_id FROM project WHERE id=$1`, projectID).Scan(&wsID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, org.ErrNotFoundf("project not found")
		}
		return nil, err
	}
	resolved, err := s.resolveSeedPolicyDef(ctx, wsID, pldID)
	if err != nil {
		return nil, err
	}
	d := &models.Seed{
		ID:                 models.NewSeedID(),
		ProjectID:          projectID,
		Title:              title,
		BodyMD:             bodyMD,
		Specification:      specification,
		Status:             models.SeedStaged,
		PolicyDefinitionID: resolved,
		CreatedBy:          &creatorID,
	}
	err = s.pool.QueryRow(ctx, `
		INSERT INTO seed (id, project_id, title, body_md, specification, status,
		                  policy_definition_id, created_by)
		VALUES ($1,$2,$3,$4,$5,'staged',$6,$7)
		RETURNING created_at, updated_at`,
		d.ID, d.ProjectID, d.Title, d.BodyMD, d.Specification, resolved, creatorID).
		Scan(&d.CreatedAt, &d.UpdatedAt)
	if err != nil {
		return nil, fmt.Errorf("create seed: %w", err)
	}
	return d, nil
}

// ListSeeds lists a project's seeds (newest first).
func (s *Service) ListSeeds(ctx context.Context, projectID string) ([]models.Seed, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, project_id, title, body_md, specification, current_stage,
		       status, blocked_reason, policy_definition_id, started_by,
		       created_by, created_at, updated_at
		FROM seed WHERE project_id=$1 ORDER BY created_at DESC, id DESC`, projectID)
	if err != nil {
		return nil, err
	}
	return scanSeeds(rows)
}

func scanSeeds(rows pgx.Rows) ([]models.Seed, error) {
	defer rows.Close()
	out := []models.Seed{}
	for rows.Next() {
		var d models.Seed
		if err := rows.Scan(&d.ID, &d.ProjectID, &d.Title, &d.BodyMD, &d.Specification,
			&d.CurrentStage, &d.Status, &d.BlockedReason, &d.PolicyDefinitionID,
			&d.StartedBy, &d.CreatedBy, &d.CreatedAt, &d.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// PatchSeedFields are the updatable seed fields (while staged).
type PatchSeed struct {
	Title         *string
	BodyMD        *string
	Specification *string
}

// seedEditableErr reports whether a seed is inside the editable window (S4):
// staged seeds, and seeds that have not passed the ideate gate yet (queued,
// or running/awaiting_approval while current_stage is ideate). Once ideate
// is approved the specification is locked (GitSeed invariant, design §5) and
// the seed refuses edits. It returns the client error for a seed that moved
// past the window, so PatchSeed and the S11b session push share ONE
// predicate instead of two copies that can drift apart.
func seedEditableErr(d *models.Seed) error {
	if d.Status == models.SeedStaged {
		return nil
	}
	if d.Status == models.SeedQueued ||
		((d.Status == models.SeedRunning || d.Status == models.SeedAwaitingApproval) &&
			d.CurrentStage != nil && *d.CurrentStage == models.StageIdeate) {
		return nil
	}
	return org.ErrInvalidf("seed is %s and no longer editable", d.Status)
}

// seedIdeateGatePending reports whether the seed is parked at the ideate
// approval gate. While that gate is PENDING only the title stays editable:
// editing the spec/body then would diverge the reviewed artifact (the run's
// output) from the spec that proceeds — request changes instead, which
// re-runs ideate.
func seedIdeateGatePending(d *models.Seed) bool {
	return d.Status == models.SeedAwaitingApproval &&
		d.CurrentStage != nil && *d.CurrentStage == models.StageIdeate
}

// PatchSeed updates editable seed fields. Editable window (S4): staged
// seeds, and seeds that have not passed the ideate gate yet (queued, or
// running/awaiting_approval while current_stage is ideate). Once ideate is
// approved the specification is locked (GitSeed invariant, design §5) and
// the seed refuses edits. While the ideate gate is PENDING only the title
// stays editable: editing the spec/body then would diverge the reviewed
// artifact (the run's output) from the spec that proceeds — request
// changes instead, which re-runs ideate.
func (s *Service) PatchSeed(ctx context.Context, seedID, projectID string, f PatchSeed) (*models.Seed, error) {
	if f.Title != nil && *f.Title == "" {
		return nil, org.ErrInvalidf("title must not be empty")
	}
	d, err := s.LoadSeedForProject(ctx, seedID, projectID)
	if err != nil {
		return nil, err
	}
	if err := seedEditableErr(d); err != nil {
		return nil, err
	}
	if seedIdeateGatePending(d) && (f.Specification != nil || f.BodyMD != nil) {
		return nil, org.ErrInvalidf("the ideate gate is pending: request changes to revise the specification")
	}
	sets, args := []string{}, []any{}
	add := func(col string, v any) {
		args = append(args, v)
		sets = append(sets, fmt.Sprintf("%s=$%d", col, len(args)))
	}
	if f.Title != nil {
		add("title", *f.Title)
	}
	if f.BodyMD != nil {
		add("body_md", *f.BodyMD)
	}
	if f.Specification != nil {
		add("specification", *f.Specification)
	}
	if len(sets) == 0 {
		return d, nil
	}
	sets = append(sets, "updated_at=now()")
	args = append(args, d.ID, projectID)
	var u models.Seed
	err = s.pool.QueryRow(ctx, `
		UPDATE seed SET `+joinSets(sets)+` WHERE id=$`+itoa(len(args)-1)+` AND project_id=$`+itoa(len(args))+
		` RETURNING id, project_id, title, body_md, specification, current_stage,
		           status, blocked_reason, policy_definition_id, started_by,
		           created_by, created_at, updated_at`, args...).
		Scan(&u.ID, &u.ProjectID, &u.Title, &u.BodyMD, &u.Specification, &u.CurrentStage,
			&u.Status, &u.BlockedReason, &u.PolicyDefinitionID, &u.StartedBy,
			&u.CreatedBy, &u.CreatedAt, &u.UpdatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, org.ErrNotFoundf("seed not found")
		}
		return nil, err
	}
	return &u, nil
}

// DeleteSeed removes a seed and its tasks (maintainer or ws admin).
func (s *Service) DeleteSeed(ctx context.Context, seedID, projectID string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM seed WHERE id=$1 AND project_id=$2`, seedID, projectID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return org.ErrNotFoundf("seed not found")
	}
	return nil
}

// seedTransition applies one M1 status transition. Allowed source statuses
// come from seedTransitions[to]; a mismatched state is a 409 conflict.
// extra appends transition-specific column changes (e.g. current_stage).
func (s *Service) seedTransition(ctx context.Context, seedID, projectID, to, extra string, extraArgs []any) (*models.Seed, error) {
	sets := "status=$1, updated_at=now()"
	if extra != "" {
		sets = "status=$1, " + extra + ", updated_at=now()"
	}
	args := []any{to, seedID, projectID, seedTransitions[to]}
	args = append(args, extraArgs...)
	tag, err := s.pool.Exec(ctx,
		`UPDATE seed SET `+sets+` WHERE id=$2 AND project_id=$3 AND status = ANY($4)`, args...)
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() == 0 {
		d, err := s.LoadSeedForProject(ctx, seedID, projectID)
		if err != nil {
			return nil, err
		}
		return nil, org.ErrConflictf("seed is %s, cannot move it to %s", d.Status, to)
	}
	// S3: a seed reaching a terminal status completes (merged/failed) or
	// cancels (stopped/closed) its routine run. Best effort — the timeout
	// sweep is the safety net.
	s.finishRoutineRunForSeed(ctx, seedID, to)
	return s.LoadSeedForProject(ctx, seedID, projectID)
}

// seedTransitions is the seed state machine: which current statuses may
// enter each target status. Any (from, to) pair not listed here is rejected
// with a 409 conflict. M1 covered the staging flow; M2 S4 adds the engine
// transitions (running / awaiting_approval / blocked / failed / merged)
// and the extended stop/close windows.
var seedTransitions = map[string][]string{
	models.SeedQueued:           {models.SeedStaged},
	models.SeedRunning:          {models.SeedQueued, models.SeedBlocked},
	models.SeedAwaitingApproval: {models.SeedRunning},
	models.SeedBlocked:          {models.SeedRunning},
	models.SeedFailed:           {models.SeedRunning, models.SeedAwaitingApproval},
	models.SeedMerged:           {models.SeedRunning, models.SeedAwaitingApproval},
	models.SeedStopped:          {models.SeedQueued, models.SeedRunning, models.SeedAwaitingApproval, models.SeedBlocked, models.SeedFailed},
	models.SeedClosed:           {models.SeedStaged, models.SeedStopped, models.SeedRunning, models.SeedAwaitingApproval, models.SeedBlocked, models.SeedFailed},
}

// StageSeed moves a staged seed to queued (starts its flow at ideate).
func (s *Service) StageSeed(ctx context.Context, seedID, projectID, actorID string) (*models.Seed, error) {
	return s.seedTransition(ctx, seedID, projectID, models.SeedQueued,
		"current_stage='ideate', started_by=$5", []any{actorID})
}

// StopSeed pulls an active seed out of the flow (queued, mid-stage, gated
// or blocked) and stops its work.
func (s *Service) StopSeed(ctx context.Context, seedID, projectID string) (*models.Seed, error) {
	d, err := s.seedTransition(ctx, seedID, projectID, models.SeedStopped, "", nil)
	if err != nil {
		return nil, err
	}
	s.stopSeedWork(ctx, seedID)
	return d, nil
}

// CloseSeed closes an active or parked seed (terminal).
func (s *Service) CloseSeed(ctx context.Context, seedID, projectID string) (*models.Seed, error) {
	d, err := s.seedTransition(ctx, seedID, projectID, models.SeedClosed, "", nil)
	if err != nil {
		return nil, err
	}
	s.stopSeedWork(ctx, seedID)
	return d, nil
}

// stopSeedWork stops the seed's in-flight runs and resolves its pending
// approvals (best effort — the engine's approval sweep is the backstop;
// a run whose runner died is landed by the run-deadline sweep, S5-a).
func (s *Service) stopSeedWork(ctx context.Context, seedID string) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		slog.Warn("stop seed work", "seed_id", seedID, "err", err)
		return
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `
		UPDATE run SET status='stopped', finished_at=now()
		WHERE seed_id=$1 AND status IN ('pending','preparing','running','awaiting_approval')`,
		seedID); err != nil {
		slog.Warn("stop seed runs", "seed_id", seedID, "err", err)
		return
	}
	if _, err := tx.Exec(ctx, `
		UPDATE approval SET status='timeout', decided_at=now(),
		    decision_note=COALESCE(decision_note, 'seed no longer active')
		WHERE status='pending'
		  AND run_id IN (SELECT id FROM run WHERE seed_id=$1)`, seedID); err != nil {
		slog.Warn("resolve seed approvals", "seed_id", seedID, "err", err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		slog.Warn("stop seed work", "seed_id", seedID, "err", err)
	}
}

// ---------- seed tasks ----------

// LoadSeedTaskForProject loads a task and enforces its seed belongs to the
// project (404 otherwise).
func (s *Service) LoadSeedTaskForProject(ctx context.Context, taskID, seedID, projectID string) (*models.SeedTask, error) {
	var t models.SeedTask
	err := s.pool.QueryRow(ctx, `
		SELECT t.id, t.seed_id, t.title, t.description, t.status, t.agent_id,
		       t.position, t.created_by, t.created_at, t.updated_at
		FROM seed_task t JOIN seed sd ON sd.id = t.seed_id
		WHERE t.id=$1 AND sd.id=$2 AND sd.project_id=$3`, taskID, seedID, projectID).
		Scan(&t.ID, &t.SeedID, &t.Title, &t.Description, &t.Status, &t.AgentID,
			&t.Position, &t.CreatedBy, &t.CreatedAt, &t.UpdatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, org.ErrNotFoundf("seed task not found")
		}
		return nil, err
	}
	return &t, nil
}

// ListSeedTasks lists a seed's tasks (by position).
func (s *Service) ListSeedTasks(ctx context.Context, seedID, projectID string) ([]models.SeedTask, error) {
	if _, err := s.LoadSeedForProject(ctx, seedID, projectID); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, seed_id, title, description, status, agent_id, position,
		       created_by, created_at, updated_at
		FROM seed_task WHERE seed_id=$1 ORDER BY position, created_at, id`, seedID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []models.SeedTask{}
	for rows.Next() {
		var t models.SeedTask
		if err := rows.Scan(&t.ID, &t.SeedID, &t.Title, &t.Description, &t.Status,
			&t.AgentID, &t.Position, &t.CreatedBy, &t.CreatedAt, &t.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// CreateSeedTask adds a task to a seed (position auto-appended).
func (s *Service) CreateSeedTask(ctx context.Context, seedID, projectID, title, description, status string, agentID *string, creatorID string) (*models.SeedTask, error) {
	if title == "" {
		return nil, org.ErrInvalidf("title must not be empty")
	}
	if status == "" {
		status = models.TaskTodo
	}
	if status != models.TaskTodo && status != models.TaskDoing && status != models.TaskDone {
		return nil, org.ErrInvalidf("invalid task status %q (todo|doing|done)", status)
	}
	if _, err := s.LoadSeedForProject(ctx, seedID, projectID); err != nil {
		return nil, err
	}
	if agentID != nil && *agentID == "" {
		agentID = nil // empty string means "no agent"
	}
	if agentID != nil {
		var wsID string
		err := s.pool.QueryRow(ctx, `SELECT workspace_id FROM project WHERE id=$1`, projectID).Scan(&wsID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, org.ErrNotFoundf("project not found")
			}
			return nil, err
		}
		if err := s.checkAgentUsable(ctx, creatorID, wsID, *agentID); err != nil {
			return nil, err
		}
	}
	var position int
	err := s.pool.QueryRow(ctx, `
		SELECT COALESCE(MAX(position), 0) + 1 FROM seed_task WHERE seed_id=$1`, seedID).
		Scan(&position)
	if err != nil {
		return nil, err
	}
	t := &models.SeedTask{
		ID:          models.NewSeedTaskID(),
		SeedID:      seedID,
		Title:       title,
		Description: description,
		Status:      status,
		AgentID:     agentID,
		Position:    position,
		CreatedBy:   &creatorID,
	}
	err = s.pool.QueryRow(ctx, `
		INSERT INTO seed_task (id, seed_id, title, description, status, agent_id, position, created_by)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8) RETURNING created_at, updated_at`,
		t.ID, t.SeedID, t.Title, t.Description, t.Status, t.AgentID, t.Position, creatorID).
		Scan(&t.CreatedAt, &t.UpdatedAt)
	if err != nil {
		return nil, fmt.Errorf("create seed task: %w", err)
	}
	return t, nil
}

// PatchSeedTaskFields are the updatable task fields.
type PatchSeedTask struct {
	Title       *string
	Description *string
	Status      *string
	AgentID     *string
	Position    *int
}

// PatchSeedTask updates a seed task. actorID scopes personal-agent checks.
func (s *Service) PatchSeedTask(ctx context.Context, taskID, seedID, projectID, actorID string, f PatchSeedTask) (*models.SeedTask, error) {
	if f.Title != nil && *f.Title == "" {
		return nil, org.ErrInvalidf("title must not be empty")
	}
	if f.Status != nil && *f.Status != models.TaskTodo && *f.Status != models.TaskDoing && *f.Status != models.TaskDone {
		return nil, org.ErrInvalidf("invalid task status %q (todo|doing|done)", *f.Status)
	}
	t, err := s.LoadSeedTaskForProject(ctx, taskID, seedID, projectID)
	if err != nil {
		return nil, err
	}
	sets, args := []string{}, []any{}
	add := func(col string, v any) {
		args = append(args, v)
		sets = append(sets, fmt.Sprintf("%s=$%d", col, len(args)))
	}
	if f.Title != nil {
		add("title", *f.Title)
	}
	if f.Description != nil {
		add("description", *f.Description)
	}
	if f.Status != nil {
		add("status", *f.Status)
	}
	if f.AgentID != nil {
		var aID *string
		if *f.AgentID != "" {
			aID = f.AgentID
			var wsID string
			err := s.pool.QueryRow(ctx, `SELECT workspace_id FROM project WHERE id=$1`, projectID).Scan(&wsID)
			if err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return nil, org.ErrNotFoundf("project not found")
				}
				return nil, err
			}
			if err := s.checkAgentUsable(ctx, actorID, wsID, *f.AgentID); err != nil {
				return nil, err
			}
		}
		add("agent_id", aID)
	}
	if f.Position != nil {
		if *f.Position < 0 {
			return nil, org.ErrInvalidf("position must be >= 0")
		}
		add("position", *f.Position)
	}
	if len(sets) == 0 {
		return t, nil
	}
	sets = append(sets, "updated_at=now()")
	args = append(args, t.ID)
	var u models.SeedTask
	err = s.pool.QueryRow(ctx, `
		UPDATE seed_task SET `+joinSets(sets)+` WHERE id=$`+itoa(len(args))+
		` RETURNING id, seed_id, title, description, status, agent_id,
		           position, created_by, created_at, updated_at`, args...).
		Scan(&u.ID, &u.SeedID, &u.Title, &u.Description, &u.Status, &u.AgentID,
			&u.Position, &u.CreatedBy, &u.CreatedAt, &u.UpdatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, org.ErrNotFoundf("seed task not found")
		}
		return nil, err
	}
	return &u, nil
}

// DeleteSeedTask removes a seed task.
func (s *Service) DeleteSeedTask(ctx context.Context, taskID, seedID, projectID string) error {
	tag, err := s.pool.Exec(ctx, `
		DELETE FROM seed_task t
		USING seed sd
		WHERE t.id=$1 AND t.seed_id=sd.id AND sd.id=$2 AND sd.project_id=$3`, taskID, seedID, projectID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return org.ErrNotFoundf("seed task not found")
	}
	return nil
}
