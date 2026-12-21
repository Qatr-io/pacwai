// The S5-c K8s runner: one namespace + NetworkPolicy + pod per run, driven
// entirely by the run row and the cluster — the runner holds NO mutable
// per-run state, so a control-plane restart loses nothing: Start re-derives
// every coordinate from (RunID → workspace slug → namespace) and Poll reads
// the pod back through the coordinates SetRunPod persisted. That is also
// what makes re-Start safe (last-write-wins, like Mock): the deterministic
// names collapse duplicates instead of leaking pods.
//
// Deferred by design: pod reaping for runs the deadline sweep already
// resolved (the sweep is the safety net; GC lags are observable, not
// silent), the real prepare/agent images and context staging (clone → S7 —
// the initContainer here only proves the volume wiring), and per-workspace
// resource quotas.
package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/Qatr-io/pacwai/internal/auth"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes"
)

// appLabelValue marks the objects pacwai owns (namespaces, the egress
// policy) — the ownership check on namespace adoption keys off it.
const appLabelValue = "pacwai"

// K8sConfig is the runner's static configuration (from PACWAI_K8S_* env;
// see internal/config). Everything here is process-wide — per-run state
// lives in the run row and the cluster, never here.
type K8sConfig struct {
	// NamespacePrefix names the per-workspace namespaces
	// ("pacwai" → "pacwai-{workspace-slug}").
	NamespacePrefix string
	// PrepareImage is the initContainer image staging the run context
	// (the real staging image is S5-c3; the wiring is pinned here).
	PrepareImage string
	// AgentImage is the agent container image (sandboxed, holds only the
	// run-scoped GSA token — design §6).
	AgentImage string
	// EgressCIDRs are the egress allowances the per-namespace
	// NetworkPolicy grants beyond DNS (port 53). Each CIDR is allowed on
	// ALL ports (the API URL's port is not parsed). The control plane
	// MUST be reachable from the pods for the report path: include the
	// CIDR serving PACWAI_API_URL — typically the cluster Service CIDR
	// for an in-cluster URL.
	EgressCIDRs []string
	// APIURL is the base URL the agent pod calls back to with its GSA.
	APIURL string
	// StubEmitSecret turns on the stub agent image's secret-emitting mode
	// (the agent container gets PACWAI_STUB_EMIT_SECRET=true): the stub
	// then reports a diff carrying a fake AWS key, which the server-side
	// secret-scan (S5-c2) must reject — the end-to-end verification of
	// that scan on kind. STUB-ONLY testing knob: it dies with the stub
	// image when the real agent lands (S7).
	StubEmitSecret bool
}

// RunStore is the run-row view the runner needs (domain.Service
// implements it; main.go injects the service). Keeping it a small
// interface — rather than the whole domain surface — pins the runner to
// exactly the persistence contract it observes from the outside.
type RunStore interface {
	// GetRunWorkspaceSlug resolves the run's workspace slug (run → seed
	// → project → workspace): the namespace naming input.
	GetRunWorkspaceSlug(ctx context.Context, runID string) (string, error)
	// SetRunPod records the pod coordinates on the run row (the restart
	// contract: everything Poll needs is persisted here).
	SetRunPod(ctx context.Context, runID, namespace, pod string) error
	// GetRunPod reads the coordinates back.
	GetRunPod(ctx context.Context, runID string) (namespace, pod string, err error)
	// GetRunOutput reads the artifact the pod reported (run.output,
	// written via the GSA report path). NULL yields (nil, nil).
	GetRunOutput(ctx context.Context, runID string) (map[string]any, error)
}

// K8sRunner executes stage runs as pods in a Kubernetes cluster. It is
// stateless between calls (see the package comment): Start and Poll read
// everything from the RunStore and the clientset, so concurrent use and
// restarts are both safe.
type K8sRunner struct {
	client kubernetes.Interface
	gsa    *auth.GSAMinter
	store  RunStore
	cfg    K8sConfig
}

// NewK8s builds the K8s runner. store is typically *domain.Service
// (main.go injects it); cfg comes from PACWAI_K8S_* configuration.
func NewK8s(client kubernetes.Interface, gsa *auth.GSAMinter, store RunStore, cfg K8sConfig) *K8sRunner {
	return &K8sRunner{client: client, gsa: gsa, store: store, cfg: cfg}
}

