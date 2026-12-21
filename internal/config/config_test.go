package config

import (
	"strings"
	"testing"
)

func setK8sTestEnv(t *testing.T) {
	t.Helper()
	t.Setenv("PACWAI_RUNNER_MODE", "k8s")
	t.Setenv("PACWAI_K8S_PREPARE_IMAGE", "prepare:test")
	t.Setenv("PACWAI_K8S_AGENT_IMAGE", "agent:test")
	t.Setenv("PACWAI_K8S_SESSION_IMAGE", "session:test")
	t.Setenv("PACWAI_K8S_API_URL", "http://pacwai:8080")
	t.Setenv("PACWAI_DB_URL", "postgres://pacwai:test@127.0.0.1/pacwai_test?sslmode=disable")
	t.Setenv("PACWAI_SECRET_KEY", "0123456789abcdef0123456789abcdef")
	t.Setenv("PACWAI_K8S_EGRESS_CIDRS", "")
	t.Setenv("PACWAI_K8S_SESSION_EGRESS_CIDRS", "")
}

func TestLoadSessionEgressCIDRs(t *testing.T) {
	setK8sTestEnv(t)
	t.Setenv("PACWAI_K8S_SESSION_EGRESS_CIDRS", " 192.0.2.0/24, ,2001:db8::/32 ")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() = %v, want nil", err)
	}
	if len(cfg.K8sSessionEgressCIDRs) != 2 || cfg.K8sSessionEgressCIDRs[0] != "192.0.2.0/24" || cfg.K8sSessionEgressCIDRs[1] != "2001:db8::/32" {
		t.Fatalf("session egress CIDRs = %v", cfg.K8sSessionEgressCIDRs)
	}
}

func TestLoadRejectsInvalidSessionEgressCIDR(t *testing.T) {
	setK8sTestEnv(t)
	t.Setenv("PACWAI_K8S_SESSION_EGRESS_CIDRS", "not-a-cidr")
	_, err := Load()
	if err == nil || !strings.Contains(err.Error(), "PACWAI_K8S_SESSION_EGRESS_CIDRS") {
		t.Fatalf("Load() error = %v, want session CIDR validation error", err)
	}
}
