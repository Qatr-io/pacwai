package domain

import (
	"strings"
	"testing"

	"github.com/Qatr-io/pacwai/internal/models"
)

func TestValidateProviderInput(t *testing.T) {
	for _, baseURL := range []string{
		"https://gw.example.com/v1",
		"http://127.0.0.1:8080/v1",
		"http://gateway.internal/v1",
		"https://10.0.0.8/v1",
	} {
		if err := validateProviderInput("Main Gateway", "main-gateway", baseURL); err != nil {
			t.Errorf("valid self-hosted input %q rejected: %v", baseURL, err)
		}
	}
	if err := validateProviderInput("x", "Main-Gateway", "https://gw.example.com"); err == nil {
		t.Fatal("uppercase slug accepted")
	}
	if err := validateProviderInput("", "main-gateway", "https://gw.example.com"); err == nil {
		t.Fatal("empty name accepted")
	}
	if err := validateProviderInput("x", "main-gateway", "ftp://gw.example.com"); err == nil {
		t.Fatal("non-http scheme accepted")
	}
	if err := validateProviderInput("x", "main-gateway", "https://"); err == nil {
		t.Fatal("host-less URL accepted")
	}
	if err := validateProviderInput("x", "main-gateway", "not a url"); err == nil {
		t.Fatal("garbage URL accepted")
	}
	if err := validateProviderInput("x", "main-gateway", "https://user:pass@gw.example.com/v1"); err == nil {
		t.Fatal("URL with embedded credentials accepted")
	}
}

func TestValidateProviderType(t *testing.T) {
	for _, providerType := range []string{
		"anthropic",
		"openai",
		"openai_compatible",
		"other",
	} {
		t.Run(providerType, func(t *testing.T) {
			if err := validateProviderType(providerType); err != nil {
				t.Fatalf("validateProviderType(%q) returned error: %v", providerType, err)
			}
		})
	}

	for _, providerType := range []string{
		"",
		"anthropic ",
		"anthropic\n",
		"Athropic",
		"ANTHROPIC",
		"openai-compatible",
		"azure_openai",
		"unknown",
	} {
		t.Run(providerType, func(t *testing.T) {
			if err := validateProviderType(providerType); err == nil {
				t.Fatalf("validateProviderType(%q) accepted an invalid provider type", providerType)
			}
		})
	}
}

func TestProviderPresetByID(t *testing.T) {
	knownIDs := []string{
		"anthropic",
		"openai",
		"openrouter",
		"google_gemini",
		"mistral",
		"groq",
	}
	for _, id := range append(knownIDs, "custom") {
		t.Run(id, func(t *testing.T) {
			var preset *models.ModelProviderPreset
			var ok bool
			preset, ok = ProviderPresetByID(id)
			if !ok {
				t.Fatalf("ProviderPresetByID(%q) reported that the preset does not exist", id)
			}
			if preset == nil {
				t.Fatalf("ProviderPresetByID(%q) returned no preset", id)
			}

			if strings.TrimSpace(preset.Name) == "" {
				t.Errorf("ProviderPresetByID(%q).Name is empty", id)
			}
			if strings.TrimSpace(preset.Slug) == "" {
				t.Errorf("ProviderPresetByID(%q).Slug is empty", id)
			}
			if strings.TrimSpace(preset.BaseURL) == "" {
				t.Errorf("ProviderPresetByID(%q).BaseURL is empty", id)
			}
			if strings.TrimSpace(preset.ProviderType) == "" {
				t.Errorf("ProviderPresetByID(%q).ProviderType is empty", id)
			}
		})
	}

	for _, id := range []string{"", "anthropics", "azure", "openai-compatible"} {
		t.Run(id, func(t *testing.T) {
			preset, ok := ProviderPresetByID(id)
			if ok {
				t.Fatalf("ProviderPresetByID(%q) reported an unknown preset as existing", id)
			}
			if preset != nil {
				t.Fatalf("ProviderPresetByID(%q) returned a preset with ok=false", id)
			}
		})
	}
}
