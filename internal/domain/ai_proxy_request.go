package domain

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/Qatr-io/pacwai/internal/org"
)

// AIProxyRequestResolution is the server-only result of revalidating one AI
// token. Credential is the current upstream plaintext and must never be logged
// or serialized; the API adapter copies only the fields needed by its proxy.
type AIProxyRequestResolution struct {
	BaseURL      string
	ProviderType string
	Credential   string `json:"-"`
	Keyless      bool
}

type aiProxySessionPin struct {
	SessionID       string
	UserID          string
	ProjectID       string
	WorkspaceID     string
	ProviderID      string
	ProviderType    string
	ProviderScope   string
	UpstreamBaseURL string
}

// ResolveAIProxyRequest revalidates an opaque token on every request. It uses
// exactly three database statements: session/access/pins/policy, the pinned
// provider visible in the current context, and that provider's raw overrides.
// No default-provider lookup or context-validation query is hidden here.
func (s *Service) ResolveAIProxyRequest(ctx context.Context, tokenHash string) (*AIProxyRequestResolution, error) {
	if s == nil || !s.aiProxyEnabled || s.aiProxyURL == "" || tokenHash == "" {
		return nil, org.ErrNotFoundf("AI proxy authorization is unavailable")
	}

	var pin aiProxySessionPin
	var policyRaw []byte
	err := s.pool.QueryRow(ctx, `
		SELECT s.id, s.user_id, s.project_id, p.workspace_id,
		       s.ai_provider_id, s.ai_provider_type, s.ai_provider_scope,
		       s.ai_upstream_base_url, setting.value
		FROM agent_session s
		JOIN users u ON u.id=s.user_id AND u.status='active'
		JOIN project p ON p.id=s.project_id
		JOIN workspace w ON w.id=p.workspace_id AND w.status='active'
		JOIN project_member pm ON pm.project_id=p.id AND pm.user_id=s.user_id
		JOIN workspace_member wm ON wm.workspace_id=w.id AND wm.user_id=s.user_id
		LEFT JOIN instance_setting setting ON setting.key='ai_endpoints'
		WHERE s.ai_token_hash=$1
		  AND s.ai_start_id IS NOT NULL AND s.ai_start_id <> ''
		  AND s.ai_provider_id IS NOT NULL AND s.ai_provider_id <> ''
		  AND s.ai_provider_type IS NOT NULL AND s.ai_provider_type <> ''
		  AND s.ai_provider_scope IS NOT NULL AND s.ai_provider_scope <> ''
		  AND s.ai_upstream_base_url IS NOT NULL AND s.ai_upstream_base_url <> ''
		  AND (
		    (s.status='created' AND s.ai_start_expires_at IS NOT NULL AND s.ai_start_expires_at > now())
		    OR
		    (s.status='running' AND s.ai_start_expires_at IS NULL
		     AND s.k8s_namespace IS NOT NULL AND s.k8s_namespace <> ''
		     AND s.k8s_pod IS NOT NULL AND s.k8s_pod <> '')
		  )`, tokenHash).Scan(
		&pin.SessionID, &pin.UserID, &pin.ProjectID, &pin.WorkspaceID,
		&pin.ProviderID, &pin.ProviderType, &pin.ProviderScope, &pin.UpstreamBaseURL,
		&policyRaw,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, org.ErrNotFoundf("AI proxy session or reservation is not accessible")
	}
	if err != nil {
		return nil, fmt.Errorf("resolve AI proxy session access: %w", err)
	}
	policy, err := parseAIEndpointsSetting(policyRaw)
	if err != nil {
		return nil, err
	}

	context := ProviderContext{UserID: pin.UserID, WorkspaceID: pin.WorkspaceID, ProjectID: pin.ProjectID}
	provider, err := scanModelProvider(s.pool.QueryRow(ctx, `
		SELECT `+modelProviderColumns+` FROM model_provider
		WHERE id=$4 AND `+providerVisibilityPredicate,
		context.UserID, context.ProjectID, context.WorkspaceID, pin.ProviderID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, org.ErrNotFoundf("pinned AI provider is not visible")
	}
	if err != nil {
		return nil, fmt.Errorf("resolve pinned AI provider: %w", err)
	}
	if provider.ID != pin.ProviderID || provider.ProviderType != pin.ProviderType {
		return nil, org.ErrNotFoundf("pinned AI provider changed")
	}
	currentBaseURL, currentScope, err := aiProxyProviderPin(*provider)
	if err != nil {
		return nil, org.ErrNotFoundf("pinned AI provider is not proxy-compatible")
	}
	if currentBaseURL != pin.UpstreamBaseURL || currentScope != pin.ProviderScope {
		return nil, org.ErrNotFoundf("pinned AI provider destination or scope changed")
	}
	if !aiProxyEndpointGranted(policy, provider.ID, currentBaseURL) {
		return nil, org.ErrNotFoundf("pinned AI provider endpoint is not granted")
	}

	overrides, err := s.loadModelProviderOverrides(ctx, []string{provider.ID})
	if err != nil {
		return nil, fmt.Errorf("resolve pinned AI provider overrides: %w", err)
	}
	credential, keyless, err := s.resolveCredentialForProxy(*provider, overrides[provider.ID], context)
	if err != nil {
		return nil, err
	}
	return &AIProxyRequestResolution{
		BaseURL:      currentBaseURL,
		ProviderType: provider.ProviderType,
		Credential:   credential,
		Keyless:      keyless,
	}, nil
}
