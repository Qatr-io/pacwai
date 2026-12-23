package config

import (
	"fmt"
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
	t.Setenv("PACWAI_AI_PROXY_ENABLED", "")
	t.Setenv("PACWAI_AI_PROXY_URL", "")
	t.Setenv("PACWAI_AI_PROXY_ALLOW_INTERNAL_CIDRS", "")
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

// ---------------------------------------------------------------------------
// Model discovery (docs/provider-models-plan.md « Découverte dynamique des
// modèles »): PACWAI_MODEL_DISCOVERY_ENABLED / _ALLOWLIST /
// _ALLOW_INTERNAL_CIDRS.
//
// Discovery is a privileged egress feature — it sends the provider's
// decrypted key to an operator-allowed URL — so its configuration contract is
// as strict as the K8s CIDR lists: fail-fast at Load, exact URL normalization
// (no userinfo/query/fragment/%/backslash/dot segments), and an explicit
// opt-in for internal CIDRs with blanket /0 prefixes refused. Unlike the K8s
// settings, discovery validation is NOT runner-mode gated: it applies in mock
// mode too.
// ---------------------------------------------------------------------------

// setDiscoveryTestEnv sets the minimal env for Load (explicitly the mock
// runner — discovery config must validate in every runner mode) and clears
// the three discovery variables so each case starts from the documented
// defaults (for os.Getenv, "" == unset).
func setDiscoveryTestEnv(t *testing.T) {
	t.Helper()
	t.Setenv("PACWAI_RUNNER_MODE", "mock")
	t.Setenv("PACWAI_DB_URL", "postgres://pacwai:test@127.0.0.1/pacwai_test?sslmode=disable")
	t.Setenv("PACWAI_SECRET_KEY", "0123456789abcdef0123456789abcdef")
	t.Setenv("PACWAI_MODEL_DISCOVERY_ENABLED", "")
	t.Setenv("PACWAI_MODEL_DISCOVERY_ALLOWLIST", "")
	t.Setenv("PACWAI_MODEL_DISCOVERY_ALLOW_INTERNAL_CIDRS", "")
	t.Setenv("PACWAI_AI_PROXY_ENABLED", "")
	t.Setenv("PACWAI_AI_PROXY_URL", "")
	t.Setenv("PACWAI_AI_PROXY_ALLOW_INTERNAL_CIDRS", "")
}

// TestLoadModelDiscoveryDisabledByDefault pins the security default:
// discovery is OFF unless explicitly enabled, and both operator lists stay
// empty. A deployment that sets nothing must never egress provider keys.
func TestLoadModelDiscoveryDisabledByDefault(t *testing.T) {
	setDiscoveryTestEnv(t)
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() = %v, want nil", err)
	}
	if cfg.ModelDiscoveryEnabled {
		t.Error("ModelDiscoveryEnabled = true, want the default false")
	}
	if len(cfg.ModelDiscoveryAllowlist) != 0 {
		t.Errorf("ModelDiscoveryAllowlist = %v, want empty by default", cfg.ModelDiscoveryAllowlist)
	}
	if len(cfg.ModelDiscoveryAllowInternalCIDRs) != 0 {
		t.Errorf("ModelDiscoveryAllowInternalCIDRs = %v, want empty by default", cfg.ModelDiscoveryAllowInternalCIDRs)
	}
}

// TestLoadModelDiscoveryEnabledWithAllowlist pins the parsing of the exact
// allowlist: comma-separated, whitespace-trimmed, empty parts skipped — the
// same shape as the egress/ingress CIDR lists.
func TestLoadModelDiscoveryEnabledWithAllowlist(t *testing.T) {
	setDiscoveryTestEnv(t)
	t.Setenv("PACWAI_MODEL_DISCOVERY_ENABLED", "true")
	t.Setenv("PACWAI_MODEL_DISCOVERY_ALLOWLIST", " https://gw.example/v1 ,, https://gw2.example ")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() = %v, want nil", err)
	}
	if !cfg.ModelDiscoveryEnabled {
		t.Error("ModelDiscoveryEnabled = false, want true")
	}
	if len(cfg.ModelDiscoveryAllowlist) != 2 ||
		cfg.ModelDiscoveryAllowlist[0] != "https://gw.example/v1" ||
		cfg.ModelDiscoveryAllowlist[1] != "https://gw2.example" {
		t.Fatalf("ModelDiscoveryAllowlist = %v, want [https://gw.example/v1 https://gw2.example]", cfg.ModelDiscoveryAllowlist)
	}
}

