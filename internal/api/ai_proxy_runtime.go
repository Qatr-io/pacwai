package api

import (
	"errors"
	"net/http"

	"github.com/Qatr-io/pacwai/internal/auth"
	"github.com/Qatr-io/pacwai/internal/config"
	"github.com/Qatr-io/pacwai/internal/domain"
)

// ConfigureAIProxy wires the server-side resolver and verified transport. It is
// called explicitly by main after the domain has received the same runtime
// configuration. Disabled mode leaves both dependencies nil, so the exact AI
// routes remain fail-closed rather than becoming an alias for another auth
// group or a direct-provider path.
func (h *Handler) ConfigureAIProxy(dom *domain.Service, cfg *config.Config) error {
	if h == nil {
		return errors.New("AI proxy handler is required")
	}
	h.aiProxyResolver = nil
	h.aiProxyTransport = nil
	if cfg == nil {
		return errors.New("AI proxy config is required")
	}
	if !cfg.AIProxyEnabled {
		return nil
	}
	if dom == nil || cfg.AIProxyURL == "" {
		return errors.New("AI proxy domain and internal URL are required when enabled")
	}
	transport, err := newAIProxyTransport(cfg.AIProxyAllowInternalCIDRs)
	if err != nil {
		return err
	}
	h.aiProxyTransport = transport
	h.aiProxyResolver = func(r *http.Request, token string) (*aiProxyUpstreamState, error) {
		if r == nil {
			return nil, errors.New("AI proxy request is required")
		}
		resolved, err := dom.ResolveAIProxyRequest(r.Context(), auth.HashAIToken(token))
		if err != nil {
			return nil, err
		}
		if resolved == nil {
			return nil, errors.New("AI proxy resolution returned no state")
		}
		return &aiProxyUpstreamState{
			BaseURL:      resolved.BaseURL,
			ProviderType: resolved.ProviderType,
			Credential:   resolved.Credential,
			Keyless:      resolved.Keyless,
		}, nil
	}
	return nil
}
