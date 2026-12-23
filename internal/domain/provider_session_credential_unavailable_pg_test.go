package domain

import (
	"context"
	"errors"
	"testing"

	"github.com/Qatr-io/pacwai/internal/crypto"
	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TestStartAgentSessionCorruptWinningOverrideIsCredentialUnavailable pins the
// public startup contract for an unreadable winning model-provider key override
// in both direct and AI-proxy mode. The failure is infrastructure/credential
// unavailability, not a client conflict: it must be classified with the domain
// sentinel, must not reach the session runner, and must leave the already-created
// session row in created status.
func TestStartAgentSessionCorruptWinningOverrideIsCredentialUnavailable(t *testing.T) {
	t.Run("direct mode", func(t *testing.T) {
		svc, pool := ssService(t)
		rec := psxWireSessionRunner(t, svc)
		provider := ssSeedDefaultProvider(t, svc)
		userScope := models.ProviderScope{OwnerUserID: providerScopeString(pgTestUserAlice)}
		if _, err := svc.UpsertModelProviderKeyOverride(context.Background(), provider.ID, userScope,
			pgKey("provider-session-corrupt-override-key"), false); err != nil {
			t.Fatalf("create winning provider key override: %v", err)
		}
		psxCorruptOverrideKeyAtRest(t, pool, provider.ID)

		psxAssertCredentialUnavailableStart(t, svc, rec, pool, "direct mode with corrupt winning override")
	})

	t.Run("AI proxy mode", func(t *testing.T) {
		svc, pool := ssService(t)
		rec := psxWireSessionRunner(t, svc)
		provider := aiplxSetup(t, svc, pool)
		userScope := models.ProviderScope{OwnerUserID: providerScopeString(pgTestUserAlice)}
		if _, err := svc.UpsertModelProviderKeyOverride(context.Background(), provider.ID, userScope,
			pgKey("provider-session-proxy-corrupt-override-key"), false); err != nil {
			t.Fatalf("create winning provider key override: %v", err)
		}
		psxCorruptOverrideKeyAtRest(t, pool, provider.ID)

		psxAssertCredentialUnavailableStart(t, svc, rec, pool, "AI proxy mode with corrupt winning override")
	})
}

// ---------- winning-credential fixtures ----------

// psxAssertWinningOverrideAtRest pins the staged at-rest state of the
// provider's override row: non-cleared, blob NOT NULL, and exactly wantLen
// bytes. It guards the empty-credential fixtures against silently
// degenerating (a NULL blob or a cleared row would test a different
// contract), so a fixture break aborts instead of misreporting.
func psxAssertWinningOverrideAtRest(t *testing.T, pool *pgxpool.Pool, providerID string, wantLen int) {
	t.Helper()
	var cleared, notNull bool
	var byteLen int
	if err := pool.QueryRow(context.Background(), `
		SELECT cleared, api_key_encrypted IS NOT NULL, COALESCE(octet_length(api_key_encrypted), -1)
		FROM model_provider_key_override WHERE provider_id=$1`, providerID).Scan(&cleared, &notNull, &byteLen); err != nil {
		t.Fatalf("read winning override at rest: %v", err)
	}
	if cleared {
		t.Fatalf("winning override is cleared; these fixtures pin a NON-cleared winning override")
	}
	if !notNull {
		t.Fatalf("winning override api_key_encrypted IS NULL; the pinned variants are non-NULL bytea")
	}
	if byteLen != wantLen {
		t.Fatalf("winning override blob length = %d, want %d", byteLen, wantLen)
	}
}

// psxStageEmptyOverrideBlobAtRest rewrites the provider's winning override so
// its encrypted key is an EMPTY, non-NULL bytea. The public upsert API cannot
// produce this row (it rejects empty keys), but the DB CHECK only requires
// api_key_encrypted IS NOT NULL for non-cleared rows, so non-null empty bytes
// are a legal at-rest state that must be staged with direct SQL (house
// pattern: psxCorruptOverrideKeyAtRest).
func psxStageEmptyOverrideBlobAtRest(t *testing.T, pool *pgxpool.Pool, providerID string) {
	t.Helper()
	tag, err := pool.Exec(context.Background(),
		`UPDATE model_provider_key_override SET api_key_encrypted=''::bytea, cleared=false WHERE provider_id=$1`,
		providerID)
	if err != nil {
		t.Fatalf("stage empty override blob: %v", err)
	}
	if tag.RowsAffected() != 1 {
		t.Fatalf("stage empty override blob: %d rows affected, want 1", tag.RowsAffected())
	}
	psxAssertWinningOverrideAtRest(t, pool, providerID, 0)
}

// psxStageOverrideBlobDecryptingToEmptyAtRest replaces the winning override
// blob with a VALID ciphertext of the empty plaintext: structurally sound and
// decryptable, but carrying no usable credential.
func psxStageOverrideBlobDecryptingToEmptyAtRest(t *testing.T, svc *Service, pool *pgxpool.Pool, providerID string) {
	t.Helper()
	blob, err := crypto.Encrypt(svc.encKey, "")
	if err != nil {
		t.Fatalf("encrypt empty-plaintext override fixture: %v", err)
	}
	tag, err := pool.Exec(context.Background(),
		`UPDATE model_provider_key_override SET api_key_encrypted=$2, cleared=false WHERE provider_id=$1`,
		providerID, blob)
	if err != nil {
		t.Fatalf("stage decrypts-to-empty override blob: %v", err)
	}
	if tag.RowsAffected() != 1 {
		t.Fatalf("stage decrypts-to-empty override blob: %d rows affected, want 1", tag.RowsAffected())
	}
	psxAssertWinningOverrideAtRest(t, pool, providerID, len(blob))
	// Fixture sanity: the at-rest blob really is a valid ciphertext of the
	// empty string, so a start failure below can only come from the
	// empty-plaintext rule, never from a broken fixture.
	var atRest []byte
	if err := pool.QueryRow(context.Background(),
		`SELECT api_key_encrypted FROM model_provider_key_override WHERE provider_id=$1`, providerID).Scan(&atRest); err != nil {
		t.Fatalf("read staged override blob: %v", err)
	}
	if plain, err := crypto.Decrypt(svc.encKey, atRest); err != nil || plain != "" {
		t.Fatalf("decrypts-to-empty fixture broken: decrypt = (%q, %v), want (\"\", nil)", plain, err)
	}
}

// psxAssertCredentialUnavailableStart pins the public startup contract for a
// winning non-cleared override whose key is unreadable or present-but-unusable
// (an EMPTY bytea, invalid ciphertext, or a valid ciphertext of the empty
// string). The start must fail with the domain sentinel ErrCredentialUnavailable
// — infrastructure, never a client *org.Error — return no session, never reach
// the runner (an unusable credential is NOT a keyless start), and leave the
// session created with no lease and no reservation.
func psxAssertCredentialUnavailableStart(t *testing.T, svc *Service, rec *psxSessionRecorder, pool *pgxpool.Pool, label string) {
	t.Helper()

	runnerBefore := rec.startCount()
	sess := psxCreateSession(t, svc, pgTestUserAlice, pgTestPrjOne)
	got, err := svc.StartAgentSession(context.Background(), pgTestUserAlice, pgTestPrjOne, sess.ID)
	if err == nil {
		t.Fatalf("%s: StartAgentSession succeeded with session %+v (an unusable credential must not start keyless), want ErrCredentialUnavailable", label, got)
	}
	if !errors.Is(err, ErrCredentialUnavailable) {
		t.Fatalf("%s: StartAgentSession error = %v (%T), want it to match ErrCredentialUnavailable", label, err, err)
	}
	var domainErr *org.Error
	if errors.As(err, &domainErr) {
		t.Errorf("%s: StartAgentSession error is a client domain error (kind %d: %v); credential unavailability must be infrastructure, not *org.Error", label, domainErr.Kind, err)
	}
	if got != nil {
		t.Errorf("%s: StartAgentSession returned a session with an error: %+v", label, got)
	}
	if n := rec.startCount(); n != runnerBefore {
		t.Errorf("%s: session runner received %d new StartSession call(s), want 0", label, n-runnerBefore)
	}

	after, err := svc.GetAgentSession(context.Background(), pgTestUserAlice, pgTestPrjOne, sess.ID)
	if err != nil {
		t.Fatalf("%s: reload session after refused start: %v", label, err)
	}
	if after.Status != models.SessionCreated {
		t.Errorf("%s: persisted session status = %q, want %q", label, after.Status, models.SessionCreated)
	}
	if leases := ssLeaseRows(t, pool, pgTestUserAlice, pgTestPrjOne); len(leases) != 0 {
		t.Errorf("%s: lease rows after refused start = %d, want 0: %+v", label, len(leases), leases)
	}
	if n := aiplxNullReservationFieldCount(t, pool, sess.ID); n != 7 {
		t.Errorf("%s: NULL AI-proxy reservation fields = %d, want 7 (credential unavailability must fail before reservation)", label, n)
	}
}

// TestStartAgentSessionEmptyBlobWinningOverrideIsCredentialUnavailable pins
// the acceptance rule for a winning non-cleared override whose
// api_key_encrypted is an EMPTY bytea (non-NULL — the DB CHECK permits
// non-null empty bytes): direct and AI-proxy startup must both fail with
// ErrCredentialUnavailable instead of starting keyless.
func TestStartAgentSessionEmptyBlobWinningOverrideIsCredentialUnavailable(t *testing.T) {
	t.Run("direct mode", func(t *testing.T) {
		svc, pool := ssService(t)
		rec := psxWireSessionRunner(t, svc)
		provider := ssSeedDefaultProvider(t, svc)
		userScope := models.ProviderScope{OwnerUserID: providerScopeString(pgTestUserAlice)}
		// The public API creates the winning row with a valid key; the empty
		// blob itself is staged at rest with SQL (the API rejects it).
		if _, err := svc.UpsertModelProviderKeyOverride(context.Background(), provider.ID, userScope,
			pgKey("provider-session-empty-blob-override-key"), false); err != nil {
			t.Fatalf("create winning provider key override: %v", err)
		}
		psxStageEmptyOverrideBlobAtRest(t, pool, provider.ID)

		psxAssertCredentialUnavailableStart(t, svc, rec, pool, "direct mode with empty-bytea winning override")
	})

	t.Run("AI proxy mode", func(t *testing.T) {
		svc, pool := ssService(t)
		rec := psxWireSessionRunner(t, svc)
		provider := aiplxSetup(t, svc, pool)
		userScope := models.ProviderScope{OwnerUserID: providerScopeString(pgTestUserAlice)}
		if _, err := svc.UpsertModelProviderKeyOverride(context.Background(), provider.ID, userScope,
			pgKey("provider-session-proxy-empty-blob-override-key"), false); err != nil {
			t.Fatalf("create winning provider key override: %v", err)
		}
		psxStageEmptyOverrideBlobAtRest(t, pool, provider.ID)

		psxAssertCredentialUnavailableStart(t, svc, rec, pool, "AI proxy mode with empty-bytea winning override")
	})
}

// TestStartAgentSessionDecryptsToEmptyWinningOverrideIsCredentialUnavailable
// pins the companion rule: a winning non-cleared override holding a VALID
// encrypted blob that decrypts to the EMPTY plaintext is equally unusable —
// direct and AI-proxy startup must both fail with ErrCredentialUnavailable
// instead of starting keyless.
func TestStartAgentSessionDecryptsToEmptyWinningOverrideIsCredentialUnavailable(t *testing.T) {
	t.Run("direct mode", func(t *testing.T) {
		svc, pool := ssService(t)
		rec := psxWireSessionRunner(t, svc)
		provider := ssSeedDefaultProvider(t, svc)
		userScope := models.ProviderScope{OwnerUserID: providerScopeString(pgTestUserAlice)}
		if _, err := svc.UpsertModelProviderKeyOverride(context.Background(), provider.ID, userScope,
			pgKey("provider-session-decrypts-empty-override-key"), false); err != nil {
			t.Fatalf("create winning provider key override: %v", err)
		}
		psxStageOverrideBlobDecryptingToEmptyAtRest(t, svc, pool, provider.ID)

		psxAssertCredentialUnavailableStart(t, svc, rec, pool, "direct mode with decrypts-to-empty winning override")
	})

	t.Run("AI proxy mode", func(t *testing.T) {
		svc, pool := ssService(t)
		rec := psxWireSessionRunner(t, svc)
		provider := aiplxSetup(t, svc, pool)
		userScope := models.ProviderScope{OwnerUserID: providerScopeString(pgTestUserAlice)}
		if _, err := svc.UpsertModelProviderKeyOverride(context.Background(), provider.ID, userScope,
			pgKey("provider-session-proxy-decrypts-empty-override-key"), false); err != nil {
			t.Fatalf("create winning provider key override: %v", err)
		}
		psxStageOverrideBlobDecryptingToEmptyAtRest(t, svc, pool, provider.ID)

		psxAssertCredentialUnavailableStart(t, svc, rec, pool, "AI proxy mode with decrypts-to-empty winning override")
	})
}

// TestStartAgentSessionPersistentEmptyOverrideFailsBeforeLease is the
// persistent-session direct variant. Unlike the ephemeral starts above — for
// which the lease assertion is trivially zero — a persistent start acquires
// the (user, project) pair lease immediately before the runner, so a
// surviving lease row would prove the credential gate ran AFTER lease
// acquisition. The refusal must therefore leave the lease table empty.
func TestStartAgentSessionPersistentEmptyOverrideFailsBeforeLease(t *testing.T) {
	svc, pool := ssService(t)
	rec := psxWireSessionRunner(t, svc)
	provider := ssSeedDefaultProvider(t, svc)
	userScope := models.ProviderScope{OwnerUserID: providerScopeString(pgTestUserAlice)}
	if _, err := svc.UpsertModelProviderKeyOverride(context.Background(), provider.ID, userScope,
		pgKey("provider-session-persistent-empty-override-key"), false); err != nil {
		t.Fatalf("create winning provider key override: %v", err)
	}
	psxStageEmptyOverrideBlobAtRest(t, pool, provider.ID)

	ssEnablePersistence(t, pool, "1Gi", "50Gi")
	const sessionID = "psx-persistent-empty-override"
	ssSeedSession(t, pool, sessionID, pgTestUserAlice, pgTestPrjOne, true, ssSize("5Gi"))

	runnerBefore := rec.startCount()
	got, err := svc.StartAgentSession(context.Background(), pgTestUserAlice, pgTestPrjOne, sessionID)
	if err == nil {
		t.Fatalf("StartAgentSession succeeded with session %+v (an empty credential must not start keyless), want ErrCredentialUnavailable", got)
	}
	if !errors.Is(err, ErrCredentialUnavailable) {
		t.Fatalf("StartAgentSession error = %v (%T), want it to match ErrCredentialUnavailable", err, err)
	}
	var domainErr *org.Error
	if errors.As(err, &domainErr) {
		t.Errorf("StartAgentSession error is a client domain error (kind %d: %v); credential unavailability must be infrastructure, not *org.Error", domainErr.Kind, err)
	}
	if got != nil {
		t.Errorf("StartAgentSession returned a session with an error: %+v", got)
	}
	if n := rec.startCount(); n != runnerBefore {
		t.Errorf("session runner received %d new StartSession call(s), want 0", n-runnerBefore)
	}
	if leases := ssLeaseRows(t, pool, pgTestUserAlice, pgTestPrjOne); len(leases) != 0 {
		t.Errorf("lease rows after refused persistent start = %d, want 0 (the credential gate must fail before lease acquisition): %+v", len(leases), leases)
	}
	if n := aiplxNullReservationFieldCount(t, pool, sessionID); n != 7 {
		t.Errorf("NULL AI-proxy reservation fields = %d, want 7 (credential unavailability must fail before reservation)", n)
	}
	if status := ssStatus(t, pool, sessionID); status != models.SessionCreated {
		t.Errorf("persisted session status = %q, want %q", status, models.SessionCreated)
	}
}