// TestLoadRejectsEnabledWithoutAllowlist pins the startup contract: an
// enabled discovery without a non-empty allowlist is a configuration error —
// discovery never runs on a missing allowlist.
func TestLoadRejectsEnabledWithoutAllowlist(t *testing.T) {
	cases := []struct {
		name      string
		allowlist string
	}{
		{"allowlist unset", ""},
		{"allowlist only empty parts", " , "},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setDiscoveryTestEnv(t)
			t.Setenv("PACWAI_MODEL_DISCOVERY_ENABLED", "true")
			t.Setenv("PACWAI_MODEL_DISCOVERY_ALLOWLIST", tc.allowlist)
			_, err := Load()
			if err == nil {
				t.Fatalf("Load() with enabled=true and allowlist %q = nil, want an error", tc.allowlist)
			}
			if !strings.Contains(err.Error(), "PACWAI_MODEL_DISCOVERY") {
				t.Errorf("Load() error = %v, want it to name the discovery settings", err)
			}
		})
	}
}

// TestLoadRejectsInvalidDiscoveryAllowlistURL pins the exact-URL contract:
// every allowlist entry is normalized at startup and refused when it carries
// userinfo, a query, a fragment, a percent escape, a backslash, or ./.. path
// segments. There is no suffix or prefix matching on domains, so a malformed
// or smuggled entry is rejected — including one hidden behind a valid entry.
func TestLoadRejectsInvalidDiscoveryAllowlistURL(t *testing.T) {
	cases := []struct {
		name  string
		entry string
	}{
		{"userinfo", "https://user:pass@gw.example/v1"},
		{"query", "https://gw.example/v1?key=secret"},
		{"fragment", "https://gw.example/v1#frag"},
		{"percent escape", "https://gw.example/%761"},
		{"backslash in path", `https://gw.example/v1\models`},
		{"backslash in host", `https://gw.example\evil`},
		{"internationalized host", "https://gw.exämple/v1"},
		{"path requiring percent escaping", "https://gw.example/v 1"},
		{"non-ASCII path", "https://gw.example/véf1"},
		{"dot segment", "https://gw.example/./v1"},
		{"dot-dot segment", "https://gw.example/../v1"},
		{"trailing dot segment", "https://gw.example/v1/."},
		{"hidden behind a valid entry", "https://good.example/v1,https://gw.example/./v1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setDiscoveryTestEnv(t)
			t.Setenv("PACWAI_MODEL_DISCOVERY_ENABLED", "true")
			t.Setenv("PACWAI_MODEL_DISCOVERY_ALLOWLIST", tc.entry)
			_, err := Load()
			if err == nil {
				t.Fatalf("Load() accepted allowlist entry %q (%s), want an error", tc.entry, tc.name)
			}
			if !strings.Contains(err.Error(), "PACWAI_MODEL_DISCOVERY_ALLOWLIST") {
				t.Errorf("Load() error = %v, want it to name PACWAI_MODEL_DISCOVERY_ALLOWLIST", err)
			}
		})
	}
}

// TestLoadModelDiscoveryAllowInternalCIDRs pins the parsing of the explicit
// internal-CIDR opt-in: comma-separated, whitespace-trimmed, empty parts
// skipped — validated in mock mode like the rest of the discovery config.
func TestLoadModelDiscoveryAllowInternalCIDRs(t *testing.T) {
	setDiscoveryTestEnv(t)
	t.Setenv("PACWAI_MODEL_DISCOVERY_ENABLED", "true")
	t.Setenv("PACWAI_MODEL_DISCOVERY_ALLOWLIST", "https://gw.internal/v1")
	t.Setenv("PACWAI_MODEL_DISCOVERY_ALLOW_INTERNAL_CIDRS", " 127.0.0.0/8 , 10.0.0.0/8 , 2001:db8::/32 ")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() = %v, want nil", err)
	}
	if len(cfg.ModelDiscoveryAllowInternalCIDRs) != 3 ||
		cfg.ModelDiscoveryAllowInternalCIDRs[0] != "127.0.0.0/8" ||
		cfg.ModelDiscoveryAllowInternalCIDRs[1] != "10.0.0.0/8" ||
		cfg.ModelDiscoveryAllowInternalCIDRs[2] != "2001:db8::/32" {
		t.Fatalf("ModelDiscoveryAllowInternalCIDRs = %v, want the 3 trimmed CIDRs", cfg.ModelDiscoveryAllowInternalCIDRs)
	}
}

// TestLoadRejectsInvalidDiscoveryInternalCIDR pins the two ways an internal
// CIDR is refused: one that is not a prefix at all, and one that would
// re-open the internal-only gate to the entire internet (0.0.0.0/0 and its
// IPv6 twin). The blanket case is checked per element, not just on the first.
func TestLoadRejectsInvalidDiscoveryInternalCIDR(t *testing.T) {
	cases := []struct {
		name  string
		value string
	}{
		{"not a CIDR", "not-a-cidr"},
		{"mask out of range", "10.0.0.0/33"},
		{"IPv4 blanket", "0.0.0.0/0"},
		{"IPv6 blanket", "::/0"},
		{"blanket hidden behind a valid CIDR", "10.0.0.0/8,0.0.0.0/0"},
		{"IPv6 blanket among valid CIDRs", "10.0.0.0/8,::/0"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setDiscoveryTestEnv(t)
			t.Setenv("PACWAI_MODEL_DISCOVERY_ENABLED", "true")
			t.Setenv("PACWAI_MODEL_DISCOVERY_ALLOWLIST", "https://gw.internal/v1")
			t.Setenv("PACWAI_MODEL_DISCOVERY_ALLOW_INTERNAL_CIDRS", tc.value)
			_, err := Load()
			if err == nil {
				t.Fatalf("Load() with PACWAI_MODEL_DISCOVERY_ALLOW_INTERNAL_CIDRS=%q = nil, want an error", tc.value)
			}
			if !strings.Contains(err.Error(), "PACWAI_MODEL_DISCOVERY_ALLOW_INTERNAL_CIDRS") {
				t.Errorf("Load() error = %v, want it to name PACWAI_MODEL_DISCOVERY_ALLOW_INTERNAL_CIDRS", err)
			}
		})
	}
}

