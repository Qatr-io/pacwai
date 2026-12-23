// Package domain implements the SDLC domain (M1): projects, agents, skills,
// policies, seeds and routines on top of the organization domain.
package domain

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Qatr-io/pacwai/internal/crypto"
	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
	"github.com/Qatr-io/pacwai/internal/runner"
)

var slugRE = regexp.MustCompile(`^[a-z][a-z0-9-]{1,39}$`)

// repoURLRE guards the project repository reference: M2's runner clones over
// http(s), so anything else is rejected at write time (empty = unlink).
var repoURLRE = regexp.MustCompile(`^https?://`)

// Service implements the SDLC domain.
type Service struct {
	pool   *pgxpool.Pool
	encKey []byte
	runner runner.Runner // stage runner for the engine; nil = engine idle
	// sessionRunner launches the interactive session pods (S11a-ii); nil =
	// sessions stay record-only (start/stop are no-ops on the pod side).
	sessionRunner runner.SessionRunner
	// sessionWorkspace serves the S11b workspace seam: the files inside a
	// running session pod and the diff capture that feeds push-to-seed. It
	// is a SEPARATE dependency from sessionRunner on purpose — the
	// lifecycle runner owns pod start/stop, the workspace runner owns what
	// happens inside the pod — so a build that wires only one of them is a
	// misconfiguration the workspace calls must report, not paper over.
	// nil = every workspace call fails closed.
	sessionWorkspace runner.SessionWorkspaceRunner
	// runTimeout is the per-run deadline stamped at insert (S5-a);
	// <=0 = default.
	runTimeout time.Duration
	// sessionStorageLeaseTxTimeout and sessionPodTeardownTimeout default to
	// the lease defaults. They are Service-scoped so regression tests
	// can shorten them without mutating process-global state.
	sessionStorageLeaseTxTimeout time.Duration
	sessionPodTeardownTimeout    time.Duration
	// AI proxy runtime is opt-in. The zero value preserves the historical
	// direct-provider session path; enabling it never falls back to that path.
	aiProxyEnabled bool
	aiProxyURL     string
}

// New builds the domain service. secretKey derives the AES key used to
// encrypt stored secrets at rest (model provider API keys, M2 S1).
func New(pool *pgxpool.Pool, secretKey string) (*Service, error) {
	key, err := crypto.KeyFromSecret(secretKey)
	if err != nil {
		return nil, err
	}
	return &Service{pool: pool, encKey: key}, nil
}

// SetRunner wires the stage runner used by the engine. Without it
// the engine tick is a no-op and queued seeds simply wait.
func (s *Service) SetRunner(r runner.Runner) { s.runner = r }

// SetSessionRunner wires the interactive-session pod runner (S11a-ii). This
// is required wiring: main.go always sets one (mock or k8s by
// PACWAI_RUNNER_MODE), and the session lifecycle calls it unconditionally —
// a session that starts without a runner is a misconfiguration, not a
// degraded mode.
func (s *Service) SetSessionRunner(r runner.SessionRunner) { s.sessionRunner = r }

// SetSessionWorkspaceRunner wires the session-workspace file/draft runner
// (S11b). This is required wiring for the workspace API: main sets it next
// to SetSessionRunner (the mock and the k8s runner both serve the lifecycle
// and the workspace seam). Until it is wired every file / draft / push call
// fails closed with a configuration error instead of pretending a pod has no
// files.
func (s *Service) SetSessionWorkspaceRunner(r runner.SessionWorkspaceRunner) {
	s.sessionWorkspace = r
}

// SetRunTimeout wires the per-run deadline stamped at run insert (S5-a);
// <=0 keeps the engine default.
func (s *Service) SetRunTimeout(d time.Duration) { s.runTimeout = d }

// ---------- projects ----------

// ProjectWithRole is a project plus the actor's effective role.
type ProjectWithRole struct {
	Project models.Project `json:"project"`
	Role    string         `json:"role"` // maintainer|developer|viewer, "" if only visible
}

