package domain

import (
	"fmt"
	"strings"

	"github.com/Qatr-io/pacwai/internal/config"
	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
)

// SetAIProxyConfig enables the runtime proxy only with its exact internal
// Pacwai base URL. Disabled mode deliberately ignores the URL and preserves the
// historical direct-provider behavior.
func (s *Service) SetAIProxyConfig(enabled bool, rawURL string) error {
	if !enabled {
		s.aiProxyEnabled = false
		s.aiProxyURL = ""
		return nil
	}
	canonical, err := config.CanonicalAIProxyURL(rawURL)
	if err != nil {
		return fmt.Errorf("invalid AI proxy URL: %w", err)
	}
	s.aiProxyURL = canonical
	s.aiProxyEnabled = true
	return nil
}

// aiProxyProviderPin returns the canonical upstream base and the canonical
// scope identity stored with a reservation. The provider type is checked here
// as well; callers can use p.ProviderType after a nil error.
func aiProxyProviderPin(p models.ModelProvider) (baseURL, scope string, err error) {
	switch p.ProviderType {
	case models.ProviderTypeAnthropic, models.ProviderTypeOpenAI,
		models.ProviderTypeOpenAICompatible, models.ProviderTypeOther:
	default:
		return "", "", org.ErrInvalidf("unsupported AI proxy provider type %q", p.ProviderType)
	}
	canonical, err := config.CanonicalAIBaseURL(p.BaseURL)
	if err != nil {
		return "", "", org.ErrInvalidf("AI proxy provider base URL is not canonical HTTPS: %v", err)
	}
	if p.ProviderType == models.ProviderTypeAnthropic && canonical.Path == "" {
		return "", "", org.ErrInvalidf("Anthropic AI proxy base URL must include an explicit path")
	}
	if strings.Contains(canonical.Path, "//") {
		return "", "", org.ErrInvalidf("AI proxy provider base URL must not contain empty path segments")
	}

	providerScope := p.Scope()
	if !providerScope.Valid() {
		return "", "", org.ErrInvalidf("model provider has multiple scope identities")
	}
	switch {
	case providerScope.OwnerUserID != nil:
		if *providerScope.OwnerUserID == "" {
			return "", "", org.ErrInvalidf("model provider user scope is empty")
		}
		scope = "user:" + *providerScope.OwnerUserID
	case providerScope.ProjectID != nil:
		if *providerScope.ProjectID == "" {
			return "", "", org.ErrInvalidf("model provider project scope is empty")
		}
		scope = "project:" + *providerScope.ProjectID
	case providerScope.WorkspaceID != nil:
		if *providerScope.WorkspaceID == "" {
			return "", "", org.ErrInvalidf("model provider workspace scope is empty")
		}
		scope = "workspace:" + *providerScope.WorkspaceID
	default:
		scope = models.ProviderScopeInstance
	}
	return canonical.String(), scope, nil
}

// aiProxyEndpointGranted is an exact grant check. Provider presence alone is
// insufficient when its URL changed: both the pinned ID and canonical URL must
// match the admin policy entry.
func aiProxyEndpointGranted(policy *models.InstanceAIEndpoints, providerID, baseURL string) bool {
	if policy == nil {
		return false
	}
	for _, endpoint := range policy.Endpoints {
		if endpoint.ProviderID == providerID && endpoint.BaseURL == baseURL {
			return true
		}
	}
	return false
}
