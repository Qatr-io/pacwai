package domain

import (
	"encoding/json"
	"fmt"

	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
)

const providerTokenEnv = "PACWAI_PROVIDER_TOKEN"

type openCodeModelJSON struct {
	ModelID  string `json:"modelID"`
	Disabled bool   `json:"disabled,omitempty"`
}

type openCodeProviderJSON struct {
	Package  string                       `json:"package"`
	Env      []string                     `json:"env,omitempty"`
	Settings map[string]string            `json:"settings"`
	Models   map[string]openCodeModelJSON `json:"models"`
}

type openCodeConfigJSON struct {
	Providers  map[string]openCodeProviderJSON `json:"providers"`
	Model      string                          `json:"model,omitempty"`
	SmallModel string                          `json:"small_model,omitempty"`
}

// buildOpenCodeConfig serializes one resolved provider without ever including
// its encrypted or plaintext key. The caller separately injects that key as
// PACWAI_PROVIDER_TOKEN; OpenCode expands the placeholder inside the pod.
func buildOpenCodeConfig(p *models.ModelProvider, hasAPIKey bool) (string, error) {
	if p == nil {
		return "", org.ErrInvalidf("model provider is required")
	}
	if !slugRE.MatchString(p.Slug) {
		return "", org.ErrInvalidf("invalid provider slug %q", p.Slug)
	}
	var providerPackage string
	switch p.ProviderType {
	case models.ProviderTypeAnthropic:
		providerPackage = "@opencode/ai/providers/anthropic"
	case models.ProviderTypeOpenAI:
		providerPackage = "@opencode/ai/providers/openai"
	case models.ProviderTypeOpenAICompatible, models.ProviderTypeOther:
		providerPackage = "@opencode/ai/providers/openai-compatible"
	default:
		return "", org.ErrInvalidf("invalid provider_type %q", p.ProviderType)
	}

	entries, err := normalizeProviderModels(p.Models)
	if err != nil {
		return "", fmt.Errorf("validate provider models: %w", err)
	}
	defaultModel := (models.ModelProvider{Models: entries}).DefaultModel()
	if defaultModel == "" {
		return "", org.ErrInvalidf("provider %q has no enabled models", p.Slug)
	}

	providerID := "pacwai-" + p.Slug
	settings := map[string]string{"baseURL": p.BaseURL}
	var env []string
	if hasAPIKey {
		env = []string{providerTokenEnv}
		settings["apiKey"] = "{env:" + providerTokenEnv + "}"
	}
	modelConfigs := make(map[string]openCodeModelJSON, len(entries))
	for _, entry := range entries {
		modelConfigs[entry.ID] = openCodeModelJSON{ModelID: entry.ID, Disabled: !entry.Enabled}
	}
	config := openCodeConfigJSON{
		Providers: map[string]openCodeProviderJSON{
			providerID: {
				Package:  providerPackage,
				Env:      env,
				Settings: settings,
				Models:   modelConfigs,
			},
		},
		Model:      providerID + "/" + defaultModel,
		SmallModel: providerID + "/" + defaultModel,
	}
	encoded, err := json.Marshal(config)
	if err != nil {
		return "", fmt.Errorf("encode OpenCode config: %w", err)
	}
	return string(encoded), nil
}