// gsaReportingMargin is how long the run-scoped GSA outlives the run
// deadline: the agent's final artifact report (and post-stop diagnostics)
// must still be accepted after the deadline sweep resolves the run
// (design §6: the token must outlive the run — by this margin, no longer).
const gsaReportingMargin = 5 * time.Minute

// namespaceFor derives the deterministic per-workspace namespace
// "<prefix>-<slug>" (design §6), making the slug a valid DNS-1123 label:
// lowercased, every character outside [a-z0-9-] replaced by '-', runs of
// '-' collapsed, leading/trailing '-' stripped. A slug that sanitizes to
// nothing is an error, not a silently invalid namespace. When
// "<prefix>-<slug>" would exceed the 63-character limit, the slug is
// truncated and suffixed with the first 4 hex digits of sha256 over the
// sanitized (pre-truncation) slug — deterministic, collision-resistant for
// the truncation width, and still ending alphanumeric (hex).
func namespaceFor(prefix, workspaceSlug string) (string, error) {
	slug := sanitizeSlug(workspaceSlug)
	if slug == "" {
		return "", fmt.Errorf("k8s runner: workspace slug %q sanitizes to an empty namespace name", workspaceSlug)
	}
	full := prefix + "-" + slug
	if len(full) <= 63 {
		return full, nil
	}
	// Budget for the truncated slug: 63 total, minus prefix, the joining
	// '-', the hash's joining '-' and 4 hex digits.
	budget := 63 - len(prefix) - 1 - 1 - 4
	if budget <= 0 {
		return "", fmt.Errorf("k8s runner: namespace prefix %q leaves no room for a slug (63-char limit)", prefix)
	}
	// The slug never starts with '-' (sanitizeSlug trims), so the cut can
	// only end on one — trim it back so the label stays DNS-1123 valid.
	trunc := strings.Trim(slug[:budget], "-")
	sum := sha256.Sum256([]byte(slug))
	return prefix + "-" + trunc + "-" + hex.EncodeToString(sum[:])[:4], nil
}

// nonSlugRE matches a run of characters that may not appear in a DNS-1123
// label; sanitizeSlug replaces each run with a single '-' (house pattern:
// regexp sanitization, cf. org's slugRE).
var nonSlugRE = regexp.MustCompile("[^a-z0-9]+")

// sanitizeSlug applies the DNS-1123 label sanitization documented on
// namespaceFor (empty in, empty out — the caller decides whether that is
// an error). The trailing-dash trim is load-bearing: the app's workspace
// slug rule permits a trailing '-', which would otherwise compose into an
// invalid namespace that fails only at apply time on a real cluster.
// Sanitization is deliberately NOT injective over DB-legal slugs ("ab" and
// "ab-" both sanitize to "ab"); the one-namespace-per-workspace invariant
// for colliding slugs is a documented pre-S7 follow-up (m2-plan backlog).
func sanitizeSlug(slug string) string {
	return strings.Trim(nonSlugRE.ReplaceAllString(strings.ToLower(slug), "-"), "-")
}

// egressRules builds the DNS + configured-CIDR egress rules shared by the
// run policy and the session-only additive policy. Each configured CIDR is
// allowed on all ports; DNS remains UDP/TCP port 53.
func egressRules(egressCIDRs []string) []networkingv1.NetworkPolicyEgressRule {
	udp := corev1.ProtocolUDP
	tcp := corev1.ProtocolTCP
	dnsPort := intstr.FromInt32(53)
	rules := []networkingv1.NetworkPolicyEgressRule{{
		To: []networkingv1.NetworkPolicyPeer{{IPBlock: &networkingv1.IPBlock{CIDR: "0.0.0.0/0"}}},
		Ports: []networkingv1.NetworkPolicyPort{
			{Protocol: &udp, Port: &dnsPort},
			{Protocol: &tcp, Port: &dnsPort},
		},
	}}
	for _, cidr := range egressCIDRs {
		rules = append(rules, networkingv1.NetworkPolicyEgressRule{
			To: []networkingv1.NetworkPolicyPeer{{IPBlock: &networkingv1.IPBlock{CIDR: cidr}}},
		})
	}
	return rules
}

// buildNetworkPolicy builds the per-namespace run policy: ingress is
// deny-all (no allowances at all — the pod initiates, nothing reaches in),
// egress explicitly allows DNS plus the configured CIDRs. PolicyTypes must
// list Ingress and Egress for real clusters to enforce anything at all.
func buildNetworkPolicy(ns string, egressCIDRs []string) *networkingv1.NetworkPolicy {
	return &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pacwai-egress",
			Namespace: ns,
			Labels:    map[string]string{"app": appLabelValue},
		},
		Spec: networkingv1.NetworkPolicySpec{
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
			Ingress:     []networkingv1.NetworkPolicyIngressRule{}, // deny-all
			Egress:      egressRules(egressCIDRs),
		},
	}
}

