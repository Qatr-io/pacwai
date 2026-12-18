package domain

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/robfig/cron/v3"

	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
)

// ---------- routines ----------

// RoutineCreate carries the fields of a new routine.
type RoutineCreate struct {
	Name           string
	Slug           string
	Cron           string // "" = on-demand only
	PromptMD       string
	AgentID        string
	ProjectID      *string
	MaxCostPerRun  *float64
	OverlapPolicy  string // "" = skip
	MaxAttempts    int    // 0 = default 3
	TimeoutMinutes int    // 0 = default 120
	Enabled        bool
}

// RoutinePatch carries the updatable routine fields (nil = keep).
// ProjectID: nil = keep, pointer to "" = clear.
type RoutinePatch struct {
	Name           *string
	Cron           *string
	PromptMD       *string
	AgentID        *string
	ProjectID      *string
	MaxCostPerRun  *float64
	OverlapPolicy  *string
	MaxAttempts    *int
	TimeoutMinutes *int
	Enabled        *bool
}

const (
	defaultRoutineMaxAttempts = 3
	defaultRoutineTimeout     = 120
)

// validateRoutineFields checks the cross-cutting routine constraints.
func validateRoutineFields(cronExpr, overlap string, maxAttempts, timeout int) error {
	if cronExpr != "" {
		if _, err := cron.ParseStandard(cronExpr); err != nil {
			return org.ErrInvalidf("invalid cron expression %q", cronExpr)
		}
	}
	if overlap != models.OverlapSkip && overlap != models.OverlapQueueOne && overlap != models.OverlapCancelPrevious {
		return org.ErrInvalidf("invalid overlap policy %q (skip|queue_one|cancel_previous)", overlap)
	}
	if maxAttempts < 1 || maxAttempts > 10 {
		return org.ErrInvalidf("max_attempts must be between 1 and 10")
	}
	if timeout < 1 || timeout > 1440 {
		return org.ErrInvalidf("timeout_minutes must be between 1 and 1440")
	}
	return nil
}

// nextRunFor computes the next fire time of a cron expression (nil for
// on-demand routines or invalid expressions).
func nextRunFor(cronExpr string, now time.Time) *time.Time {
	if cronExpr == "" {
		return nil
	}
	sched, err := cron.ParseStandard(cronExpr)
	if err != nil {
		return nil
	}
	next := sched.Next(now)
	return &next
}

// checkRoutineAgent enforces the routine's agent is a ws agent of the
// workspace or the actor's own personal agent.
func (s *Service) checkRoutineAgent(ctx context.Context, wsID, agentID, actorID string) error {
	return s.checkAgentUsable(ctx, actorID, wsID, agentID)
}

func (s *Service) checkRoutineProject(ctx context.Context, wsID string, projectID *string) error {
	if projectID == nil || *projectID == "" {
		return nil
	}
	var pWSID string
	err := s.pool.QueryRow(ctx, `SELECT workspace_id FROM project WHERE id=$1`, *projectID).Scan(&pWSID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return org.ErrNotFoundf("project not found")
		}
		return err
	}
	if pWSID != wsID {
		return org.ErrNotFoundf("project not found")
	}
	return nil
}

// CreateRoutine creates a workspace routine (ws admin).
func (s *Service) CreateRoutine(ctx context.Context, wsID string, f RoutineCreate, creatorID string) (*models.Routine, error) {
	if !slugRE.MatchString(f.Slug) {
		return nil, org.ErrInvalidf("invalid routine slug %q (^[a-z][a-z0-9-]{1,39}$)", f.Slug)
	}
	if f.Name == "" {
		return nil, org.ErrInvalidf("name must not be empty")
	}
	if f.PromptMD == "" {
		return nil, org.ErrInvalidf("prompt_md must not be empty")
	}
	if f.AgentID == "" {
		return nil, org.ErrInvalidf("agent_id is required")
	}
	overlap := f.OverlapPolicy
	if overlap == "" {
		overlap = models.OverlapSkip
	}
	maxAttempts := f.MaxAttempts
	if maxAttempts == 0 {
		maxAttempts = defaultRoutineMaxAttempts
	}
	timeout := f.TimeoutMinutes
	if timeout == 0 {
		timeout = defaultRoutineTimeout
	}
	if err := validateRoutineFields(f.Cron, overlap, maxAttempts, timeout); err != nil {
		return nil, err
	}
	if err := s.checkRoutineAgent(ctx, wsID, f.AgentID, creatorID); err != nil {
		return nil, err
	}
	var projectID *string
	if f.ProjectID != nil && *f.ProjectID != "" {
		if err := s.checkRoutineProject(ctx, wsID, f.ProjectID); err != nil {
			return nil, err
		}
		projectID = f.ProjectID
	}
	nextRun := nextRunFor(f.Cron, time.Now())
	if !f.Enabled {
		nextRun = nil
	}
	rt := &models.Routine{
		ID:             models.NewRoutineID(),
		WorkspaceID:    wsID,
		ProjectID:      projectID,
		Name:           f.Name,
		Slug:           f.Slug,
		Cron:           f.Cron,
		PromptMD:       f.PromptMD,
		AgentID:        f.AgentID,
		MaxCostPerRun:  f.MaxCostPerRun,
		OverlapPolicy:  overlap,
		MaxAttempts:    maxAttempts,
		TimeoutMinutes: timeout,
		Enabled:        f.Enabled,
		NextRunAt:      nextRun,
		CreatedBy:      &creatorID,
	}
	err := s.pool.QueryRow(ctx, `
		INSERT INTO routine (id, workspace_id, project_id, name, slug, cron, prompt_md,
		                     agent_id, max_cost_per_run, overlap_policy, max_attempts,
		                     timeout_minutes, enabled, next_run_at, created_by)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15)
		RETURNING created_at`,
		rt.ID, rt.WorkspaceID, projectID, rt.Name, rt.Slug, rt.Cron, rt.PromptMD,
		rt.AgentID, rt.MaxCostPerRun, rt.OverlapPolicy, rt.MaxAttempts,
		rt.TimeoutMinutes, rt.Enabled, rt.NextRunAt, creatorID).Scan(&rt.CreatedAt)
	if err != nil {
		if isUniqueViolation(err) {
			return nil, org.ErrConflictf("routine slug %q already taken in this workspace", f.Slug)
		}
		return nil, fmt.Errorf("create routine: %w", err)
	}
	return rt, nil
}

