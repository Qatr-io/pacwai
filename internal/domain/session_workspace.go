// M2 S11b — the session workspace: the owner's files inside their own
// running session pod, and the reviewed draft that carries that work into
// the project's seed pipeline.
//
// Three invariants shape everything below.
//
//  1. OWNER-ONLY, checked twice. A session belongs to its creator (S11a),
//     so every entry point here is scoped by user_id AND project_id; on top
//     of that the file/draft/push path re-runs the strict IDE access gate
//     (GetAgentSessionAccess: active user, active workspace, project
//     member, workspace member, running pod). A removed member or a
//     suspended account loses the workspace along with the IDE, and a
//     foreign session id 404s rather than leaking existence.
//  2. The draft is a REVIEW SNAPSHOT, not a cache. It is captured on
//     purpose (POST /push/draft), held to the 256 KiB storage bound (an
//     over-cap patch is refused, never truncated), secret-scanned line by
//     line, and invalidated by every successful file mutation. Push
//     re-captures and refuses with 409 workspace_changed when the workspace
//     moved since the owner last looked at it: what was reviewed is what
//     gets pushed.
//  3. The seed is the project's surface; the session never is. Push writes
//     the patch into the seed body (summary -> body_md, acceptance criteria
//     -> specification) and records the attachment on the draft. The draft
//     text stays out of the agent_session list/get SELECTs, and a pushed
//     seed is an ordinary staged seed like any other.
package domain

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
	"github.com/Qatr-io/pacwai/internal/runner"
	"github.com/Qatr-io/pacwai/internal/secretscan"
)

// ---------- bounds ----------

const (
	// maxSessionDiffBytes is the 256 KiB cap on a captured workspace diff —
	// the bound on the draft row and on the patch a seed body may carry.
	//
	// It is a hard REJECTION, never a truncation: a patch cut to fit is not
	// the patch the owner reviewed, and a seed carrying a partial diff would
	// mislead every reviewer after them. An over-cap capture is a 422 the
	// owner can act on (narrow the change set); silently keeping a prefix
	// would not be.
	maxSessionDiffBytes = 256 * 1024

	// sessionWorkspaceRoot is the path the runner lists and discards at
	// ("." — the workspace root). An empty path means the same thing on the
	// wire and is normalised to it.
	//
	// File CONTENT has no second bound here on purpose: the runner owns the
	// per-file bound (maxWorkspaceFileBytes) and answers past it with
	// ErrWorkspaceTooLarge, which mapWorkspaceError turns into a 422. Two
	// caps in two layers would only drift apart.
	sessionWorkspaceRoot = "."
)

// ---------- runner seam + access ----------

// sessionWorkspaceRunner returns the wired workspace runner. Failing closed
// here (rather than degrading to "the pod has no files") is deliberate: an
// unwired runner is a deployment bug, and a 500 that says so is the only
// answer that cannot mislead the owner into thinking their work is gone.
func (s *Service) sessionWorkspaceRunner() (runner.SessionWorkspaceRunner, error) {
	if s.sessionWorkspace == nil {
		return nil, fmt.Errorf("session workspace: no workspace runner configured")
	}
	return s.sessionWorkspace, nil
}

