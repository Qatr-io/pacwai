package runner

// S11a-ii contract tests for the session runner (internal/runner/session.go).
//
// Like the stage-runner tests, these need no cluster: client-go's fake
// clientset stands in for the API server. What is pinned is the observable
// contract — the session pod's shape (one hardened container, the user's
// credentials injected, a writable /workspace, RestartPolicy Always), the
// coordinates StartSession returns, and that StopSession removes the pod and
// tolerates a missing one. The MockSession lifecycle is pinned too (it is the
// dev/CI/smoke path).
//
// The S10a/B2 SessionTarget resolution (spec §2) is pinned as well: only a
// Running pod with a ready container, a
// non-empty PodIP and a listening session port resolves to a SessionTarget;
// every other state is errors.Is ErrSessionTargetNotReady.

import (
	"context"
	"errors"
	"net"
	"slices"
	"strconv"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes/fake"
)

// The compile-time assertions are the RED of the slice: K8sSession and
// MockSession must both satisfy SessionRunner — the interface whose S10a/B2
// extension (SessionTarget) the tests below pin.
var (
	_ SessionRunner = (*K8sSession)(nil)
	_ SessionRunner = (*MockSession)(nil)
)

func sessionTestCfg() SessionConfig {
	return SessionConfig{
		NamespacePrefix:    "pacwai",
		SessionImage:       "registry.example/pacwai-session:v1",
		RunEgressCIDRs:     []string{"10.0.0.0/8"},
		SessionEgressCIDRs: []string{"192.0.2.0/24"},
		// PACWAI_K8S_SESSION_PORT's default (spec s10a-b2 §2): the IDE
		// port the session pod listens on and the proxy dials.
		SessionPort: 3000,
		// B2 (spec s10a-b2 §3): the session's ingress boundary. The peer is
		// the pacwai release's own server pods — namespace + chart name +
		// instance, so two releases sharing a namespace cannot reach each
		// other's IDEs — and the CIDRs are the additional explicit peers an
		// out-of-cluster control plane needs.
		SessionIngressPeer: &SessionIngressPeer{
			Namespace: "platform",
			Name:      "pacwai",
			Instance:  "prod-1",
		},
		SessionIngressCIDRs: []string{"198.51.100.0/24"},
	}
}

// TestBuildSessionPod pins the session pod shape Start must submit: ONE
// container running cfg.SessionImage (not the prepare/agent pair of a run),
// the user's git/provider tokens injected, the session id and (optional) ref,
// a writable /workspace emptyDir, RestartPolicy Always (a session is
// long-lived), and no auto-mounted service-account token.
func TestBuildSessionPod(t *testing.T) {
	cfg := sessionTestCfg()
	cfg.SessionPort = 8443
	req := SessionRequest{
		SessionID:      "ses_deadbeef",
		WorkspaceSlug:  "acme",
		GitToken:       "git-pat-1",
		ProviderToken:  "prov-pat-1",
		PreferredAgent: "opencode",
		Ref:            "feature/x",
	}
	const ns, podName = "pacwai-acme", "ses-deadbeef"

	pod := buildSessionPod(req, ns, podName, cfg)
	if pod == nil {
		t.Fatal("buildSessionPod = nil, want a *corev1.Pod")
	}
	if pod.Namespace != ns || pod.Name != podName {
		t.Errorf("Pod = (%q, %q), want (%q, %q)", pod.Namespace, pod.Name, ns, podName)
	}
	if got := pod.Labels["app"]; got != "pacwai-session" {
		t.Errorf("label app = %q, want pacwai-session", got)
	}
	if got := pod.Labels["session-id"]; got != podName {
		t.Errorf("label session-id = %q, want %q", got, podName)
	}
	if pod.Spec.RestartPolicy != corev1.RestartPolicyAlways {
		t.Errorf("RestartPolicy = %q, want Always (a session is long-lived)", pod.Spec.RestartPolicy)
	}
	if pod.Spec.AutomountServiceAccountToken == nil || *pod.Spec.AutomountServiceAccountToken {
		t.Error("AutomountServiceAccountToken must be explicitly false")
	}
	// Exactly one container: the session workspace (no prepare/agent pair).
	if len(pod.Spec.Containers) != 1 {
		t.Fatalf("containers = %d, want exactly 1 (got %v)", len(pod.Spec.Containers), containerNames(pod.Spec.Containers))
	}
	c := pod.Spec.Containers[0]
	if c.Image != cfg.SessionImage {
		t.Errorf("container image = %q, want %q", c.Image, cfg.SessionImage)
	}
	for _, want := range []struct{ env, value string }{
		{"PACWAI_SESSION_ID", req.SessionID},
		{"PACWAI_SESSION_PORT", "8443"},
		{"PACWAI_GIT_TOKEN", req.GitToken},
		{"PACWAI_PROVIDER_TOKEN", req.ProviderToken},
		{"PACWAI_PREFERRED_AGENT", req.PreferredAgent},
		{"PACWAI_GIT_REF", req.Ref},
		{"GIT_CONFIG_COUNT", "1"},
		{"GIT_CONFIG_KEY_0", "safe.directory"},
		{"GIT_CONFIG_VALUE_0", workspaceMount},
	} {
		got, ok := envValue(c, want.env)
		if !ok {
			t.Errorf("env %q is missing", want.env)
			continue
		}
		if got != want.value {
			t.Errorf("env %s = %q, want %q", want.env, got, want.value)
		}
	}
	// The writable workspace volume is mounted at /workspace.
	if p, ok := mountPath(c, workspaceVolume); !ok {
		t.Errorf("container does not mount the %q volume", workspaceVolume)
	} else if p != workspaceMount {
		t.Errorf("%q mounted at %q, want %q", workspaceVolume, p, workspaceMount)
	}
}