// ListRoutines lists a workspace's routines.
func (s *Service) ListRoutines(ctx context.Context, wsID string) ([]models.Routine, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, workspace_id, project_id, name, slug, cron, prompt_md, agent_id,
		       max_cost_per_run, overlap_policy, max_attempts, timeout_minutes, enabled,
		       next_run_at, consecutive_failures, created_by, created_at
		FROM routine WHERE workspace_id=$1 ORDER BY created_at, id`, wsID)
	if err != nil {
		return nil, err
	}
	return scanRoutines(rows)
}

func scanRoutines(rows pgx.Rows) ([]models.Routine, error) {
	defer rows.Close()
	out := []models.Routine{}
	for rows.Next() {
		var rt models.Routine
		if err := rows.Scan(&rt.ID, &rt.WorkspaceID, &rt.ProjectID, &rt.Name, &rt.Slug,
			&rt.Cron, &rt.PromptMD, &rt.AgentID, &rt.MaxCostPerRun, &rt.OverlapPolicy,
			&rt.MaxAttempts, &rt.TimeoutMinutes, &rt.Enabled, &rt.NextRunAt,
			&rt.ConsecutiveFailures, &rt.CreatedBy, &rt.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, rt)
	}
	return out, rows.Err()
}

// GetRoutine loads a routine by ID.
func (s *Service) GetRoutine(ctx context.Context, id string) (*models.Routine, error) {
	var rt models.Routine
	err := s.pool.QueryRow(ctx, `
		SELECT id, workspace_id, project_id, name, slug, cron, prompt_md, agent_id,
		       max_cost_per_run, overlap_policy, max_attempts, timeout_minutes, enabled,
		       next_run_at, consecutive_failures, created_by, created_at
		FROM routine WHERE id=$1`, id).
		Scan(&rt.ID, &rt.WorkspaceID, &rt.ProjectID, &rt.Name, &rt.Slug,
			&rt.Cron, &rt.PromptMD, &rt.AgentID, &rt.MaxCostPerRun, &rt.OverlapPolicy,
			&rt.MaxAttempts, &rt.TimeoutMinutes, &rt.Enabled, &rt.NextRunAt,
			&rt.ConsecutiveFailures, &rt.CreatedBy, &rt.CreatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, org.ErrNotFoundf("routine not found")
		}
		return nil, err
	}
	return &rt, nil
}

// PatchRoutine updates routine fields and re-computes next_run_at.
func (s *Service) PatchRoutine(ctx context.Context, id string, f RoutinePatch, actorID string) (*models.Routine, error) {
	if f.Name != nil && *f.Name == "" {
		return nil, org.ErrInvalidf("name must not be empty")
	}
	if f.PromptMD != nil && *f.PromptMD == "" {
		return nil, org.ErrInvalidf("prompt_md must not be empty")
	}
	rt, err := s.GetRoutine(ctx, id)
	if err != nil {
		return nil, err
	}
	// Effective values after applying the patch.
	cronExpr := rt.Cron
	if f.Cron != nil {
		cronExpr = *f.Cron
	}
	overlap := rt.OverlapPolicy
	if f.OverlapPolicy != nil {
		overlap = *f.OverlapPolicy
	}
	maxAttempts := rt.MaxAttempts
	if f.MaxAttempts != nil {
		maxAttempts = *f.MaxAttempts
	}
	timeout := rt.TimeoutMinutes
	if f.TimeoutMinutes != nil {
		timeout = *f.TimeoutMinutes
	}
	enabled := rt.Enabled
	if f.Enabled != nil {
		enabled = *f.Enabled
	}
	if err := validateRoutineFields(cronExpr, overlap, maxAttempts, timeout); err != nil {
		return nil, err
	}
	var projectID *string
	if f.ProjectID != nil {
		if err := s.checkRoutineProject(ctx, rt.WorkspaceID, f.ProjectID); err != nil {
			return nil, err
		}
		if *f.ProjectID != "" {
			projectID = f.ProjectID
		}
	}
	var agentID string
	if f.AgentID != nil {
		if *f.AgentID == "" {
			return nil, org.ErrInvalidf("agent_id cannot be cleared")
		}
		agentID = *f.AgentID
		if err := s.checkRoutineAgent(ctx, rt.WorkspaceID, agentID, actorID); err != nil {
			return nil, err
		}
	}

	sets, args := []string{}, []any{}
	add := func(col string, v any) {
		args = append(args, v)
		sets = append(sets, fmt.Sprintf("%s=$%d", col, len(args)))
	}
	if f.Name != nil {
		add("name", *f.Name)
	}
	if f.Cron != nil {
		add("cron", *f.Cron)
	}
	if f.PromptMD != nil {
		add("prompt_md", *f.PromptMD)
	}
	if f.AgentID != nil {
		add("agent_id", *f.AgentID)
	}
	if f.ProjectID != nil {
		add("project_id", projectID) // nil clears
	}
	if f.MaxCostPerRun != nil {
		add("max_cost_per_run", *f.MaxCostPerRun)
	}
	if f.OverlapPolicy != nil {
		add("overlap_policy", *f.OverlapPolicy)
	}
	if f.MaxAttempts != nil {
		add("max_attempts", *f.MaxAttempts)
	}
	if f.TimeoutMinutes != nil {
		add("timeout_minutes", *f.TimeoutMinutes)
	}
	if f.Enabled != nil {
		add("enabled", *f.Enabled)
	}
	nextRun := nextRunFor(cronExpr, time.Now())
	if !enabled {
		nextRun = nil
	}
	add("next_run_at", nextRun)
	args = append(args, rt.ID)
	var u models.Routine
	err = s.pool.QueryRow(ctx, `
		UPDATE routine SET `+joinSets(sets)+` WHERE id=$`+itoa(len(args))+`
		RETURNING id, workspace_id, project_id, name, slug, cron, prompt_md, agent_id,
		          max_cost_per_run, overlap_policy, max_attempts, timeout_minutes, enabled,
		          next_run_at, consecutive_failures, created_by, created_at`, args...).
		Scan(&u.ID, &u.WorkspaceID, &u.ProjectID, &u.Name, &u.Slug, &u.Cron, &u.PromptMD,
			&u.AgentID, &u.MaxCostPerRun, &u.OverlapPolicy, &u.MaxAttempts,
			&u.TimeoutMinutes, &u.Enabled, &u.NextRunAt, &u.ConsecutiveFailures,
			&u.CreatedBy, &u.CreatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, org.ErrNotFoundf("routine not found")
		}
		return nil, err
	}
	if f.Enabled != nil && !*f.Enabled {
		// S3: disabling a routine cancels its in-flight runs (and stops
		// their queued seeds). Best effort — the promotion's enabled
		// check and the timeout sweep are the backstops; log on failure
		// so a persistently failing cancel is visible in ops.
		if err := s.CancelActiveRoutineRuns(ctx, rt.ID); err != nil {
			slog.Warn("cancel routine runs on disable", "routine_id", rt.ID, "err", err)
		}
	}
	return &u, nil
}

// DeleteRoutine removes a routine and its run history (ws admin).
func (s *Service) DeleteRoutine(ctx context.Context, id string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM routine WHERE id=$1`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return org.ErrNotFoundf("routine not found")
	}
	return nil
}

// ListRoutineRuns lists a routine's runs (newest first; empty until M2).
func (s *Service) ListRoutineRuns(ctx context.Context, routineID string) ([]models.RoutineRun, error) {
	if _, err := s.GetRoutine(ctx, routineID); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, routine_id, status, seed_id, started_at, finished_at, error
		FROM routine_run WHERE routine_id=$1
		ORDER BY started_at DESC NULLS LAST, id DESC`, routineID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []models.RoutineRun{}
	for rows.Next() {
		var rr models.RoutineRun
		if err := rows.Scan(&rr.ID, &rr.RoutineID, &rr.Status, &rr.SeedID,
			&rr.StartedAt, &rr.FinishedAt, &rr.Error); err != nil {
			return nil, err
		}
		out = append(out, rr)
	}
	return out, rows.Err()
}
