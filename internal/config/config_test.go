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
	// B2 session network configuration. Cleared here so every case below
	// starts from the documented defaults (for os.Getenv, "" == unset).
	t.Setenv("PACWAI_K8S_SESSION_PORT", "")
	t.Setenv("PACWAI_K8S_SESSION_INGRESS_CIDRS", "")
	t.Setenv("PACWAI_K8S_SESSION_PEER_NAMESPACE", "")
	t.Setenv("PACWAI_K8S_SESSION_PEER_NAME", "")
	t.Setenv("PACWAI_K8S_SESSION_PEER_INSTANCE", "")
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

// ---------------------------------------------------------------------------
// B2: session network configuration (PACWAI_K8S_SESSION_PORT /
// PACWAI_K8S_SESSION_INGRESS_CIDRS / PACWAI_K8S_SESSION_PEER_*)
//
// The session pod is the only workload in a workspace namespace that anything
// may reach INBOUND, so its whole ingress boundary is configuration: the port
// the IDE listens on, the peer (namespace + chart name + instance) allowed to
// reach it, and any explicit extra CIDRs. All of it is validated HERE, in k8s
// mode, because a typo would otherwise surface as a pod that is up but
// unreachable — or, for the CIDR cases, as an allow-all rule on a real
// cluster. The mock runner needs none of it (same rule as the other
// PACWAI_K8S_* settings: never validated outside k8s mode).
// ---------------------------------------------------------------------------

// TestLoadSessionPort pins PACWAI_K8S_SESSION_PORT: unset means the documented
// default 3000 (the port the session image's entrypoint and the proxy's dial
// agree on), and an explicit value is honoured verbatim.
func TestLoadSessionPort(t *testing.T) {
	t.Run("unset defaults to 3000", func(t *testing.T) {
		setK8sTestEnv(t)
		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load() = %v, want nil", err)
		}
		if cfg.K8sSessionPort != 3000 {
			t.Errorf("K8sSessionPort = %d, want the default 3000", cfg.K8sSessionPort)
		}
	})
	t.Run("explicit port is honoured", func(t *testing.T) {
		setK8sTestEnv(t)
		t.Setenv("PACWAI_K8S_SESSION_PORT", "8443")
		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load() = %v, want nil", err)
		}
		if cfg.K8sSessionPort != 8443 {
			t.Errorf("K8sSessionPort = %d, want 8443", cfg.K8sSessionPort)
		}
	})
}

// TestLoadRejectsInvalidSessionPort pins the fail-fast contract: a port the
// session pod could not listen on, or a NetworkPolicy could not allow, is a
// configuration error — never a silently defaulted one. (An explicit 0 is a
// typo, not "unset": the default is applied when the variable is absent, and
// the runner's own zero-fallback is not a configuration contract.)
func TestLoadRejectsInvalidSessionPort(t *testing.T) {
	cases := []struct {
		name  string
		value string
	}{
		{"not a number", "abc"},
		{"zero", "0"},
		{"negative", "-1"},
		{"one past the TCP range", "65536"},
		{"far past the TCP range", "70000"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setK8sTestEnv(t)
			t.Setenv("PACWAI_K8S_SESSION_PORT", tc.value)
			_, err := Load()
			if err == nil {
				t.Fatalf("Load() with PACWAI_K8S_SESSION_PORT=%q = nil, want an error", tc.value)
			}
			if !strings.Contains(err.Error(), "PACWAI_K8S_SESSION_PORT") {
				t.Errorf("Load() error = %v, want it to name PACWAI_K8S_SESSION_PORT", err)
			}
		})
	}
}

// TestLoadSessionIngressCIDRs pins the parsing of the additional explicit
// ingress peers: comma-separated, whitespace-trimmed, empty parts skipped —
// the same shape as the egress CIDR lists.
func TestLoadSessionIngressCIDRs(t *testing.T) {
	setK8sTestEnv(t)
	t.Setenv("PACWAI_K8S_SESSION_INGRESS_CIDRS", " 198.51.100.0/24, ,2001:db8::/32 ")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() = %v, want nil", err)
	}
	if len(cfg.K8sSessionIngressCIDRs) != 2 ||
		cfg.K8sSessionIngressCIDRs[0] != "198.51.100.0/24" ||
		cfg.K8sSessionIngressCIDRs[1] != "2001:db8::/32" {
		t.Fatalf("session ingress CIDRs = %v, want [198.51.100.0/24 2001:db8::/32]", cfg.K8sSessionIngressCIDRs)
	}
}

