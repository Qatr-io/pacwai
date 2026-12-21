package runner

// S5-c1 contract tests for the K8s runner (internal/runner/k8s.go).
//
// The slice is verifiable without a cluster: client-go's fake clientset
// stands in for the API server and fakeRunStore stands in for the run row
// domain.Service owns. What is pinned here is the observable contract —
// K8s object shape, the Outcome Poll returns, and the calls the runner makes
// on its RunStore — never the runner's internal fields or label vocabulary.
//
// These tests are the RED of the slice: they are written against the
// signatures in /tmp/opencode/s5c1-spec.md before k8s.go exists.

import (
	"context"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Qatr-io/pacwai/internal/auth"
	"github.com/Qatr-io/pacwai/internal/models"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes/fake"
)

// The compile-time assertions are the first RED of the slice: they fail the
// build the moment the K8s runner drifts from the two contracts it must
// honour — Runner (Start/Poll, runner.go) and RunStore (the run-row view
// domain.Service implements and main.go injects).
var (
	_ Runner   = (*K8sRunner)(nil)
	_ RunStore = (*fakeRunStore)(nil)
)

// ---------------------------------------------------------------------------
// In-memory RunStore (no DB, no domain import)
// ---------------------------------------------------------------------------

// setPodCall records one SetRunPod invocation.
type setPodCall struct {
	runID     string
	namespace string
	pod       string
}

// fakeRunStore is the run-row view the K8s runner tests run against: a map
// per concern, seeded by the test and read back by the runner. It records the
// pod coordinates so the restart-safety contract (state lives in the run row,
// not in the runner) is observable from the outside.
type fakeRunStore struct {
	slug    string // served by GetRunWorkspaceSlug
	coords  map[string][2]string
	output  map[string]map[string]any
	setPods []setPodCall
}

func newFakeRunStore(slug string) *fakeRunStore {
	return &fakeRunStore{
		slug:   slug,
		coords: map[string][2]string{},
		output: map[string]map[string]any{},
	}
}

func (s *fakeRunStore) GetRunWorkspaceSlug(_ context.Context, _ string) (string, error) {
	return s.slug, nil
}

func (s *fakeRunStore) SetRunPod(_ context.Context, runID, namespace, pod string) error {
	s.coords[runID] = [2]string{namespace, pod}
	s.setPods = append(s.setPods, setPodCall{runID: runID, namespace: namespace, pod: pod})
	return nil
}

func (s *fakeRunStore) GetRunPod(_ context.Context, runID string) (string, string, error) {
	c, ok := s.coords[runID]
	if !ok {
		return "", "", fmt.Errorf("fake run store: run %q has no pod", runID)
	}
	return c[0], c[1], nil
}

func (s *fakeRunStore) GetRunOutput(_ context.Context, runID string) (map[string]any, error) {
	return s.output[runID], nil
}

// lastSetPod returns the most recent SetRunPod call. The call COUNT is
// deliberately not pinned: re-Start is last-write-wins (like Mock), so the
// runner may record once or once per Start.
func (s *fakeRunStore) lastSetPod() (setPodCall, bool) {
	if len(s.setPods) == 0 {
		return setPodCall{}, false
	}
	return s.setPods[len(s.setPods)-1], true
}

// setOutput seeds the artifact the agent pod reported through the GSA
// endpoints (what the real store reads back from run.output).
func (s *fakeRunStore) setOutput(runID string, out map[string]any) {
	s.output[runID] = out
}

// ---------------------------------------------------------------------------
// Shared fixtures and inspection helpers
// ---------------------------------------------------------------------------

// k8sTestSecret is the HS256 shared secret the tests mint GSA tokens with
// (a real auth.GSAMinter, so the token is verified, not mocked).
const k8sTestSecret = "0123456789abcdef0123456789abcdef"

// k8sTestCfg is the runner configuration the Start/Poll tests share.
func k8sTestCfg() K8sConfig {
	return K8sConfig{
		NamespacePrefix: "pacwai",
		PrepareImage:    "registry.example/pacwai-prepare:v1",
		AgentImage:      "registry.example/pacwai-agent:v1",
		EgressCIDRs:     []string{"10.0.0.0/8", "192.168.0.0/16"},
		APIURL:          "http://pacwai.pacwai.svc:8080",
	}
}

// k8sTestPod builds a bare pod for the fake clientset in the given phase
// (Poll reads the phase; the spec is irrelevant to the mapping).
func k8sTestPod(ns, name string, phase corev1.PodPhase) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Status:     corev1.PodStatus{Phase: phase},
	}
}

