package domain

import (
	"errors"

	"github.com/Qatr-io/pacwai/internal/crypto"
	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
)

// credentialState is the security-relevant state of the winning raw key row.
// It is deliberately not derived from EffectiveModelProvider.APIKeySet or
// KeySource: those public surfaces collapse a missing key and a cleared
// override, while the proxy must treat them differently.
type credentialState uint8

const (
	credentialStateKeyAbsent credentialState = iota
	credentialStateUsable
	credentialStateCleared
	credentialStateCorrupt
)

type credentialResolution struct {
	State     credentialState
	Encrypted []byte
}

// winningModelProviderKeyOverride applies the existing inheritance rules to
// raw override rows. The first row wins an equal-rank tie, exactly as the
// legacy effective-provider view does.
func winningModelProviderKeyOverride(p models.ModelProvider, overrides []models.ModelProviderKeyOverride, context ProviderContext) *models.ModelProviderKeyOverride {
	var winning *models.ModelProviderKeyOverride
	for i := range overrides {
		o := &overrides[i]
		if !overrideInContext(*o, context) || oScopeRank(o) < p.Scope().Rank() {
			continue
		}
		if winning == nil || oScopeRank(o) > oScopeRank(winning) {
			copy := *o
			winning = &copy
		}
	}
	return winning
}

// resolveCredentialState derives proxy credential state from the raw
// definition and override rows. A missing definition blob is keyless (including
// an explicit apiKey:"" clear on the definition). A winning cleared override is
// always revoked. A non-cleared override with an empty blob is corrupt, not a
// keyless fallback.
func resolveCredentialState(definition models.ModelProvider, overrides []models.ModelProviderKeyOverride, context ProviderContext) credentialResolution {
	winning := winningModelProviderKeyOverride(definition, overrides, context)
	if winning != nil {
		if winning.Cleared {
			return credentialResolution{State: credentialStateCleared}
		}
		if len(winning.APIKeyEncrypted) == 0 {
			return credentialResolution{State: credentialStateCorrupt}
		}
		return credentialResolution{State: credentialStateUsable, Encrypted: winning.APIKeyEncrypted}
	}
	if len(definition.APIKeyEncrypted) == 0 {
		return credentialResolution{State: credentialStateKeyAbsent}
	}
	return credentialResolution{State: credentialStateUsable, Encrypted: definition.APIKeyEncrypted}
}

// resolveCredentialForProxy is the shared start/request credential boundary.
// The caller must still enforce the admin endpoint grant; keyless only means
// that no upstream authentication header may be injected, never that access is
// allowed without that grant. No plaintext or encrypted blob is included in an
// error.
func (s *Service) resolveCredentialForProxy(definition models.ModelProvider, overrides []models.ModelProviderKeyOverride, context ProviderContext) (plaintext string, keyless bool, err error) {
	resolution := resolveCredentialState(definition, overrides, context)
	switch resolution.State {
	case credentialStateKeyAbsent:
		return "", true, nil
	case credentialStateCleared:
		return "", false, org.ErrConflictf("the winning model-provider credential override is cleared")
	case credentialStateCorrupt:
		// A control-plane key/blob failure is infrastructure, not a bad
		// client credential. Keep it as a raw error so the API middleware
		// returns 503 rather than disguising it as a client 401.
		return "", false, errors.New("the winning model-provider credential blob is empty or invalid")
	case credentialStateUsable:
		if s == nil || len(s.encKey) == 0 || len(resolution.Encrypted) == 0 {
			return "", false, errors.New("the model-provider credential cannot be decrypted")
		}
		plaintext, err := crypto.Decrypt(s.encKey, resolution.Encrypted)
		if err != nil || plaintext == "" {
			return "", false, errors.New("the model-provider credential is corrupt or cannot be decrypted")
		}
		return plaintext, false, nil
	default:
		return "", false, errors.New("unknown model-provider credential state")
	}
}
