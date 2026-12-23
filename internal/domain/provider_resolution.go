package domain

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
)

// providerDefaultOrder is the SQL counterpart of the stable sort used by
// ListEffectiveModelProviders. Keep both in sync; the parity tests compare the
// targeted result with the effective list for mixed-scope default fixtures.
const providerDefaultOrder = `CASE
  WHEN owner_user_id IS NOT NULL THEN 3
  WHEN project_id IS NOT NULL THEN 2
  WHEN workspace_id IS NOT NULL THEN 1
  ELSE 0
END DESC, model_provider.name, model_provider.id`

// newEffectiveModelProvider applies the same nearest-override rule to every
// read path. In particular, the embedded encrypted blob is replaced by the
// winning override blob (or cleared), so a caller cannot accidentally decrypt
// the definition's own key after an override has won.
func newEffectiveModelProvider(p models.ModelProvider, overrides []models.ModelProviderKeyOverride, context ProviderContext) models.EffectiveModelProvider {
	winning := winningModelProviderKeyOverride(p, overrides, context)

	effective := models.EffectiveModelProvider{
		ModelProvider: p,
		OriginScope:   p.Scope().Name(),
		Inherited:     p.Scope().Rank() < context.Scope().Rank(),
	}
	effective.APIKeySet = len(p.APIKeyEncrypted) > 0
	effective.KeySource = "none"
	if len(p.APIKeyEncrypted) > 0 {
		effective.KeySource = "own"
		if effective.Inherited {
			effective.KeySource = "inherited"
		}
	}
	if winning != nil {
		effective.APIKeyEncrypted = nil
		if winning.Cleared {
			effective.APIKeySet = false
			effective.KeySource = "none"
		} else {
			effective.APIKeyEncrypted = winning.APIKeyEncrypted
			effective.APIKeySet = len(winning.APIKeyEncrypted) > 0
			effective.KeySource = "override"
		}
	}
	return effective
}

// loadModelProviderOverrides loads only the requested providers' overrides.
// Session startup uses a one-element ID list; the effective list uses all
// visible IDs. No plaintext key is reconstructed here.
func (s *Service) loadModelProviderOverrides(ctx context.Context, ids []string) (map[string][]models.ModelProviderKeyOverride, error) {
	overrides := make(map[string][]models.ModelProviderKeyOverride)
	if len(ids) == 0 {
		return overrides, nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT provider_id, workspace_id, project_id, owner_user_id, api_key_encrypted, cleared, created_at, updated_at
		FROM model_provider_key_override WHERE provider_id = ANY($1)`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var o models.ModelProviderKeyOverride
		if err := rows.Scan(&o.ProviderID, &o.WorkspaceID, &o.ProjectID, &o.OwnerUserID, &o.APIKeyEncrypted, &o.Cleared, &o.CreatedAt, &o.UpdatedAt); err != nil {
			return nil, err
		}
		overrides[o.ProviderID] = append(overrides[o.ProviderID], o)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return overrides, nil
}

// loadEffectiveModelProvider merges one already-visible definition with only
// its own overrides through newEffectiveModelProvider. It backs targeted model
// discovery reads, so their result cannot drift from ListEffectiveModelProviders.
func (s *Service) loadEffectiveModelProvider(ctx context.Context, p *models.ModelProvider, context ProviderContext) (*models.EffectiveModelProvider, error) {
	overrides, err := s.loadModelProviderOverrides(ctx, []string{p.ID})
	if err != nil {
		return nil, err
	}
	effective := newEffectiveModelProvider(*p, overrides[p.ID], context)
	return &effective, nil
}

// findDefaultModelProviderDefinitionForContext performs the targeted default
// lookup without collapsing raw key rows. Both direct and proxy session startup
// need the definition and every override to distinguish keyless, cleared and
// corrupt state.
func (s *Service) findDefaultModelProviderDefinitionForContext(ctx context.Context, context ProviderContext) (*models.ModelProvider, []models.ModelProviderKeyOverride, error) {
	if err := s.validateProviderContext(ctx, context); err != nil {
		return nil, nil, err
	}
	p, err := scanModelProvider(s.pool.QueryRow(ctx, `
		SELECT `+modelProviderColumns+` FROM model_provider
		WHERE `+providerVisibilityPredicate+` AND is_default
		ORDER BY `+providerDefaultOrder+` LIMIT 1`,
		context.UserID, context.ProjectID, context.WorkspaceID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	overrides, err := s.loadModelProviderOverrides(ctx, []string{p.ID})
	if err != nil {
		return nil, nil, err
	}
	return p, overrides[p.ID], nil
}

// findDefaultModelProviderForContext performs the targeted default lookup and
// effective-view projection for callers that need provider metadata. It returns
// (nil, nil) when no default is visible. Session startup uses the raw-definition
// helper directly in both modes so it can distinguish keyless, cleared and
// corrupt credentials without falling back to another credential source.
func (s *Service) findDefaultModelProviderForContext(ctx context.Context, context ProviderContext) (*models.EffectiveModelProvider, error) {
	p, overrides, err := s.findDefaultModelProviderDefinitionForContext(ctx, context)
	if err != nil || p == nil {
		return nil, err
	}
	effective := newEffectiveModelProvider(*p, overrides, context)
	effective.IsEffectiveDefault = true
	return &effective, nil
}

// DecryptModelProviderCredential returns the plaintext credential of an
// already resolved effective provider. "", nil when the effective view holds no
// key — a keyless definition or a cleared override, both KeySource "none" and
// both valid configurations — and the decryption of the winning encrypted blob
// otherwise. A winning, non-cleared override (KeySource "override") whose blob
// is empty is corrupt, not keyless: it fails closed with ErrCredentialUnavailable
// rather than reporting an empty credential that would reach the outbound
// provider as if it were configured. An encrypted blob that decrypts to empty
// plaintext is equally corrupt and fails closed in the shared helper.
//
// Backend-only. The result feeds the outbound provider request or the session
// container and must never be written to a response, a log or a catalog;
// EffectiveModelProvider.APIKeyEncrypted stays `json:"-"` for that reason. A
// failure is wrapped without carrying the plaintext or the stored blob, so the
// error cannot be used as a decryption oracle.
func (s *Service) DecryptModelProviderCredential(effective *models.EffectiveModelProvider) (string, error) {
	if effective == nil {
		return "", org.ErrInvalidf("effective model provider is required")
	}
	if len(effective.APIKeyEncrypted) == 0 {
		// A winning, non-cleared override with an empty blob is corrupt, not a
		// keyless credential. Genuine keyless and cleared rows have KeySource
		// "none" and stay ("", nil).
		if effective.KeySource == "override" {
			return "", credentialUnavailablef("the winning model-provider credential blob is empty")
		}
		return "", nil
	}
	plain, err := s.decryptModelProviderCredential(effective.APIKeyEncrypted)
	if err != nil {
		// Classify the failure with ErrCredentialUnavailable. The historical
		// decrypt prefix wraps it from the OUTSIDE, because Error() returns the
		// fixed sentinel message, not the cause.
		return "", fmt.Errorf("decrypt effective model provider credential: %w", credentialUnavailable(err))
	}
	return plain, nil
}