// buildSessionNetworkPolicy is additive to the namespace run policy. It
// selects only interactive session pods and changes EGRESS only; ingress stays
// deny-all here — buildSessionIngressNetworkPolicy owns that boundary (B2).
func buildSessionNetworkPolicy(ns string, egressCIDRs []string) *networkingv1.NetworkPolicy {
	return &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pacwai-session-egress",
			Namespace: ns,
			Labels:    map[string]string{"app": appLabelValue},
		},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{"app": "pacwai-session"}},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
			Egress:      egressRules(egressCIDRs),
		},
	}
}

// buildSessionIngressNetworkPolicy builds the session pods' INGRESS boundary —
// the third per-namespace policy (spec s10a-b2 §3). It is a separate object,
// and ingress-ONLY, because NetworkPolicy is additive: a policy that names its
// peers widens ingress without touching egress, and listing Egress here would
// drag the session pods into this policy's egress set as well, silently
// coupling the two boundaries.
//
// It selects only app=pacwai-session pods and allows exactly ONE TCP port (the
// resolved session port — never "all ports") from exactly the configured peers:
//
//   - the control-plane release, as a single peer carrying BOTH a
//     namespaceSelector (kubernetes.io/metadata.name) and a podSelector (chart
//     name + release instance + component=server). Both halves are required: a
//     bare podSelector means "every pod in this namespace", a bare
//     namespaceSelector means "every pod in that namespace".
//   - each configured CIDR as an IPBlock peer, for an out-of-cluster control
//     plane. Never a blanket 0.0.0.0/0 or ::/0: every host inside an allowed
//     range can reach an IDE that runs --without-connection-token (config.Load
//     rejects those prefixes too).
//
// A nil peer and no CIDRs yields NO ingress rules at all. The policy still
// exists and still selects the session pods — it is the object that records
// "nothing is allowed in" — which is the explicit deny-all an operator who has
// not wired the proxy yet should get. (An ingress rule with an empty `from`
// would mean the opposite: allow every source.)
func buildSessionIngressNetworkPolicy(ns string, port int, peer *SessionIngressPeer, cidrs []string) *networkingv1.NetworkPolicy {
	tcp := corev1.ProtocolTCP
	allowedPort := intstr.FromInt32(int32(resolveSessionPort(port)))

	var from []networkingv1.NetworkPolicyPeer
	if peer != nil {
		from = append(from, networkingv1.NetworkPolicyPeer{
			NamespaceSelector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"kubernetes.io/metadata.name": peer.Namespace},
			},
			PodSelector: &metav1.LabelSelector{
				MatchLabels: map[string]string{
					"app.kubernetes.io/name":      peer.Name,
					"app.kubernetes.io/instance":  peer.Instance,
					"app.kubernetes.io/component": "server",
				},
			},
		})
	}
	for _, cidr := range cidrs {
		from = append(from, networkingv1.NetworkPolicyPeer{
			IPBlock: &networkingv1.IPBlock{CIDR: cidr},
		})
	}

	ingress := []networkingv1.NetworkPolicyIngressRule{}
	if len(from) > 0 {
		// ONE rule carrying every peer and the single port. A rule per peer
		// would repeat the port per peer, and a rule left without `from` would
		// allow every source.
		ingress = append(ingress, networkingv1.NetworkPolicyIngressRule{
			From:  from,
			Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &allowedPort}},
		})
	}
	return &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pacwai-session-ingress",
			Namespace: ns,
			Labels:    map[string]string{"app": appLabelValue},
		},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{"app": "pacwai-session"}},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
			Ingress:     ingress,
		},
	}
}

// contextVolume and contextMount are the shared emptyDir through which the
// prepare initContainer stages the run context for the agent container.
const (
	contextVolume = "context"
	contextMount  = "/context"
)

