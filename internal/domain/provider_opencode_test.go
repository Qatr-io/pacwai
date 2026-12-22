// Tests for the OpenCode configuration builder (docs/provider-models-plan.md).
// The builder serializes a resolved model provider into the JSON config
// consumed by OpenCode 2.6.6 via PACWAI_OPENCODE_CONFIG.
//
// Key invariants:
//   - Provider key is "pacwai-<slug>", never the built-in slug (anthropic, openai, etc.)
//   - Package maps provider_type to the correct @opencode/ai/providers/* package
//   - Models are in providers.<pacwai-slug>.models.<id> with modelID and disabled
//   - Root model/small_model point to pacwai-<slug>/<default> only when a default exists
//   - API key placeholder {env:PACWAI_PROVIDER_TOKEN} only when hasAPIKey=true
//   - No plaintext secret ever appears in the output
//   - Empty or all-disabled catalogs return an error
package domain

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Qatr-io/pacwai/internal/models"
)

// opencodeModelEntry represents one entry in the models map of an OpenCode provider.
type opencodeModelEntry struct {
	ModelID  string `json:"modelID"`
	Disabled bool   `json:"disabled,omitempty"`
}

// opencodeProvider represents the provider configuration in the OpenCode JSON.
type opencodeProvider struct {
	Package  string                        `json:"package"`
	Env      []string                      `json:"env,omitempty"`
	Settings map[string]string             `json:"settings"`
	Models   map[string]opencodeModelEntry `json:"models"`
}

// opencodeConfig represents the full OpenCode configuration JSON.
type opencodeConfig struct {
	Providers  map[string]opencodeProvider `json:"providers"`
	Model      string                      `json:"model,omitempty"`
	SmallModel string                      `json:"small_model,omitempty"`
}

func TestBuildOpenCodeConfigAnthropicProvider(t *testing.T) {
	p := &models.ModelProvider{
		ID:           "mp_test123",
		Slug:         "anthropic",
		ProviderType: models.ProviderTypeAnthropic,
		BaseURL:      "https://api.anthropic.com",
		Models: []models.ProviderModel{
			{ID: "claude-sonnet-4-5", Enabled: true, IsDefault: true},
			{ID: "claude-opus-4", Enabled: true, IsDefault: false},
			{ID: "claude-haiku-3-5", Enabled: false, IsDefault: false},
		},
	}

	configStr, err := buildOpenCodeConfig(p, true)
	if err != nil {
		t.Fatalf("buildOpenCodeConfig: %v", err)
	}

	var config opencodeConfig
	if err := json.Unmarshal([]byte(configStr), &config); err != nil {
		t.Fatalf("config is not valid JSON: %v\n%s", err, configStr)
	}

	// Provider key must be pacwai-<slug>, not the built-in slug.
	providerKey := "pacwai-anthropic"
	prov, ok := config.Providers[providerKey]
	if !ok {
		t.Fatalf("config missing provider key %q; got keys: %v", providerKey, mapKeys(config.Providers))
	}

	// Package must map anthropic to the anthropic provider package.
	if prov.Package != "@opencode/ai/providers/anthropic" {
		t.Errorf("package = %q, want %q", prov.Package, "@opencode/ai/providers/anthropic")
	}

	// Settings must include baseURL.
	if got := prov.Settings["baseURL"]; got != p.BaseURL {
		t.Errorf("settings.baseURL = %q, want %q", got, p.BaseURL)
	}

	// When hasAPIKey=true, env and apiKey placeholder must be present.
	if len(prov.Env) != 1 || prov.Env[0] != "PACWAI_PROVIDER_TOKEN" {
		t.Errorf("env = %v, want [PACWAI_PROVIDER_TOKEN]", prov.Env)
	}
	if got := prov.Settings["apiKey"]; got != "{env:PACWAI_PROVIDER_TOKEN}" {
		t.Errorf("settings.apiKey = %q, want {env:PACWAI_PROVIDER_TOKEN}", got)
	}

	// Models must be present with correct modelID and disabled flags.
	if len(prov.Models) != 3 {
		t.Errorf("models count = %d, want 3", len(prov.Models))
	}
	for id, entry := range prov.Models {
		if entry.ModelID != id {
			t.Errorf("model %q: modelID = %q, want %q", id, entry.ModelID, id)
		}
	}
	if entry := prov.Models["claude-haiku-3-5"]; !entry.Disabled {
		t.Error("claude-haiku-3-5 should be disabled")
	}
	if entry := prov.Models["claude-sonnet-4-5"]; entry.Disabled {
		t.Error("claude-sonnet-4-5 should be enabled")
	}

	// Root model and small_model must point to the default.
	wantModel := providerKey + "/claude-sonnet-4-5"
	if config.Model != wantModel {
		t.Errorf("model = %q, want %q", config.Model, wantModel)
	}
	if config.SmallModel != wantModel {
		t.Errorf("small_model = %q, want %q", config.SmallModel, wantModel)
	}

	// No plaintext secret in the output.
	if strings.Contains(configStr, "sk-ant-") || strings.Contains(configStr, "api_key_") {
		t.Error("config contains a plaintext secret")
	}
}