// CreateProject creates a project owned by a team of the same workspace.
// The handler enforces "team admin or workspace admin" before calling this.
func (s *Service) CreateProject(ctx context.Context, wsID, teamID, name, slug, visibility, creatorID string) (*models.Project, error) {
	if !slugRE.MatchString(slug) {
		return nil, org.ErrInvalidf("invalid project slug %q (^[a-z][a-z0-9-]{1,39}$)", slug)
	}
	if name == "" {
		return nil, org.ErrInvalidf("name must not be empty")
	}
	if visibility != models.ProjectVisibilityPrivate && visibility != models.ProjectVisibilityWorkspace {
		return nil, org.ErrInvalidf("invalid visibility %q", visibility)
	}
	var tWSID string
	if err := s.pool.QueryRow(ctx, `SELECT workspace_id FROM team WHERE id=$1`, teamID).Scan(&tWSID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, org.ErrNotFoundf("team not found")
		}
		return nil, err
	}
	if tWSID != wsID {
		return nil, org.ErrNotFoundf("team not found in this workspace")
	}
	p := &models.Project{
		ID:          models.NewProjectID(),
		WorkspaceID: wsID,
		TeamID:      teamID,
		Name:        name,
		Slug:        slug,
		Visibility:  visibility,
		CreatedBy:   &creatorID,
	}
	// Project and creator membership commit together so the project never
	// exists without its maintainer grant.
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	_, err = tx.Exec(ctx, `
		INSERT INTO project (id, workspace_id, team_id, name, slug, visibility, created_by)
		VALUES ($1,$2,$3,$4,$5,$6,$7)`,
		p.ID, p.WorkspaceID, p.TeamID, p.Name, p.Slug, p.Visibility, creatorID)
	if err != nil {
		if isUniqueViolation(err) {
			return nil, org.ErrConflictf("project slug %q already taken in this workspace", slug)
		}
		return nil, fmt.Errorf("create project: %w", err)
	}
	// The creator becomes the project maintainer (if already a ws member;
	// the caller is guaranteed to be a team/ws admin of this workspace).
	var wsRole string
	if err := tx.QueryRow(ctx, `SELECT role FROM workspace_member
		WHERE workspace_id=$1 AND user_id=$2`, wsID, creatorID).Scan(&wsRole); err == nil {
		_, _ = tx.Exec(ctx, `
			INSERT INTO project_member (project_id, user_id, role) VALUES ($1,$2,$3)
			ON CONFLICT (project_id, user_id) DO NOTHING`,
			p.ID, creatorID, models.ProjRoleMaintainer)
	}
	return p, tx.Commit(ctx)
}

// ProjectRole returns the actor's role in a project ("" if not a member).
func (s *Service) ProjectRole(ctx context.Context, projectID, userID string) (string, error) {
	var role string
	err := s.pool.QueryRow(ctx, `
		SELECT role FROM project_member WHERE project_id=$1 AND user_id=$2`, projectID, userID).
		Scan(&role)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", nil
		}
		return "", err
	}
	return role, nil
}

// GetProject loads a project by ID.
func (s *Service) GetProject(ctx context.Context, id string) (*models.Project, error) {
	var p models.Project
	err := s.pool.QueryRow(ctx, `
		SELECT id, workspace_id, team_id, name, slug, repo_url, repo_provider,
		       visibility, created_by, created_at
		FROM project WHERE id=$1`, id).
		Scan(&p.ID, &p.WorkspaceID, &p.TeamID, &p.Name, &p.Slug, &p.RepoURL,
			&p.RepoProvider, &p.Visibility, &p.CreatedBy, &p.CreatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, org.ErrNotFoundf("project not found")
		}
		return nil, err
	}
	return &p, nil
}

