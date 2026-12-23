package domain

import (
	"errors"
	"testing"

	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
)

func TestSetAIProxyConfigIsFailClosedAndCanonical(t *testing.T) {
	svc := &Service{}
	if svc.aiProxyEnabled {
		t.Fatal("zero-value service enables AI proxy")
	}
	if err := svc.SetAIProxyConfig(true, " HTTP://Pacwai.Example:80/api/v1/ai-proxy "); err != nil {
		t.Fatalf("SetAIProxyConfig: %v", err)
	}
	if !svc.aiProxyEnabled || svc.aiProxyURL != "http://pacwai.example/api/v1/ai-proxy" {
		t.Fatalf("proxy config = (%t, %q), want enabled canonical URL", svc.aiProxyEnabled, svc.aiProxyURL)
	}
	if err := svc.SetAIProxyConfig(true, "https://upstream.example/v1"); err == nil {
		t.Fatal("SetAIProxyConfig accepted an upstream URL")
	}
	if err := svc.SetAIProxyConfig(false, "not-a-url"); err != nil {
		t.Fatalf("disabled config must preserve legacy mode: %v", err)
	}
	if svc.aiProxyEnabled || svc.aiProxyURL != "" {
		t.Fatal("disabled config retained proxy state")
	}
}

func TestAIProxyProviderPinValidation(t *testing.T) {
	workspaceID := "wsp_alpha"
	projectID := "prj_one"
	userID := "usr_alice"
	tests := []struct {
		name      string
		provider  models.ModelProvider
		wantBase  string
		wantScope string
		wantError bool
	}{
		{
			name:      "instance OpenAI endpoint",
			provider:  models.ModelProvider{ProviderType: models.ProviderTypeOpenAI, BaseURL: " HTTPS://Gateway.Example:443/v1/ "},
			wantBase:  "https://gateway.example/v1",
			wantScope: "instance",
		},
		{
			name:      "workspace scope identity",
			provider:  models.ModelProvider{ProviderType: models.ProviderTypeOpenAICompatible, BaseURL: "https://gateway.example/v1", WorkspaceID: &workspaceID},
			wantBase:  "https://gateway.example/v1",
			wantScope: "workspace:wsp_alpha",
		},
		{
			name:      "project scope identity",
			provider:  models.ModelProvider{ProviderType: models.ProviderTypeOther, BaseURL: "https://gateway.example/v1", ProjectID: &projectID},
			wantBase:  "https://gateway.example/v1",
			wantScope: "project:prj_one",
		},
		{
			name:      "user scope identity",
			provider:  models.ModelProvider{ProviderType: models.ProviderTypeAnthropic, BaseURL: "https://gateway.example/v1", OwnerUserID: &userID},
			wantBase:  "https://gateway.example/v1",
			wantScope: "user:usr_alice",
		},
		{
			name:      "Anthropic root path is refused",
			provider:  models.ModelProvider{ProviderType: models.ProviderTypeAnthropic, BaseURL: "https://gateway.example"},
			wantError: true,
		},
		{
			name:      "HTTP upstream is refused",
			provider:  models.ModelProvider{ProviderType: models.ProviderTypeOpenAI, BaseURL: "http://gateway.example/v1"},
			wantError: true,
		},
		{
			name:      "unsupported provider type is refused",
			provider:  models.ModelProvider{ProviderType: "unsupported", BaseURL: "https://gateway.example/v1"},
			wantError: true,
		},
		{
			name:      "empty path segments are refused",
			provider:  models.ModelProvider{ProviderType: models.ProviderTypeOpenAI, BaseURL: "https://gateway.example//v1"},
			wantError: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			base, scope, err := aiProxyProviderPin(tc.provider)
			if (err != nil) != tc.wantError {
				t.Fatalf("error = %v, wantError %t", err, tc.wantError)
			}
			if !tc.wantError && (base != tc.wantBase || scope != tc.wantScope) {
				t.Errorf("pin = (%q, %q), want (%q, %q)", base, scope, tc.wantBase, tc.wantScope)
			}
		})
	}
}

func TestAIProxyCommitAmbiguousErrorClassification(t *testing.T) {
	cause := org.ErrConflictf("AI proxy reservation commit outcome is unknown; stop/delete the session or wait for the reservation and lease TTL before retrying")
	err := error(&aiProxyCommitAmbiguousError{cause: cause})
	if !errors.Is(err, errAIProxyReservationCommitAmbiguous) {
		t.Fatal("ambiguous commit error does not match its sentinel")
	}
	var domainErr *org.Error
	if !errors.As(err, &domainErr) || domainErr.Kind != org.ErrConflict {
		t.Fatalf("ambiguous commit error lost its public conflict kind: %v", err)
	}
}

func TestAIProxyEndpointGrantRequiresExactProviderAndURL(t *testing.T) {
	policy := &models.InstanceAIEndpoints{Endpoints: []models.AIAgentEndpoint{
		{ProviderID: "mp_one", BaseURL: "https://gateway.example/v1"},
		{ProviderID: "mp_two", BaseURL: "https://other.example/v1"},
	}}
	for _, tc := range []struct {
		name                string
		policy              *models.InstanceAIEndpoints
		providerID, baseURL string
		want                bool
	}{
		{name: "exact grant", policy: policy, providerID: "mp_one", baseURL: "https://gateway.example/v1", want: true},
		{name: "same provider different URL", policy: policy, providerID: "mp_one", baseURL: "https://evil.example/v1", want: false},
		{name: "same URL different provider", policy: policy, providerID: "mp_three", baseURL: "https://gateway.example/v1", want: false},
		{name: "empty policy", policy: &models.InstanceAIEndpoints{}, providerID: "mp_one", baseURL: "https://gateway.example/v1", want: false},
		{name: "nil policy", policy: nil, providerID: "mp_one", baseURL: "https://gateway.example/v1", want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := aiProxyEndpointGranted(tc.policy, tc.providerID, tc.baseURL); got != tc.want {
				t.Errorf("grant = %t, want %t", got, tc.want)
			}
		})
	}
}