// TestBuildSessionPodOptionalFields pins that an empty ref adds no env var,
// and empty tokens are still injected as (empty) values — the pod always
// knows its session id, and the clone consumer keys off the ref's presence.
func TestBuildSessionPodOptionalFields(t *testing.T) {
	cfg := sessionTestCfg()
	req := SessionRequest{SessionID: "ses_noref", WorkspaceSlug: "acme"}
	pod := buildSessionPod(req, "pacwai-acme", "ses-noref", cfg)
	c := pod.Spec.Containers[0]
	if _, ok := envValue(c, "PACWAI_GIT_REF"); ok {
		t.Error("empty ref must NOT set PACWAI_GIT_REF")
	}
	if v, ok := envValue(c, "PACWAI_SESSION_PORT"); !ok || v != "3000" {
		t.Errorf("default PACWAI_SESSION_PORT = (%q, %v), want 3000", v, ok)
	}
	if v, ok := envValue(c, "PACWAI_GIT_TOKEN"); !ok || v != "" {
		t.Errorf("PACWAI_GIT_TOKEN = (%q, %v), want an empty value present", v, ok)
	}
}

// TestBuildSessionNetworkPolicy pins the additive egress boundary: only
// session pods are selected, only egress is affected, and DNS plus the
// configured session destinations are present.
func TestBuildSessionNetworkPolicy(t *testing.T) {
	pol := buildSessionNetworkPolicy("pacwai-acme", []string{"192.0.2.0/24"})
	if pol.Name != "pacwai-session-egress" || pol.Namespace != "pacwai-acme" {
		t.Fatalf("policy coordinates = %s/%s", pol.Namespace, pol.Name)
	}
	if pol.Spec.PodSelector.MatchLabels["app"] != "pacwai-session" {
		t.Errorf("pod selector = %v, want app=pacwai-session", pol.Spec.PodSelector.MatchLabels)
	}
	if len(pol.Spec.PolicyTypes) != 1 || pol.Spec.PolicyTypes[0] != "Egress" {
		t.Errorf("policy types = %v, want Egress only", pol.Spec.PolicyTypes)
	}
	if !egressAllowsPort(pol, 53) {
		t.Error("session policy must retain DNS port 53")
	}
	got := egressCIDRs(pol)
	if len(got) != 2 || got[0] != "0.0.0.0/0" || got[1] != "192.0.2.0/24" {
		t.Errorf("egress CIDRs = %v, want DNS peer plus 192.0.2.0/24", got)
	}
}

// TestBuildSessionPodSecurityContext pins the hardening parity with the stage
// runner: nobody 65534, FSGroup for the emptyDir, drop ALL, read-only root.
func TestBuildSessionPodSecurityContext(t *testing.T) {
	pod := buildSessionPod(SessionRequest{SessionID: "ses_x", WorkspaceSlug: "acme"},
		"pacwai-acme", "ses-x", sessionTestCfg())
	psc := pod.Spec.SecurityContext
	if psc == nil || psc.RunAsNonRoot == nil || !*psc.RunAsNonRoot {
		t.Fatal("pod RunAsNonRoot must be explicitly true")
	}
	if psc.RunAsUser == nil || *psc.RunAsUser != 65534 {
		t.Errorf("RunAsUser = %v, want 65534", psc.RunAsUser)
	}
	if psc.FSGroup == nil || *psc.FSGroup != 65534 {
		t.Error("FSGroup must be 65534 (emptyDir writable)")
	}
	csc := pod.Spec.Containers[0].SecurityContext
	if csc == nil || csc.ReadOnlyRootFilesystem == nil || !*csc.ReadOnlyRootFilesystem {
		t.Error("container ReadOnlyRootFilesystem must be explicitly true")
	}
	if csc.AllowPrivilegeEscalation == nil || *csc.AllowPrivilegeEscalation {
		t.Error("container AllowPrivilegeEscalation must be explicitly false")
	}
	dropAll := false
	for _, cap := range csc.Capabilities.Drop {
		if cap == corev1.Capability("ALL") {
			dropAll = true
		}
	}
	if !dropAll {
		t.Errorf("container must drop ALL capabilities, have %v", csc.Capabilities.Drop)
	}
}

