// M2 S11 agent sessions: the user's interactive code-agent sessions,
// their own git credential, and their VS Code profile.
//
// The governing invariant is OWNER-ONLY: a session belongs to its
// creator and is invisible to everyone else — including project
// maintainers (the personal domain follows the user, the same rule
// personal agents already follow). Every read/write below is therefore
// scoped by user_id, and a foreign session id 404s rather than leaking
// existence. Scope enforcement on the project side lives in the handlers
// (projectScope); these methods take the project id so a session id from
// another project 404s too.
//
// Credentials (user_secret) are AES-256-GCM at rest — the model_provider
// / repo convention — and the plaintext is write-only: API responses never
// return it. Decryption for session-container injection lands with the pod
// lifecycle (S11a-ii).
package domain

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Qatr-io/pacwai/internal/crypto"
	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
	"github.com/Qatr-io/pacwai/internal/runner"
)

// ---------- user secrets ----------

// validSecretKind reports whether kind is the one credential class a
// session launches with (the user's git PAT).
func validSecretKind(kind string) bool {
	return kind == models.SecretKindGit
}

// validatePreferredAgent is the allow-list for the coding runtime stored on
// the account. Keep this check in the domain: the value is later handed to
// the session runner and must never be an arbitrary string from the browser.
func validatePreferredAgent(agent string) error {
	if agent != models.PreferredAgentOpenCode {
		return org.ErrInvalidf("preferred_agent must be %q", models.PreferredAgentOpenCode)
	}
	return nil
}

// SetPreferredAgent updates only the caller's account preference. The
// handler supplies actorID; no client-provided user ID is accepted.
func (s *Service) SetPreferredAgent(ctx context.Context, userID, agent string) error {
	if err := validatePreferredAgent(agent); err != nil {
		return err
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE users SET preferred_agent=$2, updated_at=now() WHERE id=$1`, userID, agent)
	if err != nil {
		return fmt.Errorf("set preferred agent: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return org.ErrNotFoundf("user not found")
	}
	return nil
}

// getPreferredAgent resolves the runtime used for a new session launch.
func (s *Service) getPreferredAgent(ctx context.Context, userID string) (string, error) {
	var agent string
	err := s.pool.QueryRow(ctx, `SELECT preferred_agent FROM users WHERE id=$1`, userID).Scan(&agent)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", org.ErrNotFoundf("user not found")
	}
	if err != nil {
		return "", err
	}
	if err := validatePreferredAgent(agent); err != nil {
		return "", fmt.Errorf("stored account preference: %w", err)
	}
	return agent, nil
}

// CreateUserSecret stores one of the user's credentials, encrypted at
// rest. The plaintext is the caller's own write-only token and is never
// echoed by the handler; a second secret of the same kind conflicts —
// revoke (delete) then re-create to rotate.
func (s *Service) CreateUserSecret(ctx context.Context, userID, kind, token string) (*models.UserSecret, error) {
	if !validSecretKind(kind) {
		return nil, org.ErrInvalidf("kind must be %q", models.SecretKindGit)
	}
	if token == "" {
		return nil, org.ErrInvalidf("token must not be empty")
	}
	enc, err := crypto.Encrypt(s.encKey, token)
	if err != nil {
		return nil, fmt.Errorf("encrypt user secret: %w", err)
	}
	sec := &models.UserSecret{
		ID:             models.NewUserSecretID(),
		UserID:         userID,
		Kind:           kind,
		TokenEncrypted: enc,
	}
	err = s.pool.QueryRow(ctx, `
		INSERT INTO user_secret (id, user_id, kind, token_encrypted)
		VALUES ($1,$2,$3,$4) RETURNING created_at, updated_at`,
		sec.ID, userID, kind, enc).Scan(&sec.CreatedAt, &sec.UpdatedAt)
	if err != nil {
		if isUniqueViolation(err) {
			return nil, org.ErrConflictf("a %s credential is already stored — delete it first to rotate", kind)
		}
		return nil, fmt.Errorf("create user secret: %w", err)
	}
	return sec, nil
}

// ListUserSecrets lists the user's stored credentials (metadata only —
// TokenEncrypted is json:"-" and never leaves the domain encrypted).
func (s *Service) ListUserSecrets(ctx context.Context, userID string) ([]models.UserSecret, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, user_id, kind, token_encrypted, created_at, updated_at
		FROM user_secret WHERE user_id=$1 ORDER BY kind`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []models.UserSecret{}
	for rows.Next() {
		var sec models.UserSecret
		if err := rows.Scan(&sec.ID, &sec.UserID, &sec.Kind, &sec.TokenEncrypted,
			&sec.CreatedAt, &sec.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, sec)
	}
	return out, rows.Err()
}

// DeleteUserSecret revokes one credential (by kind — the natural key,
// UNIQUE(user_id, kind)). Idempotent against a missing row is NOT the
// behaviour: a 404 tells the caller the revoke targeted nothing.
func (s *Service) DeleteUserSecret(ctx context.Context, userID, kind string) error {
	tag, err := s.pool.Exec(ctx,
		`DELETE FROM user_secret WHERE user_id=$1 AND kind=$2`, userID, kind)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return org.ErrNotFoundf("no %s credential stored", kind)
	}
	return nil
}

// ---------- VS Code profile ----------

// GetVSCodeProfile returns the user's editor profile, lazily creating the
// default row (empty extensions, empty settings) on first access so the
// caller always gets a usable profile.
func (s *Service) GetVSCodeProfile(ctx context.Context, userID string) (*models.VSCodeProfile, error) {
	if _, err := s.pool.Exec(ctx, `
		INSERT INTO vscode_profile (user_id) VALUES ($1)
		ON CONFLICT (user_id) DO NOTHING`, userID); err != nil {
		return nil, fmt.Errorf("ensure vscode profile: %w", err)
	}
	return s.loadVSCodeProfile(ctx, userID)
}