// buildPod builds the run's pod: a "prepare" initContainer + the sandboxed
// "agent" container holding exactly one credential — the run-scoped GSA
// token — plus the API URL, run id and stage it needs to report (design
// §6). The service-account token is explicitly NOT mounted: an
// auto-mounted SA token would make the one-credential claim false and hand
// the untrusted workload whatever the namespace's default SA happens to be
// bound to. The prepare image is a placeholder proving the shared-volume
// wiring; the real context staging (seed body/spec/stage prompt →
// /context) lands with the git clone (S7) — oversized env values are an
// anti-pattern, the stage travels as one small env the stub keys its
// artifact contract on. Both containers run hardened (non-root nobody, no
// privilege escalation, capabilities dropped, read-only root filesystem;
// the shared emptyDir is group-writable via FSGroup). RestartPolicy Never:
// a failed stage must not silently restart inside the same pod (the engine
// owns retries, with a fresh run row).
func buildPod(req Request, ns, podName, gsaToken string, cfg K8sConfig) *corev1.Pod {
	mounts := []corev1.VolumeMount{{Name: contextVolume, MountPath: contextMount}}
	noAutomount := false
	nonRoot := true
	runAs := int64(65534) // nobody (alpine) — the stub images run as it
	allowEscalation := false
	readOnlyRoot := true
	dropAll := corev1.Capability("ALL")
	containerSC := &corev1.SecurityContext{
		AllowPrivilegeEscalation: &allowEscalation,
		ReadOnlyRootFilesystem:   &readOnlyRoot,
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{dropAll}},
	}
	agentEnv := []corev1.EnvVar{
		{Name: "PACWAI_GSA_TOKEN", Value: gsaToken},
		{Name: "PACWAI_API_URL", Value: cfg.APIURL},
		{Name: "PACWAI_RUN_ID", Value: req.RunID},
		{Name: "PACWAI_STAGE", Value: string(req.Stage)},
	}
	if cfg.StubEmitSecret {
		// Stub-only E2E knob (see K8sConfig.StubEmitSecret): absent
		// unless explicitly on — the secret-emitting stub must never be
		// the default behavior.
		agentEnv = append(agentEnv, corev1.EnvVar{Name: "PACWAI_STUB_EMIT_SECRET", Value: "true"})
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      podName,
			Namespace: ns,
			Labels: map[string]string{
				"app":    "pacwai-run",
				"run-id": podName,
			},
		},
		Spec: corev1.PodSpec{
			RestartPolicy:                corev1.RestartPolicyNever,
			AutomountServiceAccountToken: &noAutomount,
			SecurityContext: &corev1.PodSecurityContext{
				RunAsNonRoot: &nonRoot,
				RunAsUser:    &runAs,
				RunAsGroup:   &runAs,
				FSGroup:      &runAs,
			},
			InitContainers: []corev1.Container{{
				Name:            "prepare",
				Image:           cfg.PrepareImage,
				Command:         []string{"sh", "-c", "exit 0"},
				VolumeMounts:    mounts,
				SecurityContext: containerSC,
			}},
			Containers: []corev1.Container{{
				Name:            "agent",
				Image:           cfg.AgentImage,
				Env:             agentEnv,
				VolumeMounts:    mounts,
				SecurityContext: containerSC,
			}},
			Volumes: []corev1.Volume{{
				Name:         contextVolume,
				VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
			}},
		},
	}
}

// mapPodOutcome maps a pod's phase to the run Outcome: Succeeded/Failed are
// terminal; Pending/Running/Unknown are "still in flight" (the engine keeps
// polling; the deadline sweep is the net for Unknown). Terminal container
// states surface as pod phases — with RestartPolicy Never a failed init or
// agent container fails the pod — so the phase alone carries the outcome
// (the failure TEXT lives in pod.Status.Message, read separately by Poll).
func mapPodOutcome(phase corev1.PodPhase) Outcome {
	switch phase {
	case corev1.PodSucceeded:
		return OutcomeSucceeded
	case corev1.PodFailed:
		return OutcomeFailed
	default:
		return OutcomeRunning
	}
}