// TestK8sSessionStart pins StartSession against a fake API: get-or-create the
// namespace + egress policy, create the deterministically named pod carrying
// the user's credentials, and return the coordinates. Re-Start stays
// idempotent (one pod).
func TestK8sSessionStart(t *testing.T) {
	ctx := context.Background()
	client := fake.NewSimpleClientset()
	s := NewK8sSession(client, sessionTestCfg())
	req := SessionRequest{
		SessionID:     "ses_start_1",
		WorkspaceSlug: "acme",
		GitToken:      "git-pat",
		ProviderToken: "prov-pat",
		Ref:           "main",
	}
	const ns, wantPod = "pacwai-acme", "ses-start-1"

	gotNS, gotPod, err := s.StartSession(ctx, req)
	if err != nil {
		t.Fatalf("StartSession = %v, want nil", err)
	}
	if gotNS != ns || gotPod != wantPod {
		t.Fatalf("StartSession = (%q, %q), want (%q, %q)", gotNS, gotPod, ns, wantPod)
	}
	// The namespace and its policies + pod exist. B2 (spec s10a-b2 §3) adds a
	// THIRD policy: the ingress-only boundary for session pods, reconciled
	// next to the run egress policy and the additive session egress policy.
	if _, err := client.CoreV1().Namespaces().Get(ctx, ns, metav1.GetOptions{}); err != nil {
		t.Errorf("namespace %q not created: %v", ns, err)
	}
	policies, err := client.NetworkingV1().NetworkPolicies(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatalf("list network policies: %v", err)
	}
	if len(policies.Items) != 3 {
		t.Errorf("network policies = %d, want run egress + session egress + session ingress", len(policies.Items))
	}
	for _, want := range []string{"pacwai-egress", "pacwai-session-egress", "pacwai-session-ingress"} {
		if n := countString(policyNames(policies.Items), want); n != 1 {
			t.Errorf("policy %q appears %d times, want exactly 1 (have %v)", want, n, policyNames(policies.Items))
		}
	}
	pods, err := client.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatalf("list pods: %v", err)
	}
	if len(pods.Items) != 1 || pods.Items[0].Name != wantPod {
		t.Fatalf("pods = %v, want exactly one %q", pods.Items, wantPod)
	}
	c := pods.Items[0].Spec.Containers[0]
	if v, _ := envValue(c, "PACWAI_GIT_TOKEN"); v != "git-pat" {
		t.Errorf("pod git token = %q, want git-pat", v)
	}

	// Re-Start: still one pod (delete-then-create idempotency).
	if _, _, err := s.StartSession(ctx, req); err != nil {
		t.Fatalf("re-StartSession = %v, want nil", err)
	}
	pods, _ = client.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{})
	if len(pods.Items) != 1 {
		t.Errorf("after re-Start: %d pods, want exactly 1", len(pods.Items))
	}
}

// TestK8sSessionReconcilesSessionEgress pins that an existing workspace
// namespace receives changed session destinations on a later start.
func TestK8sSessionReconcilesSessionEgress(t *testing.T) {
	ctx := context.Background()
	client := fake.NewSimpleClientset()
	cfg := sessionTestCfg()
	req := SessionRequest{SessionID: "ses_egress", WorkspaceSlug: "acme"}
	if _, _, err := NewK8sSession(client, cfg).StartSession(ctx, req); err != nil {
		t.Fatalf("first StartSession = %v", err)
	}
	cfg.SessionEgressCIDRs = []string{"198.51.100.0/24"}
	if _, _, err := NewK8sSession(client, cfg).StartSession(ctx, req); err != nil {
		t.Fatalf("second StartSession = %v", err)
	}
	pol, err := client.NetworkingV1().NetworkPolicies("pacwai-acme").Get(ctx, "pacwai-session-egress", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get session policy: %v", err)
	}
	got := egressCIDRs(pol)
	if len(got) != 2 || got[1] != "198.51.100.0/24" {
		t.Errorf("reconciled egress CIDRs = %v, want 198.51.100.0/24", got)
	}
}

// ---------------------------------------------------------------------------
// B2 (spec s10a-b2 §3): the session ingress boundary
//
// The run policy keeps ingress deny-all and the additive session policy keeps
// changing EGRESS only; B2 adds a THIRD, separate policy that is ingress-only
// and names its peers explicitly. Two properties carry the whole slice:
//
//   - the allowance is narrow — one TCP port, one selector peer (namespace +
//     chart name + instance + component), plus only the CIDRs an operator
//     listed. No blanket 0.0.0.0/0, ever.
//   - removing the configuration must REMOVE the allowance. A policy that
//     kept the old peer after the env vars went away would leave the IDE
//     reachable from a peer nobody configured any more.
// ---------------------------------------------------------------------------

// ingressPeers flattens every peer of every ingress rule of pol.
func ingressPeers(pol *networkingv1.NetworkPolicy) []networkingv1.NetworkPolicyPeer {
	var peers []networkingv1.NetworkPolicyPeer
	for _, rule := range pol.Spec.Ingress {
		peers = append(peers, rule.From...)
	}
	return peers
}

