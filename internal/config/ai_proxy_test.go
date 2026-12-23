package config

import (
	"strings"
	"testing"
)

func setAIProxyTestEnv(t *testing.T) {
	t.Helper()
	setDiscoveryTestEnv(t)
	t.Setenv("PACWAI_K8S_SESSION_EGRESS_CIDRS", "")
	t.Setenv("PACWAI_AI_PROXY_ENABLED", "")
	t.Setenv("PACWAI_AI_PROXY_URL", "")
	t.Setenv("PACWAI_AI_PROXY_ALLOW_INTERNAL_CIDRS", "")
}

func TestLoadAIProxyDisabledByDefault(t *testing.T) {
	setAIProxyTestEnv(t)
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() = %v, want nil", err)
	}
	if cfg.AIProxyEnabled {
		t.Error("AIProxyEnabled = true, want false by default")
	}
	if cfg.AIProxyURL != "" {
		t.Errorf("AIProxyURL = %q, want empty by default", cfg.AIProxyURL)
	}
	if len(cfg.AIProxyAllowInternalCIDRs) != 0 {
		t.Errorf("AIProxyAllowInternalCIDRs = %v, want empty by default", cfg.AIProxyAllowInternalCIDRs)
	}
}

func TestLoadAIProxyEnabledAndCanonicalURL(t *testing.T) {
	setAIProxyTestEnv(t)
	t.Setenv("PACWAI_AI_PROXY_ENABLED", "true")
	t.Setenv("PACWAI_AI_PROXY_URL", " HTTP://Pacwai.Example:80/api/v1/ai-proxy ")
	t.Setenv("PACWAI_AI_PROXY_ALLOW_INTERNAL_CIDRS", " 127.0.0.0/8, ,10.0.0.0/8,2001:db8::/32 ")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() = %v, want nil", err)
	}
	if !cfg.AIProxyEnabled {
		t.Error("AIProxyEnabled = false, want true")
	}
	if cfg.AIProxyURL != "http://pacwai.example/api/v1/ai-proxy" {
		t.Errorf("AIProxyURL = %q, want canonical internal proxy URL", cfg.AIProxyURL)
	}
	wantCIDRs := []string{"127.0.0.0/8", "10.0.0.0/8", "2001:db8::/32"}
	if len(cfg.AIProxyAllowInternalCIDRs) != len(wantCIDRs) {
		t.Fatalf("AIProxyAllowInternalCIDRs = %v, want %v", cfg.AIProxyAllowInternalCIDRs, wantCIDRs)
	}
	for i := range wantCIDRs {
		if cfg.AIProxyAllowInternalCIDRs[i] != wantCIDRs[i] {
			t.Errorf("AIProxyAllowInternalCIDRs[%d] = %q, want %q", i, cfg.AIProxyAllowInternalCIDRs[i], wantCIDRs[i])
		}
	}
}