// loadSessionWorkspace resolves the session a workspace call may operate on,
// plus the runner that serves it. Two gates, in this order:
//
//  1. GetAgentSessionAccess — the strict IDE gate (owner + project, active
//     user, active workspace, project_member, workspace_member, running with
//     pod coordinates). Anything it refuses is indistinguishable from an
//     unknown session: 404.
//  2. Ownership, for the one case the strict gate cannot express: a session
//     the caller owns that is simply not running yet. That is a 409 (start
//     it first), not a 404 — the owner is entitled to the difference, and
//     nobody else ever reaches this branch.
func (s *Service) loadSessionWorkspace(ctx context.Context, userID, projectID, sessionID string) (*models.AgentSession, runner.SessionWorkspaceRunner, error) {
	sess, err := s.GetAgentSessionAccess(ctx, userID, projectID, sessionID)
	if err == nil {
		wr, rerr := s.sessionWorkspaceRunner()
		if rerr != nil {
			return nil, nil, rerr
		}
		return sess, wr, nil
	}
	if !org.IsNotFound(err) {
		return nil, nil, err
	}
	owned, oerr := s.GetAgentSession(ctx, userID, projectID, sessionID)
	if oerr != nil {
		return nil, nil, err // not the caller's session (or gone): keep the 404
	}
	if owned.Status != models.SessionRunning ||
		owned.K8sNamespace == nil || *owned.K8sNamespace == "" ||
		owned.K8sPod == nil || *owned.K8sPod == "" {
		return nil, nil, org.ErrConflictf("session is not running — start it before using its workspace")
	}
	// Owned, running and addressed, yet the strict gate refused: a
	// membership or active-status check failed. Fail closed as unknown.
	return nil, nil, org.ErrNotFoundf("session not found")
}

// ---------- paths + error mapping ----------

// sessionWorkspacePath normalises and validates one workspace path. The
// runner owns the rules (no traversal, no absolute paths, no agent-state
// directories); the domain calls the same validator so a bad path is a 422
// from the API boundary instead of whatever the pod's exec happens to
// return, and so an empty path means the root only where the root is
// allowed.
func sessionWorkspacePath(path string, allowRoot bool) (string, error) {
	p := path
	if p == "" {
		if !allowRoot {
			return "", org.ErrInvalidf("path is required")
		}
		p = sessionWorkspaceRoot
	}
	if err := runner.ValidateSessionWorkspacePath(p, allowRoot); err != nil {
		return "", mapWorkspaceError("validate workspace path", err)
	}
	return p, nil
}

// mapWorkspaceError translates a session-workspace runner failure into the
// client error:
//
//   - ErrInvalidWorkspacePath      → 422 (the caller's path, not a fault)
//   - ErrWorkspaceFileNotFound     → 404 (nothing there to read/delete)
//   - ErrSessionWorkspaceNotReady  → 409 (the pod exists but is not serving)
//   - ErrWorkspaceNotARepo         → 409 workspace_not_a_repo (the session
//     image has no git baseline to diff or discard against)
//   - ErrWorkspaceContentNotText   → 422 not_text (binary or invalid UTF-8)
//   - ErrWorkspaceTooLarge         → 422. The runner would prefer a 413, but
//     the org error kinds — the only thing writeErr maps — have no
//     payload-too-large, and the S11b contract answers an oversized capture
//     or file with a 422 the owner can act on (shrink it) rather than a
//     transport-level rejection.
//
// Anything else is wrapped as an internal error: writeErr logs it and
// returns a generic message, because a pod/exec failure is not the owner's
// doing and must not be dressed up as a client mistake.
func mapWorkspaceError(op string, err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, runner.ErrInvalidWorkspacePath):
		return org.ErrInvalidf("%s: invalid workspace path", op)
	case errors.Is(err, runner.ErrWorkspaceFileNotFound):
		return org.ErrNotFoundf("%s: workspace file not found", op)
	case errors.Is(err, runner.ErrSessionWorkspaceNotReady):
		return org.ErrConflictf("%s: session workspace is not ready", op)
	case errors.Is(err, runner.ErrWorkspaceNotARepo):
		return org.ErrConflictf("%s: workspace_not_a_repo — the session workspace has no git repository to diff against", op)
	case errors.Is(err, runner.ErrWorkspaceContentNotText):
		return org.ErrInvalidf("not_text: %s is not UTF-8 text", op)
	case errors.Is(err, runner.ErrWorkspaceTooLarge):
		return org.ErrInvalidf("%s: the workspace content exceeds its bound", op)
	}
	return fmt.Errorf("%s: %w", op, err)
}

// ---------- files ----------