// TestLoadRejectsInvalidSessionIngressCIDR pins the two ways an ingress CIDR
// is refused: one that is not a prefix at all, and one that would open the
// session pod to the entire internet (0.0.0.0/0 and its IPv6 twin). The
// blanket case is checked per element, not just on the first: a list that
// hides 0.0.0.0/0 behind a sane CIDR must fail just the same.
func TestLoadRejectsInvalidSessionIngressCIDR(t *testing.T) {
	cases := []struct {
		name  string
		value string
	}{
		{"not a CIDR", "not-a-cidr"},
		{"mask out of range", "192.0.2.0/33"},
		{"IPv4 blanket", "0.0.0.0/0"},
		{"IPv6 blanket", "::/0"},
		{"blanket hidden behind a valid CIDR", "10.0.0.0/8,0.0.0.0/0"},
		{"IPv6 blanket among valid CIDRs", "198.51.100.0/24,::/0"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setK8sTestEnv(t)
			t.Setenv("PACWAI_K8S_SESSION_INGRESS_CIDRS", tc.value)
			_, err := Load()
			if err == nil {
				t.Fatalf("Load() with PACWAI_K8S_SESSION_INGRESS_CIDRS=%q = nil, want an error", tc.value)
			}
			if !strings.Contains(err.Error(), "PACWAI_K8S_SESSION_INGRESS_CIDRS") {
				t.Errorf("Load() error = %v, want it to name PACWAI_K8S_SESSION_INGRESS_CIDRS", err)
			}
		})
	}
}

// TestLoadSessionPeer pins the complete-peer case: the three parts of the
// peer selector (release namespace, chart name, instance) round-trip from
// their environment variables.
func TestLoadSessionPeer(t *testing.T) {
	setK8sTestEnv(t)
	t.Setenv("PACWAI_K8S_SESSION_PEER_NAMESPACE", "platform")
	t.Setenv("PACWAI_K8S_SESSION_PEER_NAME", "pacwai")
	t.Setenv("PACWAI_K8S_SESSION_PEER_INSTANCE", "prod-1")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() = %v, want nil", err)
	}
	if cfg.K8sSessionPeerNamespace != "platform" {
		t.Errorf("K8sSessionPeerNamespace = %q, want %q", cfg.K8sSessionPeerNamespace, "platform")
	}
	if cfg.K8sSessionPeerName != "pacwai" {
		t.Errorf("K8sSessionPeerName = %q, want %q", cfg.K8sSessionPeerName, "pacwai")
	}
	if cfg.K8sSessionPeerInstance != "prod-1" {
		t.Errorf("K8sSessionPeerInstance = %q, want %q", cfg.K8sSessionPeerInstance, "prod-1")
	}
}

// TestLoadRejectsPartialSessionPeer pins the all-or-nothing peer contract:
// the policy's peer is ONE selector carrying namespace AND pod labels, so a
// half-specified peer cannot be rendered at all. Every subset of the three
// variables (including explicitly empty ones) is a configuration error
// naming the peer settings — never a silently dropped or half-built peer.
func TestLoadRejectsPartialSessionPeer(t *testing.T) {
	cases := []struct {
		caseName string
		ns       string
		peerName string
		instance string
	}{
		{"namespace only", "platform", "", ""},
		{"name only", "", "pacwai", ""},
		{"instance only", "", "", "prod-1"},
		{"namespace and name", "platform", "pacwai", ""},
		{"namespace and instance", "platform", "", "prod-1"},
		{"name and instance", "", "pacwai", "prod-1"},
	}
	for _, tc := range cases {
		t.Run(tc.caseName, func(t *testing.T) {
			setK8sTestEnv(t)
			t.Setenv("PACWAI_K8S_SESSION_PEER_NAMESPACE", tc.ns)
			t.Setenv("PACWAI_K8S_SESSION_PEER_NAME", tc.peerName)
			t.Setenv("PACWAI_K8S_SESSION_PEER_INSTANCE", tc.instance)
			_, err := Load()
			if err == nil {
				t.Fatalf("Load() with a partial peer (%q/%q/%q) = nil, want an error", tc.ns, tc.peerName, tc.instance)
			}
			if !strings.Contains(err.Error(), "PACWAI_K8S_SESSION_PEER") {
				t.Errorf("Load() error = %v, want it to name the PACWAI_K8S_SESSION_PEER_* settings", err)
			}
		})
	}
}

// TestLoadSessionPeerOptional pins that NO peer is a valid configuration: the
// runner then reconciles an ingress-only deny-all policy (see
// internal/runner/session_test.go), which is exactly what an operator who has
// not wired the proxy yet should get — not an error, and not an allow-all.
func TestLoadSessionPeerOptional(t *testing.T) {
	setK8sTestEnv(t)
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() with no session peer = %v, want nil (no peer is valid)", err)
	}
	if cfg.K8sSessionPeerNamespace != "" || cfg.K8sSessionPeerName != "" || cfg.K8sSessionPeerInstance != "" {
		t.Errorf("peer = (%q, %q, %q), want all empty when unconfigured",
			cfg.K8sSessionPeerNamespace, cfg.K8sSessionPeerName, cfg.K8sSessionPeerInstance)
	}
}
