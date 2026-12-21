package org

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Qatr-io/pacwai/internal/auth"
	"github.com/Qatr-io/pacwai/internal/models"
)

var slugRE = regexp.MustCompile(`^[a-z][a-z0-9-]{1,39}$`)

// Service implements the organization domain on top of Postgres.
type Service struct {
	pool *pgxpool.Pool
}

// New builds the org service.
func New(pool *pgxpool.Pool) *Service { return &Service{pool: pool} }

// ---------- users ----------

// User is an authenticated account.
type User = models.User

// Team is a workspace team.
type Team = models.Team

// CreateUser inserts a user (bootstrap: first user becomes instance admin).
func (s *Service) CreateUser(ctx context.Context, email, passwordHash, displayName, orgRole string, createdByID *string) (*User, error) {
	u := &User{
		ID:             models.NewUserID(),
		Email:          email,
		DisplayName:    displayName,
		OrgRole:        orgRole,
		Status:         models.UserStatusActive,
		PreferredAgent: models.PreferredAgentOpenCode,
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO users (id, email, password_hash, display_name, org_role, preferred_agent, created_by)
		VALUES ($1,$2,$3,$4,$5,$6,$7)`,
		u.ID, email, passwordHash, displayName, orgRole, u.PreferredAgent, createdByID)
	if err != nil {
		if isUniqueViolation(err) {
			return nil, ErrConflict.newf("email %q already registered", email)
		}
		return nil, fmt.Errorf("create user: %w", err)
	}
	return u, nil
}

// IsInstanceEmpty reports whether no user exists yet (bootstrap check).
func (s *Service) IsInstanceEmpty(ctx context.Context) (bool, error) {
	var n int
	err := s.pool.QueryRow(ctx, `SELECT count(*) FROM users`).Scan(&n)
	return n == 0, err
}

// GetUser loads a user by ID.
func (s *Service) GetUser(ctx context.Context, id string) (*User, error) {
	var u User
	err := s.pool.QueryRow(ctx, `
		SELECT id, email, display_name, org_role, status, preferred_agent, created_at
		FROM users WHERE id=$1`, id).
		Scan(&u.ID, &u.Email, &u.DisplayName, &u.OrgRole, &u.Status, &u.PreferredAgent, &u.CreatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound.newf("user not found")
		}
		return nil, err
	}
	return &u, nil
}

// GetUserByEmail loads a user by email (case-insensitive), including the
// password hash for credential verification.
func (s *Service) GetUserByEmail(ctx context.Context, email string) (*User, error) {
	var u User
	err := s.pool.QueryRow(ctx, `
		SELECT id, email, password_hash, display_name, org_role, status, preferred_agent, created_at
		FROM users WHERE email=$1`, email).
		Scan(&u.ID, &u.Email, &u.PasswordHash, &u.DisplayName, &u.OrgRole, &u.Status, &u.PreferredAgent, &u.CreatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound.newf("no user with email %q", email)
		}
		return nil, err
	}
	return &u, nil
}

// ListUsers returns all users (instance admin).
func (s *Service) ListUsers(ctx context.Context) ([]User, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, email, display_name, org_role, status, preferred_agent, created_at
		FROM users ORDER BY created_at, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []User{}
	for rows.Next() {
		var u User
		if err := rows.Scan(&u.ID, &u.Email, &u.DisplayName, &u.OrgRole, &u.Status, &u.PreferredAgent, &u.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// SetUserRole changes a user's instance role (admin instance only).
// Demoting the last living instance admin is refused (lockout guard).
func (s *Service) SetUserRole(ctx context.Context, id, role string) error {
	if role != models.OrgRoleAdmin && role != models.OrgRoleMember {
		return ErrInvalid.newf("invalid org role %q", role)
	}
	var curRole, curStatus string
	err := s.pool.QueryRow(ctx, `SELECT org_role, status FROM users WHERE id=$1`, id).Scan(&curRole, &curStatus)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound.newf("user not found")
		}
		return err
	}
	if curRole == models.OrgRoleAdmin && role != models.OrgRoleAdmin && curStatus == models.UserStatusActive {
		// A suspended target holds no active admin power; demoting them
		// cannot lock the instance out. Otherwise refuse when no other
		// living admin exists.
		var n int
		if err := s.pool.QueryRow(ctx, `
			SELECT count(*) FROM users
			WHERE org_role='admin' AND status='active' AND id <> $1`, id).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			return ErrInvalid.newf("cannot demote the last instance admin")
		}
	}
	tag, err := s.pool.Exec(ctx, `UPDATE users SET org_role=$2, updated_at=now() WHERE id=$1`, id, role)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound.newf("user not found")
	}
	return nil
}

// SetUserStatus suspends or reactivates a user. actorID guards against
// changing one's own status (which could lock the actor out mid-request).
func (s *Service) SetUserStatus(ctx context.Context, actorID, id, status string) error {
	if status != models.UserStatusActive && status != models.UserStatusSuspended {
		return ErrInvalid.newf("invalid status %q", status)
	}
	if id == actorID {
		return ErrInvalid.newf("cannot change your own status")
	}
	tag, err := s.pool.Exec(ctx, `UPDATE users SET status=$2, updated_at=now() WHERE id=$1`, id, status)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound.newf("user not found")
	}
	return nil
}

// ---------- PATs (personal domain) ----------

// CreatePAT mints a token; the plaintext is returned once.
func (s *Service) CreatePAT(ctx context.Context, userID, name string, expiresAt *time.Time) (*models.PAT, error) {
	plaintext, hash, err := auth.GeneratePAT()
	if err != nil {
		return nil, err
	}
	p := &models.PAT{
		ID:        models.NewPATID(),
		UserID:    userID,
		Name:      name,
		Token:     plaintext,
		ExpiresAt: expiresAt,
	}
	_, err = s.pool.Exec(ctx, `
		INSERT INTO pat (id, user_id, name, token_hash, expires_at)
		VALUES ($1,$2,$3,$4,$5)`, p.ID, userID, name, hash, expiresAt)
	if err != nil {
		return nil, fmt.Errorf("create pat: %w", err)
	}
	return p, nil
}

// ListPats returns the actor's tokens (no hashes, no plaintext).
func (s *Service) ListPats(ctx context.Context, userID string) ([]models.PAT, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, user_id, name, expires_at, created_at
		FROM pat WHERE user_id=$1 ORDER BY created_at DESC, id DESC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []models.PAT{}
	for rows.Next() {
		var p models.PAT
		if err := rows.Scan(&p.ID, &p.UserID, &p.Name, &p.ExpiresAt, &p.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// DeletePAT revokes a token owned by the actor.
func (s *Service) DeletePAT(ctx context.Context, userID, id string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM pat WHERE id=$1 AND user_id=$2`, id, userID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound.newf("token not found")
	}
	return nil
}