// Start implements Runner: resolve the workspace, get-or-create the
// namespace and its NetworkPolicy, mint the run-scoped GSA, and
// last-write the deterministically named pod, then record the coordinates
// on the run row. Any error fails the attempt (the engine handles retries).
func (r *K8sRunner) Start(ctx context.Context, req Request) error {
	slug, err := r.store.GetRunWorkspaceSlug(ctx, req.RunID)
	if err != nil {
		return fmt.Errorf("k8s runner: resolve workspace for run %q: %w", req.RunID, err)
	}
	ns, err := namespaceFor(r.cfg.NamespacePrefix, slug)
	if err != nil {
		return fmt.Errorf("k8s runner: run %q: %w", req.RunID, err)
	}
	if err := ensureNamespace(ctx, r.client, ns); err != nil {
		return err
	}
	if err := ensureNetworkPolicy(ctx, r.client, ns, r.cfg.EgressCIDRs); err != nil {
		return err
	}
	// TTL = deadline − now + reporting margin, deliberately NOT clamped:
	// a zero/past deadline yields an immediately-expired token (fail-
	// closed — the agent cannot report, and the deadline sweep terminates
	// the run anyway) rather than a token outliving the run it was scoped
	// to (design §6).
	ttl := req.Deadline.Sub(time.Now()) + gsaReportingMargin
	token, err := r.gsa.Mint(req.RunID, req.SeedID, req.ProjectID, req.Stage, ttl)
	if err != nil {
		return fmt.Errorf("k8s runner: mint GSA for run %q: %w", req.RunID, err)
	}
	podName := strings.ReplaceAll(req.RunID, "_", "-")
	pod := buildPod(req, ns, podName, token, r.cfg)
	// Last-write idempotency (like Mock's re-Start-overwrites): delete
	// then create leaves exactly ONE pod and refreshes the GSA token. The
	// zero grace period matters on a real cluster — the default 30s grace
	// would have the old pod Terminating (and Create rejected with
	// AlreadyExists) when the replacement is submitted.
	if err := deletePod(ctx, r.client, ns, podName); err != nil {
		return err
	}
	if _, err := r.client.CoreV1().Pods(ns).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		return fmt.Errorf("k8s runner: create pod %q in %q: %w", podName, ns, err)
	}
	if err := r.store.SetRunPod(ctx, req.RunID, ns, podName); err != nil {
		return fmt.Errorf("k8s runner: record pod %q for run %q: %w", podName, req.RunID, err)
	}
	return nil
}

// deletePod removes a pod, tolerating NotFound (the common case: first
// Start, or a pod the GC already reaped). Package-level so the session
// runner (session.go) shares it.
func deletePod(ctx context.Context, client kubernetes.Interface, ns, podName string) error {
	var grace int64 // delete immediately; see Start
	err := client.CoreV1().Pods(ns).Delete(ctx, podName, metav1.DeleteOptions{GracePeriodSeconds: &grace})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("k8s runner: delete pod %q in %q: %w", podName, ns, err)
	}
	return nil
}

// ensureNamespace gets-or-creates the run namespace. A pre-existing
// namespace is adopted ONLY when pacwai created it (ownership label) — a
// prefix colliding with an unrelated namespace on a shared cluster must
// fail loudly, not run pods inside someone else's isolation boundary.
// AlreadyExists on create is a benign race (two replicas starting the same
// workspace) and is treated as success. Package-level so the session runner
// (session.go) shares it.
func ensureNamespace(ctx context.Context, client kubernetes.Interface, ns string) error {
	existing, err := client.CoreV1().Namespaces().Get(ctx, ns, metav1.GetOptions{})
	if err == nil {
		if existing.Labels["app"] != appLabelValue {
			return fmt.Errorf("k8s runner: namespace %q exists but is not managed by pacwai (label app=%s missing) — check PACWAI_K8S_NAMESPACE_PREFIX", ns, appLabelValue)
		}
		return nil
	}
	if !apierrors.IsNotFound(err) {
		return fmt.Errorf("k8s runner: get namespace %q: %w", ns, err)
	}
	_, err = client.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   ns,
			Labels: map[string]string{"app": appLabelValue},
		},
	}, metav1.CreateOptions{})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("k8s runner: create namespace %q: %w", ns, err)
	}
	return nil
}

// ensureNetworkPolicy creates the namespace's egress policy, tolerating
// AlreadyExists (a second replica, or a re-Start). Drift (e.g. changed
// EgressCIDRs) is NOT reconciled — recreating means deleting the namespace;
// documented deferral (the policy is created once per namespace).
// Package-level so the session runner (session.go) shares it.
func ensureNetworkPolicy(ctx context.Context, client kubernetes.Interface, ns string, egressCIDRs []string) error {
	_, err := client.NetworkingV1().NetworkPolicies(ns).Create(
		ctx, buildNetworkPolicy(ns, egressCIDRs), metav1.CreateOptions{})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("k8s runner: create network policy in %q: %w", ns, err)
	}
	return nil
}