// containerByName finds a container by name, failing the test when absent.
func containerByName(t *testing.T, containers []corev1.Container, name string) corev1.Container {
	t.Helper()
	for _, c := range containers {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("container %q not found; have %v", name, containerNames(containers))
	return corev1.Container{}
}

func containerNames(containers []corev1.Container) []string {
	names := make([]string, 0, len(containers))
	for _, c := range containers {
		names = append(names, c.Name)
	}
	return names
}

// envValue reads one environment variable of a container.
func envValue(c corev1.Container, name string) (string, bool) {
	for _, e := range c.Env {
		if e.Name == name {
			return e.Value, true
		}
	}
	return "", false
}

// mountPath returns the path at which a container mounts the named volume.
func mountPath(c corev1.Container, volume string) (string, bool) {
	for _, m := range c.VolumeMounts {
		if m.Name == volume {
			return m.MountPath, true
		}
	}
	return "", false
}

// egressCIDRs collects every IPBlock CIDR the policy allows on egress.
func egressCIDRs(pol *networkingv1.NetworkPolicy) []string {
	var cidrs []string
	for _, rule := range pol.Spec.Egress {
		for _, peer := range rule.To {
			if peer.IPBlock != nil {
				cidrs = append(cidrs, peer.IPBlock.CIDR)
			}
		}
	}
	slices.Sort(cidrs)
	return cidrs
}

// egressAllowsPort reports whether the policy explicitly allows `port`.
// A rule with no Ports matches every port, so an explicit entry is required
// to pin "DNS is allowed"; the protocol is not pinned (UDP+TCP or either).
func egressAllowsPort(pol *networkingv1.NetworkPolicy, port int32) bool {
	for _, rule := range pol.Spec.Egress {
		for _, p := range rule.Ports {
			if p.Port == nil {
				continue
			}
			if p.Port.Type == intstr.Int && p.Port.IntVal == port {
				return true
			}
			if p.Port.Type == intstr.String && p.Port.StrVal == strconv.FormatInt(int64(port), 10) {
				return true
			}
		}
	}
	return false
}

func countString(haystack []string, needle string) int {
	n := 0
	for _, s := range haystack {
		if s == needle {
			n++
		}
	}
	return n
}

// dns1123LabelRE is the Kubernetes namespace-name constraint (RFC 1123
// label): lowercase alphanumerics and '-', starting and ending alphanumeric,
// at most 63 characters.
var dns1123LabelRE = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

// ---------------------------------------------------------------------------
// Pure builders
// ---------------------------------------------------------------------------

// TestNamespaceFor pins the namespace naming contract (design §6:
// "pacwai-{workspace-slug}"): "<prefix>-<slug>" with the slug made K8s-safe —
// lowercased, every character outside [a-z0-9-] replaced by '-', runs of '-'
// collapsed, leading/trailing '-' stripped — and the result a valid DNS-1123
// label. An empty slug, or one that sanitizes to nothing, is an error rather
// than a silently invalid namespace.
func TestNamespaceFor(t *testing.T) {
	cases := []struct {
		name    string
		prefix  string
		slug    string
		want    string
		wantErr bool
	}{
		{"plain slug", "pacwai", "acme", "pacwai-acme", false},
		{"prefix is honoured", "team-a", "acme", "team-a-acme", false},
		{"lowercased", "pacwai", "ACME", "pacwai-acme", false},
		{"spaces and uppercase sanitized", "pacwai", "Acme WS", "pacwai-acme-ws", false},
		{"dash runs collapsed", "pacwai", "acme---ws", "pacwai-acme-ws", false},
		{"leading and trailing dashes stripped", "pacwai", "-acme-", "pacwai-acme", false},
		{"other characters become dashes", "pacwai", "my_proj.v1", "pacwai-my-proj-v1", false},
		{"empty slug", "pacwai", "", "", true},
		{"slug that sanitizes to empty", "pacwai", "___", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := namespaceFor(tc.prefix, tc.slug)
			if tc.wantErr {
				if err == nil {
					t.Errorf("namespaceFor(%q, %q) = %q, want an error", tc.prefix, tc.slug, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("namespaceFor(%q, %q) = %v, want nil", tc.prefix, tc.slug, err)
			}
			if got != tc.want {
				t.Errorf("namespaceFor(%q, %q) = %q, want %q", tc.prefix, tc.slug, got, tc.want)
			}
			if !dns1123LabelRE.MatchString(got) {
				t.Errorf("namespaceFor(%q, %q) = %q, want a DNS-1123 label", tc.prefix, tc.slug, got)
			}
		})
	}

	// The 63-char bound, determinism and distinctness are properties of the
	// result rather than a fixed string, so they cannot live in the table.
	t.Run("long slug stays bounded, deterministic and distinct", func(t *testing.T) {
		const prefix = "pacwai"
		// Two slugs sharing a long common prefix and differing only at the
		// end: once truncated they are identical, so distinctness can only
		// come from the hash of the ORIGINAL slug (spec: 4-hex sha256).
		base := strings.Repeat("ab", 60)
		slugA, slugB := base+"-alpha", base+"-beta"

		first, err := namespaceFor(prefix, slugA)
		if err != nil {
			t.Fatalf("namespaceFor(long A) = %v, want nil", err)
		}
		second, err := namespaceFor(prefix, slugA)
		if err != nil {
			t.Fatalf("namespaceFor(long A, again) = %v, want nil", err)
		}
		other, err := namespaceFor(prefix, slugB)
		if err != nil {
			t.Fatalf("namespaceFor(long B) = %v, want nil", err)
		}

		if first != second {
			t.Errorf("namespaceFor is not deterministic: %q then %q", first, second)
		}
		if first == other {
			t.Errorf("distinct long slugs collided on %q (the hash must cover the original slug)", first)
		}
		for _, ns := range []string{first, other} {
			if len(ns) > 63 {
				t.Errorf("namespaceFor(long) = %q (%d chars), want <= 63", ns, len(ns))
			}
			if !dns1123LabelRE.MatchString(ns) {
				t.Errorf("namespaceFor(long) = %q, want a DNS-1123 label ending alphanumeric", ns)
			}
		}
	})

	// The REACHABLE truncation path (review finding): an ordinary operator
	// prefix (config.go allows up to 56 chars) composed with a DB-legal
	// 40-char slug. Config's prefix cap and namespaceFor's budget are
	// coupled — this pins the coupling.
	t.Run("long prefix with production-shaped slug", func(t *testing.T) {
		const prefix = "platform-agents-eu-central-1" // 28 chars
		base := strings.Repeat("a", 38)
		slugA, slugB := base+"bc", base+"bd" // DB-legal: 40 chars, [a-z][a-z0-9-]
		if len(slugA) != 40 {
			t.Fatalf("fixture: slugA = %d chars, want 40", len(slugA))
		}
		first, err := namespaceFor(prefix, slugA)
		if err != nil {
			t.Fatalf("namespaceFor(long prefix) = %v, want nil", err)
		}
		other, err := namespaceFor(prefix, slugB)
		if err != nil {
			t.Fatalf("namespaceFor(long prefix B) = %v, want nil", err)
		}
		again, err := namespaceFor(prefix, slugA)
		if err != nil || again != first {
			t.Fatalf("namespaceFor not deterministic: %q then %q (%v)", first, again, err)
		}
		if first == other {
			t.Errorf("distinct slugs collided under a long prefix: %q", first)
		}
		if !strings.HasPrefix(first, prefix+"-") {
			t.Errorf("namespaceFor(%q, …) = %q, want the prefix preserved", prefix, first)
		}
		for _, ns := range []string{first, other} {
			if len(ns) > 63 {
				t.Errorf("namespaceFor = %q (%d chars), want <= 63", ns, len(ns))
			}
			if !dns1123LabelRE.MatchString(ns) {
				t.Errorf("namespaceFor = %q, want a DNS-1123 label", ns)
			}
		}
	})
}

// TestBuildNetworkPolicy pins the per-namespace policy shape: ingress is
// deny-all (no allowances at all), egress explicitly allows DNS (port 53)
// plus exactly one IPBlock per configured CIDR. Both policy types are
// pinned because dropping either silently disables that isolation direction;
// label keys are deliberately NOT pinned.
func TestBuildNetworkPolicy(t *testing.T) {
	const ns = "pacwai-acme"
	egress := []string{"10.0.0.0/8", "192.168.0.0/16"}

	pol := buildNetworkPolicy(ns, egress)
	if pol == nil {
		t.Fatal("buildNetworkPolicy = nil, want a *networkingv1.NetworkPolicy")
	}
	if pol.Namespace != ns {
		t.Errorf("NetworkPolicy.Namespace = %q, want %q", pol.Namespace, ns)
	}
	if pol.Name == "" {
		t.Error(`NetworkPolicy.Name = "", want a name (the object must be creatable)`)
	}
	if len(pol.Labels) == 0 {
		t.Error("NetworkPolicy.Labels = {}, want house-style labels")
	}
	if len(pol.Spec.Ingress) != 0 {
		t.Errorf("ingress allowances = %d, want 0 (deny-all): %v", len(pol.Spec.Ingress), pol.Spec.Ingress)
	}
	if !slices.Contains(pol.Spec.PolicyTypes, networkingv1.PolicyTypeIngress) ||
		!slices.Contains(pol.Spec.PolicyTypes, networkingv1.PolicyTypeEgress) {
		t.Errorf("policyTypes = %v, want both Ingress and Egress", pol.Spec.PolicyTypes)
	}
	if !egressAllowsPort(pol, 53) {
		t.Error("egress does not explicitly allow DNS port 53")
	}

	got := egressCIDRs(pol)
	for _, cidr := range egress {
		if n := countString(got, cidr); n != 1 {
			t.Errorf("egress IPBlock %q appears %d times, want exactly 1 (got %v)", cidr, n, got)
		}
	}
	// The DNS allowance may be expressed as 0.0.0.0/0 (spec: "kube-system /
	// 0.0.0.0/0"); nothing else may sneak into the egress list.
	for _, cidr := range got {
		if cidr != "0.0.0.0/0" && !slices.Contains(egress, cidr) {
			t.Errorf("unexpected egress IPBlock %q (configured: %v)", cidr, egress)
		}
	}

	t.Run("no configured CIDRs", func(t *testing.T) {
		pol := buildNetworkPolicy(ns, nil)
		if pol == nil {
			t.Fatal("buildNetworkPolicy(ns, nil) = nil, want a policy")
		}
		if len(pol.Spec.Ingress) != 0 {
			t.Errorf("ingress allowances = %d, want 0 (deny-all)", len(pol.Spec.Ingress))
		}
		if !egressAllowsPort(pol, 53) {
			t.Error("egress does not explicitly allow DNS port 53")
		}
		for _, cidr := range egressCIDRs(pol) {
			if cidr != "0.0.0.0/0" {
				t.Errorf("egress IPBlock %q with no configured CIDRs", cidr)
			}
		}
	})
}

// TestBuildPod pins the pod shape Start must submit: an initContainer
// "prepare" running cfg.PrepareImage, an "agent" container running
// cfg.AgentImage carrying the run-scoped GSA token, the API URL and the run
// id, both sharing the emptyDir "context" volume, and restartPolicy Never (a
// failed stage must not silently restart inside the same pod).
func TestBuildPod(t *testing.T) {
	const (
		contextVolume = "context"
		ns            = "pacwai-acme"
		podName       = "run-deadbeef"
		token         = "gsa_token_under_test"
	)
	cfg := k8sTestCfg()
	// buildPod reads two Request fields — RunID and Stage (the GSA token,
	// API URL and run id are the agent's whole input; the stage tells it
	// WHICH artifact contract to emit). The seed context staging (body/
	// spec/stage prompt → /context) is deliberately NOT here: the real
	// staging lands with the git clone (S7), and oversized env values are
	// an anti-pattern.
	req := Request{RunID: "run_deadbeef", Stage: models.StageExecute}

	pod := buildPod(req, ns, podName, token, cfg)
	if pod == nil {
		t.Fatal("buildPod = nil, want a *corev1.Pod")
	}
	if pod.Namespace != ns {
		t.Errorf("Pod.Namespace = %q, want %q", pod.Namespace, ns)
	}
	if pod.Name != podName {
		t.Errorf("Pod.Name = %q, want %q", pod.Name, podName)
	}
	if len(pod.Labels) == 0 {
		t.Error("Pod.Labels = {}, want house-style labels")
	}
	if pod.Spec.RestartPolicy != corev1.RestartPolicyNever {
		t.Errorf("Pod.Spec.RestartPolicy = %q, want %q", pod.Spec.RestartPolicy, corev1.RestartPolicyNever)
	}
	// The pod's only credential is the GSA token: the kubelet must NOT
	// project a service-account token into it (review M-2 — an auto-mounted
	// SA token would falsify the one-credential claim and hand the untrusted
	// workload whatever the default SA is bound to).
	if pod.Spec.AutomountServiceAccountToken == nil || *pod.Spec.AutomountServiceAccountToken {
		t.Error("Pod.Spec.AutomountServiceAccountToken must be explicitly false")
	}

	prepare := containerByName(t, pod.Spec.InitContainers, "prepare")
	if prepare.Image != cfg.PrepareImage {
		t.Errorf("initContainer prepare image = %q, want %q", prepare.Image, cfg.PrepareImage)
	}
	agent := containerByName(t, pod.Spec.Containers, "agent")
	if agent.Image != cfg.AgentImage {
		t.Errorf("container agent image = %q, want %q", agent.Image, cfg.AgentImage)
	}

	for _, want := range []struct{ env, value string }{
		{"PACWAI_GSA_TOKEN", token},
		{"PACWAI_API_URL", cfg.APIURL},
		{"PACWAI_RUN_ID", req.RunID},
		{"PACWAI_STAGE", string(req.Stage)},
	} {
		got, ok := envValue(agent, want.env)
		if !ok {
			t.Errorf("agent container env %q is missing", want.env)
			continue
		}
		if got != want.value {
			t.Errorf("agent env %s = %q, want %q", want.env, got, want.value)
		}
	}

	var contextVol *corev1.Volume
	for i := range pod.Spec.Volumes {
		if pod.Spec.Volumes[i].Name == contextVolume {
			contextVol = &pod.Spec.Volumes[i]
			break
		}
	}
	if contextVol == nil {
		t.Fatalf("volume %q is missing; have %v", contextVolume, pod.Spec.Volumes)
	}
	if contextVol.EmptyDir == nil {
		t.Errorf("volume %q is not an emptyDir: %+v", contextVolume, contextVol.VolumeSource)
	}
	if p, ok := mountPath(prepare, contextVolume); !ok {
		t.Errorf("initContainer prepare does not mount the %q volume", contextVolume)
	} else if p != "/context" {
		t.Errorf("prepare mounts %q at %q, want /context (the agent reads what prepare stages)", contextVolume, p)
	}
	if p, ok := mountPath(agent, contextVolume); !ok {
		t.Errorf("container agent does not mount the %q volume", contextVolume)
	} else if p == "" {
		t.Errorf("container agent mounts %q at an empty path", contextVolume)
	}
}

// TestBuildPodSecurityContext pins the pod+container hardening (S5-c3
// review prerequisite): the fake clientset enforces nothing — this is
// the only place the contract is pinned before a real cluster.
func TestBuildPodSecurityContext(t *testing.T) {
	req := Request{RunID: "run_deadbeef", Stage: models.StageExecute}
	pod := buildPod(req, "pacwai-acme", "run-deadbeef", "gsa_token_under_test", k8sTestCfg())

	// Pod-level: the untrusted workload runs as nobody (65534, alpine's
	// nobody) and the shared emptyDir must be group-writable for that
	// uid (FSGroup), else the agent cannot write /context on a hardened
	// cluster.
	psc := pod.Spec.SecurityContext
	if psc == nil {
		t.Fatal("Pod.Spec.SecurityContext = nil, want pod-level hardening")
	}
	if psc.RunAsNonRoot == nil || !*psc.RunAsNonRoot {
		t.Error("pod SecurityContext.RunAsNonRoot must be explicitly true")
	}
	if psc.RunAsUser == nil || *psc.RunAsUser != 65534 {
		t.Errorf("pod SecurityContext.RunAsUser = %v, want 65534", psc.RunAsUser)
	}
	if psc.RunAsGroup == nil || *psc.RunAsGroup != 65534 {
		t.Errorf("pod SecurityContext.RunAsGroup = %v, want 65534", psc.RunAsGroup)
	}
	if psc.FSGroup == nil || *psc.FSGroup != 65534 {
		t.Errorf("pod SecurityContext.FSGroup = %v, want 65534 (emptyDir writable)", psc.FSGroup)
	}
	// Container-level hardening on BOTH containers: no privilege
	// escalation, all capabilities dropped, read-only root filesystem
	// (the only writable path is the shared emptyDir).
	for _, c := range []corev1.Container{
		containerByName(t, pod.Spec.InitContainers, "prepare"),
		containerByName(t, pod.Spec.Containers, "agent"),
	} {
		csc := c.SecurityContext
		if csc == nil {
			t.Errorf("container %q: SecurityContext = nil, want container-level hardening", c.Name)
			continue
		}
		if csc.AllowPrivilegeEscalation == nil || *csc.AllowPrivilegeEscalation {
			t.Errorf("container %q: AllowPrivilegeEscalation must be explicitly false", c.Name)
		}
		if csc.ReadOnlyRootFilesystem == nil || !*csc.ReadOnlyRootFilesystem {
			t.Errorf("container %q: ReadOnlyRootFilesystem must be explicitly true", c.Name)
		}
		if csc.Privileged != nil && *csc.Privileged {
			t.Errorf("container %q: Privileged must not be true", c.Name)
		}
		dropAll := false
		for _, cap := range csc.Capabilities.Drop {
			if cap == corev1.Capability("ALL") {
				dropAll = true
			}
		}
		if !dropAll {
			t.Errorf("container %q: Capabilities must drop ALL, have %v", c.Name, csc.Capabilities.Drop)
		}
	}
}

// TestBuildPodStubKnob pins the S5-c2/c3 E2E knob: the stub agent image
// emits a diff carrying a fake AWS key when PACWAI_K8S_STUB_EMIT_SECRET is
// on — that is how the server-side secret-scan gets verified end-to-end on
// kind. The knob is a STUB-ONLY testing device (documented: it dies with
// the stub in S7) and must be ABSENT by default — a stub that always
// emitted secrets would fail every execute/merge run in production.
func TestBuildPodStubKnob(t *testing.T) {
	req := Request{RunID: "run_knob", Stage: models.StageExecute}
	ns, podName := "pacwai-acme", "run-knob"

	off := buildPod(req, ns, podName, "gsa_x", k8sTestCfg())
	if v, ok := envValue(containerByName(t, off.Spec.Containers, "agent"), "PACWAI_STUB_EMIT_SECRET"); ok {
		t.Errorf("StubEmitSecret=false must NOT set the env var (got %q)", v)
	}

	cfg := k8sTestCfg()
	cfg.StubEmitSecret = true
	on := buildPod(req, ns, podName, "gsa_x", cfg)
	v, ok := envValue(containerByName(t, on.Spec.Containers, "agent"), "PACWAI_STUB_EMIT_SECRET")
	if !ok {
		t.Fatal("StubEmitSecret=true: agent env PACWAI_STUB_EMIT_SECRET is missing")
	}
	if v != "true" {
		t.Errorf("PACWAI_STUB_EMIT_SECRET = %q, want \"true\"", v)
	}
	// The knob belongs to the AGENT stub only — prepare never sees it.
	if _, ok := envValue(containerByName(t, on.Spec.InitContainers, "prepare"), "PACWAI_STUB_EMIT_SECRET"); ok {
		t.Error("StubEmitSecret must not leak into the prepare initContainer")
	}
}

// TestMapPodOutcome pins the pod-phase → Outcome mapping. The signature is
// deliberately mapPodOutcome(PodPhase): with RestartPolicy Never, terminal
// container states surface as pod phases, so the phase alone carries the
// outcome (the failure text is pod.Status.Message, read by Poll separately).
func TestMapPodOutcome(t *testing.T) {
	cases := []struct {
		name  string
		phase corev1.PodPhase
		want  Outcome
	}{
		{"succeeded", corev1.PodSucceeded, OutcomeSucceeded},
		{"failed", corev1.PodFailed, OutcomeFailed},
		{"pending", corev1.PodPending, OutcomeRunning},
		{"running", corev1.PodRunning, OutcomeRunning},
		{"unknown", corev1.PodUnknown, OutcomeRunning},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := mapPodOutcome(tc.phase)
			if got != tc.want {
				t.Errorf("mapPodOutcome(phase %q) = %d, want %d", tc.phase, got, tc.want)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Start / Poll orchestration (fake clientset + fake run store)
// ---------------------------------------------------------------------------

// TestK8sRunnerStart pins what Start must do against a real (fake) API:
// get-or-create the namespace, ensure the NetworkPolicy, create the
// deterministically named pod carrying a valid run-scoped GSA token, and
// record the coordinates on the run row. Re-Starting the same run is
// idempotent: still one namespace, one policy, one pod.
func TestK8sRunnerStart(t *testing.T) {
	ctx := context.Background()
	client := fake.NewSimpleClientset()
	store := newFakeRunStore("acme")
	gsa := auth.NewGSAMinter(k8sTestSecret)
	r := NewK8s(client, gsa, store, k8sTestCfg())

	deadline := time.Now().Add(30 * time.Minute)
	req := Request{
		RunID:     "run_start_1",
		SeedID:    "seed_1",
		ProjectID: "proj_1",
		Stage:     models.StageExecute,
		Attempt:   1,
		SeedTitle: "T",
		Deadline:  deadline,
	}
	const ns = "pacwai-acme"
	// The pod name is deterministic from the runID: "_" → "-".
	wantPod := strings.ReplaceAll(req.RunID, "_", "-")

	check := func(label string) {
		t.Helper()

		nss, err := client.CoreV1().Namespaces().List(ctx, metav1.ListOptions{})
		if err != nil {
			t.Fatalf("%s: list namespaces: %v", label, err)
		}
		if n := countString(namespaceNames(nss.Items), ns); n != 1 {
			t.Errorf("%s: %d namespaces named %q, want exactly 1", label, n, ns)
		}

		nps, err := client.NetworkingV1().NetworkPolicies(ns).List(ctx, metav1.ListOptions{})
		if err != nil {
			t.Fatalf("%s: list networkpolicies: %v", label, err)
		}
		if len(nps.Items) != 1 {
			t.Errorf("%s: %d NetworkPolicies in %q, want exactly 1", label, len(nps.Items), ns)
		}

		pods, err := client.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{})
		if err != nil {
			t.Fatalf("%s: list pods: %v", label, err)
		}
		if len(pods.Items) != 1 {
			t.Fatalf("%s: %d pods in %q, want exactly 1 (the deterministically named one)", label, len(pods.Items), ns)
		}
		pod := pods.Items[0]
		if pod.Name != wantPod {
			t.Errorf("%s: pod name = %q, want sanitize(%q) = %q", label, pod.Name, req.RunID, wantPod)
		}

		call, ok := store.lastSetPod()
		if !ok {
			t.Fatalf("%s: SetRunPod was never called", label)
		}
		if call.runID != req.RunID || call.namespace != ns || call.pod != wantPod {
			t.Errorf("%s: SetRunPod(%q, %q, %q), want (%q, %q, %q)",
				label, call.runID, call.namespace, call.pod, req.RunID, ns, wantPod)
		}

		// The agent pod holds exactly one credential: a run-scoped GSA that
		// outlives the run by the 5m reporting margin (design §6).
		agent := containerByName(t, pod.Spec.Containers, "agent")
		tok, ok := envValue(agent, "PACWAI_GSA_TOKEN")
		if !ok || tok == "" {
			t.Fatalf("%s: agent container carries no PACWAI_GSA_TOKEN", label)
		}
		claims, err := gsa.Parse(tok)
		if err != nil {
			t.Fatalf("%s: PACWAI_GSA_TOKEN is not a valid GSA: %v", label, err)
		}
		if claims.RunID != req.RunID {
			t.Errorf("%s: GSA run_id = %q, want %q", label, claims.RunID, req.RunID)
		}
		if claims.SeedID != req.SeedID {
			t.Errorf("%s: GSA seed_id = %q, want %q", label, claims.SeedID, req.SeedID)
		}
		if claims.ProjectID != req.ProjectID {
			t.Errorf("%s: GSA project_id = %q, want %q", label, claims.ProjectID, req.ProjectID)
		}
		if claims.Stage != req.Stage {
			t.Errorf("%s: GSA stage = %q, want %q", label, claims.Stage, req.Stage)
		}
		if claims.ExpiresAt == nil {
			t.Fatalf("%s: GSA carries no expiry (a GSA must be ephemeral)", label)
		}
		// exp has one-second granularity in JWT, hence the tolerance.
		wantExp := deadline.Add(5 * time.Minute)
		if drift := claims.ExpiresAt.Time.Sub(wantExp); drift > 10*time.Second || drift < -10*time.Second {
			t.Errorf("%s: GSA expires at %s, want deadline+5m = %s (±10s)",
				label, claims.ExpiresAt.Time.Format(time.RFC3339), wantExp.Format(time.RFC3339))
		}
	}

	if err := r.Start(ctx, req); err != nil {
		t.Fatalf("Start = %v, want nil", err)
	}
	check("first Start")

	// Re-Start: the engine retries a stage and re-Start is last-write (like
	// Mock), so nothing may be duplicated.
	if err := r.Start(ctx, req); err != nil {
		t.Fatalf("Start (re-Start) = %v, want nil", err)
	}
	check("re-Start")
}

func namespaceNames(ns []corev1.Namespace) []string {
	names := make([]string, 0, len(ns))
	for _, n := range ns {
		names = append(names, n.Name)
	}
	return names
}

// TestK8sRunnerStartForeignNamespace pins the namespace ownership check: a
// pre-existing namespace with a colliding name that pacwai did NOT create
// (no app=pacwai label) is never adopted — Start fails loudly instead of
// running pods inside someone else's isolation boundary (shared-cluster
// prefix misconfiguration).
func TestK8sRunnerStartForeignNamespace(t *testing.T) {
	ctx := context.Background()
	client := fake.NewSimpleClientset(&corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: "pacwai-acme"}, // foreign: no labels
	})
	store := newFakeRunStore("acme")
	r := NewK8s(client, auth.NewGSAMinter(k8sTestSecret), store, k8sTestCfg())
	req := Request{
		RunID:     "run_foreign_1",
		SeedID:    "seed_1",
		ProjectID: "proj_1",
		Stage:     models.StageExecute,
		Deadline:  time.Now().Add(30 * time.Minute),
	}
	err := r.Start(ctx, req)
	if err == nil {
		t.Fatal("Start into a foreign namespace = nil, want an error (ownership label check)")
	}
	if _, _, gerr := store.GetRunPod(ctx, req.RunID); gerr == nil {
		t.Error("SetRunPod recorded coordinates despite the foreign namespace")
	}
}

// TestK8sRunnerPoll pins the Poll contract: the coordinates come from the run
// row (GetRunPod), the outcome from the pod's phase, and a Succeeded pod
// yields the artifact the pod reported (GetRunOutput). A pod that is gone
// (GC'd) is a failure — the pod is the source of truth. The error return on
// the Failed paths is deliberately not pinned (the engine treats poll errors
// as transient).
func TestK8sRunnerPoll(t *testing.T) {
	const (
		runID = "run_poll_1"
		ns    = "pacwai-acme"
		pod   = "run-poll-1"
	)
	artifact := map[string]any{"summary": "stage done"}

	cases := []struct {
		name    string
		phase   corev1.PodPhase
		seedPod bool
		want    Outcome
	}{
		{"succeeded", corev1.PodSucceeded, true, OutcomeSucceeded},
		{"failed", corev1.PodFailed, true, OutcomeFailed},
		{"running", corev1.PodRunning, true, OutcomeRunning},
		{"pending", corev1.PodPending, true, OutcomeRunning},
		{"pod missing (GC'd)", corev1.PodSucceeded, false, OutcomeFailed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			client := fake.NewSimpleClientset()
			if tc.seedPod {
				client = fake.NewSimpleClientset(k8sTestPod(ns, pod, tc.phase))
			}
			store := newFakeRunStore("acme")
			if err := store.SetRunPod(ctx, runID, ns, pod); err != nil {
				t.Fatalf("seeding the run row: %v", err)
			}
			store.setOutput(runID, artifact)

			r := NewK8s(client, auth.NewGSAMinter(k8sTestSecret), store, k8sTestCfg())
			outcome, out, err := r.Poll(ctx, runID)
			if outcome != tc.want {
				t.Errorf("Poll(%s) outcome = %d, want %d", runID, outcome, tc.want)
			}
			if tc.want == OutcomeSucceeded {
				if err != nil {
					t.Errorf("Poll(%s) = %v, want a nil error on success", runID, err)
				}
				if !reflect.DeepEqual(out, artifact) {
					t.Errorf("Poll(%s) artifact = %v, want the reported %v", runID, out, artifact)
				}
			}
		})
	}

	// A Succeeded pod that never reported: run.output is NULL → Poll passes
	// the nil artifact through; the engine's validateArtifact is what fails
	// such a run (fail-closed — the comments lean on this chain, pin it).
	t.Run("succeeded without a reported artifact", func(t *testing.T) {
		ctx := context.Background()
		client := fake.NewSimpleClientset(k8sTestPod(ns, pod, corev1.PodSucceeded))
		store := newFakeRunStore("acme")
		if err := store.SetRunPod(ctx, runID, ns, pod); err != nil {
			t.Fatalf("seeding the run row: %v", err)
		}
		r := NewK8s(client, auth.NewGSAMinter(k8sTestSecret), store, k8sTestCfg())
		outcome, out, err := r.Poll(ctx, runID)
		if outcome != OutcomeSucceeded || out != nil || err != nil {
			t.Errorf("Poll = (%v, %v, %v), want (OutcomeSucceeded, nil, nil)", outcome, out, err)
		}
	})

	// A run row without pod coordinates (Start failed before SetRunPod):
	// transient — the engine re-polls next tick, the deadline sweep is the net.
	t.Run("run row has no pod coordinates", func(t *testing.T) {
		ctx := context.Background()
		client := fake.NewSimpleClientset()
		store := newFakeRunStore("acme") // never SetRunPod'd
		r := NewK8s(client, auth.NewGSAMinter(k8sTestSecret), store, k8sTestCfg())
		outcome, out, err := r.Poll(ctx, runID)
		if outcome != OutcomeRunning || out != nil || err == nil {
			t.Errorf("Poll = (%v, %v, %v), want (OutcomeRunning, nil, error)", outcome, out, err)
		}
	})
}

// TestK8sRunnerRestartSafe pins the restart-safety contract: after a control-
// plane restart, a brand-new runner over the SAME clientset and run store —
// one that never saw the Start — still resolves the run from the run row.
// Nothing but the cluster and the run row may carry the state.
func TestK8sRunnerRestartSafe(t *testing.T) {
	ctx := context.Background()
	client := fake.NewSimpleClientset()
	store := newFakeRunStore("acme")
	gsa := auth.NewGSAMinter(k8sTestSecret)
	cfg := k8sTestCfg()

	req := Request{
		RunID:     "run_restart_1",
		SeedID:    "seed_1",
		ProjectID: "proj_1",
		Stage:     models.StagePlan,
		Attempt:   1,
		SeedTitle: "T",
		Deadline:  time.Now().Add(30 * time.Minute),
	}
	before := NewK8s(client, gsa, store, cfg)
	if err := before.Start(ctx, req); err != nil {
		t.Fatalf("Start (before restart) = %v, want nil", err)
	}

	// The coordinates were persisted on the run row ...
	ns, podName, err := store.GetRunPod(ctx, req.RunID)
	if err != nil {
		t.Fatalf("GetRunPod after Start = %v, want the coordinates Start recorded", err)
	}
	if ns == "" || podName == "" {
		t.Fatalf("GetRunPod = (%q, %q), want non-empty coordinates", ns, podName)
	}

	// ... and the pod reached Succeeded, reporting its artifact (what the GSA
	// endpoints write and GetRunOutput reads back). The pre-restart pod is
	// replaced by a terminal one: the runner must not care which pod object
	// it finds, only where the run row points.
	artifact := map[string]any{"plan_md": "## Plan"}
	store.setOutput(req.RunID, artifact)
	if err := client.CoreV1().Pods(ns).Delete(ctx, podName, metav1.DeleteOptions{}); err != nil {
		t.Fatalf("deleting the pre-restart pod: %v", err)
	}
	if _, err := client.CoreV1().Pods(ns).Create(ctx, k8sTestPod(ns, podName, corev1.PodSucceeded), metav1.CreateOptions{}); err != nil {
		t.Fatalf("re-creating the pod as Succeeded: %v", err)
	}

	after := NewK8s(client, gsa, store, cfg)
	outcome, out, err := after.Poll(ctx, req.RunID)
	if err != nil {
		t.Fatalf("Poll after restart = %v, want a nil error", err)
	}
	if outcome != OutcomeSucceeded {
		t.Errorf("Poll after restart = %d, want OutcomeSucceeded (state must live in the run row, not the runner)", outcome)
	}
	if !reflect.DeepEqual(out, artifact) {
		t.Errorf("artifact after restart = %v, want %v", out, artifact)
	}
}
