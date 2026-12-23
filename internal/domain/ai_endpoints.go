// Instance-admin AI endpoint policy (instance settings slice).
//
// One setting, one DEDICATED route — there is deliberately no generic
// key/value settings API. The instance_setting table (one jsonb row per
// key) is only the persistence:
//
//   - ai_endpoints: {endpoints:[{provider_id,base_url}]} — the instance
//     allowlist of AI provider endpoints. Fail-closed: a fresh installation
//     (no row yet) reports the EMPTY policy, so no endpoint may receive a
//     provider credential until an admin has authorized one.
//
// The value is validated and canonicalized HERE, before the row is written:
// every base_url goes through config.CanonicalAIBaseURL (HTTPS only;
// lowercase scheme/host, default port stripped, no userinfo, query,
// fragment, percent escape, backslash, or "."/".." segments), provider IDs
// must be non-empty and whitespace-free with no duplicates. On read the
// stored policy is re-validated and re-canonicalized with strict JSON
// decoding: a row written outside the API in a shape the contract does not
// pin fails closed instead of authorizing an endpoint.
package domain

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode"

	"github.com/jackc/pgx/v5"

	"github.com/Qatr-io/pacwai/internal/config"
	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
)

// The instance_setting key for the AI endpoint policy. Internal addressing
// only — the API surface is the dedicated route, never this key.
const instanceSettingAIEndpoints = "ai_endpoints"

// GetInstanceAIEndpoints returns the instance AI endpoint policy. A fresh
// installation (no row yet) reports the EMPTY, non-nil list — the fail-
// closed initial state; the GET never creates a row. Stored entries are
// re-validated and re-canonicalized on read — the endpoint policy is a
// security decision. A null or absent stored list reads as the empty deny-all
// policy; a wrong-typed list, unknown field, empty or duplicated provider ID,
// or invalid/non-HTTPS base URL fails closed with an error instead of
// authorizing an endpoint.
func (s *Service) GetInstanceAIEndpoints(ctx context.Context) (*models.InstanceAIEndpoints, error) {
	var raw []byte
	err := s.pool.QueryRow(ctx, `
		SELECT value FROM instance_setting WHERE key=$1`, instanceSettingAIEndpoints).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return parseAIEndpointsSetting(nil)
	}
	if err != nil {
		return nil, fmt.Errorf("get instance ai-endpoints settings: %w", err)
	}
	return parseAIEndpointsSetting(raw)
}

// PutInstanceAIEndpoints validates and persists the endpoint policy as a
// FULL ATOMIC REPLACEMENT: every entry must carry a non-empty provider_id
// without whitespace/control characters (provider IDs need not exist in
// model_provider — the
// endpoint policy and the provider catalog are separate concerns) and a
// base URL that config.CanonicalAIBaseURL accepts; duplicate provider IDs
// are rejected. An explicit empty list is the valid deny-all policy. The
// whole list is rejected as one unit (422) on any invalid entry, leaving
// the stored policy untouched; valid base URLs are canonicalized before the
// row is written, and endpoint order is preserved.
func (s *Service) PutInstanceAIEndpoints(ctx context.Context, endpoints []models.AIAgentEndpoint) (*models.InstanceAIEndpoints, error) {
	normalized, err := normalizeAIEndpoints(endpoints)
	if err != nil {
		return nil, err
	}
	out := &models.InstanceAIEndpoints{Endpoints: normalized}
	if err := s.putInstanceSetting(ctx, instanceSettingAIEndpoints, out); err != nil {
		return nil, err
	}
	return out, nil
}

// normalizeAIEndpoints validates and canonicalizes the complete endpoint
// list in one pass: provider IDs non-empty, free of whitespace/control
// characters and unique; base URLs canonical HTTPS via
// config.CanonicalAIBaseURL. Order is
// preserved and the result is always non-nil (an empty list is a valid
// deny-all policy). Validation failures are 422 domain errors, so a list
// with any invalid entry is rejected as a whole and never half-applies.
func normalizeAIEndpoints(in []models.AIAgentEndpoint) ([]models.AIAgentEndpoint, error) {
	out := make([]models.AIAgentEndpoint, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for i, ep := range in {
		if ep.ProviderID == "" {
			return nil, org.ErrInvalidf("endpoints[%d].provider_id must not be empty", i)
		}
		if strings.IndexFunc(ep.ProviderID, func(r rune) bool {
			return unicode.IsSpace(r) || unicode.IsControl(r)
		}) >= 0 {
			return nil, org.ErrInvalidf("endpoints[%d].provider_id %q must not contain whitespace or control characters", i, ep.ProviderID)
		}
		if _, dup := seen[ep.ProviderID]; dup {
			return nil, org.ErrInvalidf("duplicate provider_id %q in endpoints", ep.ProviderID)
		}
		seen[ep.ProviderID] = struct{}{}
		u, err := config.CanonicalAIBaseURL(ep.BaseURL)
		if err != nil {
			return nil, org.ErrInvalidf("endpoints[%d].base_url is not a valid HTTPS base URL: %v", i, err)
		}
		out = append(out, models.AIAgentEndpoint{ProviderID: ep.ProviderID, BaseURL: u.String()})
	}
	return out, nil
}

// parseAIEndpointsSetting is the shared raw-policy parser for the admin GET
// and the three-SELECT proxy request resolver. A missing row is the empty
// deny-all policy; every stored document is strictly decoded and canonicalized
// before it can authorize a provider.
func parseAIEndpointsSetting(raw []byte) (*models.InstanceAIEndpoints, error) {
	if len(raw) == 0 {
		return &models.InstanceAIEndpoints{Endpoints: []models.AIAgentEndpoint{}}, nil
	}
	var out models.InstanceAIEndpoints
	if err := decodeInstanceSettingStrict(raw, &out); err != nil {
		return nil, fmt.Errorf("decode instance ai-endpoints settings: %w", err)
	}
	endpoints, err := normalizeAIEndpoints(out.Endpoints)
	if err != nil {
		return nil, fmt.Errorf("instance ai-endpoints policy is malformed: %w", err)
	}
	return &models.InstanceAIEndpoints{Endpoints: endpoints}, nil
}

// decodeInstanceSettingStrict decodes one stored instance_setting document
// under the settings contract: unknown fields are rejected — the AI endpoint
// shape is exactly {endpoints:[...]}, with no enabled/allowed extensions.
// instance_setting.value is jsonb, so PostgreSQL has already guaranteed one
// complete JSON document; there is no trailing-data case to handle here.
func decodeInstanceSettingStrict(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}