// ListProjects lists the workspaces' projects the actor may see:
// every project for admins, plus visibility=workspace and their own private
// projects for members.
func (s *Service) ListProjects(ctx context.Context, wsID, userID string, isAdmin bool) ([]ProjectWithRole, error) {
	q := `
		SELECT p.id, p.workspace_id, p.team_id, p.name, p.slug, p.repo_url, p.repo_provider,
		       p.visibility, p.created_by, p.created_at,
		       COALESCE((SELECT role FROM project_member m
		                 WHERE m.project_id = p.id AND m.user_id = $2), '')
		FROM project p WHERE p.workspace_id=$1`
	if !isAdmin {
		q += ` AND (p.visibility='workspace'
		       OR EXISTS (SELECT 1 FROM project_member m2
		                  WHERE m2.project_id = p.id AND m2.user_id = $2))`
	}
	q += ` ORDER BY p.created_at, p.id`
	rows, err := s.pool.Query(ctx, q, wsID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ProjectWithRole{}
	for rows.Next() {
		var e ProjectWithRole
		if err := rows.Scan(&e.Project.ID, &e.Project.WorkspaceID, &e.Project.TeamID,
			&e.Project.Name, &e.Project.Slug, &e.Project.RepoURL, &e.Project.RepoProvider,
			&e.Project.Visibility, &e.Project.CreatedBy, &e.Project.CreatedAt, &e.Role); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// canSeeProject reports whether the actor may see the project at all
// (admins always; members by role or workspace visibility).
func canSeeProject(p *models.Project, role string, isAdmin bool) bool {
	if isAdmin {
		return true
	}
	if role != "" {
		return true
	}
	return p.Visibility == models.ProjectVisibilityWorkspace
}

// GetProjectFor loads a project and enforces visibility (404 otherwise).
func (s *Service) GetProjectFor(ctx context.Context, id, userID string, isAdmin bool) (*ProjectWithRole, error) {
	p, err := s.GetProject(ctx, id)
	if err != nil {
		return nil, err
	}
	role, err := s.ProjectRole(ctx, id, userID)
	if err != nil {
		return nil, err
	}
	if !canSeeProject(p, role, isAdmin) {
		return nil, org.ErrNotFoundf("project not found")
	}
	return &ProjectWithRole{Project: *p, Role: role}, nil
}

// PatchProjectFields are the updatable project fields.
type PatchProject struct {
	Name         *string
	Visibility   *string
	RepoURL      *string
	RepoProvider *string
}

// PatchProject updates project fields (maintainer or ws admin — handler).
// Legacy repo_url/repo_provider are compatible only while the project has no
// executable project_repo links. The guard and update share one transaction,
// and the project row lock serializes them with link insertion: a mixed
// name/visibility + legacy-repo request is refused atomically, while those
// non-repo fields remain usable when no legacy field is present.
func (s *Service) PatchProject(ctx context.Context, id string, f PatchProject) (*models.Project, error) {
	if f.Name != nil && *f.Name == "" {
		return nil, org.ErrInvalidf("name must not be empty")
	}
	if f.Visibility != nil && *f.Visibility != models.ProjectVisibilityPrivate &&
		*f.Visibility != models.ProjectVisibilityWorkspace {
		return nil, org.ErrInvalidf("invalid visibility %q", *f.Visibility)
	}
	if f.RepoURL != nil && *f.RepoURL != "" && !repoURLRE.MatchString(*f.RepoURL) {
		return nil, org.ErrInvalidf("repo_url must start with http:// or https://")
	}
	sets, args := []string{}, []any{}
	add := func(col string, v any) {
		args = append(args, v)
		sets = append(sets, fmt.Sprintf("%s=$%d", col, len(args)))
	}
	if f.Name != nil {
		add("name", *f.Name)
	}
	if f.Visibility != nil {
		add("visibility", *f.Visibility)
	}
	if f.RepoURL != nil {
		add("repo_url", *f.RepoURL)
	}
	if f.RepoProvider != nil {
		add("repo_provider", *f.RepoProvider)
	}
	if len(sets) == 0 {
		return s.GetProject(ctx, id)
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if f.RepoURL != nil || f.RepoProvider != nil {
		// FOR UPDATE conflicts with the KEY SHARE taken by project_repo's
		// project FK. Thus a concurrent link is either visible here (409) or
		// inserted after this transaction commits (legacy-first ordering).
		var lockedID string
		if err := tx.QueryRow(ctx, `SELECT id FROM project WHERE id=$1 FOR UPDATE`, id).Scan(&lockedID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, org.ErrNotFoundf("project not found")
			}
			return nil, err
		}
		var linked bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM project_repo WHERE project_id=$1)`, id).Scan(&linked); err != nil {
			return nil, err
		}
		if linked {
			return nil, org.ErrConflictf("legacy repo fields cannot be patched while project repo links exist; unlink them first")
		}
	}

	args = append(args, id)
	var p models.Project
	err = tx.QueryRow(ctx,
		`UPDATE project SET `+strings.Join(sets, ", ")+` WHERE id=$`+strconv.Itoa(len(args))+
			` RETURNING id, workspace_id, team_id, name, slug, repo_url, repo_provider,
			          visibility, created_by, created_at`, args...).
		Scan(&p.ID, &p.WorkspaceID, &p.TeamID, &p.Name, &p.Slug, &p.RepoURL,
			&p.RepoProvider, &p.Visibility, &p.CreatedBy, &p.CreatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, org.ErrNotFoundf("project not found")
		}
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &p, nil
}

// DeleteProject removes a project (cascades to members, seeds, runs). The
// FK cascade also removes its agent_session rows — so before the DELETE we
// tear down any session workspace pods, or they would be orphaned running
// with the users' credentials and no API path left to stop them.
//
// The teardown is GATED for persistent and lease-backed pods (plan §2, see
// session_project_teardown.go): the project, its session rows and its
// session_storage_lease rows are all retained when such a pod's absence
// cannot be confirmed, so a retry can finish the job. Ephemeral pods keep
// the historical best-effort behaviour. The stop pass hands the final
// transaction the set of gated coordinates it CONFIRMED gone; the final
// transaction (project FOR UPDATE, shared with the explicit lease cleanup)
// rechecks the state still named against that subset — an in-flight start's
// empty-coordinate lease or a coordinate that appeared between the passes
// aborts the deletion retryably instead of cascading under a live start.
func (s *Service) DeleteProject(ctx context.Context, id string) error {
	confirmed, err := s.stopProjectSessionPods(ctx, id)
	if err != nil {
		return err
	}
	return s.deleteProjectWithLeaseCleanup(ctx, id, confirmed)
}

// ---------- project members ----------

type ProjectMemberDetail struct {
	UserID      string `json:"user_id"`
	Email       string `json:"email"`
	DisplayName string `json:"display_name"`
	Role        string `json:"role"`
}

func (s *Service) ListProjectMembers(ctx context.Context, projectID string) ([]ProjectMemberDetail, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT m.user_id, m.role, u.email, u.display_name
		FROM project_member m JOIN users u ON u.id = m.user_id
		WHERE m.project_id=$1 ORDER BY m.created_at, m.user_id`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ProjectMemberDetail{}
	for rows.Next() {
		var d ProjectMemberDetail
		if err := rows.Scan(&d.UserID, &d.Role, &d.Email, &d.DisplayName); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// AddProjectMember adds an existing workspace member to the project.
func (s *Service) AddProjectMember(ctx context.Context, wsID, projectID, email, role string) (*ProjectMemberDetail, error) {
	if !validProjRole(role) {
		return nil, org.ErrInvalidf("invalid project role %q (maintainer|developer|viewer)", role)
	}
	var uID string
	err := s.pool.QueryRow(ctx, `SELECT id FROM users WHERE email=$1`, email).Scan(&uID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, org.ErrNotFoundf("no user with email %q", email)
		}
		return nil, err
	}
	var wsRole string
	err = s.pool.QueryRow(ctx, `SELECT role FROM workspace_member WHERE workspace_id=$1 AND user_id=$2`, wsID, uID).Scan(&wsRole)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, org.ErrInvalidf("user %q is not a member of this workspace", email)
		}
		return nil, err
	}
	_, err = s.pool.Exec(ctx, `
		INSERT INTO project_member (project_id, user_id, role) VALUES ($1,$2,$3)`,
		projectID, uID, role)
	if err != nil {
		if isUniqueViolation(err) {
			return nil, org.ErrConflictf("user %q is already a member", email)
		}
		return nil, err
	}
	var d ProjectMemberDetail
	_ = s.pool.QueryRow(ctx, `SELECT user_id, role, email, display_name
		FROM project_member m JOIN users u ON u.id=m.user_id
		WHERE m.project_id=$1 AND m.user_id=$2`, projectID, uID).
		Scan(&d.UserID, &d.Role, &d.Email, &d.DisplayName)
	return &d, nil
}

func (s *Service) PatchProjectMember(ctx context.Context, projectID, userID, role string) error {
	if !validProjRole(role) {
		return org.ErrInvalidf("invalid project role %q (maintainer|developer|viewer)", role)
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE project_member SET role=$3 WHERE project_id=$1 AND user_id=$2`, projectID, userID, role)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return org.ErrNotFoundf("member not found")
	}
	return nil
}

func (s *Service) RemoveProjectMember(ctx context.Context, projectID, userID string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM project_member WHERE project_id=$1 AND user_id=$2`, projectID, userID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return org.ErrNotFoundf("member not found")
	}
	return nil
}

func validProjRole(role string) bool {
	return role == models.ProjRoleMaintainer || role == models.ProjRoleDeveloper || role == models.ProjRoleViewer
}

// joinSets renders a SET clause body: "a=$1, b=$2".
func joinSets(sets []string) string { return strings.Join(sets, ", ") }

// itoa renders a placeholder position.
func itoa(n int) string { return strconv.Itoa(n) }

// ---------- helpers ----------

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}