// LookupPAT resolves a token hash to a user ID (auth path).
func (s *Service) LookupPAT(ctx context.Context, hash string) (string, error) {
	var (
		userID    string
		expiresAt *time.Time
	)
	err := s.pool.QueryRow(ctx, `
		SELECT user_id, expires_at FROM pat WHERE token_hash=$1`, hash).
		Scan(&userID, &expiresAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", ErrNotFound.newf("invalid token")
		}
		return "", err
	}
	if expiresAt != nil && expiresAt.Before(time.Now()) {
		return "", ErrNotFound.newf("token expired")
	}
	// Audit trail; best effort — a failure here must not reject the token.
	_, _ = s.pool.Exec(ctx, `UPDATE pat SET last_used_at=now() WHERE token_hash=$1`, hash)
	return userID, nil
}

// ---------- workspaces ----------

// WorkspaceWithRole is a workspace plus the actor's role and counters.
type WorkspaceWithRole struct {
	Workspace   models.Workspace `json:"workspace"`
	Role        string           `json:"role"`
	TeamCount   int              `json:"team_count"`
	MemberCount int              `json:"member_count"`
}

// CreateWorkspace creates a workspace and makes the creator its admin.
func (s *Service) CreateWorkspace(ctx context.Context, slug, name, creatorID string) (*models.Workspace, error) {
	if !slugRE.MatchString(slug) {
		return nil, ErrInvalid.newf("invalid workspace slug %q (^[a-z][a-z0-9-]{1,39}$)", slug)
	}
	if name == "" {
		return nil, ErrInvalid.newf("name must not be empty")
	}
	ws := &models.Workspace{
		ID:        models.NewWorkspaceID(),
		Slug:      slug,
		Name:      name,
		Status:    models.WSStatusActive,
		CreatedBy: &creatorID,
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `
		INSERT INTO workspace (id, slug, name, created_by) VALUES ($1,$2,$3,$4)`,
		ws.ID, ws.Slug, ws.Name, creatorID); err != nil {
		if isUniqueViolation(err) {
			return nil, ErrConflict.newf("workspace slug %q already taken", slug)
		}
		return nil, fmt.Errorf("create workspace: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO workspace_member (workspace_id, user_id, role) VALUES ($1,$2,$3)`,
		ws.ID, creatorID, models.WSRoleAdmin); err != nil {
		return nil, fmt.Errorf("add creator: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return ws, nil
}

// GetWorkspaceRef resolves a workspace by ID (wsp_…) or slug.
func (s *Service) GetWorkspaceRef(ctx context.Context, ref string) (*models.Workspace, error) {
	var w models.Workspace
	q := `SELECT id, slug, name, status, settings, created_by, created_at FROM workspace WHERE `
	var arg any
	if len(ref) > 4 && ref[:4] == "wsp_" {
		q += "id=$1"
		arg = ref
	} else {
		q += "slug=$1"
		arg = ref
	}
	err := s.pool.QueryRow(ctx, q, arg).
		Scan(&w.ID, &w.Slug, &w.Name, &w.Status, &w.Settings, &w.CreatedBy, &w.CreatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound.newf("workspace not found")
		}
		return nil, err
	}
	return &w, nil
}

// GetWorkspaceID loads a workspace by ID.
func (s *Service) GetWorkspaceID(ctx context.Context, id string) (*models.Workspace, error) {
	var w models.Workspace
	err := s.pool.QueryRow(ctx, `
		SELECT id, slug, name, status, settings, created_by, created_at FROM workspace WHERE id=$1`, id).
		Scan(&w.ID, &w.Slug, &w.Name, &w.Status, &w.Settings, &w.CreatedBy, &w.CreatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound.newf("workspace not found")
		}
		return nil, err
	}
	return &w, nil
}

// ListWorkspacesForUser returns the workspaces the user belongs to, with role.
func (s *Service) ListWorkspacesForUser(ctx context.Context, userID string) ([]WorkspaceWithRole, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT w.id, w.slug, w.name, w.status, w.settings, w.created_by, w.created_at, m.role,
		       (SELECT count(*) FROM team t WHERE t.workspace_id = w.id),
		       (SELECT count(*) FROM workspace_member x WHERE x.workspace_id = w.id)
		FROM workspace w
		JOIN workspace_member m ON m.workspace_id = w.id AND m.user_id = $1
		ORDER BY w.created_at, w.id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []WorkspaceWithRole{}
	for rows.Next() {
		var e WorkspaceWithRole
		if err := rows.Scan(&e.Workspace.ID, &e.Workspace.Slug, &e.Workspace.Name,
			&e.Workspace.Status, &e.Workspace.Settings, &e.Workspace.CreatedBy, &e.Workspace.CreatedAt,
			&e.Role, &e.TeamCount, &e.MemberCount); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// ListAllWorkspaces returns every workspace (instance admin).
func (s *Service) ListAllWorkspaces(ctx context.Context) ([]models.Workspace, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, slug, name, status, settings, created_by, created_at
		FROM workspace ORDER BY created_at, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []models.Workspace{}
	for rows.Next() {
		var w models.Workspace
		if err := rows.Scan(&w.ID, &w.Slug, &w.Name, &w.Status, &w.Settings, &w.CreatedBy, &w.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// PatchWorkspace updates name, status and/or settings (workspace admin).
// Settings, when provided, replaces the whole settings object.
func (s *Service) PatchWorkspace(ctx context.Context, id string, name *string, status *string, settings *models.WorkspaceSettings) (*models.Workspace, error) {
	if name != nil && *name == "" {
		return nil, ErrInvalid.newf("name must not be empty")
	}
	if status != nil {
		switch *status {
		case models.WSStatusActive, models.WSStatusSuspended, models.WSStatusArchived:
		default:
			return nil, ErrInvalid.newf("invalid status %q", *status)
		}
	}
	if name == nil && status == nil && settings == nil {
		return s.GetWorkspaceID(ctx, id)
	}
	sets := []string{}
	args := []any{}
	add := func(col string, v any) {
		args = append(args, v)
		sets = append(sets, fmt.Sprintf("%s=$%d", col, len(args)))
	}
	if name != nil {
		add("name", *name)
	}
	if status != nil {
		add("status", *status)
		if *status == models.WSStatusArchived {
			add("archived_at", time.Now())
		}
	}
	if settings != nil {
		b, err := json.Marshal(settings)
		if err != nil {
			return nil, err
		}
		add("settings", b)
	}
	args = append(args, id)
	var w models.Workspace
	err := s.pool.QueryRow(ctx,
		`UPDATE workspace SET `+strings.Join(sets, ", ")+` WHERE id=$`+strconv.Itoa(len(args))+
			` RETURNING id, slug, name, status, settings, created_by, created_at`, args...).
		Scan(&w.ID, &w.Slug, &w.Name, &w.Status, &w.Settings, &w.CreatedBy, &w.CreatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound.newf("workspace not found")
		}
		return nil, err
	}
	return &w, nil
}

// ---------- workspace members ----------

// MemberDetail is a membership with account info (shared by ws and teams).
type MemberDetail struct {
	UserID      string `json:"user_id"`
	Email       string `json:"email"`
	DisplayName string `json:"display_name"`
	Role        string `json:"role"`
	Source      string `json:"source"`
}

const memberQueryCols = `m.user_id, m.role, m.source, u.email, u.display_name`

// ListWorkspaceMembers lists members with their account info.
func (s *Service) ListWorkspaceMembers(ctx context.Context, wsID string) ([]MemberDetail, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT `+memberQueryCols+`
		FROM workspace_member m JOIN users u ON u.id = m.user_id
		WHERE m.workspace_id=$1 ORDER BY m.created_at, m.user_id`, wsID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMembers(rows)
}

func scanMembers(rows pgx.Rows) ([]MemberDetail, error) {
	out := []MemberDetail{}
	for rows.Next() {
		var d MemberDetail
		if err := rows.Scan(&d.UserID, &d.Role, &d.Source, &d.Email, &d.DisplayName); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// WorkspaceMembership returns the actor's role in a workspace ("" if none).
func (s *Service) WorkspaceMembership(ctx context.Context, wsID, userID string) (string, error) {
	var role string
	err := s.pool.QueryRow(ctx, `
		SELECT role FROM workspace_member WHERE workspace_id=$1 AND user_id=$2`, wsID, userID).
		Scan(&role)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", nil
		}
		return "", err
	}
	return role, nil
}

// AddWorkspaceMember adds an existing user to a workspace.
func (s *Service) AddWorkspaceMember(ctx context.Context, wsID, email, role string) (*MemberDetail, error) {
	if role != models.WSRoleAdmin && role != models.WSRoleMember {
		return nil, ErrInvalid.newf("invalid role %q", role)
	}
	u, err := s.GetUserByEmail(ctx, email)
	if err != nil {
		return nil, err
	}
	_, err = s.pool.Exec(ctx, `
		INSERT INTO workspace_member (workspace_id, user_id, role) VALUES ($1,$2,$3)`,
		wsID, u.ID, role)
	if err != nil {
		if isUniqueViolation(err) {
			return nil, ErrConflict.newf("user %q is already a member", email)
		}
		return nil, err
	}
	return &MemberDetail{UserID: u.ID, Email: u.Email, DisplayName: u.DisplayName, Role: role, Source: models.SourceManual}, nil
}

const (
	qCountWSAdmins = `SELECT count(*) FROM workspace_member m
	JOIN users u ON u.id = m.user_id AND u.status = 'active'
	WHERE m.workspace_id=$1 AND m.role='admin' AND m.user_id <> $2`
	qCountTeamAdmins = `SELECT count(*) FROM team_member m
	JOIN users u ON u.id = m.user_id AND u.status = 'active'
	WHERE m.team_id=$1 AND m.role='admin' AND m.user_id <> $2`
)

func (s *Service) countLivingAdmins(ctx context.Context, query, scopeID, excludeID string) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, query, scopeID, excludeID).Scan(&n)
	return n, err
}

// guardLastAdmin returns a 422 (ErrInvalid) if removing/demoting userID
// would leave the scope without a living admin. A suspended target holds no
// active power, so the guard does not apply to them; the count excludes the
// target and only active admins.
func (s *Service) guardLastAdmin(ctx context.Context, query, scopeID, userID, currentRole, newRole string) error {
	if currentRole != models.WSRoleAdmin || newRole == models.WSRoleAdmin {
		return nil
	}
	var status string
	err := s.pool.QueryRow(ctx, `SELECT status FROM users WHERE id=$1`, userID).Scan(&status)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound.newf("user not found")
		}
		return err
	}
	if status != models.UserStatusActive {
		return nil
	}
	n, err := s.countLivingAdmins(ctx, query, scopeID, userID)
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrInvalid.newf("cannot remove or demote the last admin")
	}
	return nil
}

// PatchWorkspaceMember changes a member's role (last-admin guarded).
func (s *Service) PatchWorkspaceMember(ctx context.Context, wsID, userID, newRole string) error {
	if newRole != models.WSRoleAdmin && newRole != models.WSRoleMember {
		return ErrInvalid.newf("invalid role %q", newRole)
	}
	var curRole string
	err := s.pool.QueryRow(ctx, `
		SELECT role FROM workspace_member WHERE workspace_id=$1 AND user_id=$2`, wsID, userID).
		Scan(&curRole)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound.newf("member not found")
		}
		return err
	}
	if err := s.guardLastAdmin(ctx, qCountWSAdmins, wsID, userID, curRole, newRole); err != nil {
		return err
	}
	_, err = s.pool.Exec(ctx, `
		UPDATE workspace_member SET role=$3 WHERE workspace_id=$1 AND user_id=$2`, wsID, userID, newRole)
	return err
}

// RemoveWorkspaceMember removes a member (last-admin guarded). Team and
// project memberships inside the workspace cascade so no grant outlives the
// workspace membership.
func (s *Service) RemoveWorkspaceMember(ctx context.Context, wsID, userID string) error {
	var role string
	err := s.pool.QueryRow(ctx, `
		SELECT role FROM workspace_member WHERE workspace_id=$1 AND user_id=$2`, wsID, userID).
		Scan(&role)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound.newf("member not found")
		}
		return err
	}
	if err := s.guardLastAdmin(ctx, qCountWSAdmins, wsID, userID, role, ""); err != nil {
		return err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `
		DELETE FROM team_member WHERE user_id=$1
		AND team_id IN (SELECT id FROM team WHERE workspace_id=$2)`, userID, wsID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		DELETE FROM project_member WHERE user_id=$1
		AND project_id IN (SELECT id FROM project WHERE workspace_id=$2)`, userID, wsID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		DELETE FROM workspace_member WHERE workspace_id=$1 AND user_id=$2`, wsID, userID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ---------- teams ----------

// CreateTeam creates a team; the creator becomes its admin.
func (s *Service) CreateTeam(ctx context.Context, wsID, slug, name, creatorID string) (*models.Team, error) {
	if !slugRE.MatchString(slug) {
		return nil, ErrInvalid.newf("invalid team slug %q", slug)
	}
	if name == "" {
		return nil, ErrInvalid.newf("name must not be empty")
	}
	t := &models.Team{
		ID:          models.NewTeamID(),
		WorkspaceID: wsID,
		Slug:        slug,
		Name:        name,
		CreatedBy:   &creatorID,
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `
		INSERT INTO team (id, workspace_id, slug, name, created_by) VALUES ($1,$2,$3,$4,$5)`,
		t.ID, wsID, slug, name, creatorID); err != nil {
		if isUniqueViolation(err) {
			return nil, ErrConflict.newf("team slug %q already taken in this workspace", slug)
		}
		return nil, fmt.Errorf("create team: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO team_member (team_id, user_id, role) VALUES ($1,$2,$3)`,
		t.ID, creatorID, models.WSRoleAdmin); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return t, nil
}

// GetTeam loads a team by ID.
func (s *Service) GetTeam(ctx context.Context, id string) (*models.Team, error) {
	var t models.Team
	err := s.pool.QueryRow(ctx, `
		SELECT id, workspace_id, slug, name, created_by, created_at FROM team WHERE id=$1`, id).
		Scan(&t.ID, &t.WorkspaceID, &t.Slug, &t.Name, &t.CreatedBy, &t.CreatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound.newf("team not found")
		}
		return nil, err
	}
	return &t, nil
}

// ListTeams lists a workspace's teams with member counts.
func (s *Service) ListTeams(ctx context.Context, wsID string) ([]models.Team, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT t.id, t.workspace_id, t.slug, t.name, t.created_by, t.created_at,
		       (SELECT count(*) FROM team_member m WHERE m.team_id = t.id)
		FROM team t WHERE t.workspace_id=$1 ORDER BY t.created_at, t.id`, wsID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []models.Team{}
	for rows.Next() {
		var t models.Team
		if err := rows.Scan(&t.ID, &t.WorkspaceID, &t.Slug, &t.Name, &t.CreatedBy, &t.CreatedAt, &t.MemberCount); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// TeamForUser is a team with the actor's role in it (for /me).
type TeamForUser struct {
	Team models.Team `json:"team"`
	Role string      `json:"role"`
}

// ListTeamsForUser returns every team the user belongs to.
func (s *Service) ListTeamsForUser(ctx context.Context, userID string) ([]TeamForUser, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT t.id, t.workspace_id, t.slug, t.name, t.created_by, t.created_at, m.role
		FROM team t
		JOIN team_member m ON m.team_id = t.id AND m.user_id = $1
		ORDER BY t.created_at, t.id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []TeamForUser{}
	for rows.Next() {
		var e TeamForUser
		if err := rows.Scan(&e.Team.ID, &e.Team.WorkspaceID, &e.Team.Slug, &e.Team.Name,
			&e.Team.CreatedBy, &e.Team.CreatedAt, &e.Role); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// TeamMembership returns the actor's role in a team ("" if none).
func (s *Service) TeamMembership(ctx context.Context, teamID, userID string) (string, error) {
	var role string
	err := s.pool.QueryRow(ctx, `
		SELECT role FROM team_member WHERE team_id=$1 AND user_id=$2`, teamID, userID).
		Scan(&role)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", nil
		}
		return "", err
	}
	return role, nil
}

// PatchTeam renames a team.
func (s *Service) PatchTeam(ctx context.Context, id, name string) (*models.Team, error) {
	if name == "" {
		return nil, ErrInvalid.newf("name must not be empty")
	}
	t, err := s.GetTeam(ctx, id)
	if err != nil {
		return nil, err
	}
	if _, err := s.pool.Exec(ctx, `UPDATE team SET name=$2 WHERE id=$1`, id, name); err != nil {
		return nil, err
	}
	t.Name = name
	return t, nil
}

// DeleteTeam removes a team; only while it has no members.
func (s *Service) DeleteTeam(ctx context.Context, id string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM team WHERE id=$1 AND NOT EXISTS
		(SELECT 1 FROM team_member WHERE team_id=$1)`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		var empty bool
		if err := s.pool.QueryRow(ctx, `SELECT NOT EXISTS(SELECT 1 FROM team WHERE id=$1)`, id).Scan(&empty); err != nil {
			return err
		}
		if empty {
			return ErrNotFound.newf("team not found")
		}
		return ErrInvalid.newf("cannot delete a team with members; remove its members first")
	}
	return nil
}

// ListTeamMembers lists a team's members with account info.
func (s *Service) ListTeamMembers(ctx context.Context, teamID string) ([]MemberDetail, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT `+memberQueryCols+`
		FROM team_member m JOIN users u ON u.id = m.user_id
		WHERE m.team_id=$1 ORDER BY m.created_at, m.user_id`, teamID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMembers(rows)
}

// AddTeamMember adds a workspace member to a team.
func (s *Service) AddTeamMember(ctx context.Context, teamID, email, role string) (*MemberDetail, error) {
	if role != models.WSRoleAdmin && role != models.WSRoleMember {
		return nil, ErrInvalid.newf("invalid role %q", role)
	}
	t, err := s.GetTeam(ctx, teamID)
	if err != nil {
		return nil, err
	}
	u, err := s.GetUserByEmail(ctx, email)
	if err != nil {
		return nil, err
	}
	wsRole, err := s.WorkspaceMembership(ctx, t.WorkspaceID, u.ID)
	if err != nil {
		return nil, err
	}
	if wsRole == "" {
		return nil, ErrInvalid.newf("%q is not a member of the workspace", email)
	}
	_, err = s.pool.Exec(ctx, `
		INSERT INTO team_member (team_id, user_id, role) VALUES ($1,$2,$3)`,
		teamID, u.ID, role)
	if err != nil {
		if isUniqueViolation(err) {
			return nil, ErrConflict.newf("user %q is already in this team", email)
		}
		return nil, err
	}
	return &MemberDetail{UserID: u.ID, Email: u.Email, DisplayName: u.DisplayName, Role: role, Source: models.SourceManual}, nil
}

// PatchTeamMember changes a team member's role (last-admin guarded).
func (s *Service) PatchTeamMember(ctx context.Context, teamID, userID, newRole string) error {
	if newRole != models.WSRoleAdmin && newRole != models.WSRoleMember {
		return ErrInvalid.newf("invalid role %q", newRole)
	}
	var curRole string
	err := s.pool.QueryRow(ctx, `
		SELECT role FROM team_member WHERE team_id=$1 AND user_id=$2`, teamID, userID).
		Scan(&curRole)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound.newf("member not found")
		}
		return err
	}
	if err := s.guardLastAdmin(ctx, qCountTeamAdmins, teamID, userID, curRole, newRole); err != nil {
		return err
	}
	_, err = s.pool.Exec(ctx, `
		UPDATE team_member SET role=$3 WHERE team_id=$1 AND user_id=$2`, teamID, userID, newRole)
	return err
}

// RemoveTeamMember removes a team member (last-admin guarded).
func (s *Service) RemoveTeamMember(ctx context.Context, teamID, userID string) error {
	var role string
	err := s.pool.QueryRow(ctx, `
		SELECT role FROM team_member WHERE team_id=$1 AND user_id=$2`, teamID, userID).
		Scan(&role)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound.newf("member not found")
		}
		return err
	}
	if err := s.guardLastAdmin(ctx, qCountTeamAdmins, teamID, userID, role, ""); err != nil {
		return err
	}
	_, err = s.pool.Exec(ctx, `
		DELETE FROM team_member WHERE team_id=$1 AND user_id=$2`, teamID, userID)
	return err
}

// ---------- SSO group bindings (managed from M0, active in M3) ----------

// ListSsoBindings lists a workspace's bindings.
func (s *Service) ListSsoBindings(ctx context.Context, wsID string) ([]models.SsoGroupBinding, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, workspace_id, group_claim, team_id, role, created_at
		FROM sso_group_binding WHERE workspace_id=$1 ORDER BY created_at, id`, wsID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []models.SsoGroupBinding{}
	for rows.Next() {
		var b models.SsoGroupBinding
		if err := rows.Scan(&b.ID, &b.WorkspaceID, &b.GroupClaim, &b.TeamID, &b.Role, &b.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// AddSsoBinding maps a group claim to a workspace- or team-level role.
func (s *Service) AddSsoBinding(ctx context.Context, wsID, groupClaim, role string, teamID *string) (*models.SsoGroupBinding, error) {
	if groupClaim == "" {
		return nil, ErrInvalid.newf("group_claim must not be empty")
	}
	if role != models.WSRoleAdmin && role != models.WSRoleMember {
		return nil, ErrInvalid.newf("invalid role %q", role)
	}
	if teamID != nil {
		t, err := s.GetTeam(ctx, *teamID)
		if err != nil {
			return nil, err
		}
		if t.WorkspaceID != wsID {
			return nil, ErrNotFound.newf("team not found in this workspace")
		}
	}
	b := &models.SsoGroupBinding{
		ID:          models.NewSsoBindingID(),
		WorkspaceID: wsID,
		GroupClaim:  groupClaim,
		TeamID:      teamID,
		Role:        role,
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO sso_group_binding (id, workspace_id, group_claim, team_id, role)
		VALUES ($1,$2,$3,$4,$5)`, b.ID, wsID, groupClaim, teamID, role)
	if err != nil {
		if isUniqueViolation(err) {
			return nil, ErrConflict.newf("binding for group %q already exists", groupClaim)
		}
		return nil, err
	}
	return b, nil
}

// DeleteSsoBinding removes a binding.
func (s *Service) DeleteSsoBinding(ctx context.Context, wsID, id string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM sso_group_binding WHERE id=$1 AND workspace_id=$2`, id, wsID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound.newf("binding not found")
	}
	return nil
}

// ---------- helpers ----------

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}