// PutVSCodeProfile upserts the user's extensions + settings.
func (s *Service) PutVSCodeProfile(ctx context.Context, userID string, extensions []string, settings map[string]any) (*models.VSCodeProfile, error) {
	if extensions == nil {
		extensions = []string{}
	}
	if settings == nil {
		settings = map[string]any{}
	}
	extJSON, err := json.Marshal(extensions)
	if err != nil {
		return nil, fmt.Errorf("encode extensions: %w", err)
	}
	setJSON, err := json.Marshal(settings)
	if err != nil {
		return nil, fmt.Errorf("encode settings: %w", err)
	}
	if _, err := s.pool.Exec(ctx, `
		INSERT INTO vscode_profile (user_id, extensions, settings, updated_at)
		VALUES ($1,$2,$3,now())
		ON CONFLICT (user_id) DO UPDATE
		SET extensions=$2, settings=$3, updated_at=now()`,
		userID, extJSON, setJSON); err != nil {
		return nil, fmt.Errorf("upsert vscode profile: %w", err)
	}
	return s.loadVSCodeProfile(ctx, userID)
}

func (s *Service) loadVSCodeProfile(ctx context.Context, userID string) (*models.VSCodeProfile, error) {
	var (
		p           models.VSCodeProfile
		extJSON     []byte
		settingsRaw []byte
	)
	err := s.pool.QueryRow(ctx, `
		SELECT user_id, extensions, settings, created_at, updated_at
		FROM vscode_profile WHERE user_id=$1`, userID).
		Scan(&p.UserID, &extJSON, &settingsRaw, &p.CreatedAt, &p.UpdatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, org.ErrNotFoundf("vs code profile not found")
		}
		return nil, err
	}
	if err := json.Unmarshal(extJSON, &p.Extensions); err != nil {
		return nil, fmt.Errorf("decode extensions: %w", err)
	}
	if p.Extensions == nil {
		p.Extensions = []string{}
	}
	if err := json.Unmarshal(settingsRaw, &p.Settings); err != nil {
		return nil, fmt.Errorf("decode settings: %w", err)
	}
	if p.Settings == nil {
		p.Settings = map[string]any{}
	}
	return &p, nil
}

// ---------- agent sessions ----------

// AgentSessionStorageOptions are the optional persistent-storage fields of
// session creation (plan §1). The zero value is the historical behaviour:
// an emptyDir session with no recorded size.
type AgentSessionStorageOptions struct {
	// PersistentStorage requests the persistent workspace — one RWO PVC
	// per (user, project) pair instead of the historical emptyDir. False
	// (the zero value) keeps the emptyDir behaviour untouched.
	PersistentStorage bool
	// StorageSize is the requested PVC size as a Kubernetes quantity
	// (e.g. "10Gi"); nil asks for the documented default on a new claim
	// and "reuse the retained size" on an existing one. It is normalized
	// through resource.Quantity before it is stored — never kept as the
	// raw request string (plan §1).
	StorageSize *string
}

// CreateAgentSession opens a new interactive session owned by the caller
// in the project. The agent reference is optional; when given it must be
// an agent the user may run — their own personal agent, or a workspace
// agent of the project's workspace (no arbitrary-agent references).
//
// This is the storage-free form of CreateAgentSessionWithOptions, kept so
// every existing caller keeps its exact signature: a session created
// through it is the historical emptyDir session.
func (s *Service) CreateAgentSession(ctx context.Context, userID, projectID string, agentID *string, ref, title *string) (*models.AgentSession, error) {
	return s.CreateAgentSessionWithOptions(ctx, userID, projectID, agentID, ref, title, AgentSessionStorageOptions{})
}

// CreateAgentSessionWithOptions is CreateAgentSession plus the optional
// persistent-storage fields (plan §1). The storage policy is enforced HERE,
// before the row is written: a non-null storage_size without persistent
// storage is a 422, persistent creation while the instance has persistence
// disabled is a 409, and an explicit size is normalized through
// resource.Quantity (422 malformed/non-positive) and must lie inside the
// admin interval (409 carrying the bounds). An omitted size stays NULL —
// the start resolves it (the admin minimum for a new claim). Absent/false
// storage fields keep the historical emptyDir semantics untouched.
func (s *Service) CreateAgentSessionWithOptions(ctx context.Context, userID, projectID string, agentID *string, ref, title *string, opts AgentSessionStorageOptions) (*models.AgentSession, error) {
	p, err := s.GetProject(ctx, projectID)
	if err != nil {
		return nil, err
	}
	if agentID != nil && *agentID != "" {
		// House check (shared with the seed pipeline): personal agents
		// must be owned by the user, shared agents must belong to the
		// project's workspace; every failure is the same generic 404 so
		// the reference is not an existence oracle.
		if err := s.checkAgentUsable(ctx, userID, p.WorkspaceID, *agentID); err != nil {
			return nil, err
		}
	}
	if ref != nil && *ref != "" {
		if err := validateGitRef(*ref); err != nil {
			return nil, err
		}
	}
	storageSize, err := s.resolveCreationStorageSize(ctx, opts.PersistentStorage, opts.StorageSize)
	if err != nil {
		return nil, err
	}
	sess := &models.AgentSession{
		ID:                models.NewAgentSessionID(),
		UserID:            userID,
		ProjectID:         projectID,
		AgentID:           nilAgentID(agentID),
		Title:             derefOrEmpty(title),
		Ref:               ref,
		Status:            models.SessionCreated,
		PersistentStorage: opts.PersistentStorage,
		StorageSize:       storageSize,
	}
	err = s.pool.QueryRow(ctx, `
		INSERT INTO agent_session (id, user_id, project_id, agent_id, title, ref, status, saved,
		                           persistent_storage, storage_size)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
		RETURNING created_at, updated_at`,
		sess.ID, userID, projectID, sess.AgentID, sess.Title, sess.Ref, sess.Status, sess.Saved,
		sess.PersistentStorage, sess.StorageSize).
		Scan(&sess.CreatedAt, &sess.UpdatedAt)
	if err != nil {
		return nil, fmt.Errorf("create agent session: %w", err)
	}
	return sess, nil
}