func TestBuildOpenCodeConfigOpenAIProvider(t *testing.T) {
	p := &models.ModelProvider{
		ID:           "mp_test456",
		Slug:         "openai",
		ProviderType: models.ProviderTypeOpenAI,
		BaseURL:      "https://api.openai.com/v1",
		Models: []models.ProviderModel{
			{ID: "gpt-5", Enabled: true, IsDefault: true},
			{ID: "gpt-4-turbo", Enabled: true, IsDefault: false},
		},
	}

	configStr, err := buildOpenCodeConfig(p, false)
	if err != nil {
		t.Fatalf("buildOpenCodeConfig: %v", err)
	}

	var config opencodeConfig
	if err := json.Unmarshal([]byte(configStr), &config); err != nil {
		t.Fatalf("config is not valid JSON: %v", err)
	}

	providerKey := "pacwai-openai"
	prov, ok := config.Providers[providerKey]
	if !ok {
		t.Fatalf("config missing provider key %q", providerKey)
	}

	// Package must map openai to the openai provider package.
	if prov.Package != "@opencode/ai/providers/openai" {
		t.Errorf("package = %q, want %q", prov.Package, "@opencode/ai/providers/openai")
	}

	// When hasAPIKey=false, env and apiKey must be absent.
	if len(prov.Env) > 0 {
		t.Errorf("env should be absent when hasAPIKey=false, got %v", prov.Env)
	}
	if _, hasKey := prov.Settings["apiKey"]; hasKey {
		t.Error("settings.apiKey should be absent when hasAPIKey=false")
	}

	wantModel := providerKey + "/gpt-5"
	if config.Model != wantModel {
		t.Errorf("model = %q, want %q", config.Model, wantModel)
	}
}

func TestBuildOpenCodeConfigOpenAICompatibleProvider(t *testing.T) {
	p := &models.ModelProvider{
		ID:           "mp_test789",
		Slug:         "openrouter",
		ProviderType: models.ProviderTypeOpenAICompatible,
		BaseURL:      "https://openrouter.ai/api/v1",
		Models: []models.ProviderModel{
			{ID: "meta-llama/llama-3.1-405b", Enabled: true, IsDefault: true},
		},
	}

	configStr, err := buildOpenCodeConfig(p, true)
	if err != nil {
		t.Fatalf("buildOpenCodeConfig: %v", err)
	}

	var config opencodeConfig
	if err := json.Unmarshal([]byte(configStr), &config); err != nil {
		t.Fatalf("config is not valid JSON: %v", err)
	}

	providerKey := "pacwai-openrouter"
	prov, ok := config.Providers[providerKey]
	if !ok {
		t.Fatalf("config missing provider key %q", providerKey)
	}

	// Package must map openai_compatible to the openai-compatible package.
	if prov.Package != "@opencode/ai/providers/openai-compatible" {
		t.Errorf("package = %q, want %q", prov.Package, "@opencode/ai/providers/openai-compatible")
	}

	// Model IDs with slashes must work correctly.
	entry, ok := prov.Models["meta-llama/llama-3.1-405b"]
	if !ok {
		t.Fatalf("model with slash not found in models map")
	}
	if entry.ModelID != "meta-llama/llama-3.1-405b" {
		t.Errorf("modelID = %q, want %q", entry.ModelID, "meta-llama/llama-3.1-405b")
	}
}

