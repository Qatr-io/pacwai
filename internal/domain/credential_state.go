package domain

import (
	"errors"
	"fmt"

	"github.com/Qatr-io/pacwai/internal/crypto"
	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
)

// ErrCredentialUnavailable classifies an unreadable control-plane model
// provider credential — an empty or corrupt winning blob, a missing instance
// encryption key, a GCM decryption failure or a blob decrypting to empty
// plaintext — as infrastructure unavailability. It is deliberately a plain
// error and never an *org.Error: a credential read failure is not a client
// conflict, invalid request or authorization outcome. The API layer maps it
// to HTTP 503 with a fixed generic message and must never log the wrapped
// cause, which can carry credential material.
var ErrCredentialUnavailable = errors.New("model provider credential is unavailable")

// credentialUnavailableError classifies an unreadable control-plane credential
// as infrastructure. Error() returns the fixed ErrCredentialUnavailable message
// rather than the cause, so no caller or logger can surface a cause that might
// one day carry credential material; Unwrap still exposes the cause for
// server-side diagnosis and the sentinel for errors.Is. The wrapper is not an
// *org.Error itself, but errors.As walks the entire chain, so this type does
// not by itself keep an *org.Error carried by the cause from being seen: the
// causes wrapped here must stay plain (non-org) errors for that guarantee.
type credentialUnavailableError struct{ cause error }

// Error returns the fixed sentinel message, never the cause's message.
func (e *credentialUnavailableError) Error() string { return ErrCredentialUnavailable.Error() }

// Unwrap exposes both the cause and the sentinel: errors.Is matches
// ErrCredentialUnavailable and the cause chain stays inspectable for
// server-side diagnosis.
func (e *credentialUnavailableError) Unwrap() []error {
	return []error{e.cause, ErrCredentialUnavailable}
}

// credentialUnavailable wraps an existing cause as an infrastructure
// credential failure. The cause stays reachable through Unwrap for diagnosis,
// but Error returns the fixed sentinel message instead of the cause's.
func credentialUnavailable(cause error) error {
	return &credentialUnavailableError{cause: cause}
}

// credentialUnavailablef builds a credential-unavailability error from a
// constant diagnostic cause. Never format plaintext, blob bytes or any other
// credential material into it; Error returns the fixed sentinel message, not
// this text.
func credentialUnavailablef(format string, args ...any) error {
	return credentialUnavailable(fmt.Errorf(format, args...))
}

// decryptModelProviderCredential is the shared decryption boundary for one
// winning encrypted credential blob. An encrypted blob that decrypts to empty
// plaintext is corrupt, never a successful keyless credential. A missing
// instance encryption key or a GCM failure fails closed with a generic error
// that carries neither the plaintext nor the stored blob, so the error cannot
// be used as a decryption oracle.
func (s *Service) decryptModelProviderCredential(encrypted []byte) (string, error) {
	if len(encrypted) == 0 || s == nil || len(s.encKey) == 0 {
		return "", errors.New("the model-provider credential cannot be decrypted")
	}
	plain, err := crypto.Decrypt(s.encKey, encrypted)
	if err != nil || plain == "" {
		return "", errors.New("the model-provider credential is corrupt or cannot be decrypted")
	}
	return plain, nil
}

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

// credentialMode names the direct start and AI-proxy start/request boundaries
// that share the raw credential state machine but treat a cleared override
// differently: proxy mode refuses it as a client conflict, direct mode accepts
// it as a valid keyless start.
type credentialMode uint8

const (
	credentialModeProxy credentialMode = iota
	credentialModeDirect
)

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

// resolveCredentialState derives the credential state from the raw
// definition and override rows, shared by the direct and proxy start
// boundaries. A missing definition blob is keyless (including an explicit
// apiKey:"" clear on the definition). A winning cleared override is always
// revoked. A non-cleared override with an empty blob is corrupt, not a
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

// resolveCredential is the single shared credential boundary over one resolved
// raw credential state, used by the direct start path and the AI-proxy
// start/request paths. The two modes differ on only two points: a cleared
// override is a client conflict in proxy mode but a valid keyless start in
// direct mode, and only the direct
// decrypt failure keeps its historical message prefix. Every other unreadable
// state — corrupt or empty blob, missing instance key, decryption failure,
// empty plaintext and an unknown state — fails closed with
// ErrCredentialUnavailable, before any start side effect, so the caller keeps
// the session's current status. No plaintext or encrypted blob is included in
// an error.
func (s *Service) resolveCredential(resolution credentialResolution, mode credentialMode) (plaintext string, keyless bool, err error) {
	switch resolution.State {
	case credentialStateKeyAbsent:
		return "", true, nil
	case credentialStateCleared:
		if mode == credentialModeDirect {
			return "", true, nil
		}
		return "", false, org.ErrConflictf("the winning model-provider credential override is cleared")
	case credentialStateCorrupt:
		// A control-plane key/blob failure is infrastructure, not a bad
		// client credential. Classify it with ErrCredentialUnavailable so the
		// API middleware returns 503 rather than disguising it as a client
		// 401 or an internal error.
		return "", false, credentialUnavailablef("the winning model-provider credential blob is empty or invalid")
	case credentialStateUsable:
		plain, err := s.decryptModelProviderCredential(resolution.Encrypted)
		if err != nil {
			if mode == credentialModeDirect {
				// Keep the historical direct-start decrypt message. The prefix
				// wraps the credential-unavailable error from the OUTSIDE,
				// because Error() returns the fixed sentinel message, not the
				// cause, so an inside prefix would be hidden.
				return "", false, fmt.Errorf("decrypt effective model provider credential: %w", credentialUnavailable(err))
			}
			return "", false, credentialUnavailable(err)
		}
		return plain, false, nil
	default:
		return "", false, credentialUnavailablef("unknown model-provider credential state")
	}
}

// resolveCredentialForProxy is the shared start/request credential boundary
// for AI-proxy mode. The caller must still enforce the admin endpoint grant;
// keyless only means that no upstream authentication header may be injected,
// never that access is allowed without that grant. A winning cleared override
// is an explicit revocation and stays a client domain conflict; every other
// unreadable credential state fails closed with ErrCredentialUnavailable. No
// plaintext or encrypted blob is included in an error.
func (s *Service) resolveCredentialForProxy(definition models.ModelProvider, overrides []models.ModelProviderKeyOverride, context ProviderContext) (plaintext string, keyless bool, err error) {
	return s.resolveCredential(resolveCredentialState(definition, overrides, context), credentialModeProxy)
}

// resolveCredentialForDirect is the direct-start credential boundary. It
// shares the raw state machine with the proxy resolver and differs on one
// state only: a winning cleared override is a valid keyless start in direct
// mode, while proxy mode refuses that explicit revocation. A keyless
// definition and a cleared override both yield keyless=true and never
// resurrect another credential source. Every unreadable credential state
// (empty or corrupt blob, missing encryption key, decryption failure, empty
// plaintext, unknown state) fails closed with ErrCredentialUnavailable, so
// the caller refuses the start BEFORE the runner, the storage lease and the
// reservation and the session keeps its current status. The decryption
// failure keeps the historical "decrypt effective model provider credential"
// message. No plaintext or encrypted blob is included in an error.
func (s *Service) resolveCredentialForDirect(definition models.ModelProvider, overrides []models.ModelProviderKeyOverride, context ProviderContext) (plaintext string, keyless bool, err error) {
	return s.resolveCredential(resolveCredentialState(definition, overrides, context), credentialModeDirect)
}
