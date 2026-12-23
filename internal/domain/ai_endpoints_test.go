package domain

import (
	"testing"

	"github.com/Qatr-io/pacwai/internal/models"
)

func TestNormalizeAIEndpointsRejectsUnsafeProviderIDs(t *testing.T) {
	for _, id := range []string{
		"openai\x00",
		"openai\u00a0",
		"openai\u2028",
		"openai\v",
	} {
		t.Run(id, func(t *testing.T) {
			_, err := normalizeAIEndpoints([]models.AIAgentEndpoint{{
				ProviderID: id,
				BaseURL:    "https://gw.example/v1",
			}})
			if err == nil {
				t.Fatalf("normalizeAIEndpoints accepted unsafe provider_id %q", id)
			}
		})
	}
}

func TestNormalizeAIEndpointsCanonicalizesAndKeepsEmptyNonNil(t *testing.T) {
	empty, err := normalizeAIEndpoints(nil)
	if err != nil {
		t.Fatalf("normalizeAIEndpoints(nil): %v", err)
	}
	if empty == nil || len(empty) != 0 {
		t.Fatalf("normalizeAIEndpoints(nil) = %#v, want non-nil empty slice", empty)
	}

	got, err := normalizeAIEndpoints([]models.AIAgentEndpoint{{
		ProviderID: "openai",
		BaseURL:    " HTTPS://OpenAI.Example:443/v1/ ",
	}})
	if err != nil {
		t.Fatalf("normalizeAIEndpoints: %v", err)
	}
	if len(got) != 1 || got[0].ProviderID != "openai" || got[0].BaseURL != "https://openai.example/v1" {
		t.Fatalf("normalizeAIEndpoints = %#v, want canonical endpoint", got)
	}
}