// ListAgentSessionIDs returns every session ID owned by a user. Logout uses
// this server-side inventory because IDE cookies are scoped to /vscode paths
// and therefore are not present on the /auth/logout request itself.
func (s *Service) ListAgentSessionIDs(ctx context.Context, userID string) ([]string, error) {
	rows, err := s.pool.Query(ctx, `SELECT id FROM agent_session WHERE user_id=$1 ORDER BY id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// ListAgentSessions lists the caller's own sessions in a project, newest
// first. savedOnly restricts to sessions the user marked as kept; limit
// bounds the page (the HTTP handler validates 1..100 and supplies the
// default, per the ListRunEvents convention — the domain trusts it).
func (s *Service) ListAgentSessions(ctx context.Context, userID, projectID string, savedOnly bool, limit int) ([]models.AgentSession, error) {
	q := `
		SELECT id, user_id, project_id, agent_id, title, ref, status, saved,
		       persistent_storage, storage_size,
		       k8s_namespace, k8s_pod, created_at, updated_at
		FROM agent_session
		WHERE user_id=$1 AND project_id=$2`
	if savedOnly {
		q += ` AND saved`
	}
	q += ` ORDER BY created_at DESC, id DESC LIMIT $3`
	rows, err := s.pool.Query(ctx, q, userID, projectID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []models.AgentSession{}
	for rows.Next() {
		sess, err := scanAgentSession(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *sess)
	}
	return out, rows.Err()
}

// GetAgentSession loads one session, enforcing owner AND project: a
// session id that is not the caller's own — or belongs to another project
// — 404s (existence is never leaked to a non-owner).
func (s *Service) GetAgentSession(ctx context.Context, userID, projectID, sessionID string) (*models.AgentSession, error) {
	row := s.pool.QueryRow(ctx, `
		SELECT id, user_id, project_id, agent_id, title, ref, status, saved,
		       persistent_storage, storage_size,
		       k8s_namespace, k8s_pod, created_at, updated_at
		FROM agent_session
		WHERE id=$1 AND user_id=$2 AND project_id=$3`, sessionID, userID, projectID)
	sess, err := scanAgentSession(row)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, org.ErrNotFoundf("session not found")
		}
		return nil, err
	}
	return sess, nil
}

// GetAgentSessionAccess loads the running session used by the IDE proxy and
// its WebSocket validator. Unlike GetAgentSession, this is an access check,
// not just an owner lookup: the active user must still belong to the active
// workspace and project. A removed member, suspended account/workspace, or a
// stopped session therefore fails closed with the same not-found error as an
// unknown session. The project ID comes from the verified IDE token; callers
// must not obtain it from a route parameter on /vscode/{sessionId}.
func (s *Service) GetAgentSessionAccess(ctx context.Context, userID, projectID, sessionID string) (*models.AgentSession, error) {
	row := s.pool.QueryRow(ctx, `
		SELECT s.id, s.user_id, s.project_id, s.agent_id, s.title, s.ref, s.status, s.saved,
		       s.persistent_storage, s.storage_size,
		       s.k8s_namespace, s.k8s_pod, s.created_at, s.updated_at
		FROM agent_session s
		JOIN users u ON u.id=s.user_id AND u.status='active'
		JOIN project p ON p.id=s.project_id
		JOIN workspace w ON w.id=p.workspace_id AND w.status='active'
		JOIN project_member pm ON pm.project_id=p.id AND pm.user_id=s.user_id
		JOIN workspace_member wm ON wm.workspace_id=w.id AND wm.user_id=s.user_id
		WHERE s.id=$1 AND s.user_id=$2 AND s.project_id=$3
		  AND s.status='running' AND s.k8s_namespace IS NOT NULL AND s.k8s_namespace <> ''
		  AND s.k8s_pod IS NOT NULL AND s.k8s_pod <> ''`,
		sessionID, userID, projectID)
	sess, err := scanAgentSession(row)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, org.ErrNotFoundf("session not found")
		}
		return nil, err
	}
	return sess, nil
}

// ResolveAgentSessionTarget performs the same access check as the IDE
// middleware, then resolves the pod address through the session runner. The
// runner owns Kubernetes/TCP details; the API owns URL construction and
// caching. A not-ready error is returned unchanged so the handshake can retry
// within its bounded startup window.
func (s *Service) ResolveAgentSessionTarget(ctx context.Context, userID, projectID, sessionID string) (*models.AgentSession, runner.SessionTarget, error) {
	sess, err := s.GetAgentSessionAccess(ctx, userID, projectID, sessionID)
	if err != nil {
		return nil, runner.SessionTarget{}, err
	}
	target, err := s.ResolveAgentSessionTargetForSession(ctx, sess)
	if err != nil {
		return sess, runner.SessionTarget{}, err
	}
	return sess, target, nil
}

// ResolveAgentSessionTargetForSession resolves the runner address for a
// session whose access has already been loaded and verified by the IDE
// middleware. Keeping this separate from ResolveAgentSessionTarget avoids
// repeating the membership query for every static IDE asset; callers must only
// pass a session returned by GetAgentSessionAccess (or an equivalent fresh
// access check). The runner remains the only component that reads pod state.
func (s *Service) ResolveAgentSessionTargetForSession(ctx context.Context, sess *models.AgentSession) (runner.SessionTarget, error) {
	if sess == nil || sess.K8sNamespace == nil || *sess.K8sNamespace == "" || sess.K8sPod == nil || *sess.K8sPod == "" {
		return runner.SessionTarget{}, org.ErrNotFoundf("session target not found")
	}
	if s.sessionRunner == nil {
		return runner.SessionTarget{}, fmt.Errorf("resolve session target: no session runner configured")
	}
	return s.sessionRunner.SessionTarget(ctx, *sess.K8sNamespace, *sess.K8sPod)
}

// PatchAgentSessionFields are the updatable session fields. A nil field
// is left unchanged; AgentID pointing at "" clears the reference.
type PatchAgentSessionFields struct {
	Title   *string
	Saved   *bool
	AgentID *string
}

// PatchAgentSession updates a session's title / saved flag / agent,
// owner+project scoped (404 for a foreign session).
func (s *Service) PatchAgentSession(ctx context.Context, userID, projectID, sessionID string, f PatchAgentSessionFields) (*models.AgentSession, error) {
	cur, err := s.GetAgentSession(ctx, userID, projectID, sessionID)
	if err != nil {
		return nil, err
	}
	title := cur.Title
	if f.Title != nil {
		title = *f.Title
	}
	saved := cur.Saved
	if f.Saved != nil {
		saved = *f.Saved
	}
	agentID := cur.AgentID
	if f.AgentID != nil {
		if *f.AgentID == "" {
			agentID = nil
		} else {
			p, err := s.GetProject(ctx, projectID)
			if err != nil {
				return nil, err
			}
			if err := s.checkAgentUsable(ctx, userID, p.WorkspaceID, *f.AgentID); err != nil {
				return nil, err
			}
			id := *f.AgentID
			agentID = &id
		}
	}
	_, err = s.pool.Exec(ctx, `
		UPDATE agent_session SET title=$4, saved=$5, agent_id=$6, updated_at=now()
		WHERE id=$1 AND user_id=$2 AND project_id=$3`,
		sessionID, userID, projectID, title, saved, agentID)
	if err != nil {
		return nil, fmt.Errorf("patch agent session: %w", err)
	}
	return s.GetAgentSession(ctx, userID, projectID, sessionID)
}

// maxActiveSessionsPerUser caps how many sessions one user may keep RUNNING
// at once (S11a-ii quota → 409). It bounds the NUMBER of concurrent
// interactive pods per user without a global scheduler; per-pod resource
// limits and idle reaping are a documented S10a follow-up (the emptyDir is
// unbounded until then). The count-then-start check is not atomic across
// replicas — a deliberate MVP trade-off (the window is tiny and the
// consequence one extra pod); a transactional counter is a follow-up if it
// ever matters.
const maxActiveSessionsPerUser = 3

// gitRefRE allows the character set git refs use (branch/tag names and
// commit shas): alphanumerics plus ". _ / -". Everything a shell or git
// revision-walker could misuse (~ ^ : ? * [ ] @ { } space, control chars,
// "..") is excluded by the character class itself; the remaining structural
// rules are checked in validateGitRef.
var gitRefRE = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)

// validateGitRef is the security gate a session ref must pass before the
// pod launch feeds it to clone/checkout (the S11a-ii acceptance criterion:
// a git ref, never a shell fragment). Empty is valid (the repo's default
// branch). It is deliberately conservative: anything ambiguous is rejected.
func validateGitRef(ref string) error {
	if ref == "" {
		return nil
	}
	if len(ref) > 256 {
		return org.ErrInvalidf("ref must be at most 256 characters")
	}
	if !gitRefRE.MatchString(ref) {
		return org.ErrInvalidf("ref %q is not a valid git ref", ref)
	}
	if strings.Contains(ref, "..") {
		return org.ErrInvalidf("ref %q must not contain '..'", ref)
	}
	if strings.HasSuffix(ref, ".lock") {
		return org.ErrInvalidf("ref %q must not end with '.lock'", ref)
	}
	if strings.HasPrefix(ref, "-") || strings.HasPrefix(ref, ".") || strings.HasPrefix(ref, "/") {
		return org.ErrInvalidf("ref %q must not start with '-', '.' or '/'", ref)
	}
	if strings.HasSuffix(ref, "/") {
		return org.ErrInvalidf("ref %q must not end with '/'", ref)
	}
	return nil
}

// getSessionWorkspace resolves the project's workspace ID and slug. The ID
// anchors provider inheritance; the slug is the input the session runner
// namespaces on (same "<prefix>-<slug>" as stage runs).
func (s *Service) getSessionWorkspace(ctx context.Context, projectID string) (workspaceID, slug string, err error) {
	err = s.pool.QueryRow(ctx, `
		SELECT p.workspace_id, w.slug FROM project p
		JOIN workspace w ON p.workspace_id = w.id
		WHERE p.id=$1`, projectID).Scan(&workspaceID, &slug)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", "", org.ErrNotFoundf("project not found")
		}
		return "", "", err
	}
	return workspaceID, slug, nil
}

// getDecryptedSecret returns the user's decrypted git credential, or ""
// when none is stored (the git credential is optional). Effective
// model-provider keys are decrypted separately below, only after the
// targeted provider and winning override have been resolved.
func (s *Service) getDecryptedSecret(ctx context.Context, userID, kind string) (string, error) {
	var enc []byte
	err := s.pool.QueryRow(ctx, `
		SELECT token_encrypted FROM user_secret WHERE user_id=$1 AND kind=$2`,
		userID, kind).Scan(&enc)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", nil
		}
		return "", err
	}
	if len(enc) == 0 {
		return "", nil
	}
	token, err := crypto.Decrypt(s.encKey, enc)
	if err != nil {
		return "", fmt.Errorf("decrypt %s credential: %w", kind, err)
	}
	return token, nil
}

// countRunningSessions reports how many sessions the user currently has in
// the 'running' state (the quota input).
func (s *Service) countRunningSessions(ctx context.Context, userID string) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM agent_session WHERE user_id=$1 AND status=$2`,
		userID, models.SessionRunning).Scan(&n)
	if err != nil {
		return 0, err
	}
	return n, nil
}

