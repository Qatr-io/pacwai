package api

import (
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/Qatr-io/pacwai/internal/config"
	"github.com/Qatr-io/pacwai/internal/models"
)

var (
	errInvalidAIProxyBaseURL = errors.New("invalid AI proxy base URL")
	errInvalidAIProxyRoute   = errors.New("invalid AI proxy route/provider combination")
	errInvalidAIProxyAuth    = errors.New("invalid AI proxy credential state")
)

func buildAIProxyUpstreamURL(rawBase, route, providerType string) (*url.URL, error) {
	if !aiProxyRouteAllowed(route, providerType) {
		return nil, errInvalidAIProxyRoute
	}
	base, err := config.CanonicalAIBaseURL(rawBase)
	if err != nil {
		return nil, errInvalidAIProxyBaseURL
	}
	if providerType == models.ProviderTypeAnthropic && base.Path == "" {
		return nil, errors.New("Anthropic AI proxy base URL must include a path")
	}
	// Keep the discovery canonicalizer unchanged, but reject ambiguous empty
	// path segments at the AI proxy boundary instead of accepting an endpoint
	// that its own transport would later refuse.
	if strings.Contains(base.Path, "//") {
		return nil, errors.New("AI proxy base URL must not contain empty path segments")
	}

	// OpenCode appends the bare route to baseURL. The proxy must not insert
	// another /v1 segment or accept a client-supplied upstream path.
	out := &url.URL{
		Scheme: base.Scheme,
		Host:   base.Host,
		Path:   base.Path + "/" + route,
	}
	return out, nil
}

func aiProxyRouteAllowed(route, providerType string) bool {
	switch route {
	case "messages":
		return providerType == models.ProviderTypeAnthropic
	case "responses":
		return providerType == models.ProviderTypeOpenAI
	case "chat/completions":
		return providerType == models.ProviderTypeOpenAICompatible || providerType == models.ProviderTypeOther
	default:
		return false
	}
}

func aiProxyProviderSupported(providerType string) bool {
	switch providerType {
	case models.ProviderTypeAnthropic, models.ProviderTypeOpenAI,
		models.ProviderTypeOpenAICompatible, models.ProviderTypeOther:
		return true
	default:
		return false
	}
}

// prepareAIProxyUpstreamHeaders builds a fresh header map from an explicit
// allowlist. Incoming credentials, forwarding metadata, and hop-by-hop headers
// are never copied; only the current server-side credential is injected.
func prepareAIProxyUpstreamHeaders(in http.Header, providerType, credential string, keyless bool) (http.Header, error) {
	if !aiProxyProviderSupported(providerType) {
		return nil, errInvalidAIProxyAuth
	}
	if keyless {
		if credential != "" {
			return nil, errInvalidAIProxyAuth
		}
	} else if credential == "" {
		return nil, errInvalidAIProxyAuth
	}

	out := make(http.Header)
	for _, name := range []string{"Content-Type", "Accept", "anthropic-version", "anthropic-beta"} {
		if values, present := aiProxyHeaderValues(in, name); present {
			for _, value := range values {
				out.Add(name, value)
			}
		}
	}
	if keyless {
		return out, nil
	}
	if providerType == models.ProviderTypeAnthropic {
		out.Set("X-Api-Key", credential)
	} else {
		out.Set("Authorization", "Bearer "+credential)
	}
	return out, nil
}
