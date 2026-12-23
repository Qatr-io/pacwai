package domain

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Qatr-io/pacwai/internal/auth"
	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
)

const aiProxyCompensationTimeout = 10 * time.Second

var errAIProxyReservationCommitAmbiguous = errors.New("AI proxy reservation commit outcome is ambiguous")

// aiProxyCommitAmbiguousError preserves the public 409 while allowing the
// caller to distinguish an ambiguous COMMIT from a definite rolled-back error.
type aiProxyCommitAmbiguousError struct{ cause error }

func (e *aiProxyCommitAmbiguousError) Error() string { return e.cause.Error() }
func (e *aiProxyCommitAmbiguousError) Unwrap() []error {
	return []error{e.cause, errAIProxyReservationCommitAmbiguous}
}

// aiProxyReservationClear is shared by every lifecycle exit that revokes a
// reservation. The expiration is intentionally included even though it is not
// part of the six-column all-or-none CHECK.
const aiProxyReservationClear = `ai_start_id=NULL,
  ai_token_hash=NULL,
  ai_provider_id=NULL,
  ai_provider_type=NULL,
  ai_provider_scope=NULL,
  ai_upstream_base_url=NULL,
  ai_start_expires_at=NULL`

// aiProxyReservationValid is the start-gate validity predicate. Keep the
// request-side created/running access predicate separate: it has different
// status, expiry and pod-coordinate rules.
const aiProxyReservationValid = `ai_start_id IS NOT NULL AND ai_start_id <> ''
  AND ai_token_hash IS NOT NULL AND ai_token_hash <> ''
  AND ai_provider_id IS NOT NULL AND ai_provider_id <> ''
  AND ai_provider_type IS NOT NULL AND ai_provider_type <> ''
  AND ai_provider_scope IS NOT NULL AND ai_provider_scope <> ''
  AND ai_upstream_base_url IS NOT NULL AND ai_upstream_base_url <> ''
  AND ai_start_expires_at IS NOT NULL AND ai_start_expires_at > now()`

// aiProxyActiveSessionsQuery is shared by the optimistic quota check and the
// transactional recheck so the two gates cannot drift apart.
const aiProxyActiveSessionsQuery = `SELECT COUNT(*) FROM agent_session
  WHERE user_id=$1 AND id<>$2 AND (
    status='running' OR (
      status='created'
      AND ` + aiProxyReservationValid + `
    )
  )`

type aiProxyStart struct {
	ID              string
	Token           string
	Hash            string
	ProviderID      string
	ProviderType    string
	ProviderScope   string
	UpstreamBaseURL string
}

func newAIProxyStartID() (string, error) {
	bytes := make([]byte, 16) // exactly 128 random bits
	if _, err := rand.Read(bytes); err != nil {
		return "", fmt.Errorf("generate AI start id: %w", err)
	}
	return hex.EncodeToString(bytes), nil
}

func (s *Service) countActiveSessionsForAIProxy(ctx context.Context, userID, sessionID string) (int, error) {
	var count int
	err := s.pool.QueryRow(ctx, aiProxyActiveSessionsQuery, userID, sessionID).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("count active AI proxy sessions: %w", err)
	}
	return count, nil
}