// StartAgentSession launches the session's workspace pod (owner+project
// scoped). Allowed from created / stopped / error; a running session is a
// 409, and so is exceeding the per-user running-session quota. The pod runs
// with the user's decrypted git credential and the resolved effective provider
// credential. A start with no default model provider in scope is an explicit
// 409 returned BEFORE the lease, the reservation and the runner — the session
// keeps its current status. On a launch failure the
// row is marked 'error' (so the user sees it and can retry) and the error is
// surfaced.
//
// Persistent storage (plan §1-§2) layers three ordered gates onto that flow,
// each BEFORE the runner and — for the two policy gates — before the pair
// lease is touched, so a refused start never holds the pair's mutex:
//
//  1. the instance persistence toggle: a persistent start (new claim or
//     reattach) is a 409 while persistence is disabled;
//  2. the size policy: a malformed stored size is a 422, an explicit size
//     outside [min,max] or below the pair's retained size is a 409 carrying
//     the bounds / retained size; an omitted size resolves to the admin
//     minimum on a new claim and reuses the retained size otherwise;
//  3. the repo-links gate: a project WITH links starts only with a personal
//     git PAT and every link on an HTTPS, allowlisted host (the workspace /
//     project tokens never substitute) — a refusal marks the row 'error'.
//
// Only after all three gates does the start acquire the session_storage_lease
// (the pair's RWO mutex, atomic in PostgreSQL), hand the runner the resolved
// storage fields + the sanitized repo manifest, and record the effective size
// on the row. The lease is stamped with the runner's pod coordinates and
// released only once the pod's disappearance is confirmed (stop/delete/start
// failure).
func (s *Service) StartAgentSession(ctx context.Context, userID, projectID, sessionID string) (*models.AgentSession, error) {
	sess, err := s.GetAgentSession(ctx, userID, projectID, sessionID)
	if err != nil {
		return nil, err
	}
	switch sess.Status {
	case models.SessionRunning:
		return nil, org.ErrConflictf("session is already running")
	case models.SessionCreated, models.SessionStopped, models.SessionError:
		// startable
	default:
		return nil, org.ErrConflictf("session cannot be started from status %q", sess.Status)
	}
	var n int
	if s.aiProxyEnabled {
		n, err = s.countActiveSessionsForAIProxy(ctx, userID, sessionID)
	} else {
		n, err = s.countRunningSessions(ctx, userID)
	}
	if err != nil {
		return nil, err
	}
	if n >= maxActiveSessionsPerUser {
		return nil, org.ErrConflictf("user already has %d running sessions (max %d) — stop one first", n, maxActiveSessionsPerUser)
	}
	// The ref is a security boundary here: it is about to be handed to the
	// pod, which will feed it to clone/checkout (S7/S10a).
	if sess.Ref != nil {
		if err := validateGitRef(*sess.Ref); err != nil {
			return nil, err
		}
	}
	workspaceID, slug, err := s.getSessionWorkspace(ctx, projectID)
	if err != nil {
		return nil, err
	}
	preferredAgent, err := s.getPreferredAgent(ctx, userID)
	if err != nil {
		return nil, err
	}
	gitToken, err := s.getDecryptedSecret(ctx, userID, models.SecretKindGit)
	if err != nil {
		return nil, err
	}

	// Gate 1+2 — persistent storage policy. Ephemeral sessions skip both.
	// Every refusal here is BEFORE the runner and before the pair lease is
	// acquired, so a refused start never holds the mutex and never leaves a
	// leaked lease (the suites pin this).
	var requestSize, effectiveSize string
	var leaseExpiry time.Time
	if sess.PersistentStorage {
		settings, err := s.GetInstanceSessionStorageSettings(ctx)
		if err != nil {
			return nil, err
		}
		if !settings.Enabled {
			return nil, persistentStorageDisabledError()
		}
		reqSize, effSize, err := s.resolvePersistentStorageSize(ctx, userID, projectID, sess.StorageSize, settings)
		if err != nil {
			return nil, err
		}
		requestSize, effectiveSize = reqSize, effSize
	}

	// Gate 3 — repo links. A project WITH links clones with the PERSONAL PAT
	// only, and only to HTTPS hosts the instance admin allowlisted (fail-
	// closed: an empty allowlist refuses every link). A refusal marks the row
	// 'error' (the suites pin it) and never reaches the runner. The sanitized
	// manifest + the allowlist ride the runner request; workspace/project
	// tokens never do.
	links, err := s.ListProjectRepoLinks(ctx, projectID)
	if err != nil {
		return nil, err
	}
	var repos []runner.SessionRepo
	var allowedHosts []string
	if len(links) > 0 {
		if gitToken == "" {
			s.markAgentSessionError(ctx, userID, projectID, sessionID)
			return nil, org.ErrConflictf("this project has linked repositories, but you have no personal git credential — store one under /me/secrets (kind \"git\") to start a session here; workspace and project repo tokens are never used as the clone credential")
		}
		gitSettings, err := s.GetInstanceGitCloneSettings(ctx)
		if err != nil {
			return nil, err
		}
		allowed := make(map[string]bool, len(gitSettings.AllowedHosts))
		for _, host := range gitSettings.AllowedHosts {
			allowed[host] = true
		}
		for i := range links {
			l := &links[i]
			u, err := url.Parse(l.BaseURL)
			if err != nil || u.Scheme != "https" || u.Host == "" {
				s.markAgentSessionError(ctx, userID, projectID, sessionID)
				return nil, org.ErrConflictf("repository %s/%s/%s has base_url %q, which is not an HTTPS URL — the personal-PAT clone path refuses plaintext transports",
					l.Provider, l.Owner, l.Name, l.BaseURL)
			}
			if !allowed[u.Host] {
				s.markAgentSessionError(ctx, userID, projectID, sessionID)
				return nil, org.ErrConflictf("repository host %q is not in the instance git-clone allowlist — an instance admin must authorize it before the personal PAT may travel to it",
					u.Host)
			}
			repos = append(repos, runner.SessionRepo{
				ID:       l.RepoID,
				Provider: l.Provider,
				BaseURL:  l.BaseURL,
				Owner:    l.Owner,
				Name:     l.Name,
				// The normalized workspace-relative target under the provider
				// root; a GitLab subgroup owner stays one segment, so the path
				// is provider/owner/name verbatim.
				Path: l.Provider + "/" + l.Owner + "/" + l.Name,
			})
		}
		allowedHosts = gitSettings.AllowedHosts
	}

	// A resolved provider owns the credential path in both modes. A keyless
	// provider or a missing default must never resurrect an older personal key
	// or silently fall back to direct egress. Direct mode accepts a cleared
	// override as keyless; proxy mode refuses that explicit revocation.
	providerContext := ProviderContext{UserID: userID, WorkspaceID: workspaceID, ProjectID: projectID}
	providerToken := ""
	openCodeConfig := ""
	var proxyDefinition *models.ModelProvider
	var proxyStart *aiProxyStart
	var proxyBaseURL, proxyScope string
	if s.aiProxyEnabled {
		definition, overrides, resolveErr := s.findDefaultModelProviderDefinitionForContext(ctx, providerContext)
		if resolveErr != nil {
			return nil, resolveErr
		}
		if definition == nil {
			return nil, org.ErrConflictf("AI proxy mode requires a default model provider; direct provider fallback is disabled")
		}
		proxyBaseURL, proxyScope, err = aiProxyProviderPin(*definition)
		if err != nil {
			return nil, err
		}
		policy, policyErr := s.GetInstanceAIEndpoints(ctx)
		if policyErr != nil {
			return nil, policyErr
		}
		if !aiProxyEndpointGranted(policy, definition.ID, proxyBaseURL) {
			return nil, org.ErrConflictf("the default model provider endpoint is not in the instance AI endpoint allowlist")
		}
		// Validate the current raw credential state before reservation. The
		// plaintext is deliberately discarded: only the per-request resolver may
		// use it to construct an upstream request, never the session runner.
		if _, _, err := s.resolveCredentialForProxy(*definition, overrides, providerContext); err != nil {
			return nil, err
		}
		openCodeConfig, err = buildOpenCodeProxyConfig(definition, s.aiProxyURL)
		if err != nil {
			return nil, fmt.Errorf("build OpenCode AI proxy config: %w", err)
		}
		proxyDefinition = definition
	} else {
		definition, overrides, resolveErr := s.findDefaultModelProviderDefinitionForContext(ctx, providerContext)
		if resolveErr != nil {
			return nil, resolveErr
		}
		if definition == nil {
			// No default provider in scope: refuse explicitly BEFORE the lease,
			// the reservation and the runner — the session keeps its current
			// status. A keyless definition or a cleared override is a valid
			// configuration and never a refusal.
			return nil, org.ErrConflictf("no default model provider in scope")
		}
		// Resolve the credential from the raw definition + override rows, never
		// from the collapsed effective view: an unreadable winning credential
		// fails closed here — before the lease, the reservation and the runner —
		// with ErrCredentialUnavailable, and the session keeps its current
		// status. A keyless definition or a cleared override is a valid keyless
		// start and yields keyless=true.
		directToken, keyless, credErr := s.resolveCredentialForDirect(*definition, overrides, providerContext)
		if credErr != nil {
			return nil, credErr
		}
		providerToken = directToken
		hasAPIKey := !keyless
		openCodeConfig, err = buildOpenCodeConfig(definition, hasAPIKey)
		if err != nil {
			return nil, fmt.Errorf("build OpenCode provider config: %w", err)
		}
	}

	// The pair's RWO mutex is acquired AFTER every policy gate and IMMEDIATELY
	// before the runner, so the start window (lease → runner → recording)
	// stays well under the lease TTL. A held/expired-unrecoverable lease is a
	// retryable 409; the row is left untouched.
	if sess.PersistentStorage {
		leaseExpiry, err = s.acquireSessionStorageLease(ctx, userID, projectID, sessionID)
		if err != nil {
			return nil, err
		}
	}
	releaseLease := func(outcome string) {
		if !sess.PersistentStorage {
			return
		}
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sessionStorageLeaseReleaseTimeout)
		defer cancel()
		if err := s.releaseSessionStorageLease(releaseCtx, userID, projectID, sessionID, leaseExpiry); err != nil {
			slog.Error("sessions: release storage lease", "outcome", outcome,
				"user_id", userID, "project_id", projectID, "session_id", sessionID, "err", err)
		}
	}

	ref := ""
	if sess.Ref != nil {
		ref = *sess.Ref
	}
	startCtx := ctx
	if sess.PersistentStorage {
		var cancel context.CancelFunc
		startCtx, cancel = context.WithTimeout(ctx, sessionStartWindow)
		defer cancel()
	}
	if s.aiProxyEnabled {
		proxyStart, err = s.reserveAIProxyStart(startCtx, userID, projectID, sessionID,
			proxyDefinition, proxyBaseURL, proxyScope, sess.PersistentStorage)
		if err != nil {
			// No runner was called. Definite reservation errors rolled back their
			// transaction, so release only the exact lease generation acquired by
			// this attempt. A commit error is ambiguous: retain the lease because
			// the reservation may have committed and its plaintext token is lost.
			ambiguousCommit := errors.Is(err, errAIProxyReservationCommitAmbiguous)
			if ambiguousCommit {
				slog.Warn("sessions: AI proxy reservation commit outcome unknown; start aborted",
					"user_id", userID, "project_id", projectID, "session_id", sessionID,
					"persistent_storage", sess.PersistentStorage, "err", err)
			} else {
				releaseLease("definite AI proxy reservation failure")
			}
			return nil, err
		}
	}
	compensateStart := func() error {
		if proxyStart == nil {
			return nil
		}
		return s.failAIProxyStart(ctx, userID, projectID, sessionID, proxyStart)
	}

	sessionRequest := runner.SessionRequest{
		SessionID:         sess.ID,
		WorkspaceSlug:     slug,
		GitToken:          gitToken,
		ProviderToken:     providerToken,
		PreferredAgent:    preferredAgent,
		Ref:               ref,
		OpenCodeConfig:    openCodeConfig,
		UserID:            userID,
		ProjectID:         projectID,
		PersistentStorage: sess.PersistentStorage,
		StorageSize:       requestSize,
		Repos:             repos,
		AllowedHosts:      allowedHosts,
	}
	if proxyStart != nil {
		sessionRequest.AIProxyURL = s.aiProxyURL
		sessionRequest.AIProxyToken = proxyStart.Token
		// The upstream credential is never put in SessionRequest in proxy mode.
		sessionRequest.ProviderToken = ""
	}
	ns, pod, err := s.sessionRunner.StartSession(startCtx, sessionRequest)
	if err != nil {
		// The runner returned an error without coordinates. Proxy starts use
		// only the generation-guarded compensation; legacy starts keep their
		// original error transition. Do not infer pod absence from empty
		// coordinates: the K8s error-path follow-up is tracked in the plan.
		compensationErr := compensateStart()
		releaseLease("runner failure")
		if proxyStart == nil {
			if merr := s.markAgentSessionError(ctx, userID, projectID, sessionID); merr != nil {
				return nil, fmt.Errorf("start agent session: %w (also failed to mark error: %v)", err, merr)
			}
		}
		// The runner's typed shrink rejection is the authoritative backstop
		// for the case the domain's retained-size record cannot see (e.g. a
		// deleted session's record while its PVC is retained): surface it as
		// the same 409 the pre-check produces, carrying the runner's sizes.
		var startErr error
		if errors.Is(err, runner.ErrSessionStorageShrink) {
			startErr = org.ErrConflictf("the retained volume cannot be shrunk: %v", err)
		} else {
			startErr = fmt.Errorf("start agent session: %w", err)
		}
		return nil, withAIProxyCompensationError(startErr, compensationErr)
	}

	// Stamp the runner's pod coordinates onto the lease (the deterministic
	// crash-recovery record) before the row update, so a crash in between
	// stays recoverable from the lease alone.
	if sess.PersistentStorage {
		if err := s.recordSessionStorageLeasePod(startCtx, userID, projectID, sessionID, ns, pod, leaseExpiry); err != nil {
			compensationErr := compensateStart()
			if serr := s.sessionRunner.StopSession(ctx, ns, pod); serr != nil {
				slog.Error("sessions: tear down orphan pod after lease-record failure",
					"namespace", ns, "pod", pod, "err", serr)
			} else {
				releaseLease("orphan teardown after lease-record failure")
			}
			return nil, withAIProxyCompensationError(fmt.Errorf("start agent session: record lease pod: %w", err), compensationErr)
		}
	}

	// The effective size is recorded on the row only for a persistent start
	// (an ephemeral session has no volume; its storage_size stays NULL).
	var effectiveSizeAtRest *string
	if sess.PersistentStorage {
		effectiveSizeAtRest = &effectiveSize
	}
	// The completion UPDATE is OPTIMISTIC. Legacy starts retain the original
	// observed-status guard and never touch reservation columns. Proxy starts
	// instead require the exact generation written immediately before the
	// runner; a stop, delete, takeover or newer start therefore matches zero
	// rows and cannot be overwritten by an old completion. For a persistent
	// start both forms additionally require the lease still to name this
	// session. The committed lease stamp above remains the crash-recovery
	// record if the process dies between the two writes.
	completionQuery := `
		UPDATE agent_session SET status=$4, k8s_namespace=$5, k8s_pod=$6, storage_size=$7, updated_at=now()
		WHERE id=$1 AND user_id=$2 AND project_id=$3 AND status=$8`
	completionArgs := []any{
		sessionID, userID, projectID, models.SessionRunning, ns, pod,
		effectiveSizeAtRest, sess.Status,
	}
	if proxyStart != nil {
		completionQuery = `
			UPDATE agent_session SET status=$4, k8s_namespace=$5, k8s_pod=$6, storage_size=$7,
			    ai_start_expires_at=NULL, updated_at=now()
			WHERE id=$1 AND user_id=$2 AND project_id=$3
			  AND status='created' AND ai_start_id=$8`
		completionArgs[7] = proxyStart.ID
	}
	if sess.PersistentStorage {
		completionQuery += ` AND EXISTS (
			SELECT 1 FROM session_storage_lease AS l
			WHERE l.user_id=$9 AND l.project_id=$10 AND l.session_id=agent_session.id
			  AND l.expires_at=$11
		)`
		completionArgs = append(completionArgs, userID, projectID, leaseExpiry)
	}
	tag, uerr := s.pool.Exec(startCtx, completionQuery, completionArgs...)
	if uerr != nil {
		compensationErr := compensateStart()
		// The pod is up but its coordinates could not be recorded: tear it
		// down now. Stop/Delete key off the stored coordinates, so a pod left
		// running here could never be reclaimed — it would outlive the session
		// carrying the user's PATs. The row keeps its prior (retryable) status.
		if serr := s.sessionRunner.StopSession(ctx, ns, pod); serr != nil {
			slog.Error("sessions: tear down orphan pod after record failure",
				"namespace", ns, "pod", pod, "err", serr)
			// The pod may still exist: retain the lease (the pair stays
			// blocked until the lease expires and a takeover can confirm the
			// pod gone) rather than risk a double attachment.
		} else {
			releaseLease("orphan teardown after completion failure")
		}
		return nil, withAIProxyCompensationError(fmt.Errorf("start agent session: record pod: %w", uerr), compensationErr)
	}
	if tag.RowsAffected() == 0 {
		compensationErr := compensateStart()
		// The row moved under the start (stopped, deleted or a newer proxy
		// generation): the start must NOT resurrect it. Tear the returned pod
		// down; release the lease ONLY if the teardown confirmed absence — an
		// unconfirmed pod may still hold the volume, so the lease stays for a
		// takeover to deal with it.
		if serr := s.sessionRunner.StopSession(ctx, ns, pod); serr != nil {
			slog.Error("sessions: tear down orphan pod after mid-start state change",
				"session_id", sessionID, "namespace", ns, "pod", pod, "err", serr)
		} else {
			releaseLease("orphan teardown after mid-start state change")
		}
		conflict := org.ErrConflictf("session state changed while the start was launching (observed status %q): the session was stopped or deleted mid-start and its pod was torn down", sess.Status)
		return nil, withAIProxyCompensationError(conflict, compensationErr)
	}
	return s.GetAgentSession(ctx, userID, projectID, sessionID)
}