// TestModelDiscoveryTargetURL pins the target construction: a root base and a
// /v1 base both target <base>/v1/models (existing /v1 segments are never
// doubled, trailing slashes normalized), while bases ending in /models and
// bases carrying userinfo/query/fragment/%/backslash/dot segments are
// refused. The same normalization gates the allowlist, so a base that cannot
// be normalized can never be discovered.
func TestModelDiscoveryTargetURL(t *testing.T) {
	accepts := []struct {
		name string
		base string
		want string
	}{
		{"root base", "https://gw.example", "https://gw.example/v1/models"},
		{"root base with trailing slash", "https://gw.example/", "https://gw.example/v1/models"},
		{"v1 base", "https://gw.example/v1", "https://gw.example/v1/models"},
		{"v1 base with trailing slash", "https://gw.example/v1/", "https://gw.example/v1/models"},
		{"port is preserved", "https://gw.example:8443/v1", "https://gw.example:8443/v1/models"},
		{"default HTTPS port and host case are canonicalized", "HTTPS://GW.EXAMPLE:443/v1/", "https://gw.example/v1/models"},
		{"default HTTP port is canonicalized", "http://GW.EXAMPLE:80", "http://gw.example/v1/models"},
		{"default port with leading zeroes is canonicalized", "https://gw.example:0443", "https://gw.example/v1/models"},
		{"non-default port with leading zeroes is canonicalized", "https://gw.example:08443/v1", "https://gw.example:8443/v1/models"},
		{"plain HTTP is a valid base", "http://127.0.0.1:9999", "http://127.0.0.1:9999/v1/models"},
		{"existing v1 under a path is not doubled", "https://gw.example/api/v1", "https://gw.example/api/v1/models"},
	}
	for _, tc := range accepts {
		t.Run("accepts "+tc.name, func(t *testing.T) {
			got, err := ModelDiscoveryTargetURL(tc.base)
			if err != nil {
				t.Fatalf("ModelDiscoveryTargetURL(%q) = %v, want nil", tc.base, err)
			}
			if got == nil {
				t.Fatalf("ModelDiscoveryTargetURL(%q) = nil, want the target URL", tc.base)
			}
			if got.String() != tc.want {
				t.Errorf("ModelDiscoveryTargetURL(%q) = %q, want %q", tc.base, got.String(), tc.want)
			}
		})
	}

	rejects := []string{
		"",
		"https://gw.example/v1/models",
		"https://gw.example/models",
		"https://gw.example/v1/models/",
		"https://user:pass@gw.example/v1",
		"https://gw.example/v1?a=b",
		"https://gw.example/v1?",
		"https://gw.example/v1#f",
		"https://gw.example/v1#",
		"https://gw.example:65536/v1",
		"https://gw.example:99999/v1",
		"https://gw.exämple/v1",
		"https://gw.example/v 1",
		"https://gw.example/véf1",
		"https://gw.example/%761",
		`https://gw.example/v1\models`,
		"https://gw.example/./v1",
		"https://gw.example/../v1",
	}
	for _, base := range rejects {
		t.Run(fmt.Sprintf("rejects %q", base), func(t *testing.T) {
			got, err := ModelDiscoveryTargetURL(base)
			if err == nil {
				t.Errorf("ModelDiscoveryTargetURL(%q) = %v, want an error", base, got)
			}
		})
	}
}

func TestModelDiscoveryBaseURLCanonicalRoundTrip(t *testing.T) {
	for _, raw := range []string{
		"https://gw.example",
		"HTTPS://GW.EXAMPLE:443/v1/",
		"http://[::1]:8080/api/v1",
		"https://gw.example:8443/a-b_c~d",
	} {
		t.Run(raw, func(t *testing.T) {
			first, err := ModelDiscoveryBaseURL(raw)
			if err != nil {
				t.Fatalf("ModelDiscoveryBaseURL(%q) = %v, want nil", raw, err)
			}
			second, err := ModelDiscoveryBaseURL(first.String())
			if err != nil {
				t.Fatalf("canonical URL %q cannot be normalized again: %v", first.String(), err)
			}
			if second.String() != first.String() {
				t.Fatalf("canonical URL changed on round trip: %q -> %q", first.String(), second.String())
			}
		})
	}
}