// ListSessionFiles lists one directory of the caller's session workspace
// (owner+project scoped, running session required). An empty path lists the
// workspace root. Directories are reported as entries with Dir set; file
// contents are never part of a listing.
func (s *Service) ListSessionFiles(ctx context.Context, userID, projectID, sessionID, path string) ([]models.SessionFileEntry, error) {
	sess, wr, err := s.loadSessionWorkspace(ctx, userID, projectID, sessionID)
	if err != nil {
		return nil, err
	}
	p, err := sessionWorkspacePath(path, true)
	if err != nil {
		return nil, err
	}
	entries, err := wr.ListSessionFiles(ctx, *sess.K8sNamespace, *sess.K8sPod, p)
	if err != nil {
		return nil, mapWorkspaceError("list session workspace", err)
	}
	out := make([]models.SessionFileEntry, 0, len(entries))
	for _, e := range entries {
		out = append(out, models.SessionFileEntry{Path: e.Path, Dir: e.Dir, Size: e.Size})
	}
	return out, nil
}

// ReadSessionFile returns one file's contents (path required — the root is
// not a file).
func (s *Service) ReadSessionFile(ctx context.Context, userID, projectID, sessionID, path string) (*models.SessionFile, error) {
	sess, wr, err := s.loadSessionWorkspace(ctx, userID, projectID, sessionID)
	if err != nil {
		return nil, err
	}
	p, err := sessionWorkspacePath(path, false)
	if err != nil {
		return nil, err
	}
	f, err := wr.ReadSessionFile(ctx, *sess.K8sNamespace, *sess.K8sPod, p)
	if err != nil {
		return nil, mapWorkspaceError("read session workspace file", err)
	}
	// The runner refuses binaries, but the bound it enforces is a probe, not
	// a guarantee: content that is not text must not reach the editor.
	if err := checkWorkspaceText("workspace file", f.Content); err != nil {
		return nil, err
	}
	return &models.SessionFile{Path: f.Path, Content: f.Content, Size: f.Size}, nil
}

// WriteSessionFile creates or replaces one file in the session workspace.
// The content must be text (UTF-8, no NUL); its size bound belongs to the
// runner (ErrWorkspaceTooLarge → 422), not to a second cap here. A
// successful write invalidates the draft: the snapshot the owner reviewed no
// longer describes the workspace.
func (s *Service) WriteSessionFile(ctx context.Context, userID, projectID, sessionID, path, content string) (*models.SessionFile, error) {
	sess, wr, err := s.loadSessionWorkspace(ctx, userID, projectID, sessionID)
	if err != nil {
		return nil, err
	}
	p, err := sessionWorkspacePath(path, false)
	if err != nil {
		return nil, err
	}
	if err := checkWorkspaceText("file content", content); err != nil {
		return nil, err
	}
	f, err := wr.WriteSessionFile(ctx, *sess.K8sNamespace, *sess.K8sPod, p, content)
	if err != nil {
		return nil, mapWorkspaceError("write session workspace file", err)
	}
	if err := s.invalidateSessionDraft(ctx, sessionID); err != nil {
		return nil, err
	}
	return &models.SessionFile{Path: f.Path, Content: f.Content, Size: f.Size}, nil
}

// DeleteSessionFile removes one file from the session workspace (404 when it
// is already gone) and invalidates the draft.
func (s *Service) DeleteSessionFile(ctx context.Context, userID, projectID, sessionID, path string) error {
	sess, wr, err := s.loadSessionWorkspace(ctx, userID, projectID, sessionID)
	if err != nil {
		return err
	}
	p, err := sessionWorkspacePath(path, false)
	if err != nil {
		return err
	}
	if err := wr.DeleteSessionFile(ctx, *sess.K8sNamespace, *sess.K8sPod, p); err != nil {
		return mapWorkspaceError("delete session workspace file", err)
	}
	return s.invalidateSessionDraft(ctx, sessionID)
}