// markAgentSessionError moves a session row to the retryable 'error' status.
// Used by the start path when a launch cannot proceed (a repo-links gate
// refusal or a runner failure). It returns the DB error so a caller that must
// surface it can; callers that treat the mark as best-effort may discard it.
func (s *Service) markAgentSessionError(ctx context.Context, userID, projectID, sessionID string) error {
	// Error transitions are also the pre-reservation refusal path. Clear any
	// residue from an older proxy generation here so a later legacy start can
	// never resurrect an old token. Post-reservation failures use the
	// generation-guarded failAIProxyStart helper instead of this function.
	query := `
		UPDATE agent_session SET status=$4, ` + aiProxyReservationClear + `, updated_at=now()
		WHERE id=$1 AND user_id=$2 AND project_id=$3`
	args := []any{sessionID, userID, projectID, models.SessionError}
	if s.aiProxyEnabled {
		// A pre-reservation refusal is per attempt, not global: another start may
		// already have reserved or completed while this attempt was gated. Never
		// stomp a running row (its expiry is NULL) or a valid created generation.
		// Expired/stopped/error residue is still cleared for a later retry.
		query += ` AND status <> 'running'
			AND NOT (status='created' AND ` + aiProxyReservationValid + `)`
	}
	_, err := s.pool.Exec(ctx, query, args...)
	return err
}

