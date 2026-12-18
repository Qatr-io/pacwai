// M2 S4 approvals: the decision API behind the engine's stage gates.
//
// A gate opens when a stage run succeeds under a requires_approval rule
// (design §5). Each user posts at most one decision (approval_decision);
// the approval resolves when min_approvers distinct approvals are reached,
// or immediately on a decline / changes_requested. The engine tick applies
// the resolved outcome (advance / re-run / fail); the decision API only
// records.
package domain

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
)

// ApprovalContext is an approval plus the run/seed/project chain needed
// to scope the decision (404 when the approval does not exist).
type ApprovalContext struct {
	Approval    models.Approval `json:"approval"`
	SeedID      string          `json:"seed_id"`
	ProjectID   string          `json:"project_id"`
	WorkspaceID string          `json:"workspace_id"`
}

// GetApprovalContext loads an approval with its seed/project/workspace.
func (s *Service) GetApprovalContext(ctx context.Context, approvalID string) (*ApprovalContext, error) {
	var c ApprovalContext
	err := s.pool.QueryRow(ctx, `
		SELECT a.id, a.run_id, a.stage, a.status, a.requested_by, a.decided_by,
		       a.justification, a.decision_note, a.decided_at, a.timeout_at,
		       r.seed_id, sd.project_id, p.workspace_id
		FROM approval a
		JOIN run r ON r.id = a.run_id
		JOIN seed sd ON sd.id = r.seed_id
		JOIN project p ON p.id = sd.project_id
		WHERE a.id=$1`, approvalID).
		Scan(&c.Approval.ID, &c.Approval.RunID, &c.Approval.Stage, &c.Approval.Status,
			&c.Approval.RequestedBy, &c.Approval.DecidedBy, &c.Approval.Justification,
			&c.Approval.DecisionNote, &c.Approval.DecidedAt, &c.Approval.TimeoutAt,
			&c.SeedID, &c.ProjectID, &c.WorkspaceID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, org.ErrNotFoundf("approval not found")
		}
		return nil, err
	}
	return &c, nil
}

// ApprovalView is one approval in a list, with its seed/project context
// and the quorum state.
type ApprovalView struct {
	ID              string  `json:"id"`
	RunID           string  `json:"run_id"`
	Stage           string  `json:"stage"`
	Status          string  `json:"status"`
	RequestedBy     *string `json:"requested_by"`
	DecidedBy       *string `json:"decided_by"`
	DecisionNote    *string `json:"decision_note"`
	DecidedAt       any     `json:"decided_at"`
	TimeoutAt       any     `json:"timeout_at"`
	SeedID          string  `json:"seed_id"`
	SeedTitle       string  `json:"seed_title"`
	ProjectID       string  `json:"project_id"`
	ProjectName     string  `json:"project_name"`
	ApprovalsNeeded int     `json:"approvals_needed"`
	ApprovedCount   int     `json:"approved_count"`
}