// DiscardSessionFiles throws the session's uncommitted changes away — the
// whole workspace when path is empty or ".", one subtree when it names a
// directory. It is the destructive half of the review loop and invalidates
// the draft: after a discard there is nothing left to capture.
func (s *Service) DiscardSessionFiles(ctx context.Context, userID, projectID, sessionID, path string) error {
	sess, wr, err := s.loadSessionWorkspace(ctx, userID, projectID, sessionID)
	if err != nil {
		return err
	}
	p, err := sessionWorkspacePath(path, true)
	if err != nil {
		return err
	}
	if err := wr.DiscardSessionFiles(ctx, *sess.K8sNamespace, *sess.K8sPod, p); err != nil {
		return mapWorkspaceError("discard session workspace changes", err)
	}
	return s.invalidateSessionDraft(ctx, sessionID)
}

// ---------- draft ----------

// scanWorkspaceText rejects text carrying a secret with the redacted
// ScanError message (422). The message carries pattern names and line
// numbers only — never the matched text — because this error is rendered
// straight back to the browser (the runreport.scanEventPayload rule).
func scanWorkspaceText(what, text string) error {
	if fs := secretscan.ScanText(text); len(fs) > 0 {
		return org.ErrInvalidf("%s rejected: %s", what, (&secretscan.ScanError{Findings: fs}).Error())
	}
	return nil
}

// checkSessionDiffSize rejects a captured diff over maxSessionDiffBytes with
// a typed 422. The cap is never applied by truncation: a patch cut to fit is
// not the patch the owner reviewed, and a seed carrying a partial diff would
// mislead every reviewer after them. The message carries a stable
// "diff_too_large" token because the org error kinds have no finer code than
// "invalid" and the console branches on the condition, not on the prose.
func checkSessionDiffSize(diff string) error {
	if len(diff) > maxSessionDiffBytes {
		return org.ErrInvalidf("diff_too_large: the session workspace diff is %d bytes, over the %d byte cap — narrow the change set",
			len(diff), maxSessionDiffBytes)
	}
	return nil
}

// checkWorkspaceText rejects file content that is not text: invalid UTF-8 or
// a NUL byte. Both would corrupt the review surface (the browser renders the
// content, git and the secret scanner read it line by line), so the write is
// refused and the read is refused rather than passed through half-decoded.
// The 422 carries a stable "not_text" token for the same reason as above.
func checkWorkspaceText(what, text string) error {
	if !utf8.ValidString(text) || strings.IndexByte(text, 0) >= 0 {
		return org.ErrInvalidf("not_text: %s is not UTF-8 text", what)
	}
	return nil
}

// CaptureSessionDraft captures the session's current workspace diff, checks
// it against the storage bound, scans every line for secrets and upserts it
// as the owner's review snapshot. A workspace with no changes is a 409
// (there is nothing to review, and an empty draft could only produce an
// empty seed body); an over-cap patch is a 422, never a shortened one.
func (s *Service) CaptureSessionDraft(ctx context.Context, userID, projectID, sessionID string) (*models.SessionDraft, error) {
	sess, wr, err := s.loadSessionWorkspace(ctx, userID, projectID, sessionID)
	if err != nil {
		return nil, err
	}
	diff, err := wr.SessionWorkspaceDiff(ctx, *sess.K8sNamespace, *sess.K8sPod)
	if err != nil {
		return nil, mapWorkspaceError("capture session workspace diff", err)
	}
	if err := checkSessionDiffSize(diff); err != nil {
		return nil, err
	}
	if strings.TrimSpace(diff) == "" {
		return nil, org.ErrConflictf("the session workspace has no changes — nothing to capture")
	}
	if err := scanWorkspaceText("session workspace diff", diff); err != nil {
		return nil, err
	}
	return s.upsertSessionDraft(ctx, userID, projectID, sessionID, diff)
}