// sessionPodCoordinates resolves the pod a stop/delete must tear down: the
// coordinates recorded on the session row when it has them, otherwise the
// pair's LEASE coordinates — the deterministic crash-recovery record for a
// session whose row was never updated (crash between lease acquisition and
// the row write; plan §2). Empty/empty means nothing addressable.
func (s *Service) sessionPodCoordinates(ctx context.Context, userID, projectID, sessionID string, sess *models.AgentSession) (string, string, error) {
	if sess.K8sNamespace != nil && sess.K8sPod != nil {
		return *sess.K8sNamespace, *sess.K8sPod, nil
	}
	lease, ok, err := s.lookupSessionStorageLease(ctx, userID, projectID, sessionID)
	if err != nil {
		return "", "", err
	}
	if ok && lease.Namespace != "" && lease.Pod != "" {
		return lease.Namespace, lease.Pod, nil
	}
	return "", "", nil
}

// StopAgentSession tears a session down (owner+project scoped): it deletes
// the workspace pod (keying off the row coordinates, or the lease's when the
// row has none) and moves the row to 'stopped', clearing the now-meaningless
// pod coordinates. The pair's storage lease is released ONLY after the pod
// teardown succeeded and the row moved — a failing teardown keeps the lease
// (and the running row) so a retry can finish and no other session may take
// the pair. Stopping an already-stopped session is a no-op success
// (idempotent — the caller asked for a stopped session and got one).
func (s *Service) StopAgentSession(ctx context.Context, userID, projectID, sessionID string) (*models.AgentSession, error) {
	sess, err := s.GetAgentSession(ctx, userID, projectID, sessionID)
	if err != nil {
		return nil, err
	}
	if sess.Status == models.SessionStopped {
		// An already-stopped row can still carry residue from a crashed proxy
		// start (for example a failed clear after marking error). Revoke it even
		// on the idempotent fast path, but only when such residue exists so the
		// legacy stopped-session no-op remains a no-op.
		if _, err := s.pool.Exec(ctx, `
			UPDATE agent_session SET `+aiProxyReservationClear+`, updated_at=now()
			WHERE id=$1 AND user_id=$2 AND project_id=$3 AND status='stopped'
			  AND (ai_start_id IS NOT NULL OR ai_start_expires_at IS NOT NULL)`,
			sessionID, userID, projectID); err != nil {
			return nil, fmt.Errorf("stop agent session: clear stale AI reservation: %w", err)
		}
		return sess, nil
	}
	ns, pod, err := s.sessionPodCoordinates(ctx, userID, projectID, sessionID, sess)
	if err != nil {
		return nil, err
	}
	if ns != "" && pod != "" {
		if err := s.sessionRunner.StopSession(ctx, ns, pod); err != nil {
			// The pod is not confirmed gone: keep the row running and the
			// lease held (retryable), never release early.
			return nil, fmt.Errorf("stop agent session: tear down pod: %w", err)
		}
	}
	// The row transition and the lease release share one transaction, so a
	// stopped session never outlives its mutex and a released lease never
	// precedes the row's move to 'stopped'.
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("stop agent session: begin tx: %w", err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `
		UPDATE agent_session SET status=$4, k8s_namespace=NULL, k8s_pod=NULL, `+aiProxyReservationClear+`, updated_at=now()
		WHERE id=$1 AND user_id=$2 AND project_id=$3`,
		sessionID, userID, projectID, models.SessionStopped); err != nil {
		return nil, fmt.Errorf("stop agent session: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		DELETE FROM session_storage_lease
		WHERE user_id=$1 AND project_id=$2 AND session_id=$3`,
		userID, projectID, sessionID); err != nil {
		return nil, fmt.Errorf("stop agent session: release lease: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("stop agent session: commit: %w", err)
	}
	return s.GetAgentSession(ctx, userID, projectID, sessionID)
}

// DeleteAgentSession removes a session (owner+project scoped) and tears down
// its workspace pod first (so a deleted session never leaks a running pod),
// keying off the row coordinates or — for a crash-window session — the
// lease's. The pair's storage lease is released in the SAME transaction as
// the row deletion (the lease table carries no FK, so the cascade would never
// touch it): a deleted session never leaves an orphaned mutex behind, and a
// failing pod teardown aborts before either is removed. The PVC is retained
// (the runner has no delete seam; plan §1).
func (s *Service) DeleteAgentSession(ctx context.Context, userID, projectID, sessionID string) error {
	sess, err := s.GetAgentSession(ctx, userID, projectID, sessionID)
	if err != nil {
		return err
	}
	ns, pod, err := s.sessionPodCoordinates(ctx, userID, projectID, sessionID, sess)
	if err != nil {
		return err
	}
	if ns != "" && pod != "" {
		if err := s.sessionRunner.StopSession(ctx, ns, pod); err != nil {
			return fmt.Errorf("delete agent session: tear down pod: %w", err)
		}
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("delete agent session: begin tx: %w", err)
	}
	defer tx.Rollback(ctx)
	tag, err := tx.Exec(ctx,
		`DELETE FROM agent_session WHERE id=$1 AND user_id=$2 AND project_id=$3`,
		sessionID, userID, projectID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return org.ErrNotFoundf("session not found")
	}
	if _, err := tx.Exec(ctx, `
		DELETE FROM session_storage_lease
		WHERE user_id=$1 AND project_id=$2 AND session_id=$3`,
		userID, projectID, sessionID); err != nil {
		return fmt.Errorf("delete agent session: release lease: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("delete agent session: commit: %w", err)
	}
	return nil
}

// scanAgentSession scans one agent_session row. It takes the Scan-only
// pgx.Row interface so both a Query result set (ListAgentSessions passes
// pgx.Rows, which satisfies pgx.Row) and a QueryRow (GetAgentSession) can
// share it.
func scanAgentSession(row pgx.Row) (*models.AgentSession, error) {
	var sess models.AgentSession
	err := row.Scan(&sess.ID, &sess.UserID, &sess.ProjectID, &sess.AgentID,
		&sess.Title, &sess.Ref, &sess.Status, &sess.Saved,
		&sess.PersistentStorage, &sess.StorageSize,
		&sess.K8sNamespace, &sess.K8sPod, &sess.CreatedAt, &sess.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &sess, nil
}

func nilAgentID(in *string) *string {
	if in == nil || *in == "" {
		return nil
	}
	id := *in
	return &id
}

func derefOrEmpty(in *string) string {
	if in == nil {
		return ""
	}
	return *in
}