func TestLoadAIProxyRejectsInvalidSettings(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T)
		want  string
	}{
		{
			name: "invalid enabled boolean",
			setup: func(t *testing.T) {
				t.Setenv("PACWAI_AI_PROXY_ENABLED", "yes-please")
			},
			want: "PACWAI_AI_PROXY_ENABLED",
		},
		{
			name: "enabled without URL",
			setup: func(t *testing.T) {
				t.Setenv("PACWAI_AI_PROXY_ENABLED", "true")
			},
			want: "PACWAI_AI_PROXY_URL",
		},
		{
			name: "enabled with blank URL",
			setup: func(t *testing.T) {
				t.Setenv("PACWAI_AI_PROXY_ENABLED", "true")
				t.Setenv("PACWAI_AI_PROXY_URL", " , ")
			},
			want: "PACWAI_AI_PROXY_URL",
		},
		{
			name: "wrong proxy path",
			setup: func(t *testing.T) {
				t.Setenv("PACWAI_AI_PROXY_URL", "http://pacwai.example/api/v1")
			},
			want: "PACWAI_AI_PROXY_URL",
		},
		{
			name: "trailing slash",
			setup: func(t *testing.T) {
				t.Setenv("PACWAI_AI_PROXY_URL", "http://pacwai.example/api/v1/ai-proxy/")
			},
			want: "PACWAI_AI_PROXY_URL",
		},
		{
			name: "upstream-style HTTPS URL is not enough",
			setup: func(t *testing.T) {
				t.Setenv("PACWAI_AI_PROXY_URL", "https://gateway.example/v1")
			},
			want: "PACWAI_AI_PROXY_URL",
		},
		{
			name: "malformed CIDR",
			setup: func(t *testing.T) {
				t.Setenv("PACWAI_AI_PROXY_ALLOW_INTERNAL_CIDRS", "not-a-cidr")
			},
			want: "PACWAI_AI_PROXY_ALLOW_INTERNAL_CIDRS",
		},
		{
			name: "IPv4 blanket CIDR",
			setup: func(t *testing.T) {
				t.Setenv("PACWAI_AI_PROXY_ALLOW_INTERNAL_CIDRS", "10.0.0.0/8,0.0.0.0/0")
			},
			want: "PACWAI_AI_PROXY_ALLOW_INTERNAL_CIDRS",
		},
		{
			name: "IPv6 blanket CIDR",
			setup: func(t *testing.T) {
				t.Setenv("PACWAI_AI_PROXY_ALLOW_INTERNAL_CIDRS", "::/0")
			},
			want: "PACWAI_AI_PROXY_ALLOW_INTERNAL_CIDRS",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			setAIProxyTestEnv(t)
			tc.setup(t)
			_, err := Load()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Load() error = %v, want an error naming %s", err, tc.want)
			}
		})
	}
}

func TestLoadAIProxyCIDRsAreNotUnionedWithOtherNetworks(t *testing.T) {
	setAIProxyTestEnv(t)
	t.Setenv("PACWAI_MODEL_DISCOVERY_ALLOW_INTERNAL_CIDRS", "10.0.0.0/8")
	t.Setenv("PACWAI_K8S_SESSION_EGRESS_CIDRS", "192.168.0.0/16")
	t.Setenv("PACWAI_AI_PROXY_ALLOW_INTERNAL_CIDRS", "172.16.0.0/12")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() = %v, want nil", err)
	}
	if len(cfg.AIProxyAllowInternalCIDRs) != 1 || cfg.AIProxyAllowInternalCIDRs[0] != "172.16.0.0/12" {
		t.Fatalf("AIProxyAllowInternalCIDRs = %v, want only the AI-specific CIDR", cfg.AIProxyAllowInternalCIDRs)
	}
	if len(cfg.ModelDiscoveryAllowInternalCIDRs) != 1 || cfg.ModelDiscoveryAllowInternalCIDRs[0] != "10.0.0.0/8" {
		t.Errorf("discovery CIDRs changed: %v", cfg.ModelDiscoveryAllowInternalCIDRs)
	}
	if len(cfg.K8sSessionEgressCIDRs) != 1 || cfg.K8sSessionEgressCIDRs[0] != "192.168.0.0/16" {
		t.Errorf("session egress CIDRs changed: %v", cfg.K8sSessionEgressCIDRs)
	}
}

func TestCanonicalAIProxyURLRejectsAmbiguousShapes(t *testing.T) {
	for _, raw := range []string{
		"",
		"http://pacwai.example/api/v1/ai-proxy?debug=1",
		"http://pacwai.example/api/v1/ai-proxy#fragment",
		"http://user@pacwai.example/api/v1/ai-proxy",
		"http://pacwai.example/api/v1/ai-proxy/%2e%2e",
		"http://pacwai.example/api/v1//ai-proxy",
		"http://pacwai.example/api/v1/ai-proxy/extra",
	} {
		if got, err := CanonicalAIProxyURL(raw); err == nil {
			t.Errorf("CanonicalAIProxyURL(%q) = %q, want an error", raw, got)
		}
	}
}