func TestBuildOpenCodeConfigOtherProvider(t *testing.T) {
	p := &models.ModelProvider{
		ID:           "mp_custom1",
		Slug:         "my-gateway",
		ProviderType: models.ProviderTypeOther,
		BaseURL:      "https://gateway.example.com/v1",
		Models: []models.ProviderModel{
			{ID: "custom-model", Enabled: true, IsDefault: true},
		},
	}

	configStr, err := buildOpenCodeConfig(p, false)
	if err != nil {
		t.Fatalf("buildOpenCodeConfig: %v", err)
	}

	var config opencodeConfig
	if err := json.Unmarshal([]byte(configStr), &config); err != nil {
		t.Fatalf("config is not valid JSON: %v", err)
	}

	providerKey := "pacwai-my-gateway"
	prov, ok := config.Providers[providerKey]
	if !ok {
		t.Fatalf("config missing provider key %q", providerKey)
	}

	// Package must map other to the openai-compatible package (explicit fallback).
	if prov.Package != "@opencode/ai/providers/openai-compatible" {
		t.Errorf("package = %q, want %q", prov.Package, "@opencode/ai/providers/openai-compatible")
	}
}

func TestBuildOpenCodeConfigDisabledModelsRemainListed(t *testing.T) {
	p := &models.ModelProvider{
		ID:           "mp_mixed",
		Slug:         "mixed-provider",
		ProviderType: models.ProviderTypeAnthropic,
		BaseURL:      "https://api.anthropic.com",
		Models: []models.ProviderModel{
			{ID: "model-a", Enabled: true, IsDefault: true},
			{ID: "model-b", Enabled: false, IsDefault: false},
			{ID: "model-c", Enabled: false, IsDefault: false},
			{ID: "model-d", Enabled: true, IsDefault: false},
		},
	}

	configStr, err := buildOpenCodeConfig(p, true)
	if err != nil {
		t.Fatalf("buildOpenCodeConfig: %v", err)
	}

	var config opencodeConfig
	if err := json.Unmarshal([]byte(configStr), &config); err != nil {
		t.Fatalf("config is not valid JSON: %v", err)
	}

	providerKey := "pacwai-mixed-provider"
	prov, ok := config.Providers[providerKey]
	if !ok {
		t.Fatalf("config missing provider key %q", providerKey)
	}

	// All models must be listed, including disabled ones.
	if len(prov.Models) != 4 {
		t.Errorf("models count = %d, want 4 (all models including disabled)", len(prov.Models))
	}

	// Disabled models must have disabled=true.
	for _, id := range []string{"model-b", "model-c"} {
		entry, ok := prov.Models[id]
		if !ok {
			t.Errorf("disabled model %q not found in models map", id)
			continue
		}
		if !entry.Disabled {
			t.Errorf("model %q should have disabled=true", id)
		}
	}

	// Enabled models must have disabled=false or omitted.
	for _, id := range []string{"model-a", "model-d"} {
		entry, ok := prov.Models[id]
		if !ok {
			t.Errorf("enabled model %q not found in models map", id)
			continue
		}
		if entry.Disabled {
			t.Errorf("enabled model %q should not have disabled=true", id)
		}
	}
}

