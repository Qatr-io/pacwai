// The S11a-ii session runner: one workspace pod per interactive agent
// session. Where the stage Runner is PULL-style (the engine hands it a runID
// and it re-derives everything from the run row), the SessionRunner is
// PUSH-style — the domain owns the session row, gathers and decrypts what
// the pod needs (the user's git/provider PATs, the workspace slug, the ref)
// and hands the runner a fully resolved SessionRequest. The runner creates
// the pod and returns its coordinates; the domain persists them.
//
// The pod is the user's long-lived workspace (openvscode-server in S10, the
// OpenCode TUI over a PTY), NOT a short-lived stage run: RestartPolicy
// Always (a crashed container restarts, unlike a run's Never), one writable
// emptyDir at /workspace where the repo will be cloned (S7/S10a), and the
// user's own credentials injected — the interactive session is the user's
// work, so it runs AS the user's credentials (the mirror of the zero-
// credential stage runs, design m2-plan S10).
//
// The real session image (deploy/images/pacwai-session-real) keeps all mutable
// VS Code/OpenCode state under /workspace through its entrypoint; the stub
// remains the default for lifecycle tests until that image is selected by
// configuration. Deferred by design: the NetworkPolicy ingress rule the S10a
// proxy needs to reach the IDE (the shared per-namespace policy has ingress
// deny-all, while egress is limited to DNS + configured CIDRs), and
// Secret-resource injection of the PATs (env vars for now — a documented
// hardening follow-up, see StartSession).
package runner

import (
	"context"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// SessionRequest is everything the session runner needs to launch one
// interactive session's workspace pod. The domain resolves and decrypts it
// all before the call (the runner never touches the database).
type SessionRequest struct {
	// SessionID is the ses_ row id — the pod-naming and label input.
	SessionID string
	// WorkspaceSlug names the per-workspace namespace (same "<prefix>-<slug>"
	// derivation as stage runs, so a session and a run of one workspace share
	// a namespace and its egress policy).
	WorkspaceSlug string
	// GitToken is the user's decrypted git PAT, injected so the session can
	// clone/push as the user. Empty when the user stored no git credential.
	GitToken string
	// ProviderToken is the user's decrypted model-provider PAT, injected so
	// the agent CLI inside the session can call its provider. Empty when the
	// user stored none.
	ProviderToken string
	// Ref is the git ref (branch/tag/commit) the session checks out. The
	// domain validates it (git-ref, not shell) before the call; empty means
	// the repo's default branch.
	Ref string
}

// SessionRunner launches and tears down interactive session pods (see the
// package comment for the push-style contract). Implementations must be safe
// for concurrent use.
type SessionRunner interface {
	// StartSession creates the session's workspace pod and returns its
	// (namespace, pod) coordinates. A non-nil error means the pod could not
	// be started (the domain records status 'error' and surfaces it).
	StartSession(ctx context.Context, req SessionRequest) (namespace, pod string, err error)
	// StopSession deletes the session's workspace pod. Idempotent against a
	// missing pod: the caller asked for a stopped session and gets one.
	StopSession(ctx context.Context, namespace, pod string) error
}

// SessionConfig is the session runner's static configuration (from
// PACWAI_K8S_* env; see internal/config). Process-wide — per-session state
// lives in the agent_session row and the cluster, never here.
type SessionConfig struct {
	// NamespacePrefix names the per-workspace namespaces, shared with the
	// stage runner ("pacwai" → "pacwai-{workspace-slug}").
	NamespacePrefix string
	// SessionImage is the workspace-pod image (openvscode-server + agent
	// CLIs in S10; a stub for S11a-ii wiring). Distinct from the run agent
	// image: a session is long-lived and user-credentialed, a run is not.
	SessionImage string
	// RunEgressCIDRs is the shared run policy's CIDR list. It is created here
	// so session pods inherit the namespace's ingress deny-all; it does not
	// grant session pods the run policy's destinations.
	RunEgressCIDRs []string
	// SessionEgressCIDRs are additional destinations allowed only for pods
	// labelled app=pacwai-session. The additive policy is reconciled on every
	// StartSession so existing namespaces pick up configuration changes.
	SessionEgressCIDRs []string
}

// workspaceVolume and workspaceMount are the session's writable emptyDir —
// where the repo is cloned and the IDE/agent work (S7/S10a).
const (
	workspaceVolume = "workspace"
	workspaceMount  = "/workspace"
)

// K8sSession executes sessions as pods in a Kubernetes cluster, reusing the
// stage runner's namespace / NetworkPolicy / pod-delete primitives (they are
// package-level for exactly this sharing). Stateless between calls: the
// coordinates live in the agent_session row.
type K8sSession struct {
	client kubernetes.Interface
	cfg    SessionConfig
}

// NewK8sSession builds the K8s session runner. cfg comes from PACWAI_K8S_*
// configuration (main.go wires it next to the stage runner).
func NewK8sSession(client kubernetes.Interface, cfg SessionConfig) *K8sSession {
	return &K8sSession{client: client, cfg: cfg}
}

// sessionPodName derives the deterministic pod name from a session id
// ("ses_ab12…" → "ses-ab12"): the same "_"→"-" sanitization the stage runner
// applies to run ids. Session ids are "<prefix>_<12 hex>", so the result is
// a valid DNS-1123 label.
func sessionPodName(sessionID string) string {
	return strings.ReplaceAll(sessionID, "_", "-")
}

// buildSessionPod builds the session's workspace pod: ONE hardened container
// running cfg.SessionImage, the user's decrypted PATs injected as env, a
// writable /workspace emptyDir, and no service-account token. RestartPolicy
// Always (a session is long-lived — a crashed container restarts). The
// hardening mirrors the stage runner's pod (nobody 65534, drop ALL, read-only
// root filesystem; the emptyDir is group-writable via FSGroup) — the session
// is the user's code, but it still must not escape the container.
//
// The real openvscode-server image's entrypoint keeps its data/config dirs
// under this same writable /workspace, so the read-only root filesystem is
// safe for both the stub and the real image.
func buildSessionPod(req SessionRequest, ns, podName string, cfg SessionConfig) *corev1.Pod {
	noAutomount := false
	nonRoot := true
	runAs := int64(65534) // nobody (alpine) — the stub image runs as it
	allowEscalation := false
	readOnlyRoot := true
	dropAll := corev1.Capability("ALL")
	containerSC := &corev1.SecurityContext{
		AllowPrivilegeEscalation: &allowEscalation,
		ReadOnlyRootFilesystem:   &readOnlyRoot,
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{dropAll}},
	}
	env := []corev1.EnvVar{
		{Name: "PACWAI_SESSION_ID", Value: req.SessionID},
		// The user's own credentials — the interactive session runs AS the
		// user (design m2-plan S10). Injected as env vars for S11a-ii; moving
		// them to a Secret resource is a documented hardening follow-up.
		{Name: "PACWAI_GIT_TOKEN", Value: req.GitToken},
		{Name: "PACWAI_PROVIDER_TOKEN", Value: req.ProviderToken},
	}
	if req.Ref != "" {
		env = append(env, corev1.EnvVar{Name: "PACWAI_GIT_REF", Value: req.Ref})
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      podName,
			Namespace: ns,
			Labels: map[string]string{
				"app":        "pacwai-session",
				"session-id": podName,
			},
		},
		Spec: corev1.PodSpec{
			RestartPolicy:                corev1.RestartPolicyAlways,
			AutomountServiceAccountToken: &noAutomount,
			SecurityContext: &corev1.PodSecurityContext{
				RunAsNonRoot: &nonRoot,
				RunAsUser:    &runAs,
				RunAsGroup:   &runAs,
				FSGroup:      &runAs,
			},
			Containers: []corev1.Container{{
				Name:            "session",
				Image:           cfg.SessionImage,
				Env:             env,
				VolumeMounts:    []corev1.VolumeMount{{Name: workspaceVolume, MountPath: workspaceMount}},
				SecurityContext: containerSC,
			}},
			Volumes: []corev1.Volume{{
				Name:         workspaceVolume,
				VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
			}},
		},
	}
}