// upsertSessionDraft stores the capture, scoped through the owning session
// (id + user_id + project_id): the INSERT ... SELECT yields no row for a
// foreign session, so the statement itself cannot write a draft against a
// session the caller does not own.
//
// The bound is re-checked here rather than trusted from the caller: this is
// the one place a draft reaches the table, so an over-cap patch is refused
// at storage too — the row must never hold a partial patch.
//
// The attachment follows the snapshot: an identical re-capture keeps the
// seed the draft is attached to, while a changed diff clears it — the
// owner must look at the new patch before it can enter the pipeline again.
func (s *Service) upsertSessionDraft(ctx context.Context, userID, projectID, sessionID, diff string) (*models.SessionDraft, error) {
	if err := checkSessionDiffSize(diff); err != nil {
		return nil, err
	}
	var d models.SessionDraft
	err := s.pool.QueryRow(ctx, `
		INSERT INTO agent_session_draft (session_id, diff, seed_id, updated_at)
		SELECT $1, $2, NULL, now() FROM agent_session s
		WHERE s.id=$1 AND s.user_id=$3 AND s.project_id=$4
		ON CONFLICT (session_id) DO UPDATE SET
			diff       = EXCLUDED.diff,
			seed_id    = CASE WHEN agent_session_draft.diff IS DISTINCT FROM EXCLUDED.diff
			                  THEN NULL ELSE agent_session_draft.seed_id END,
			updated_at = now()
		RETURNING diff, seed_id, updated_at`,
		sessionID, diff, userID, projectID).
		Scan(&d.Diff, &d.SeedID, &d.UpdatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, org.ErrNotFoundf("session not found")
		}
		return nil, fmt.Errorf("upsert session draft: %w", err)
	}
	return &d, nil
}

// loadSessionDraft reads the caller's draft for a session, joined through
// agent_session so the owner+project scope is enforced by the query itself.
func (s *Service) loadSessionDraft(ctx context.Context, userID, projectID, sessionID string) (*models.SessionDraft, error) {
	var d models.SessionDraft
	err := s.pool.QueryRow(ctx, `
		SELECT d.diff, d.seed_id, d.updated_at
		FROM agent_session_draft d
		JOIN agent_session s ON s.id=d.session_id
		WHERE d.session_id=$1 AND s.user_id=$2 AND s.project_id=$3`,
		sessionID, userID, projectID).
		Scan(&d.Diff, &d.SeedID, &d.UpdatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, org.ErrConflictf("no draft captured for this session — capture one before pushing")
		}
		return nil, err
	}
	return &d, nil
}

// invalidateSessionDraft drops the session's review snapshot. Every
// successful file mutation calls it: a draft that no longer describes the
// workspace must not be pushable. The push path re-captures and compares
// anyway, so a failure here degrades to a 409 rather than a stale push.
func (s *Service) invalidateSessionDraft(ctx context.Context, sessionID string) error {
	if _, err := s.pool.Exec(ctx,
		`DELETE FROM agent_session_draft WHERE session_id=$1`, sessionID); err != nil {
		return fmt.Errorf("invalidate session draft: %w", err)
	}
	return nil
}

// ---------- push to seed ----------

// SessionPushFields are the fields POST /push carries. A nil field is "not
// supplied": the seed keeps what it has (and a new seed takes the resolved
// default).
type SessionPushFields struct {
	// Title is the seed title. Required (non-empty once trimmed) for a new
	// seed; on an attach it changes the title only when supplied.
	Title *string
	// Summary is the prose above the patch; it becomes body_md.
	Summary *string
	// AcceptanceCriteria becomes the seed specification.
	AcceptanceCriteria *string
	// SeedID attaches the draft to an existing project seed. Nil (and no
	// attachment on the draft) creates a new seed instead.
	SeedID *string
	// PolicyDefinitionID is honoured for a NEW seed only (an attached seed
	// keeps the definition it already runs under).
	PolicyDefinitionID *string
}

