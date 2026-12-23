// Package config loads pacwai runtime configuration from the environment.
package config

import (
	"errors"
	"fmt"
	"net/netip"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// k8sLabelRE is the DNS-1123 label constraint (RFC 1123): the shape every
// Kubernetes namespace name must have.
var k8sLabelRE = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

// Config holds all runtime configuration.
type Config struct {
	// DBURL is the Postgres DSN (postgres://user:pass@host:port/db).
	DBURL string
	// SecretKey signs JWTs and encrypts stored secrets.
	SecretKey string
	// HTTPAddr is the listen address, e.g. ":8080".
	HTTPAddr string
	// OpenRegister allows self-registration after the first user exists.
	// While the instance is empty, the first user can always register
	// (bootstrap). Defaults to false — set PACWAI_OPEN_REGISTER=true to
	// keep registration open.
	OpenRegister bool
	// CookieSecure marks the session cookie Secure (set behind TLS
	// termination; keep false for plain-HTTP local dev).
	CookieSecure bool
	// SessionTTL is the JWT session lifetime.
	SessionTTL time.Duration
	// SchedulerInterval is the background tick period (routines, timeout
	// sweep, dispatch). Defaults to 15s.
	SchedulerInterval time.Duration
	// RunTimeout is the per-run execution deadline: executeStage stamps
	// it at run insert and the tick's sweep times out live runs past it
	// (S5-a). Defaults to 30m.
	RunTimeout time.Duration
	// RunnerMode selects the stage runner wired into the engine: "mock"
	// (default; the in-process deterministic CI/smoke/dev mode) or
	// "k8s" (S5-c: one namespace + pod per run behind a run-scoped GSA).
	RunnerMode string
	// K8s runner settings (S5-c). Only required when RunnerMode is
	// "k8s"; ignored (never validated) in mock mode.

	// K8sNamespacePrefix is the prefix of every per-workspace run
	// namespace ("pacwai" → "pacwai-{slug}"). Defaults to "pacwai".
	K8sNamespacePrefix string
	// K8sPrepareImage is the initContainer image that stages the run
	// context before the agent starts.
	K8sPrepareImage string
	// K8sAgentImage is the agent container image.
	K8sAgentImage string
	// K8sSessionImage is the image an interactive session's workspace
	// pod runs (S11a-ii). Distinct from the run agent image: a session
	// is the user's long-lived workspace (openvscode-server in S10),
	// not a short-lived stage run.
	K8sSessionImage string
	// K8sEgressCIDRs are the egress allowances (on top of DNS) the
	// per-namespace NetworkPolicy grants the agent pod. Each CIDR is
	// allowed on ALL ports; the CIDR serving K8sAPIURL (typically the
	// cluster Service CIDR for an in-cluster URL) MUST be included or
	// pods can never report — startup warns when it does not look
	// reachable (cmd/pacwai warnAPIEgress).
	K8sEgressCIDRs []string
	// K8sSessionEgressCIDRs are additional egress destinations for
	// interactive session pods only (git/provider HTTPS, for example).
	// They are additive to the namespace policy and never widen run-pod
	// egress. Empty means DNS only; the real IDE image needs explicit
	// destinations for clone/push and provider calls.
	K8sSessionEgressCIDRs []string
	// K8sSessionPort is the IDE listener port shared by the pod entrypoint,
	// the control-plane target dial, and the session ingress policy.
	K8sSessionPort int
	// K8sSessionIngressCIDRs are additional, explicitly privileged peers
	// allowed to reach session IDEs. They never replace the Helm-derived
	// selector and blanket prefixes are rejected.
	K8sSessionIngressCIDRs []string
	// K8sSessionPeerNamespace/Name/Instance identify the control-plane
	// release allowed to reach session IDEs. All three are required together;
	// empty means an ingress-only deny-all policy.
	K8sSessionPeerNamespace string
	K8sSessionPeerName      string
	K8sSessionPeerInstance  string
	// K8sAPIURL is the in-cluster base URL the agent pod calls back to
	// with its GSA token (report path, design §6).
	K8sAPIURL string
	// K8sStubEmitSecret turns on the stub agent image's secret-emitting
	// mode (PACWAI_STUB_EMIT_SECRET in the pod): the E2E verification of
	// the server-side secret-scan (S5-c2) on kind. STUB-ONLY knob — it
	// dies with the stub image in S7.
	K8sStubEmitSecret bool
	// Model discovery (docs/provider-models-plan.md « Découverte
	// dynamique des modèles »). Unlike the K8s settings, discovery
	// validation is NOT runner-mode gated: it applies in every runner
	// mode, because discovery is a backend egress feature — the API sends
	// the provider's decrypted key to an operator-allowed URL.
	// ModelDiscoveryEnabled turns dynamic model discovery on. Defaults to
	// false: a deployment that sets nothing must never egress provider
	// keys, and enabling it requires a non-empty allowlist.
	ModelDiscoveryEnabled bool
	// ModelDiscoveryAllowlist holds the canonicalized base URLs (see
	// normalizeModelDiscoveryBase) discovery may egress to, from
	// PACWAI_MODEL_DISCOVERY_ALLOWLIST. Matching is exact: there is no
	// suffix or prefix matching on domains.
	ModelDiscoveryAllowlist []string
	// ModelDiscoveryAllowInternalCIDRs is the operator's explicit opt-in
	// for internal gateways (PACWAI_MODEL_DISCOVERY_ALLOW_INTERNAL_CIDRS):
	// only these prefixes may be dialed, and over HTTP the resolved IP
	// must belong to one of them. Blanket /0 prefixes are rejected.
	ModelDiscoveryAllowInternalCIDRs []string
	// AIProxyEnabled enables the in-process AI reverse proxy. It defaults to
	// false; enabling it never silently falls back to direct provider egress.
	AIProxyEnabled bool
	// AIProxyURL is the exact internal Pacwai proxy base injected into a
	// proxified session pod (for example the ClusterIP service URL ending in
	// /api/v1/ai-proxy). It is not an upstream provider destination.
	AIProxyURL string
	// AIProxyAllowInternalCIDRs is a separate operator opt-in for private or
	// special AI upstream addresses. It is never unioned with discovery or
	// session egress CIDRs, and blanket /0 prefixes are rejected.
	AIProxyAllowInternalCIDRs []string
}

// Load reads configuration from the environment, applying defaults.
func Load() (*Config, error) {
	cfg := &Config{
		DBURL:              os.Getenv("PACWAI_DB_URL"),
		SecretKey:          os.Getenv("PACWAI_SECRET_KEY"),
		HTTPAddr:           envOr("PACWAI_HTTP_ADDR", ":8080"),
		OpenRegister:       false,
		SessionTTL:         30 * 24 * time.Hour,
		SchedulerInterval:  15 * time.Second,
		RunTimeout:         30 * time.Minute,
		RunnerMode:         envOr("PACWAI_RUNNER_MODE", "mock"),
		K8sNamespacePrefix: envOr("PACWAI_K8S_NAMESPACE_PREFIX", "pacwai"),
		K8sPrepareImage:    os.Getenv("PACWAI_K8S_PREPARE_IMAGE"),
		K8sAgentImage:      os.Getenv("PACWAI_K8S_AGENT_IMAGE"),
		K8sSessionImage:    os.Getenv("PACWAI_K8S_SESSION_IMAGE"),
		K8sSessionPort:     3000,
		K8sAPIURL:          os.Getenv("PACWAI_K8S_API_URL"),
	}
	if v := os.Getenv("PACWAI_K8S_EGRESS_CIDRS"); v != "" {
		for _, part := range strings.Split(v, ",") {
			if p := strings.TrimSpace(part); p != "" {
				cfg.K8sEgressCIDRs = append(cfg.K8sEgressCIDRs, p)
			}
		}
	}
	if v := os.Getenv("PACWAI_K8S_SESSION_EGRESS_CIDRS"); v != "" {
		for _, part := range strings.Split(v, ",") {
			if p := strings.TrimSpace(part); p != "" {
				cfg.K8sSessionEgressCIDRs = append(cfg.K8sSessionEgressCIDRs, p)
			}
		}
	}
	if v := os.Getenv("PACWAI_K8S_SESSION_INGRESS_CIDRS"); v != "" {
		for _, part := range strings.Split(v, ",") {
			if p := strings.TrimSpace(part); p != "" {
				cfg.K8sSessionIngressCIDRs = append(cfg.K8sSessionIngressCIDRs, p)
			}
		}
	}
	cfg.K8sSessionPeerNamespace = strings.TrimSpace(os.Getenv("PACWAI_K8S_SESSION_PEER_NAMESPACE"))
	cfg.K8sSessionPeerName = strings.TrimSpace(os.Getenv("PACWAI_K8S_SESSION_PEER_NAME"))
	cfg.K8sSessionPeerInstance = strings.TrimSpace(os.Getenv("PACWAI_K8S_SESSION_PEER_INSTANCE"))
	if v := os.Getenv("PACWAI_OPEN_REGISTER"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return nil, fmt.Errorf("PACWAI_OPEN_REGISTER: %w", err)
		}
		cfg.OpenRegister = b
	}
	if v := os.Getenv("PACWAI_COOKIE_SECURE"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return nil, fmt.Errorf("PACWAI_COOKIE_SECURE: %w", err)
		}
		cfg.CookieSecure = b
	}
	if v := os.Getenv("PACWAI_K8S_STUB_EMIT_SECRET"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return nil, fmt.Errorf("PACWAI_K8S_STUB_EMIT_SECRET: %w", err)
		}
		cfg.K8sStubEmitSecret = b
	}
	if v := os.Getenv("PACWAI_SESSION_TTL"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return nil, fmt.Errorf("PACWAI_SESSION_TTL: %w", err)
		}
		cfg.SessionTTL = d
	}
	if v := os.Getenv("PACWAI_SCHEDULER_INTERVAL"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return nil, fmt.Errorf("PACWAI_SCHEDULER_INTERVAL: %w", err)
		}
		// Floor at 1s: a typo like 1ms would make every replica tick
		// continuously and hammer the database.
		if d < time.Second {
			return nil, fmt.Errorf("PACWAI_SCHEDULER_INTERVAL must be at least 1s")
		}
		cfg.SchedulerInterval = d
	}
	if v := os.Getenv("PACWAI_RUN_TIMEOUT"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return nil, fmt.Errorf("PACWAI_RUN_TIMEOUT: %w", err)
		}
		// Floor at 1s: a typo like 1ms would time out every run before
		// the runner could even start it. For a real runner (S5-c K8s)
		// keep this comfortably ABOVE PACWAI_SCHEDULER_INTERVAL — a
		// deadline shorter than the tick is swept before the first
		// in-flight poll can observe it. The mock resolves in-tick and
		// is immune.
		if d < time.Second {
			return nil, fmt.Errorf("PACWAI_RUN_TIMEOUT must be at least 1s")
		}
		cfg.RunTimeout = d
	}
	// Runner mode (S5-c): the engine always has a runner, so an unknown
	// mode is a configuration error, not a runtime surprise.
	switch cfg.RunnerMode {
	case "mock", "k8s":
	default:
		return nil, fmt.Errorf("PACWAI_RUNNER_MODE must be mock or k8s (got %q)", cfg.RunnerMode)
	}
	// K8s requirements apply only in k8s mode: the mock runner needs
	// none of these and the dev/smoke default must stay config-free.
	if cfg.RunnerMode == "k8s" {
		// The prefix is composed into every namespace name unsanitized,
		// so it must itself be a DNS-1123 label — and short enough that
		// the runner's truncation budget stays positive (63 − prefix −
		// 2 joiners − 4 hash hex digits > 0).
		if !k8sLabelRE.MatchString(cfg.K8sNamespacePrefix) || len(cfg.K8sNamespacePrefix) > 56 {
			return nil, fmt.Errorf("PACWAI_K8S_NAMESPACE_PREFIX must be a DNS-1123 label (lowercase alphanumeric and '-', starting and ending alphanumeric) of at most 56 characters (got %q)", cfg.K8sNamespacePrefix)
		}
		if cfg.K8sPrepareImage == "" {
			return nil, fmt.Errorf("PACWAI_K8S_PREPARE_IMAGE is required when PACWAI_RUNNER_MODE=k8s")
		}
		if cfg.K8sAgentImage == "" {
			return nil, fmt.Errorf("PACWAI_K8S_AGENT_IMAGE is required when PACWAI_RUNNER_MODE=k8s")
		}
		if cfg.K8sSessionImage == "" {
			return nil, fmt.Errorf("PACWAI_K8S_SESSION_IMAGE is required when PACWAI_RUNNER_MODE=k8s")
		}
		if cfg.K8sAPIURL == "" {
			return nil, fmt.Errorf("PACWAI_K8S_API_URL is required when PACWAI_RUNNER_MODE=k8s")
		}
		for _, c := range cfg.K8sEgressCIDRs {
			if _, err := netip.ParsePrefix(c); err != nil {
				return nil, fmt.Errorf("PACWAI_K8S_EGRESS_CIDRS: %q: %w", c, err)
			}
		}
		for _, c := range cfg.K8sSessionEgressCIDRs {
			if _, err := netip.ParsePrefix(c); err != nil {
				return nil, fmt.Errorf("PACWAI_K8S_SESSION_EGRESS_CIDRS: %q: %w", c, err)
			}
		}
		if v := os.Getenv("PACWAI_K8S_SESSION_PORT"); v != "" {
			port, err := strconv.Atoi(v)
			if err != nil {
				return nil, fmt.Errorf("PACWAI_K8S_SESSION_PORT: %w", err)
			}
			if port < 1 || port > 65535 {
				return nil, fmt.Errorf("PACWAI_K8S_SESSION_PORT must be between 1 and 65535 (got %d)", port)
			}
			cfg.K8sSessionPort = port
		}
		for _, c := range cfg.K8sSessionIngressCIDRs {
			prefix, err := netip.ParsePrefix(c)
			if err != nil {
				return nil, fmt.Errorf("PACWAI_K8S_SESSION_INGRESS_CIDRS: %q: %w", c, err)
			}
			if prefix.Bits() == 0 {
				return nil, fmt.Errorf("PACWAI_K8S_SESSION_INGRESS_CIDRS: blanket prefix %q grants IDE access to every host", c)
			}
		}
		peerParts := 0
		for _, value := range []string{cfg.K8sSessionPeerNamespace, cfg.K8sSessionPeerName, cfg.K8sSessionPeerInstance} {
			if value != "" {
				peerParts++
			}
		}
		if peerParts != 0 && peerParts != 3 {
			return nil, fmt.Errorf("PACWAI_K8S_SESSION_PEER_NAMESPACE, PACWAI_K8S_SESSION_PEER_NAME and PACWAI_K8S_SESSION_PEER_INSTANCE must be set together")
		}
	}
	// Model discovery config is validated in EVERY runner mode (unlike the
	// K8s settings above): discovery is a backend egress feature, and a
	// typo'd allowlist or CIDR must fail startup the same way in mock and
	// k8s. Discovery itself stays disabled by default — the security
	// posture is fail-closed.
	if v := os.Getenv("PACWAI_MODEL_DISCOVERY_ENABLED"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return nil, fmt.Errorf("PACWAI_MODEL_DISCOVERY_ENABLED: %w", err)
		}
		cfg.ModelDiscoveryEnabled = b
	}
	if v := os.Getenv("PACWAI_MODEL_DISCOVERY_ALLOWLIST"); v != "" {
		for _, part := range strings.Split(v, ",") {
			p := strings.TrimSpace(part)
			if p == "" {
				continue
			}
			// Every entry is canonicalized at startup: a malformed or
			// smuggled entry (userinfo, query, fragment, %, backslash,
			// dot segments, /models base) is refused even when hidden
			// behind a valid one.
			base, err := normalizeModelDiscoveryBase(p)
			if err != nil {
				return nil, fmt.Errorf("PACWAI_MODEL_DISCOVERY_ALLOWLIST: %q: %w", p, err)
			}
			cfg.ModelDiscoveryAllowlist = append(cfg.ModelDiscoveryAllowlist, base.String())
		}
	}
	if cfg.ModelDiscoveryEnabled && len(cfg.ModelDiscoveryAllowlist) == 0 {
		return nil, fmt.Errorf("PACWAI_MODEL_DISCOVERY_ENABLED=true requires a non-empty PACWAI_MODEL_DISCOVERY_ALLOWLIST")
	}
	if v := os.Getenv("PACWAI_MODEL_DISCOVERY_ALLOW_INTERNAL_CIDRS"); v != "" {
		for _, part := range strings.Split(v, ",") {
			p := strings.TrimSpace(part)
			if p == "" {
				continue
			}
			prefix, err := netip.ParsePrefix(p)
			if err != nil {
				return nil, fmt.Errorf("PACWAI_MODEL_DISCOVERY_ALLOW_INTERNAL_CIDRS: %q: %w", p, err)
			}
			if prefix.Bits() == 0 {
				return nil, fmt.Errorf("PACWAI_MODEL_DISCOVERY_ALLOW_INTERNAL_CIDRS: blanket prefix %q would allow every host", p)
			}
			cfg.ModelDiscoveryAllowInternalCIDRs = append(cfg.ModelDiscoveryAllowInternalCIDRs, p)
		}
	}

	// AI proxy configuration is validated in every runner mode, just like
	// discovery: a typo must fail startup rather than become a runtime fallback.
	// The internal CIDR list is deliberately separate from discovery and
	// session egress lists; no union or implicit /0 is ever constructed.
	if v := os.Getenv("PACWAI_AI_PROXY_ENABLED"); v != "" {
		enabled, err := strconv.ParseBool(v)
		if err != nil {
			return nil, fmt.Errorf("PACWAI_AI_PROXY_ENABLED: %w", err)
		}
		cfg.AIProxyEnabled = enabled
	}
	if v := os.Getenv("PACWAI_AI_PROXY_URL"); v != "" {
		canonical, err := CanonicalAIProxyURL(v)
		if err != nil {
			return nil, fmt.Errorf("PACWAI_AI_PROXY_URL: %w", err)
		}
		cfg.AIProxyURL = canonical
	}
	if cfg.AIProxyEnabled && cfg.AIProxyURL == "" {
		return nil, errors.New("PACWAI_AI_PROXY_ENABLED=true requires PACWAI_AI_PROXY_URL")
	}
	if v := os.Getenv("PACWAI_AI_PROXY_ALLOW_INTERNAL_CIDRS"); v != "" {
		values, err := parseAIProxyInternalCIDRs(v)
		if err != nil {
			return nil, fmt.Errorf("PACWAI_AI_PROXY_ALLOW_INTERNAL_CIDRS: %w", err)
		}
		cfg.AIProxyAllowInternalCIDRs = values
	}
	if cfg.DBURL == "" {
		return nil, fmt.Errorf("PACWAI_DB_URL is required")
	}
	if len(cfg.SecretKey) < 32 {
		return nil, fmt.Errorf("PACWAI_SECRET_KEY must be at least 32 chars")
	}
	return cfg, nil
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