func TestBuildOpenCodeConfigEmptyCatalogReturnsError(t *testing.T) {
	testCases := []struct {
		name   string
		models []models.ProviderModel
	}{
		{"nil models", nil},
		{"empty models", []models.ProviderModel{}},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			p := &models.ModelProvider{
				ID:           "mp_empty",
				Slug:         "empty-provider",
				ProviderType: models.ProviderTypeAnthropic,
				BaseURL:      "https://api.anthropic.com",
				Models:       tc.models,
			}

			_, err := buildOpenCodeConfig(p, true)
			if err == nil {
				t.Error("buildOpenCodeConfig should return error for empty catalog")
			}
		})
	}
}

func TestBuildOpenCodeConfigAllDisabledReturnsError(t *testing.T) {
	p := &models.ModelProvider{
		ID:           "mp_alldisabled",
		Slug:         "all-disabled",
		ProviderType: models.ProviderTypeAnthropic,
		BaseURL:      "https://api.anthropic.com",
		Models: []models.ProviderModel{
			{ID: "model-a", Enabled: false, IsDefault: false},
			{ID: "model-b", Enabled: false, IsDefault: false},
		},
	}

	_, err := buildOpenCodeConfig(p, true)
	if err == nil {
		t.Error("buildOpenCodeConfig should return error when all models are disabled")
	}
}

func TestBuildOpenCodeConfigInvalidStoredNormalizationReturnsError(t *testing.T) {
	// Simulate a provider with an invalid model ID that would fail normalization.
	p := &models.ModelProvider{
		ID:           "mp_invalid",
		Slug:         "invalid-provider",
		ProviderType: models.ProviderTypeAnthropic,
		BaseURL:      "https://api.anthropic.com",
		Models: []models.ProviderModel{
			{ID: "invalid\x00model", Enabled: true, IsDefault: true},
		},
	}

	_, err := buildOpenCodeConfig(p, true)
	if err == nil {
		t.Error("buildOpenCodeConfig should return error for invalid stored normalization")
	}
}

func TestBuildOpenCodeConfigNoBuiltInSlugFallback(t *testing.T) {
	// Even when the slug matches a built-in provider (anthropic, openai, etc.),
	// the config must use pacwai-<slug>, never the built-in slug as a provider key.
	builtInSlugs := []string{"anthropic", "openai", "openrouter"}

	for _, slug := range builtInSlugs {
		t.Run("slug="+slug, func(t *testing.T) {
			p := &models.ModelProvider{
				ID:           "mp_builtin_" + slug,
				Slug:         slug,
				ProviderType: models.ProviderTypeOpenAICompatible,
				BaseURL:      "https://example.com/v1",
				Models: []models.ProviderModel{
					{ID: "model-x", Enabled: true, IsDefault: true},
				},
			}

			configStr, err := buildOpenCodeConfig(p, false)
			if err != nil {
				t.Fatalf("buildOpenCodeConfig: %v", err)
			}

			var config opencodeConfig
			if err := json.Unmarshal([]byte(configStr), &config); err != nil {
				t.Fatalf("config is not valid JSON: %v", err)
			}

			// The built-in slug must NOT appear as a provider key.
			if _, ok := config.Providers[slug]; ok {
				t.Errorf("config contains built-in slug %q as provider key; should only have pacwai-%s", slug, slug)
			}

			// The pacwai- prefixed key must be present.
			providerKey := "pacwai-" + slug
			if _, ok := config.Providers[providerKey]; !ok {
				t.Errorf("config missing expected provider key %q", providerKey)
			}

			// Root model must use the pacwai- prefixed key.
			wantModel := providerKey + "/model-x"
			if config.Model != wantModel {
				t.Errorf("model = %q, want %q", config.Model, wantModel)
			}
		})
	}
}

