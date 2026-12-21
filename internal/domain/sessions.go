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

	"github.com/jackc/pgx/v5"

	"github.com/Qatr-io/pacwai/internal/crypto"
	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
)

// ---------- user secrets ----------

// validSecretKind reports whether kind is one of the two credential
// classes a session launches with.
func validSecretKind(kind string) bool {
	return kind == models.SecretKindGit || kind == models.SecretKindProvider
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

// StopAgentSession tears a session down (owner+project scoped). For now
// this is a status transition; the workspace pod deletion lands with the
// S11a-ii lifecycle. Stopping an already-stopped session is a no-op
// success (idempotent — the caller asked for a stopped session and got
// one).
func (s *Service) StopAgentSession(ctx context.Context, userID, projectID, sessionID string) (*models.AgentSession, error) {
	sess, err := s.GetAgentSession(ctx, userID, projectID, sessionID)
	if err != nil {
		return nil, err
	}
	if sess.Status == models.SessionStopped {
		return sess, nil
	}
	if _, err := s.pool.Exec(ctx, `
		UPDATE agent_session SET status=$4, updated_at=now()
		WHERE id=$1 AND user_id=$2 AND project_id=$3`,
		sessionID, userID, projectID, models.SessionStopped); err != nil {
		return nil, fmt.Errorf("stop agent session: %w", err)
	}
	return s.GetAgentSession(ctx, userID, projectID, sessionID)
}

// DeleteAgentSession removes a session (owner+project scoped). The
// workspace pod cleanup lands with the S11a-ii lifecycle.
func (s *Service) DeleteAgentSession(ctx context.Context, userID, projectID, sessionID string) error {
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