// PushSessionDraft turns the captured draft into project work: it creates a
// staged seed or attaches to an existing one, files the patch in the seed
// body, and records the attachment on the draft — the seed write and the
// draft update commit together, so a draft is never attached to a seed that
// did not happen.
//
// The workspace is re-captured first and must still match the reviewed
// snapshot (409 workspace_changed otherwise); the patch is scanned again
// before it is written.
func (s *Service) PushSessionDraft(ctx context.Context, userID, projectID, sessionID string, f SessionPushFields) (*models.Seed, error) {
	sess, wr, err := s.loadSessionWorkspace(ctx, userID, projectID, sessionID)
	if err != nil {
		return nil, err
	}
	draft, err := s.loadSessionDraft(ctx, userID, projectID, sessionID)
	if err != nil {
		return nil, err
	}

	// Re-capture: the draft is what the owner reviewed, the workspace is
	// what exists now. Pushing a patch the owner has not seen would put
	// unreviewed work into the approved pipeline.
	fresh, err := wr.SessionWorkspaceDiff(ctx, *sess.K8sNamespace, *sess.K8sPod)
	if err != nil {
		return nil, mapWorkspaceError("capture session workspace diff", err)
	}
	// The COMPLETE patch or nothing: an over-cap workspace is refused here
	// rather than compared, stored or pushed as a shortened one.
	if err := checkSessionDiffSize(fresh); err != nil {
		return nil, err
	}
	if fresh != draft.Diff {
		return nil, org.ErrConflictf("workspace_changed: the session workspace changed since the draft was captured — capture it again")
	}
	if err := scanWorkspaceText("session workspace diff", fresh); err != nil {
		return nil, err
	}

	title := strings.TrimSpace(derefOrEmpty(f.Title))
	summary := derefOrEmpty(f.Summary)
	criteria := derefOrEmpty(f.AcceptanceCriteria)
	block := sessionChangesBlock(fresh)

	// Attachment resolution. An explicit seed_id that contradicts the
	// draft's attachment is a conflict, never a move: the owner reviewed
	// one patch for one seed, and silently repointing it would orphan the
	// first attachment.
	attached := draft.SeedID
	if f.SeedID != nil && *f.SeedID != "" {
		if attached != nil && *attached != *f.SeedID {
			return nil, org.ErrConflictf("the draft is already attached to seed %s — push to that seed, or capture a fresh draft", *attached)
		}
		attached = f.SeedID
	}

	var target *models.Seed
	if attached != nil {
		target, err = s.LoadSeedForProject(ctx, *attached, projectID)
		if err != nil {
			return nil, err
		}
	}

	// Compose the body the seed will carry, and work out which columns the
	// write actually changes. An attach preserves the seed's title and
	// specification unless the owner supplied a different one; a new seed
	// takes all three from the push.
	var (
		newTitle string
		newBody  string
		newSpec  string
		titleSet bool
		bodySet  bool
		specSet  bool
	)
	if target == nil {
		if title == "" {
			return nil, org.ErrInvalidf("title must not be empty")
		}
		newTitle, newBody = title, sessionSeedBody(summary, block, "")
		titleSet, bodySet = true, true
		newSpec = criteria
		specSet = f.AcceptanceCriteria != nil
	} else {
		head, tail, _ := splitSessionChanges(target.BodyMD)
		prose := head
		if f.Summary != nil {
			prose = *f.Summary
		}
		newBody = sessionSeedBody(prose, block, tail)
		// Title and specification are the reviewed artifact: they move only
		// while the seed is still staged. The body follows the normal
		// editable window (and the pending-ideate lock) below.
		//
		// An attach preserves both unless the owner supplied a DIFFERENT
		// value. An empty title counts as "not supplied" rather than as an
		// override: the console sends the field unconditionally (it
		// pre-fills it from the session title, which may be blank), and a
		// blank title can never be a seed title — rejecting the attach
		// would punish the owner for a field they never meant to change.
		if f.Title != nil && title != "" && title != target.Title {
			newTitle, titleSet = title, true
		}
		if f.AcceptanceCriteria != nil && criteria != derefOrEmpty(target.Specification) {
			newSpec, specSet = criteria, true
		}
		bodySet = newBody != target.BodyMD
		if (titleSet || specSet) && target.Status != models.SeedStaged {
			return nil, org.ErrInvalidf("the seed is %s: title and acceptance criteria can only change while it is staged", target.Status)
		}
		if bodySet || specSet {
			if err := seedEditableErr(target); err != nil {
				return nil, err
			}
			if seedIdeateGatePending(target) {
				return nil, org.ErrInvalidf("the ideate gate is pending: request changes to revise the specification")
			}
		}
	}

	// Scan exactly what is about to be written. The composed body carries
	// the summary and the patch, so one scan covers both.
	if titleSet {
		if err := scanWorkspaceText("seed title", newTitle); err != nil {
			return nil, err
		}
	}
	if bodySet {
		if err := scanWorkspaceText("seed body", newBody); err != nil {
			return nil, err
		}
	}
	if specSet {
		if err := scanWorkspaceText("seed acceptance criteria", newSpec); err != nil {
			return nil, err
		}
	}

	seedID := models.NewSeedID()
	if attached != nil {
		seedID = *attached
	}

	// The policy definition is resolved for a NEW seed only (an attached
	// seed keeps the definition it already runs under) and before the
	// transaction: resolution is read-only and its 404/409 must not leave a
	// half-written push behind.
	var pld *string
	if target == nil {
		p, err := s.GetProject(ctx, projectID)
		if err != nil {
			return nil, err
		}
		pldID := f.PolicyDefinitionID
		if pldID != nil && *pldID == "" {
			pldID = nil
		}
		if pld, err = s.resolveSeedPolicyDef(ctx, p.WorkspaceID, pldID); err != nil {
			return nil, err
		}
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	if target == nil {
		if _, err := tx.Exec(ctx, `
			INSERT INTO seed (id, project_id, title, body_md, specification, status,
			                  policy_definition_id, created_by)
			VALUES ($1,$2,$3,$4,$5,'staged',$6,$7)`,
			seedID, projectID, newTitle, newBody, specValue(newSpec, specSet),
			pld, userID); err != nil {
			return nil, fmt.Errorf("push session draft: create seed: %w", err)
		}
	} else if err := pushSeedPatch(ctx, tx, projectID, seedID,
		titleSet, newTitle, bodySet, newBody, specSet, newSpec); err != nil {
		return nil, err
	}

	// The attachment commits with the seed: a draft pointing at a seed that
	// was never written would 404 on every read of the seed timeline.
	tag, err := tx.Exec(ctx, `
		UPDATE agent_session_draft d
		SET seed_id=$2, updated_at=now()
		FROM agent_session s
		WHERE d.session_id=s.id AND s.id=$1 AND s.user_id=$3 AND s.project_id=$4`,
		sessionID, seedID, userID, projectID)
	if err != nil {
		return nil, fmt.Errorf("push session draft: attach seed: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return nil, org.ErrConflictf("the session draft disappeared — capture it again")
	}

	rows, err := tx.Query(ctx, `
		SELECT id, project_id, title, body_md, specification, current_stage,
		       status, blocked_reason, policy_definition_id, started_by,
		       created_by, created_at, updated_at
		FROM seed WHERE id=$1 AND project_id=$2`, seedID, projectID)
	if err != nil {
		return nil, err
	}
	seeds, err := scanSeeds(rows)
	if err != nil {
		return nil, err
	}
	if len(seeds) == 0 {
		return nil, org.ErrNotFoundf("seed not found")
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &seeds[0], nil
}

// pushSeedPatch applies the editable columns of an attached seed inside the
// push transaction. Only the columns the push actually changes are written:
// an unchanged re-push neither bumps updated_at nor rewrites a value the
// owner may have edited in the meantime, and an unsupplied title or
// specification is preserved by never being listed in the SET clause.
func pushSeedPatch(ctx context.Context, tx pgx.Tx, projectID, seedID string,
	titleSet bool, title string, bodySet bool, body string, specSet bool, spec string) error {
	sets, args := []string{}, []any{seedID, projectID}
	add := func(col string, v any) {
		args = append(args, v)
		sets = append(sets, fmt.Sprintf("%s=$%d", col, len(args)))
	}
	if titleSet {
		add("title", title)
	}
	if bodySet {
		add("body_md", body)
	}
	if specSet {
		add("specification", spec)
	}
	if len(sets) == 0 {
		return nil
	}
	sets = append(sets, "updated_at=now()")
	if _, err := tx.Exec(ctx, `
		UPDATE seed SET `+joinSets(sets)+` WHERE id=$1 AND project_id=$2`, args...); err != nil {
		return fmt.Errorf("push session draft: update seed: %w", err)
	}
	return nil
}

// specValue renders the specification column value: the supplied acceptance
// criteria when the push carries one, NULL otherwise.
func specValue(spec string, set bool) any {
	if !set {
		return nil
	}
	return spec
}

// ---------- seed body ----------

// sessionChangesHeading is the marker the pushed patch is filed under. It
// is also the anchor a re-push replaces, so the heading text is a contract
// between two pushes of the same draft.
const sessionChangesHeading = "## Session changes"

// sessionChangesBlock renders the captured diff as the block a seed body
// carries: the heading, then the patch as a fenced diff. Plain text on
// purpose — the Seed page renders body_md as text, and a fenced block keeps
// the patch readable both as text and as markdown.
func sessionChangesBlock(diff string) string {
	return sessionChangesHeading + "\n\n```diff\n" + strings.TrimRight(diff, "\n") + "\n```"
}

// sessionSeedBody assembles a seed body: the owner's prose, the session
// changes block, then anything the owner appended after a previous block.
func sessionSeedBody(head, block, tail string) string {
	var b strings.Builder
	if h := strings.TrimSpace(head); h != "" {
		b.WriteString(h)
		b.WriteString("\n\n")
	}
	b.WriteString(block)
	if t := strings.TrimSpace(tail); t != "" {
		b.WriteString("\n\n")
		b.WriteString(t)
	}
	return b.String()
}

// splitSessionChanges splits a seed body around a previously pushed block:
// the prose before it, the text after it, and whether a block was there at
// all. A re-push replaces the old block instead of appending a second one.
//
// The block ends at its closing fence, so prose the owner added after it
// survives. The closing fence must be a bare "```" line: every content line
// of a unified diff carries a '+', '-', ' ' or '@' prefix, so an exact match
// cannot be confused with diff context. A block whose fence was edited away
// has no reliable end and is replaced to the end of the body.
func splitSessionChanges(body string) (head, tail string, hadBlock bool) {
	allLines := strings.Split(body, "\n")
	startLine := -1
	start := 0
	offset := 0
	for n, line := range allLines {
		// Only the generated heading + blank line + diff fence is a block.
		// A prose mention such as "Discuss ## Session changes" must survive
		// a re-push, even when it contains the marker verbatim.
		if line == sessionChangesHeading && n+2 < len(allLines) &&
			allLines[n+1] == "" && strings.HasPrefix(allLines[n+2], "```") {
			startLine = n
			start = offset
			break
		}
		offset += len(line) + 1
	}
	if startLine < 0 {
		return body, "", false
	}
	lines := allLines[startLine:]
	end := -1
	inFence := false
	for n, ln := range lines {
		if n == 0 {
			continue // the heading itself
		}
		t := strings.TrimSpace(ln)
		if !inFence {
			if strings.HasPrefix(t, "```") {
				inFence = true
			}
			continue
		}
		if ln == "```" {
			end = n
			break
		}
	}
	if end < 0 {
		return body[:start], "", true
	}
	return body[:start], strings.Join(lines[end+1:], "\n"), true
}
