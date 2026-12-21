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

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// The compile-time assertions are the RED of the slice: K8sSession and
// MockSession must both satisfy SessionRunner.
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
	}
}

// TestBuildSessionPod pins the session pod shape Start must submit: ONE
// container running cfg.SessionImage (not the prepare/agent pair of a run),
// the user's git/provider tokens injected, the session id and (optional) ref,
// a writable /workspace emptyDir, RestartPolicy Always (a session is
// long-lived), and no auto-mounted service-account token.
func TestBuildSessionPod(t *testing.T) {
	cfg := sessionTestCfg()
	req := SessionRequest{
		SessionID:     "ses_deadbeef",
		WorkspaceSlug: "acme",
		GitToken:      "git-pat-1",
		ProviderToken: "prov-pat-1",
		Ref:           "feature/x",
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
		{"PACWAI_GIT_TOKEN", req.GitToken},
		{"PACWAI_PROVIDER_TOKEN", req.ProviderToken},
		{"PACWAI_GIT_REF", req.Ref},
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
	// The namespace and exactly one policy + one pod exist.
	if _, err := client.CoreV1().Namespaces().Get(ctx, ns, metav1.GetOptions{}); err != nil {
		t.Errorf("namespace %q not created: %v", ns, err)
	}
	policies, err := client.NetworkingV1().NetworkPolicies(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatalf("list network policies: %v", err)
	}
	if len(policies.Items) != 2 {
		t.Errorf("network policies = %d, want run + session policies", len(policies.Items))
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
