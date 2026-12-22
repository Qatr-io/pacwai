package domain

import (
	"context"
	"strings"
	"unicode"

	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
)

// GetEffectiveModelProviderInContext resolves one definition visible in a
// context for secure model discovery (docs/provider-models-plan.md,
// "Découverte dynamique").
//
// It is the single-provider twin of ListEffectiveModelProviders: the same
// providerVisibilityPredicate decides visibility and loadEffectiveModelProvider
// applies the same nearest-override merge, so the targeted read agrees with the
// list on identity, origin/inheritance metadata, catalog and effective key
// metadata. Only the requested definition and its own overrides are read,
// never the whole catalog of encrypted blobs.
//
// The result carries the sanitized metadata (APIKeySet, KeySource, OriginScope,
// Inherited) plus the winning encrypted blob, which stays internal: the field
// is `json:"-"`, so it is never serialized. Decrypt it with
// DecryptModelProviderCredential only inside the backend, immediately before
// the outbound provider request, and never persist or log it.
//
// IsEffectiveDefault is intentionally left false: electing the nearest default
// is a catalog-wide question, answered by findDefaultModelProviderForContext /
// ResolveModelProviderForContext, not by a lookup of one definition.
//
// A missing definition and a definition that is invisible in this context are
// indistinguishable: both return org.ErrNotFound, so the lookup never leaks the
// existence of another scope's provider. Actor membership and roles remain the
// route's responsibility, as for every other provider read.
func (s *Service) GetEffectiveModelProviderInContext(ctx context.Context, providerID string, context ProviderContext) (*models.EffectiveModelProvider, error) {
	p, err := s.GetModelProviderInContext(ctx, providerID, context)
	if err != nil {
		return nil, err
	}
	return s.loadEffectiveModelProvider(ctx, p, context)
}

// NormalizeDiscoveredProviderModelID trims and validates one model ID reported
// by an upstream provider during dynamic discovery (docs/provider-models-plan.md,
// « Découverte dynamique des modèles »).
//
// It applies exactly the manual catalog rules (normalizeProviderModelID):
// trimmed and non-empty, no '#', no control characters, valid UTF-8 and at most
// providerModelIDByteLimit bytes, with case preserved and '/' kept, since
// upstream IDs are namespaced. On top of those it rejects Unicode category Cf —
// zero-width space/joiner, bidi overrides and isolates, soft hyphen — which an
// upstream can hide inside an ID that renders as a perfectly ordinary model
// name. TrimSpace does not remove any of them, so they cannot sneak in behind
// the trim either.
//
// It is a pure function of one ID: counting skipped IDs and deduplicating them
// is the discovery client's job, and one bad ID must never fail the whole
// discovery run. Errors are org.ErrInvalid, like every other catalog constraint.
func NormalizeDiscoveredProviderModelID(raw string) (string, error) {
	id, err := normalizeProviderModelID(raw)
	if err != nil {
		return "", err
	}
	if strings.IndexFunc(id, isUnicodeFormatRune) >= 0 {
		return "", org.ErrInvalidf("model ID %q must not contain Unicode format characters", id)
	}
	return id, nil
}

// isUnicodeFormatRune reports whether r is an invisible formatting character
// (Unicode category Cf): zero-width space, joiners, bidi overrides and isolates,
// soft hyphen. Such a character changes how a renderer displays an ID without
// changing the ID a human reads, which is why discovered IDs may not carry one.
func isUnicodeFormatRune(r rune) bool { return unicode.In(r, unicode.Cf) }