// ingressCIDRs collects every IPBlock CIDR the policy allows on ingress (the
// mirror of k8s_test.go's egressCIDRs).
func ingressCIDRs(pol *networkingv1.NetworkPolicy) []string {
	var cidrs []string
	for _, peer := range ingressPeers(pol) {
		if peer.IPBlock != nil {
			cidrs = append(cidrs, peer.IPBlock.CIDR)
		}
	}
	slices.Sort(cidrs)
	return cidrs
}

// selectorPeers returns the peers carrying BOTH a namespace and a pod
// selector — the only shape that pins "this chart's server pods, in that
// namespace". A peer with just one of the two would widen the allowance (a
// bare podSelector means "in this namespace", a bare namespaceSelector means
// "every pod in it").
func selectorPeers(pol *networkingv1.NetworkPolicy) []networkingv1.NetworkPolicyPeer {
	var out []networkingv1.NetworkPolicyPeer
	for _, peer := range ingressPeers(pol) {
		if peer.NamespaceSelector != nil && peer.PodSelector != nil {
			out = append(out, peer)
		}
	}
	return out
}

// ingressAllowAll reports whether any rule names no peer at all. In a
// NetworkPolicy an empty `from` means "any source", so such a rule is an
// allow-all — the one shape a deny-all policy must never contain.
func ingressAllowAll(pol *networkingv1.NetworkPolicy) bool {
	for _, rule := range pol.Spec.Ingress {
		if len(rule.From) == 0 {
			return true
		}
	}
	return false
}

// ingressPorts describes what an ingress policy lets through, one entry per
// allowed port: "TCP/8443", or "ANY" for a rule that names no port at all.
// A nil Protocol is reported as TCP — the Kubernetes default — so the
// assertion is about the PORT and the family, not about spelling out the
// default.
func ingressPorts(pol *networkingv1.NetworkPolicy) []string {
	var out []string
	for _, rule := range pol.Spec.Ingress {
		if len(rule.Ports) == 0 {
			out = append(out, "ANY")
			continue
		}
		for _, p := range rule.Ports {
			proto := string(corev1.ProtocolTCP)
			if p.Protocol != nil {
				proto = string(*p.Protocol)
			}
			switch {
			case p.Port == nil:
				out = append(out, proto+"/ANY")
			case p.Port.Type == intstr.Int:
				out = append(out, proto+"/"+strconv.Itoa(int(p.Port.IntVal)))
			default:
				out = append(out, proto+"/"+p.Port.StrVal)
			}
		}
	}
	return out
}

func policyNames(pols []networkingv1.NetworkPolicy) []string {
	names := make([]string, 0, len(pols))
	for _, p := range pols {
		names = append(names, p.Name)
	}
	return names
}

// assertIngressPorts pins that the policy lets through exactly `port` on TCP
// and nothing else: no second port, no all-port rule, no UDP sibling. The rule
// and peer LAYOUT is deliberately not pinned — one rule per peer and one rule
// carrying every peer are the same allowance, and pinning the layout would
// fail a correct implementation.
func assertIngressPorts(t *testing.T, pol *networkingv1.NetworkPolicy, port int) {
	t.Helper()
	got := ingressPorts(pol)
	if len(got) == 0 {
		t.Fatalf("ingress allows no port at all, want TCP/%d", port)
	}
	want := "TCP/" + strconv.Itoa(port)
	for _, p := range got {
		if p != want {
			t.Errorf("ingress allows %q, want only %q", p, want)
		}
	}
}

// getSessionIngressPolicy reads the reconciled B2 policy back out of the
// fake API — the object an operator would see with `kubectl get netpol`.
func getSessionIngressPolicy(t *testing.T, ctx context.Context, client *fake.Clientset, ns string) *networkingv1.NetworkPolicy {
	t.Helper()
	pol, err := client.NetworkingV1().NetworkPolicies(ns).Get(ctx, "pacwai-session-ingress", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get network policy pacwai-session-ingress in %q: %v", ns, err)
	}
	return pol
}

// assertSessionIngressPeers pins the peer half of the boundary: exactly the
// selector peer (when a peer is configured) plus exactly the configured CIDRs,
// and nothing else. Every assertion here is a widening the policy must not
// contain — an empty peer, a half-selector, or a blanket CIDR.
func assertSessionIngressPeers(t *testing.T, pol *networkingv1.NetworkPolicy, peer *SessionIngressPeer, cidrs []string) {
	t.Helper()

	peers := ingressPeers(pol)
	if peer == nil && len(cidrs) == 0 {
		if len(peers) != 0 {
			t.Fatalf("ingress peers = %d, want none (deny-all names no peer): %v", len(peers), peers)
		}
		return
	}

	wantSelectors := 0
	if peer != nil {
		wantSelectors = 1
	}
	if got := selectorPeers(pol); len(got) != wantSelectors {
		t.Fatalf("peers carrying both selectors = %d, want %d (all peers: %v)", len(got), wantSelectors, peers)
	}
	if peer != nil {
		p := selectorPeers(pol)[0]
		if ns := p.NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"]; ns != peer.Namespace {
			t.Errorf("namespaceSelector %s = %q, want %q", "kubernetes.io/metadata.name", ns, peer.Namespace)
		}
		for key, want := range map[string]string{
			"app.kubernetes.io/name":      peer.Name,
			"app.kubernetes.io/instance":  peer.Instance,
			"app.kubernetes.io/component": "server",
		} {
			if got := p.PodSelector.MatchLabels[key]; got != want {
				t.Errorf("podSelector %s = %q, want %q", key, got, want)
			}
		}
	}

	wantCIDRs := slices.Clone(cidrs)
	slices.Sort(wantCIDRs)
	if got := ingressCIDRs(pol); !slices.Equal(got, wantCIDRs) {
		t.Errorf("ingress IPBlocks = %v, want exactly the configured %v", got, wantCIDRs)
	}
	for _, p := range peers {
		if p.IPBlock == nil && p.NamespaceSelector == nil && p.PodSelector == nil {
			t.Errorf("peer selects nothing, which allows every source: %+v", p)
		}
		if p.IPBlock != nil && (p.IPBlock.CIDR == "0.0.0.0/0" || p.IPBlock.CIDR == "::/0") {
			t.Errorf("ingress IPBlock %q is a blanket allowance", p.IPBlock.CIDR)
		}
	}
}