func TestBuildOpenCodeConfigNoPlaintextSecret(t *testing.T) {
	// The config must never contain a plaintext API key, even when hasAPIKey=true.
	// The encrypted key is in p.APIKeyEncrypted, but the builder must not decrypt it
	// or include it in the output.
	p := &models.ModelProvider{
		ID:              "mp_secret",
		Slug:            "secret-test",
		ProviderType:    models.ProviderTypeAnthropic,
		BaseURL:         "https://api.anthropic.com",
		APIKeyEncrypted: []byte("encrypted-blob-that-should-not-appear"),
		Models: []models.ProviderModel{
			{ID: "claude-3", Enabled: true, IsDefault: true},
		},
	}

	configStr, err := buildOpenCodeConfig(p, true)
	if err != nil {
		t.Fatalf("buildOpenCodeConfig: %v", err)
	}

	// The encrypted blob must not appear in the output.
	if strings.Contains(configStr, "encrypted-blob") {
		t.Error("config contains the encrypted key blob")
	}

	// The config should contain the placeholder, not a real key.
	var config opencodeConfig
	if err := json.Unmarshal([]byte(configStr), &config); err != nil {
		t.Fatalf("config is not valid JSON: %v", err)
	}

	providerKey := "pacwai-secret-test"
	prov, ok := config.Providers[providerKey]
	if !ok {
		t.Fatalf("config missing provider key %q", providerKey)
	}

	if got := prov.Settings["apiKey"]; got != "{env:PACWAI_PROVIDER_TOKEN}" {
		t.Errorf("settings.apiKey = %q, want placeholder {env:PACWAI_PROVIDER_TOKEN}", got)
	}
}

func TestBuildOpenCodeConfigFirstEnabledAsDefault(t *testing.T) {
	// When no model has is_default=true, the first enabled model becomes default.
	p := &models.ModelProvider{
		ID:           "mp_firstdefault",
		Slug:         "first-default",
		ProviderType: models.ProviderTypeOpenAI,
		BaseURL:      "https://api.openai.com/v1",
		Models: []models.ProviderModel{
			{ID: "model-a", Enabled: false, IsDefault: false},
			{ID: "model-b", Enabled: true, IsDefault: false},
			{ID: "model-c", Enabled: true, IsDefault: false},
		},
	}

	configStr, err := buildOpenCodeConfig(p, false)
	if err != nil {
		t.Fatalf("buildOpenCodeConfig: %v", err)
	}

	var config opencodeConfig
	if err := json.Unmarshal([]byte(configStr), &config); err != nil {
		t.Fatalf("config is not valid JSON: %v", err)
	}

	providerKey := "pacwai-first-default"
	wantModel := providerKey + "/model-b"
	if config.Model != wantModel {
		t.Errorf("model = %q, want %q (first enabled should be default)", config.Model, wantModel)
	}
}

func TestBuildOpenCodeConfigDisabledDefaultFallsBackToFirstEnabled(t *testing.T) {
	// When the model with is_default=true is disabled, the default flag is cleared
	// and the first enabled model becomes default.
	p := &models.ModelProvider{
		ID:           "mp_disdefault",
		Slug:         "disabled-default",
		ProviderType: models.ProviderTypeAnthropic,
		BaseURL:      "https://api.anthropic.com",
		Models: []models.ProviderModel{
			{ID: "model-a", Enabled: false, IsDefault: true},
			{ID: "model-b", Enabled: true, IsDefault: false},
			{ID: "model-c", Enabled: true, IsDefault: false},
		},
	}

	configStr, err := buildOpenCodeConfig(p, false)
	if err != nil {
		t.Fatalf("buildOpenCodeConfig: %v", err)
	}

	var config opencodeConfig
	if err := json.Unmarshal([]byte(configStr), &config); err != nil {
		t.Fatalf("config is not valid JSON: %v", err)
	}

	providerKey := "pacwai-disabled-default"
	wantModel := providerKey + "/model-b"
	if config.Model != wantModel {
		t.Errorf("model = %q, want %q (first enabled after disabled default)", config.Model, wantModel)
	}
}