// reserveAIProxyStart persists a new generation immediately before the runner.
// The SELECT FOR UPDATE and the UPDATE predicate both re-check the current
// row; the quota predicate counts running sessions and valid created
// reservations, never expired/error/stopped residue.
func (s *Service) reserveAIProxyStart(ctx context.Context, userID, projectID, sessionID string, provider *models.ModelProvider, baseURL, scope string, persistent bool) (*aiProxyStart, error) {
	if provider == nil || provider.ID == "" || baseURL == "" || scope == "" {
		return nil, org.ErrInvalidf("AI proxy reservation requires a pinned provider")
	}
	pinnedBaseURL, pinnedScope, err := aiProxyProviderPin(*provider)
	if err != nil || pinnedBaseURL != baseURL || pinnedScope != scope {
		return nil, org.ErrInvalidf("AI proxy reservation pins do not match the current provider")
	}
	token, hash, err := auth.GenerateAIToken()
	if err != nil {
		return nil, err
	}
	startID, err := newAIProxyStartID()
	if err != nil {
		return nil, err
	}
	start := &aiProxyStart{
		ID: startID, Token: token, Hash: hash,
		ProviderID: provider.ID, ProviderType: provider.ProviderType,
		ProviderScope: scope, UpstreamBaseURL: baseURL,
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin AI proxy reservation: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()

	// Serialize quota rechecks for all sessions of one user. Row locks alone
	// do not prevent two different sessions from both observing the last free
	// quota slot; the pair lease does not cover ephemeral sessions either.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, userID); err != nil {
		return nil, fmt.Errorf("lock user quota for AI proxy reservation: %w", err)
	}

	var status string
	var validReservation bool
	err = tx.QueryRow(ctx, `
		SELECT status,
		       (status='created'
		        AND `+aiProxyReservationValid+`) AS valid
		FROM agent_session
		WHERE id=$1 AND user_id=$2 AND project_id=$3
		FOR UPDATE`, sessionID, userID, projectID).Scan(&status, &validReservation)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, org.ErrNotFoundf("session not found")
	}
	if err != nil {
		return nil, fmt.Errorf("lock session for AI proxy reservation: %w", err)
	}
	switch status {
	case models.SessionCreated, models.SessionStopped, models.SessionError:
	case models.SessionRunning:
		return nil, org.ErrConflictf("session is already running")
	default:
		return nil, org.ErrConflictf("session cannot be started from status %q", status)
	}
	if validReservation {
		return nil, org.ErrConflictf("session already has a valid AI proxy start reservation")
	}

	// The current row is excluded after its own valid reservation was rejected;
	// it cannot be running or carry a valid created reservation here.
	var active int
	if err := tx.QueryRow(ctx, aiProxyActiveSessionsQuery, userID, sessionID).Scan(&active); err != nil {
		return nil, fmt.Errorf("recheck AI proxy session quota: %w", err)
	}
	if active >= maxActiveSessionsPerUser {
		return nil, org.ErrConflictf("user already has %d active sessions (max %d) — stop one first", active, maxActiveSessionsPerUser)
	}

	if persistent {
		var leaseSession string
		err := tx.QueryRow(ctx, `
			SELECT session_id FROM session_storage_lease
			WHERE user_id=$1 AND project_id=$2`, userID, projectID).Scan(&leaseSession)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && leaseSession != sessionID) {
			return nil, org.ErrConflictf("session storage lease changed before AI proxy reservation")
		}
		if err != nil {
			return nil, fmt.Errorf("recheck session storage lease for AI proxy reservation: %w", err)
		}
	}

	tag, err := tx.Exec(ctx, `
		UPDATE agent_session
		SET status='created',
		    ai_start_id=$4,
		    ai_token_hash=$5,
		    ai_provider_id=$6,
		    ai_provider_type=$7,
		    ai_provider_scope=$8,
		    ai_upstream_base_url=$9,
		    ai_start_expires_at=clock_timestamp() + ($10::bigint * interval '1 second'),
		    updated_at=now()
		WHERE id=$1 AND user_id=$2 AND project_id=$3
		  AND status IN ('created','stopped','error')
		  AND NOT (
		    status='created'
		    AND `+aiProxyReservationValid+`
		  )`,
		sessionID, userID, projectID, start.ID, start.Hash, start.ProviderID,
		start.ProviderType, start.ProviderScope, start.UpstreamBaseURL,
		int64(sessionStorageLeaseTTL.Seconds()))
	if err != nil {
		return nil, fmt.Errorf("write AI proxy reservation: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return nil, org.ErrConflictf("session state changed before AI proxy reservation")
	}
	if err := tx.Commit(ctx); err != nil {
		// COMMIT has an ambiguous outcome. The caller must not start a runner or
		// release the lease on the assumption that the reservation rolled back.
		cause := org.ErrConflictf("AI proxy reservation commit outcome is unknown; stop/delete the session or wait for the reservation and lease TTL before retrying")
		return nil, &aiProxyCommitAmbiguousError{cause: cause}
	}
	return start, nil
}

// failAIProxyStart compensates every post-reservation exit. The first update
// is generation- and created-status-guarded; only a successful mark is eligible
// for the best-effort clear. A running, stopped, deleted or newer-generation
// row is never touched. The context is detached and bounded because the runner
// may already have exhausted startCtx.
func withAIProxyCompensationError(cause, compensation error) error {
	if compensation == nil {
		return cause
	}
	if cause == nil {
		return fmt.Errorf("AI proxy start compensation failed: %w", compensation)
	}
	return fmt.Errorf("%w (also failed to compensate AI proxy reservation: %v)", cause, compensation)
}

func (s *Service) failAIProxyStart(ctx context.Context, userID, projectID, sessionID string, start *aiProxyStart) error {
	if start == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), aiProxyCompensationTimeout)
	defer cancel()
	tag, err := s.pool.Exec(ctx, `
		UPDATE agent_session SET status='error', updated_at=now()
		WHERE id=$1 AND user_id=$2 AND project_id=$3
		  AND status='created' AND ai_start_id=$4`,
		sessionID, userID, projectID, start.ID)
	if err != nil {
		return fmt.Errorf("mark reserved AI proxy start error: %w", err)
	}
	if tag.RowsAffected() == 0 {
		// In particular, do not clear a running row or a newer generation.
		return nil
	}
	clearTag, err := s.pool.Exec(ctx, `
		UPDATE agent_session SET `+aiProxyReservationClear+`, updated_at=now()
		WHERE id=$1 AND user_id=$2 AND project_id=$3
		  AND ai_start_id=$4 AND status='error'`,
		sessionID, userID, projectID, start.ID)
	if err != nil {
		return fmt.Errorf("clear reserved AI proxy start: %w", err)
	}
	if clearTag.RowsAffected() != 1 {
		return org.ErrConflictf("reserved AI proxy start changed during compensation")
	}
	return nil
}