// TestBuildSessionIngressNetworkPolicy pins the object shape of the B2
// ingress allowance: a separate ingress-only policy selecting just the session
// pods, allowing exactly the configured TCP port, from exactly the configured
// peers.
func TestBuildSessionIngressNetworkPolicy(t *testing.T) {
	const ns = "pacwai-acme"
	peer := &SessionIngressPeer{Namespace: "platform", Name: "pacwai", Instance: "prod-1"}
	cidrs := []string{"198.51.100.0/24"}

	pol := buildSessionIngressNetworkPolicy(ns, 8443, peer, cidrs)
	if pol == nil {
		t.Fatal("buildSessionIngressNetworkPolicy = nil, want a *networkingv1.NetworkPolicy")
	}
	if pol.Name != "pacwai-session-ingress" || pol.Namespace != ns {
		t.Errorf("policy coordinates = %s/%s, want %s/%s", pol.Namespace, pol.Name, ns, "pacwai-session-ingress")
	}
	if got := pol.Spec.PodSelector.MatchLabels["app"]; got != "pacwai-session" {
		t.Errorf("podSelector = %v, want app=pacwai-session (only session pods are selected)", pol.Spec.PodSelector.MatchLabels)
	}
	// Ingress ONLY. Listing Egress here would drag the session pods into this
	// policy's egress set as well, silently coupling the two boundaries.
	if len(pol.Spec.PolicyTypes) != 1 || pol.Spec.PolicyTypes[0] != networkingv1.PolicyTypeIngress {
		t.Errorf("policyTypes = %v, want exactly [Ingress]", pol.Spec.PolicyTypes)
	}
	if len(pol.Spec.Ingress) == 0 {
		t.Fatal("ingress rules = 0, want the configured allowance")
	}
	// Exactly one port, and it is the one that was passed in — not a
	// hardcoded 3000, and not "all ports".
	assertIngressPorts(t, pol, 8443)
	if ingressAllowAll(pol) {
		t.Error("an ingress rule with no peers allows every source")
	}
	assertSessionIngressPeers(t, pol, peer, cidrs)

	t.Run("no peer and no CIDRs is an ingress-only deny-all", func(t *testing.T) {
		pol := buildSessionIngressNetworkPolicy(ns, 3000, nil, nil)
		if pol == nil {
			t.Fatal("buildSessionIngressNetworkPolicy(ns, port, nil, nil) = nil, want a policy")
		}
		// The policy still exists and still selects the session pods — it is
		// the object that records "nothing is allowed in" — but it names no
		// peer and contains no rule that would allow one.
		if n := len(ingressPeers(pol)); n != 0 {
			t.Errorf("ingress peers = %d, want none: %v", n, ingressPeers(pol))
		}
		if ingressAllowAll(pol) {
			t.Error("a rule with no peers allows every source; deny-all means no rules")
		}
		if len(pol.Spec.PolicyTypes) != 1 || pol.Spec.PolicyTypes[0] != networkingv1.PolicyTypeIngress {
			t.Errorf("policyTypes = %v, want exactly [Ingress]", pol.Spec.PolicyTypes)
		}
		if got := pol.Spec.PodSelector.MatchLabels["app"]; got != "pacwai-session" {
			t.Errorf("podSelector = %v, want app=pacwai-session", pol.Spec.PodSelector.MatchLabels)
		}
	})

	t.Run("CIDRs without a peer allow only those CIDRs", func(t *testing.T) {
		// An out-of-cluster control plane with no in-cluster peer is a valid
		// configuration: explicit IPBlock peers, no selector peer.
		cidrs := []string{"198.51.100.0/24", "2001:db8::/32"}
		pol := buildSessionIngressNetworkPolicy(ns, 3000, nil, cidrs)
		if got := selectorPeers(pol); len(got) != 0 {
			t.Errorf("selector peers = %d, want 0 when no peer is configured", len(got))
		}
		assertSessionIngressPeers(t, pol, nil, cidrs)
		assertIngressPorts(t, pol, 3000)
	})

	t.Run("a blanket CIDR is never synthesised", func(t *testing.T) {
		// egressRules adds 0.0.0.0/0 for DNS on purpose; the ingress boundary
		// must not invent an equivalent (config.go rejects it too).
		for _, in := range [][]string{nil, {}, {"10.0.0.0/8"}} {
			pol := buildSessionIngressNetworkPolicy(ns, 3000, nil, in)
			for _, cidr := range ingressCIDRs(pol) {
				if cidr == "0.0.0.0/0" || cidr == "::/0" {
					t.Errorf("cidrs %v produced the blanket ingress peer %q", in, cidr)
				}
			}
		}
	})
}