func TestBuildOpenCodeConfigExplicitDefaultWins(t *testing.T) {
	// When a model has is_default=true and is enabled, it wins over the first enabled.
	p := &models.ModelProvider{
		ID:           "mp_explicit",
		Slug:         "explicit-default",
		ProviderType: models.ProviderTypeOpenAI,
		BaseURL:      "https://api.openai.com/v1",
		Models: []models.ProviderModel{
			{ID: "model-a", Enabled: true, IsDefault: false},
			{ID: "model-b", Enabled: true, IsDefault: true},
			{ID: "model-c", Enabled: true, IsDefault: false},
		},
	}

	configStr, err := buildOpenCodeConfig(p, false)
	if err != nil {
		t.Fatalf("buildOpenCodeConfig: %v", err)
	}

	var config opencodeConfig
	if err := json.Unmarshal([]byte(configStr), &config); err != nil {
		t.Fatalf("config is not valid JSON: %v", err)
	}

	providerKey := "pacwai-explicit-default"
	wantModel := providerKey + "/model-b"
	if config.Model != wantModel {
		t.Errorf("model = %q, want %q (explicit default should win)", config.Model, wantModel)
	}
}

func TestBuildOpenCodeConfigListsAllModels(t *testing.T) {
	// Every catalog entry, including disabled entries, is present in the output.
	// JSON object key order is not significant.
	p := &models.ModelProvider{
		ID:           "mp_order",
		Slug:         "order-test",
		ProviderType: models.ProviderTypeOpenAICompatible,
		BaseURL:      "https://example.com/v1",
		Models: []models.ProviderModel{
			{ID: "zebra-model", Enabled: true, IsDefault: false},
			{ID: "alpha-model", Enabled: true, IsDefault: true},
			{ID: "middle-model", Enabled: false, IsDefault: false},
		},
	}

	configStr, err := buildOpenCodeConfig(p, false)
	if err != nil {
		t.Fatalf("buildOpenCodeConfig: %v", err)
	}

	var config opencodeConfig
	if err := json.Unmarshal([]byte(configStr), &config); err != nil {
		t.Fatalf("config is not valid JSON: %v", err)
	}

	providerKey := "pacwai-order-test"
	prov, ok := config.Providers[providerKey]
	if !ok {
		t.Fatalf("config missing provider key %q", providerKey)
	}

	expectedIDs := []string{"zebra-model", "alpha-model", "middle-model"}
	for _, id := range expectedIDs {
		if _, ok := prov.Models[id]; !ok {
			t.Errorf("model %q missing from output", id)
		}
	}

	// The default should be alpha-model (explicit default).
	wantModel := providerKey + "/alpha-model"
	if config.Model != wantModel {
		t.Errorf("model = %q, want %q", config.Model, wantModel)
	}
}

func TestBuildOpenCodeConfigSlashModelID(t *testing.T) {
	p := &models.ModelProvider{
		Slug:         "slash-test",
		ProviderType: models.ProviderTypeOpenAICompatible,
		BaseURL:      "https://example.com/v1",
		Models: []models.ProviderModel{
			{ID: "meta-llama/llama-3", Enabled: true, IsDefault: true},
		},
	}
	raw, err := buildOpenCodeConfig(p, false)
	if err != nil {
		t.Fatalf("buildOpenCodeConfig: %v", err)
	}
	var config opencodeConfig
	if err := json.Unmarshal([]byte(raw), &config); err != nil {
		t.Fatalf("config is not valid JSON: %v", err)
	}
	want := "pacwai-slash-test/meta-llama/llama-3"
	if config.Model != want || config.SmallModel != want {
		t.Errorf("model/small_model = %q/%q, want %q", config.Model, config.SmallModel, want)
	}
}

// mapKeys returns the keys of a map for error messages.
func mapKeys(m map[string]opencodeProvider) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}