// ListWSApprovals lists a workspace's approvals (soonest deadline first),
// optionally filtered by status ("" = all). Private projects are hidden
// from actors who are neither project members nor workspace admins — the
// same visibility rule as ListProjects (approvals of private work are not
// workspace news). The quorum fields resolve the effective stage rule per
// approval (MVP: small lists, resolved inline).
func (s *Service) ListWSApprovals(ctx context.Context, wsID, status, actorID string, isAdmin bool) ([]ApprovalView, error) {
	if status != "" {
		switch status {
		case models.ApprovalPending, models.ApprovalApproved, models.ApprovalDeclined,
			models.ApprovalChangesRequested, models.ApprovalTimeout:
		default:
			return nil, org.ErrInvalidf("invalid status %q", status)
		}
	}
	q := `
		SELECT a.id, a.run_id, a.stage, a.status, a.requested_by, a.decided_by,
		       a.decision_note, a.decided_at, a.timeout_at,
		       r.seed_id, sd.title, sd.project_id, p.name, sd.policy_definition_id,
		       (SELECT count(DISTINCT d.user_id) FROM approval_decision d
		         WHERE d.approval_id = a.id AND d.decision = 'approved')
		FROM approval a
		JOIN run r ON r.id = a.run_id
		JOIN seed sd ON sd.id = r.seed_id
		JOIN project p ON p.id = sd.project_id
		WHERE p.workspace_id = $1`
	// Placeholders are appended in lockstep so they stay contiguous
	// ($2 may be skipped entirely for admins without a status filter).
	args := []any{wsID}
	n := 1
	if !isAdmin {
		n++
		q += fmt.Sprintf(` AND (p.visibility='workspace'
		       OR EXISTS (SELECT 1 FROM project_member m2
		                 WHERE m2.project_id = p.id AND m2.user_id = $%d))`, n)
		args = append(args, actorID)
	}
	if status != "" {
		n++
		q += fmt.Sprintf(` AND a.status = $%d`, n)
		args = append(args, status)
	}
	q += ` ORDER BY a.timeout_at, a.id LIMIT 100`
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ApprovalView{}
	// (definition, project) → resolved stage rules, cached for the list.
	cache := map[string]map[string]models.Policy{}
	for rows.Next() {
		var (
			v     ApprovalView
			pldID *string
		)
		err := rows.Scan(&v.ID, &v.RunID, &v.Stage, &v.Status, &v.RequestedBy, &v.DecidedBy,
			&v.DecisionNote, &v.DecidedAt, &v.TimeoutAt, &v.SeedID, &v.SeedTitle,
			&v.ProjectID, &v.ProjectName, &pldID, &v.ApprovedCount)
		if err != nil {
			return nil, err
		}
		v.ApprovalsNeeded = defaultMinApprovers
		if pldID != nil {
			key := *pldID + "|" + v.ProjectID
			stages, ok := cache[key]
			if !ok {
				resolved, rerr := s.ResolveStages(ctx, *pldID, &v.ProjectID)
				if rerr != nil {
					return nil, rerr
				}
				stages = make(map[string]models.Policy, len(resolved))
				for _, r := range resolved {
					stages[r.Stage] = r.Rule
				}
				cache[key] = stages
			}
			if rule, ok := stages[v.Stage]; ok {
				v.ApprovalsNeeded = intOr(rule.MinApprovers, defaultMinApprovers)
			}
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// DecideApproval records one user's decision on a pending approval
// (approved | declined | changes_requested). wsAdmin reports the workspace
// (or instance) admin elevation: admins may decide any approval of their
// workspace regardless of the project role floor.
//
// Rules enforced here (plan S4): one decision per user per approval, the
// seed must still be awaiting the gate, the actor must clear the rule's
// min_approver_role (project role) floor, and — unless the rule allows it
// — the requester cannot approve their own gate. The approval resolves
// when min_approvers distinct approvals are reached; declines and
// changes_requested resolve immediately. The engine tick applies outcomes.
func (s *Service) DecideApproval(ctx context.Context, approvalID, actorID, decision string, note *string, wsAdmin bool) (*models.Approval, error) {
	switch decision {
	case models.ApprovalApproved, models.ApprovalDeclined, models.ApprovalChangesRequested:
	default:
		return nil, org.ErrInvalidf("invalid decision %q (approved|declined|changes_requested)", decision)
	}
	c, err := s.GetApprovalContext(ctx, approvalID)
	if err != nil {
		return nil, err
	}
	if c.Approval.Status != models.ApprovalPending {
		return nil, org.ErrConflictf("approval is %s", c.Approval.Status)
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Lock the approval: concurrent decisions serialize; the re-check
	// below sees the committed outcome.
	var apStatus string
	err = tx.QueryRow(ctx, `SELECT status FROM approval WHERE id=$1 FOR UPDATE`, approvalID).Scan(&apStatus)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, org.ErrNotFoundf("approval not found")
		}
		return nil, err
	}
	if apStatus != models.ApprovalPending {
		return nil, org.ErrConflictf("approval is %s", apStatus)
	}

	// The seed must still be at the gate (a stop/close/retry meanwhile
	// makes the decision stale).
	var seedStatus string
	err = tx.QueryRow(ctx, `
		SELECT sd.status FROM seed sd JOIN run r ON r.id=$1 WHERE r.seed_id=sd.id`, c.Approval.RunID).
		Scan(&seedStatus)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, org.ErrConflictf("seed is gone, the approval is stale")
		}
		return nil, err
	}
	if seedStatus != models.SeedAwaitingApproval {
		return nil, org.ErrConflictf("seed is %s, the approval is stale", seedStatus)
	}

	// Effective rule for the gated stage.
	seed, err := s.loadSeedByID(ctx, c.SeedID)
	if err != nil {
		return nil, err
	}
	stages, err := s.stageRules(ctx, seed)
	if err != nil {
		return nil, err
	}
	rule := stages[c.Approval.Stage]
	minApprovers := intOr(rule.MinApprovers, defaultMinApprovers)
	allowSelf := boolOr(rule.AllowSelfApproval, defaultAllowSelfApproval)

	// Anti self-approval: the requester of the gate (the seed's starter)
	// cannot decide their own approval unless the rule allows it. This
	// applies to admins too — it is a conflict-of-interest rule, not an
	// access rule.
	if actorID != "" && c.Approval.RequestedBy != nil && *c.Approval.RequestedBy == actorID && !allowSelf {
		return nil, org.ErrForbiddenf("cannot decide your own approval request")
	}

	// Role floor: project member required; min_approver_role raises it.
	// Workspace (or instance) admins are elevated.
	role, err := s.ProjectRole(ctx, c.ProjectID, actorID)
	if err != nil {
		return nil, err
	}
	qualified := wsAdmin || (role != "" && roleSatisfies(role, rule.MinApproverRole))
	if !qualified {
		return nil, org.ErrForbiddenf("project %s role required to approve", orRole(rule.MinApproverRole))
	}

	// One decision per user per approval.
	if _, err := tx.Exec(ctx, `
		INSERT INTO approval_decision (approval_id, user_id, decision, note)
		VALUES ($1,$2,$3,$4)`, approvalID, actorID, decision, note); err != nil {
		if isUniqueViolation(err) {
			return nil, org.ErrConflictf("you already decided this approval")
		}
		return nil, err
	}
	if err := insertRunEventTx(ctx, tx, c.Approval.RunID, models.RunEventApprovalDecision,
		map[string]any{"user_id": actorID, "decision": decision, "note": note}); err != nil {
		return nil, err
	}

	if decision == models.ApprovalApproved {
		var count int
		err := tx.QueryRow(ctx, `
			SELECT count(DISTINCT user_id) FROM approval_decision
			WHERE approval_id=$1 AND decision='approved'`, approvalID).Scan(&count)
		if err != nil {
			return nil, err
		}
		if count >= minApprovers {
			if _, err := tx.Exec(ctx, `
				UPDATE approval SET status='approved', decided_by=$2, decided_at=now(),
				    decision_note=COALESCE($3, decision_note)
				WHERE id=$1`, approvalID, actorID, note); err != nil {
				return nil, err
			}
		}
	} else {
		// A decline or changes_requested resolves the approval at once.
		if _, err := tx.Exec(ctx, `
			UPDATE approval SET status=$2, decided_by=$3, decided_at=now(),
			    decision_note=COALESCE($4, decision_note)
			WHERE id=$1`, approvalID, decision, actorID, note); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	var ap models.Approval
	err = s.pool.QueryRow(ctx, `
		SELECT id, run_id, stage, status, requested_by, decided_by, justification,
		       decision_note, decided_at, timeout_at
		FROM approval WHERE id=$1`, approvalID).
		Scan(&ap.ID, &ap.RunID, &ap.Stage, &ap.Status, &ap.RequestedBy, &ap.DecidedBy,
			&ap.Justification, &ap.DecisionNote, &ap.DecidedAt, &ap.TimeoutAt)
	if err != nil {
		return nil, fmt.Errorf("reload approval: %w", err)
	}
	return &ap, nil
}

// roleSatisfies reports whether a project role clears a min_approver_role
// floor (nil floor: any project member, viewer included). Unknown or empty
// roles (non-members) never clear a floor — the helper is the single
// authority, callers must not rely on pre-filtering.
func roleSatisfies(role string, minRole *string) bool {
	switch role {
	case models.ProjRoleMaintainer:
		return true
	case models.ProjRoleDeveloper:
		return minRole == nil || *minRole == models.ProjRoleDeveloper
	case models.ProjRoleViewer:
		return minRole == nil
	default:
		return false
	}
}

func orRole(minRole *string) string {
	if minRole == nil {
		return "member"
	}
	return *minRole
}
