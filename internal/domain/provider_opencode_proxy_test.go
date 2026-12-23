package domain

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Qatr-io/pacwai/internal/models"
)

func TestBuildOpenCodeProxyConfigAlwaysUsesAIProxyCredentialChannel(t *testing.T) {
	provider := &models.ModelProvider{
		ID:           "mp_proxy",
		Slug:         "gateway",
		ProviderType: models.ProviderTypeOpenAICompatible,
		BaseURL:      "https://upstream.example/v1",
		Models: []models.ProviderModel{
			{ID: "code", Enabled: true, IsDefault: true},
			{ID: "old", Enabled: false},
		},
	}
	const proxyURL = "http://pacwai.pacwai-deploy.svc:8080/api/v1/ai-proxy"
	encoded, err := buildOpenCodeProxyConfig(provider, proxyURL)
	if err != nil {
		t.Fatalf("buildOpenCodeProxyConfig: %v", err)
	}
	if strings.Contains(encoded, provider.BaseURL) || strings.Contains(encoded, "PACWAI_PROVIDER_TOKEN") {
		t.Fatalf("proxy config contains direct provider destination or credential channel: %s", encoded)
	}
	var config openCodeConfigJSON
	if err := json.Unmarshal([]byte(encoded), &config); err != nil {
		t.Fatalf("decode config: %v", err)
	}
	entry, ok := config.Providers["pacwai-gateway"]
	if !ok {
		t.Fatalf("providers = %#v, want pacwai-gateway", config.Providers)
	}
	if entry.Settings["baseURL"] != proxyURL {
		t.Errorf("baseURL = %q, want %q", entry.Settings["baseURL"], proxyURL)
	}
	if entry.Settings["apiKey"] != "{env:PACWAI_AI_PROXY_TOKEN}" {
		t.Errorf("apiKey = %q, want AI proxy placeholder", entry.Settings["apiKey"])
	}
	if len(entry.Env) != 1 || entry.Env[0] != "PACWAI_AI_PROXY_TOKEN" {
		t.Errorf("env = %#v, want exactly PACWAI_AI_PROXY_TOKEN", entry.Env)
	}
	if config.Model != "pacwai-gateway/code" || config.SmallModel != "pacwai-gateway/code" {
		t.Errorf("model defaults = (%q, %q), want pacwai-gateway/code", config.Model, config.SmallModel)
	}
}

func TestBuildOpenCodeProxyConfigRejectsInvalidInternalURL(t *testing.T) {
	provider := &models.ModelProvider{
		Slug: "gateway", ProviderType: models.ProviderTypeOpenAI,
		Models: []models.ProviderModel{{ID: "code", Enabled: true}},
	}
	for _, raw := range []string{"", "https://upstream.example/v1", "http://pacwai.example/api/v1/ai-proxy/"} {
		if _, err := buildOpenCodeProxyConfig(provider, raw); err == nil {
			t.Errorf("buildOpenCodeProxyConfig(%q) = nil error, want invalid internal URL", raw)
		}
	}
}