// ensureSessionNetworkPolicy creates or reconciles the additive session-only
// egress policy. Unlike the run policy's create-once contract, session config
// may change between starts; updating the existing object makes a pre-existing
// workspace namespace pick up the new destinations without deleting pods.
func ensureSessionNetworkPolicy(ctx context.Context, client kubernetes.Interface, ns string, egressCIDRs []string) error {
	desired := buildSessionNetworkPolicy(ns, egressCIDRs)
	policies := client.NetworkingV1().NetworkPolicies(ns)
	existing, err := policies.Get(ctx, desired.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		if _, err := policies.Create(ctx, desired, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("k8s session runner: create session network policy in %q: %w", ns, err)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("k8s session runner: get session network policy in %q: %w", ns, err)
	}
	existing.Labels = desired.Labels
	existing.Spec = desired.Spec
	if _, err := policies.Update(ctx, existing, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("k8s session runner: reconcile session network policy in %q: %w", ns, err)
	}
	return nil
}

// ensureSessionIngressNetworkPolicy creates or reconciles the session pods'
// INGRESS policy (spec s10a-b2 §3), under the same contract as
// ensureSessionNetworkPolicy: session configuration may change between starts,
// so the stored object is updated to describe the CURRENT configuration rather
// than created once.
//
// Reconciling (rather than create-once) is what makes configuration removal
// effective: an operator who takes the peer/CIDR settings away must not leave
// the previous allowance behind, and the updated object becomes an
// ingress-only deny-all — session pods stop being reachable until
// configuration says otherwise.
func ensureSessionIngressNetworkPolicy(ctx context.Context, client kubernetes.Interface, ns string, port int, peer *SessionIngressPeer, cidrs []string) error {
	desired := buildSessionIngressNetworkPolicy(ns, port, peer, cidrs)
	policies := client.NetworkingV1().NetworkPolicies(ns)
	existing, err := policies.Get(ctx, desired.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		if _, err := policies.Create(ctx, desired, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("k8s session runner: create session ingress network policy in %q: %w", ns, err)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("k8s session runner: get session ingress network policy in %q: %w", ns, err)
	}
	existing.Labels = desired.Labels
	existing.Spec = desired.Spec
	if _, err := policies.Update(ctx, existing, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("k8s session runner: reconcile session ingress network policy in %q: %w", ns, err)
	}
	return nil
}

// Poll implements Runner, aligned with the engine's drive loop: Succeeded
// is consumed only with a nil error (a failed artifact read must retry,
// not succeed empty), Failed consumes any error (nil → the engine
// synthesizes "runner reported failure"), everything else means "next
// tick". The pod is the source of truth: one that vanished before
// reporting (deleted/GC'd) is a failure, not "still running" — the error
// text lands in run_event via the engine's applyRunResult.
func (r *K8sRunner) Poll(ctx context.Context, runID string) (Outcome, map[string]any, error) {
	ns, podName, err := r.store.GetRunPod(ctx, runID)
	if err != nil {
		// Transient (run row not yet written, DB hiccup): the engine
		// re-polls next tick; the deadline sweep is the safety net.
		return OutcomeRunning, nil, fmt.Errorf("k8s runner: resolve pod for run %q: %w", runID, err)
	}
	pod, err := r.client.CoreV1().Pods(ns).Get(ctx, podName, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return OutcomeFailed, nil, fmt.Errorf("k8s runner: pod %q not found in namespace %q (deleted or gc'd)", podName, ns)
		}
		return OutcomeRunning, nil, fmt.Errorf("k8s runner: get pod %q in %q: %w", podName, ns, err)
	}
	switch mapPodOutcome(pod.Status.Phase) {
	case OutcomeSucceeded:
		out, oerr := r.store.GetRunOutput(ctx, runID)
		if oerr != nil {
			// Transient DB read: the pod stays Succeeded, so retry next
			// tick rather than failing a finished run.
			return OutcomeRunning, nil, fmt.Errorf("k8s runner: read artifact for run %q: %w", runID, oerr)
		}
		// out may be nil: the pod succeeded without reporting an
		// artifact — the engine's validateArtifact then fails the run
		// (fail-closed), which is the designed outcome.
		return OutcomeSucceeded, out, nil
	case OutcomeFailed:
		if msg := strings.TrimSpace(pod.Status.Message); msg != "" {
			return OutcomeFailed, nil, fmt.Errorf("k8s runner: pod %q failed: %s", podName, msg)
		}
		return OutcomeFailed, nil, nil
	default:
		return OutcomeRunning, nil, nil
	}
}