// TestK8sSessionStartReconcilesSessionIngress pins the reconciliation half of
// B2 against a fake API: StartSession creates pacwai-session-ingress from the
// session configuration, and a later start over the SAME namespace with
// changed configuration updates that object (the session policies are
// reconciled, unlike the run policy's create-once contract).
func TestK8sSessionStartReconcilesSessionIngress(t *testing.T) {
	ctx := context.Background()
	client := fake.NewSimpleClientset()
	const ns = "pacwai-acme"
	req := SessionRequest{SessionID: "ses_ingress_1", WorkspaceSlug: "acme"}

	cfg := sessionTestCfg()
	cfg.SessionPort = 8443
	cfg.SessionIngressPeer = &SessionIngressPeer{Namespace: "platform", Name: "pacwai", Instance: "prod-1"}
	cfg.SessionIngressCIDRs = []string{"198.51.100.0/24"}

	if _, _, err := NewK8sSession(client, cfg).StartSession(ctx, req); err != nil {
		t.Fatalf("first StartSession = %v", err)
	}
	pol := getSessionIngressPolicy(t, ctx, client, ns)
	// The allowed port is the configured one (8443), not a default — a policy
	// that allowed a different port than SessionTarget dials would produce a
	// pod that is up but unreachable.
	assertIngressPorts(t, pol, 8443)
	assertSessionIngressPeers(t, pol, cfg.SessionIngressPeer, cfg.SessionIngressCIDRs)

	// A second start with a different peer, port and CIDR set must land on the
	// SAME object: the namespace keeps exactly three policies and the stored
	// ingress boundary now describes the new configuration.
	cfg.SessionPort = 9443
	cfg.SessionIngressPeer = &SessionIngressPeer{Namespace: "canary", Name: "pacwai", Instance: "next"}
	cfg.SessionIngressCIDRs = []string{"203.0.113.0/24"}
	if _, _, err := NewK8sSession(client, cfg).StartSession(ctx, req); err != nil {
		t.Fatalf("second StartSession = %v", err)
	}
	policies, err := client.NetworkingV1().NetworkPolicies(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatalf("list network policies: %v", err)
	}
	if len(policies.Items) != 3 {
		t.Errorf("network policies after re-Start = %d (%v), want 3 (no duplicated or dropped policy)",
			len(policies.Items), policyNames(policies.Items))
	}
	pol = getSessionIngressPolicy(t, ctx, client, ns)
	assertIngressPorts(t, pol, 9443)
	assertSessionIngressPeers(t, pol, cfg.SessionIngressPeer, cfg.SessionIngressCIDRs)
}

// TestK8sSessionIngressRemovedConfigDeniesAll is the security regression this
// slice exists for: an operator who takes the peer/CIDR configuration away
// must not leave the previous allowance behind. The reconciled policy becomes
// an ingress-only deny-all, so session pods stop being reachable until
// configuration says otherwise.
func TestK8sSessionIngressRemovedConfigDeniesAll(t *testing.T) {
	ctx := context.Background()
	client := fake.NewSimpleClientset()
	const ns = "pacwai-acme"
	req := SessionRequest{SessionID: "ses_ingress_2", WorkspaceSlug: "acme"}

	cfg := sessionTestCfg()
	if _, _, err := NewK8sSession(client, cfg).StartSession(ctx, req); err != nil {
		t.Fatalf("first StartSession = %v", err)
	}
	// Precondition: the peer really was allowed in, so removing it proves
	// something. (If this fails, buildSessionIngressNetworkPolicy is wrong and
	// the removal assertion below would be vacuous.)
	before := getSessionIngressPolicy(t, ctx, client, ns)
	if len(ingressPeers(before)) == 0 {
		t.Fatal("precondition: the first start allowed no peer in — fix the builder before reading this test")
	}

	cfg.SessionIngressPeer = nil
	cfg.SessionIngressCIDRs = nil
	if _, _, err := NewK8sSession(client, cfg).StartSession(ctx, req); err != nil {
		t.Fatalf("second StartSession = %v", err)
	}

	after := getSessionIngressPolicy(t, ctx, client, ns)
	if n := len(ingressPeers(after)); n != 0 {
		t.Errorf("after removing the peer configuration the policy still names %d ingress peer(s): %v", n, ingressPeers(after))
	}
	if ingressAllowAll(after) {
		t.Error("after removing the peer configuration an ingress rule allows every source")
	}
	if len(after.Spec.PolicyTypes) != 1 || after.Spec.PolicyTypes[0] != networkingv1.PolicyTypeIngress {
		t.Errorf("policyTypes = %v, want exactly [Ingress]", after.Spec.PolicyTypes)
	}
}