// StartSession implements SessionRunner: resolve the workspace namespace,
// get-or-create it and its egress policy, then last-write the deterministically
// named pod and return its coordinates. Delete-then-create keeps re-Start
// idempotent (one pod, never a duplicate) even if a previous pod lingered.
func (s *K8sSession) StartSession(ctx context.Context, req SessionRequest) (string, string, error) {
	ns, err := namespaceFor(s.cfg.NamespacePrefix, req.WorkspaceSlug)
	if err != nil {
		return "", "", fmt.Errorf("k8s session runner: %w", err)
	}
	if err := ensureNamespace(ctx, s.client, ns); err != nil {
		return "", "", err
	}
	if err := ensureNetworkPolicy(ctx, s.client, ns, s.cfg.RunEgressCIDRs); err != nil {
		return "", "", err
	}
	if err := ensureSessionNetworkPolicy(ctx, s.client, ns, s.cfg.SessionEgressCIDRs); err != nil {
		return "", "", err
	}
	podName := sessionPodName(req.SessionID)
	pod := buildSessionPod(req, ns, podName, s.cfg)
	if err := deletePod(ctx, s.client, ns, podName); err != nil {
		return "", "", err
	}
	if _, err := s.client.CoreV1().Pods(ns).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		return "", "", fmt.Errorf("k8s session runner: create pod %q in %q: %w", podName, ns, err)
	}
	return ns, podName, nil
}

// StopSession implements SessionRunner: delete the pod, tolerating NotFound
// (already gone — the caller gets the stopped session it asked for).
func (s *K8sSession) StopSession(ctx context.Context, ns, pod string) error {
	return deletePod(ctx, s.client, ns, pod)
}

// MockSession is the in-process session runner for dev/CI/smoke (no cluster).
// It is stateless: StartSession returns deterministic synthetic coordinates
// ("pacwai-mock" namespace, the session's pod name) and StopSession is a
// no-op success. That is the whole lifecycle contract the API and smoke
// exercise — start yields running + coordinates, stop yields stopped — without
// the mock pretending to track cluster state it does not have.
type MockSession struct{}

// NewMockSession builds the mock session runner.
func NewMockSession() *MockSession { return &MockSession{} }

// StartSession implements SessionRunner: return deterministic synthetic
// coordinates.
func (m *MockSession) StartSession(_ context.Context, req SessionRequest) (string, string, error) {
	return "pacwai-mock", sessionPodName(req.SessionID), nil
}

// StopSession implements SessionRunner: a no-op success (idempotent by
// construction — the caller asked for a stopped session and gets one).
func (m *MockSession) StopSession(_ context.Context, _, _ string) error { return nil }
