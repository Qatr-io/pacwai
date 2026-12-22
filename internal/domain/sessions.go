// M2 S11 agent sessions: the user's interactive code-agent sessions,
// their own git/provider credentials, and their VS Code profile.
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
// / repo convention — and the plaintext is returned once at creation,
// never again. Decryption for session-container injection lands with the
// pod lifecycle (S11a-ii).
package domain

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/Qatr-io/pacwai/internal/crypto"
	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
	"github.com/Qatr-io/pacwai/internal/runner"
)

// ---------- user secrets ----------

// validSecretKind reports whether kind is one of the two credential
// classes a session launches with.
func validSecretKind(kind string) bool {
	return kind == models.SecretKindGit || kind == models.SecretKindProvider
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
// rest. The plaintext is the caller's own token (echoed once by the
// handler); a second secret of the same kind conflicts — revoke (delete)
// then re-create to rotate.
func (s *Service) CreateUserSecret(ctx context.Context, userID, kind, token string) (*models.UserSecret, error) {
	if !validSecretKind(kind) {
		return nil, org.ErrInvalidf("kind must be %q or %q", models.SecretKindGit, models.SecretKindProvider)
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

// CreateAgentSession opens a new interactive session owned by the caller
// in the project. The agent reference is optional; when given it must be
// an agent the user may run — their own personal agent, or a workspace
// agent of the project's workspace (no arbitrary-agent references).
func (s *Service) CreateAgentSession(ctx context.Context, userID, projectID string, agentID *string, ref, title *string) (*models.AgentSession, error) {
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
	sess := &models.AgentSession{
		ID:        models.NewAgentSessionID(),
		UserID:    userID,
		ProjectID: projectID,
		AgentID:   nilAgentID(agentID),
		Title:     derefOrEmpty(title),
		Ref:       ref,
		Status:    models.SessionCreated,
	}
	err = s.pool.QueryRow(ctx, `
		INSERT INTO agent_session (id, user_id, project_id, agent_id, title, ref, status, saved)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
		RETURNING created_at, updated_at`,
		sess.ID, userID, projectID, sess.AgentID, sess.Title, sess.Ref, sess.Status, sess.Saved).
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

// getDecryptedSecret returns the user's decrypted legacy credential of one
// kind, or "" when none is stored (git/provider credentials are optional).
// Effective model-provider keys are decrypted separately below, only after
// the targeted provider and winning override have been resolved.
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
// credential (or the legacy personal provider credential when no default
// provider exists). On a launch failure the
// row is marked 'error' (so the user sees it and can retry) and the error is
// surfaced.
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
	n, err := s.countRunningSessions(ctx, userID)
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

	// A resolved provider owns the credential path. Do not even read the
	// legacy user_secret.provider in this branch: a keyless provider or a
	// cleared override must not silently resurrect an older personal key.
	providerContext := ProviderContext{UserID: userID, WorkspaceID: workspaceID, ProjectID: projectID}
	effectiveProvider, err := s.findDefaultModelProviderForContext(ctx, providerContext)
	if err != nil {
		return nil, err
	}
	providerToken := ""
	openCodeConfig := ""
	if effectiveProvider == nil {
		// No default provider: preserve the original personal-secret behavior
		// and leave OpenCode configuration untouched.
		providerToken, err = s.getDecryptedSecret(ctx, userID, models.SecretKindProvider)
		if err != nil {
			return nil, err
		}
	} else {
		hasAPIKey := len(effectiveProvider.APIKeyEncrypted) > 0
		openCodeConfig, err = buildOpenCodeConfig(&effectiveProvider.ModelProvider, hasAPIKey)
		if err != nil {
			return nil, fmt.Errorf("build OpenCode provider config: %w", err)
		}
		if hasAPIKey {
			providerToken, err = crypto.Decrypt(s.encKey, effectiveProvider.APIKeyEncrypted)
			if err != nil {
				return nil, fmt.Errorf("decrypt effective model provider credential: %w", err)
			}
		}
	}
	ref := ""
	if sess.Ref != nil {
		ref = *sess.Ref
	}
	ns, pod, err := s.sessionRunner.StartSession(ctx, runner.SessionRequest{
		SessionID:      sess.ID,
		WorkspaceSlug:  slug,
		GitToken:       gitToken,
		ProviderToken:  providerToken,
		PreferredAgent: preferredAgent,
		Ref:            ref,
		OpenCodeConfig: openCodeConfig,
	})
	if err != nil {
		// Record the failure so the session is observably 'error'
		// (retryable), then surface the launch error.
		if _, merr := s.pool.Exec(ctx, `
			UPDATE agent_session SET status=$4, updated_at=now()
			WHERE id=$1 AND user_id=$2 AND project_id=$3`,
			sessionID, userID, projectID, models.SessionError); merr != nil {
			return nil, fmt.Errorf("start agent session: %w (also failed to mark error: %v)", err, merr)
		}
		return nil, fmt.Errorf("start agent session: %w", err)
	}
	if _, uerr := s.pool.Exec(ctx, `
		UPDATE agent_session SET status=$4, k8s_namespace=$5, k8s_pod=$6, updated_at=now()
		WHERE id=$1 AND user_id=$2 AND project_id=$3`,
		sessionID, userID, projectID, models.SessionRunning, ns, pod); uerr != nil {
		// The pod is up but its coordinates could not be recorded: tear it
		// down now. Stop/Delete key off the stored coordinates, so a pod left
		// running here could never be reclaimed — it would outlive the session
		// carrying the user's PATs. The row keeps its prior (retryable) status.
		if serr := s.sessionRunner.StopSession(ctx, ns, pod); serr != nil {
			slog.Error("sessions: tear down orphan pod after record failure",
				"namespace", ns, "pod", pod, "err", serr)
		}
		return nil, fmt.Errorf("start agent session: record pod: %w", uerr)
	}
	return s.GetAgentSession(ctx, userID, projectID, sessionID)
}

// StopAgentSession tears a session down (owner+project scoped): it deletes
// the workspace pod (when the row records one) and moves the row to 'stopped',
// clearing the now-meaningless pod coordinates. Stopping an already-stopped
// session is a no-op success (idempotent — the caller asked for a stopped
// session and got one).
func (s *Service) StopAgentSession(ctx context.Context, userID, projectID, sessionID string) (*models.AgentSession, error) {
	sess, err := s.GetAgentSession(ctx, userID, projectID, sessionID)
	if err != nil {
		return nil, err
	}
	if sess.Status == models.SessionStopped {
		return sess, nil
	}
	if sess.K8sNamespace != nil && sess.K8sPod != nil {
		if err := s.sessionRunner.StopSession(ctx, *sess.K8sNamespace, *sess.K8sPod); err != nil {
			return nil, fmt.Errorf("stop agent session: tear down pod: %w", err)
		}
	}
	if _, err := s.pool.Exec(ctx, `
		UPDATE agent_session SET status=$4, k8s_namespace=NULL, k8s_pod=NULL, updated_at=now()
		WHERE id=$1 AND user_id=$2 AND project_id=$3`,
		sessionID, userID, projectID, models.SessionStopped); err != nil {
		return nil, fmt.Errorf("stop agent session: %w", err)
	}
	return s.GetAgentSession(ctx, userID, projectID, sessionID)
}

// DeleteAgentSession removes a session (owner+project scoped) and tears down
// its workspace pod first (so a deleted session never leaks a running pod).
func (s *Service) DeleteAgentSession(ctx context.Context, userID, projectID, sessionID string) error {
	sess, err := s.GetAgentSession(ctx, userID, projectID, sessionID)
	if err != nil {
		return err
	}
	if sess.K8sNamespace != nil && sess.K8sPod != nil {
		if err := s.sessionRunner.StopSession(ctx, *sess.K8sNamespace, *sess.K8sPod); err != nil {
			return fmt.Errorf("delete agent session: tear down pod: %w", err)
		}
	}
	tag, err := s.pool.Exec(ctx,
		`DELETE FROM agent_session WHERE id=$1 AND user_id=$2 AND project_id=$3`,
		sessionID, userID, projectID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return org.ErrNotFoundf("session not found")
	}
	return nil
}

// teardownProjectSessionPods best-effort stops the workspace pods of every
// session in a project. It runs BEFORE the project row is deleted: the FK
// cascade (agent_session.project_id ON DELETE CASCADE) would otherwise delete
// the session rows — and with them the only record of the pod coordinates —
// leaving running pods (with the users' decrypted PATs in env) orphaned and
// unreachable through the API forever. Failures are logged, never fatal: the
// delete must not be blocked by an already-gone pod or a transient API error.
// The durable backstop is a label-based reaper (the pods carry
// app=pacwai-session + session-id), a documented follow-up.
func (s *Service) teardownProjectSessionPods(ctx context.Context, projectID string) {
	rows, err := s.pool.Query(ctx, `
		SELECT k8s_namespace, k8s_pod FROM agent_session
		WHERE project_id=$1 AND k8s_namespace IS NOT NULL AND k8s_pod IS NOT NULL`,
		projectID)
	if err != nil {
		slog.Error("sessions: list pods to tear down before project delete",
			"project_id", projectID, "err", err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var ns, pod *string
		if err := rows.Scan(&ns, &pod); err != nil {
			slog.Error("sessions: scan pod coordinates before project delete",
				"project_id", projectID, "err", err)
			continue
		}
		if ns == nil || pod == nil {
			continue
		}
		if err := s.sessionRunner.StopSession(ctx, *ns, *pod); err != nil {
			slog.Warn("sessions: tear down pod before project delete",
				"namespace", *ns, "pod", *pod, "err", err)
		}
	}
	if err := rows.Err(); err != nil {
		slog.Error("sessions: iterate pods to tear down before project delete",
			"project_id", projectID, "err", err)
	}
}

// scanAgentSession scans one agent_session row. It takes the Scan-only
// pgx.Row interface so both a Query result set (ListAgentSessions passes
// pgx.Rows, which satisfies pgx.Row) and a QueryRow (GetAgentSession) can
// share it.
func scanAgentSession(row pgx.Row) (*models.AgentSession, error) {
	var sess models.AgentSession
	err := row.Scan(&sess.ID, &sess.UserID, &sess.ProjectID, &sess.AgentID,
		&sess.Title, &sess.Ref, &sess.Status, &sess.Saved,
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