// TestK8sSessionIngressPolicyExistsWithoutPeer pins that the third policy is
// reconciled even when nothing is configured: a fresh install gets an explicit
// ingress-only deny-all for its session pods rather than "whatever the
// namespace happens to allow", and StartSession does not skip the object.
func TestK8sSessionIngressPolicyExistsWithoutPeer(t *testing.T) {
	ctx := context.Background()
	client := fake.NewSimpleClientset()
	const ns = "pacwai-acme"
	req := SessionRequest{SessionID: "ses_ingress_3", WorkspaceSlug: "acme"}

	cfg := sessionTestCfg()
	cfg.SessionIngressPeer = nil
	cfg.SessionIngressCIDRs = nil
	if _, _, err := NewK8sSession(client, cfg).StartSession(ctx, req); err != nil {
		t.Fatalf("StartSession = %v", err)
	}
	policies, err := client.NetworkingV1().NetworkPolicies(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatalf("list network policies: %v", err)
	}
	for _, want := range []string{"pacwai-egress", "pacwai-session-egress", "pacwai-session-ingress"} {
		if n := countString(policyNames(policies.Items), want); n != 1 {
			t.Errorf("policy %q appears %d times, want exactly 1 (have %v)", want, n, policyNames(policies.Items))
		}
	}
	pol := getSessionIngressPolicy(t, ctx, client, ns)
	if n := len(ingressPeers(pol)); n != 0 {
		t.Errorf("ingress peers = %d, want none when no peer is configured: %v", n, ingressPeers(pol))
	}
	if ingressAllowAll(pol) {
		t.Error("an unconfigured session must not be reachable from every source")
	}
}

// TestK8sSessionStop pins StopSession: the pod is gone afterwards, and
// stopping a pod that never existed is a no-op success (idempotent).
func TestK8sSessionStop(t *testing.T) {
	ctx := context.Background()
	client := fake.NewSimpleClientset()
	s := NewK8sSession(client, sessionTestCfg())
	req := SessionRequest{SessionID: "ses_stop_1", WorkspaceSlug: "acme"}

	ns, pod, err := s.StartSession(ctx, req)
	if err != nil {
		t.Fatalf("StartSession = %v", err)
	}
	if err := s.StopSession(ctx, ns, pod); err != nil {
		t.Fatalf("StopSession = %v, want nil", err)
	}
	if _, err := client.CoreV1().Pods(ns).Get(ctx, pod, metav1.GetOptions{}); err == nil {
		t.Error("pod still present after StopSession")
	}
	// Stopping again (or a pod that never existed) is a no-op success.
	if err := s.StopSession(ctx, ns, pod); err != nil {
		t.Errorf("StopSession on a missing pod = %v, want nil (idempotent)", err)
	}
}

// ---------------------------------------------------------------------------
// SessionTarget (S10a/B2: the IDE handshake resolves the pod's address)
// ---------------------------------------------------------------------------

// listenOnLoopback opens a TCP listener on 127.0.0.1 and returns its port.
// The listener stays open until the test ends (t.Cleanup); closing it early
// simulates a session port that is not (yet) listening — dialing it then
// gets an immediate ECONNREFUSED, which is the closed-port case.
func listenOnLoopback(t *testing.T) (net.Listener, int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen on loopback: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	return ln, ln.Addr().(*net.TCPAddr).Port
}

// sessionTargetPod builds the fake pod SessionTarget reads, in the state a
// kubelet would report it (fake clientsets store status verbatim — nothing
// is computed). The single container is named "session", matching
// buildSessionPod. A ready pod also carries the pod-level PodReady
// condition, so the fixture satisfies container-level and pod-level
// readiness checks alike; a not-ready pod carries neither.
func sessionTargetPod(ns, name string, phase corev1.PodPhase, podIP string, containerReady bool) *corev1.Pod {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Status: corev1.PodStatus{
			Phase: phase,
			PodIP: podIP,
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:  "session",
				Ready: containerReady,
				State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
			}},
		},
	}
	if containerReady {
		pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	}
	return pod
}

// TestK8sSessionTargetNotReady pins the rejection contract of
// K8sSession.SessionTarget (spec s10a-b2 §2): the IDE handshake must not
// mint anything until the workspace pod is genuinely reachable. Every
// rejection — missing pod, non-Running phase, empty PodIP, container not
// ready, and a port that refuses connections — surfaces as
// errors.Is(err, ErrSessionTargetNotReady), the sentinel the domain retries
// against its bounded startup window.
//
// The status rejections are seeded against a LIVE listener on purpose: with
// the port open, an implementation that skipped the readiness checks and
// dialed straight through would succeed, and this test would catch it. Only
// the closed-port case lets the dial fail.
func TestK8sSessionTargetNotReady(t *testing.T) {
	ctx := context.Background()
	const ns, podName = "pacwai-acme", "ses-target-1"

	_, openPort := listenOnLoopback(t)
	closedLn, closedPort := listenOnLoopback(t)
	_ = closedLn.Close() // free the port: dialing it now gets ECONNREFUSED

	noStatuses := sessionTargetPod(ns, podName, corev1.PodRunning, "127.0.0.1", true)
	noStatuses.Status.ContainerStatuses = nil
	noStatuses.Status.Conditions = nil

	cases := []struct {
		name string
		pod  *corev1.Pod // nil seeds no pod at all (NotFound)
		port int
	}{
		{"missing pod", nil, openPort},
		{"pod not running", sessionTargetPod(ns, podName, corev1.PodPending, "127.0.0.1", true), openPort},
		{"empty pod IP", sessionTargetPod(ns, podName, corev1.PodRunning, "", true), openPort},
		{"container not ready", sessionTargetPod(ns, podName, corev1.PodRunning, "127.0.0.1", false), openPort},
		{"no container statuses", noStatuses, openPort},
		{"port closed", sessionTargetPod(ns, podName, corev1.PodRunning, "127.0.0.1", true), closedPort},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := fake.NewSimpleClientset()
			if tc.pod != nil {
				if _, err := client.CoreV1().Pods(ns).Create(ctx, tc.pod, metav1.CreateOptions{}); err != nil {
					t.Fatalf("seeding pod: %v", err)
				}
			}
			cfg := sessionTestCfg()
			cfg.SessionPort = tc.port
			s := NewK8sSession(client, cfg)

			got, err := s.SessionTarget(ctx, ns, podName)
			if err == nil {
				t.Fatalf("SessionTarget(%q, %q) = (%+v, nil), want an error", ns, podName, got)
			}
			if !errors.Is(err, ErrSessionTargetNotReady) {
				t.Errorf("SessionTarget(%q, %q) error = %v, want errors.Is ErrSessionTargetNotReady", ns, podName, err)
			}
		})
	}
}

// TestK8sSessionTargetReady pins the success path (spec s10a-b2 §2): a
// Running pod with a ready container and a PodIP whose session port actually
// accepts connections resolves to the pod's address — Host from PodStatus,
// Port from SessionConfig.SessionPort. The fixture pod declares no container
// ports, so a port sourced anywhere but the config cannot match.
func TestK8sSessionTargetReady(t *testing.T) {
	ctx := context.Background()
	const ns, podName = "pacwai-acme", "ses-target-ok"

	_, port := listenOnLoopback(t) // stands in for openvscode-server listening

	client := fake.NewSimpleClientset(
		sessionTargetPod(ns, podName, corev1.PodRunning, "127.0.0.1", true),
	)
	cfg := sessionTestCfg()
	cfg.SessionPort = port
	s := NewK8sSession(client, cfg)

	got, err := s.SessionTarget(ctx, ns, podName)
	if err != nil {
		t.Fatalf("SessionTarget = %v, want nil", err)
	}
	if want := (SessionTarget{Host: "127.0.0.1", Port: port}); got != want {
		t.Errorf("SessionTarget = %+v, want %+v", got, want)
	}
}

// TestMockSessionLifecycle pins the in-process runner the smoke/dev path
// uses: StartSession returns deterministic synthetic coordinates and
// StopSession is an idempotent no-op. The mock is stateless, so this pins the
// contract the API/smoke rely on rather than any internal state.
func TestMockSessionLifecycle(t *testing.T) {
	ctx := context.Background()
	m := NewMockSession()
	ns, pod, err := m.StartSession(ctx, SessionRequest{SessionID: "ses_mock_1", WorkspaceSlug: "acme"})
	if err != nil {
		t.Fatalf("StartSession = %v, want nil", err)
	}
	if ns != "pacwai-mock" || pod != "ses-mock-1" {
		t.Errorf("StartSession = (%q, %q), want (pacwai-mock, ses-mock-1)", ns, pod)
	}
	// Stop is idempotent, including against coordinates that were never
	// started (the caller asked for a stopped session and gets one).
	if err := m.StopSession(ctx, ns, pod); err != nil {
		t.Errorf("StopSession = %v, want nil", err)
	}
	if err := m.StopSession(ctx, "ns", "nope"); err != nil {
		t.Errorf("StopSession unknown = %v, want nil", err)
	}
}

// TestMockSessionTarget pins the mock's side of the SessionTarget contract
// (spec s10a-b2 §2): the in-process runner has no pod and cannot serve a
// real IDE, so it reports the session as not ready — the API's handshake
// retries a not-ready target and eventually surfaces a retryable 503, which
// is the mock's only honest answer.
func TestMockSessionTarget(t *testing.T) {
	ctx := context.Background()
	got, err := NewMockSession().SessionTarget(ctx, "pacwai-mock", "ses-mock-1")
	if err == nil {
		t.Fatalf("MockSession.SessionTarget = (%+v, nil), want an error", got)
	}
	if !errors.Is(err, ErrSessionTargetNotReady) {
		t.Errorf("MockSession.SessionTarget error = %v, want errors.Is ErrSessionTargetNotReady", err)
	}
}
