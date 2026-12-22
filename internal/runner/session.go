// The S11a-ii session runner: one workspace pod per interactive agent
// session. Where the stage Runner is PULL-style (the engine hands it a runID
// and it re-derives everything from the run row), the SessionRunner is
// PUSH-style — the domain owns the session row, gathers and decrypts what
// the pod needs (the user's git PAT, the resolved effective provider key, the
// workspace slug, the ref and OpenCode config) and hands the runner a fully
// resolved SessionRequest. The runner creates
// the pod and returns its coordinates; the domain persists them.
//
// The pod is the user's long-lived workspace (openvscode-server in S10, the
// OpenCode TUI over a PTY), NOT a short-lived stage run: RestartPolicy
// Always (a crashed container restarts, unlike a run's Never), one writable
// emptyDir at /workspace where the repo will be cloned (S7/S10a), and the
// the user's git credential and resolved provider credential injected — the
// interactive session is the user's work, so it runs with the credentials
// selected by the provider inheritance rules (design m2-plan S10).
//
// The real session image (deploy/images/pacwai-session-real) keeps all mutable
// VS Code/OpenCode state under /workspace through its entrypoint; the stub
// remains the default for lifecycle tests until that image is selected by
// configuration. Secret-resource injection of the PATs stays deferred (env vars
// for now — a documented hardening follow-up, see StartSession).
//
// The IDE ingress boundary (spec s10a-b2 §3) is reconciled here too, as a
// THIRD policy next to the run and session egress policies: ingress-only,
// selecting just the session pods, and naming its peers explicitly (see
// buildSessionIngressNetworkPolicy in k8s.go). Nothing is reachable in by
// default — an unconfigured session gets an explicit deny-all rather than
// whatever the namespace happens to allow.
//
// The runner also owns target resolution (S10a/B2 §2): SessionTarget is the
// seam the IDE handshake reads before it mints anything, so the "is the IDE
// actually serving?" question is answered next to the pod it is about, not in
// the proxy.
package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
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
	// ProviderToken is the decrypted effective model-provider key (or the
	// legacy personal key when no default provider resolves), injected so the
	// agent CLI inside the session can call its provider. Empty when no key is
	// configured; OpenCodeConfig independently controls whether a placeholder
	// is emitted.
	ProviderToken string
	// PreferredAgent is the account's allow-listed coding runtime. OpenCode
	// is the only value currently accepted by the domain; the session image
	// entrypoint consumes PACWAI_PREFERRED_AGENT and fails closed otherwise.
	PreferredAgent string
	// Ref is the git ref (branch/tag/commit) the session checks out. The
	// domain validates it (git-ref, not shell) before the call; empty means
	// the repo's default branch.
	Ref string
	// OpenCodeConfig is the domain-generated OpenCode JSON configuration. The
	// runner transports it verbatim as PACWAI_OPENCODE_CONFIG; it never parses
	// the JSON or resolves credential placeholders. Empty means no provider
	// configuration and preserves the legacy session behavior.
	OpenCodeConfig string
	// UserID is the owning user's row id. With ProjectID it is the identity
	// half of the persistent-storage contract: one RWO PVC per
	// (UserID, ProjectID) pair, its name derived deterministically from the
	// pair (session_pvc.go). The domain resolves it before the call. Empty
	// together with PersistentStorage=true is rejected fail-closed — a
	// pair-less claim could never be attributed or adopted safely.
	UserID string
	// ProjectID is the project the session belongs to — the second half of
	// the persistent-storage identity pair (see UserID).
	ProjectID string
	// PersistentStorage selects the persistent workspace: a deterministic
	// ReadWriteOnce PVC per (UserID, ProjectID) mounted at /workspace instead
	// of the historical emptyDir. False (the zero value) keeps the emptyDir
	// behavior untouched. The PVC survives session stop/delete and the runner
	// never deletes it (plan §1; RBAC carries no delete verb).
	PersistentStorage bool
	// StorageSize is the requested Kubernetes storage quantity for the
	// session's PVC (e.g. "20Gi"). Empty means "reuse the retained size" on
	// an existing claim; on a NEW claim it is refused fail-closed
	// (ErrSessionStorageSizeRequired) — selecting the initial size is an
	// admin/domain policy decision and the runner never invents a default. A
	// size below the retained claim's spec.resources.requests.storage is
	// rejected (a PVC is never shrunk); a larger size triggers one explicit
	// growth Update. Quantities are compared as resource.Quantity values,
	// never as strings (plan §1).
	StorageSize string
	// Repos is the full, ordered set of the project's linked repositories as
	// sanitized metadata (SessionRepo) — never their tokens. The runner
	// injects them as the PACWAI_WORKSPACE_REPOS manifest; a non-empty list
	// also arms the bounded clone-readiness gate on StartSession (plan §5).
	// Empty keeps the historical local-baseline behavior.
	Repos []SessionRepo
	// AllowedHosts is the non-secret git host allowlist the domain validated
	// the repo links against. With repos present it is transported to the pod
	// as the comma-joined PACWAI_GIT_ALLOWED_HOSTS, so the entrypoint's
	// tokenless askpass discloses the PAT only to an exact allowlisted host
	// (plan §3). It carries hosts and nothing else — no credential field can
	// ride along. StartSession revalidates every entry against the canonical
	// exact-host rule and refuses a missing or malformed list BEFORE any pod
	// exists; the entrypoint revalidates again and fails closed before
	// cloning. The runner never invents hosts.
	AllowedHosts []string
}

// SessionRepo is one linked repository's sanitized metadata as the runner
// transports it: the identity the session image's entrypoint needs to clone
// and reuse the repository, and nothing else. It deliberately carries NO
// credential — the personal PAT travels through the pod's existing credential
// channel (PACWAI_GIT_TOKEN) and reaches the clone only through the
// tokenless askpass, never through this manifest (plan §3).
type SessionRepo struct {
	// ID is the repo link's row id (rpo_…).
	ID string `json:"id"`
	// Provider is the repository provider key (github, gitlab, …).
	Provider string `json:"provider"`
	// BaseURL is the repository host base (e.g. "https://github.com") — the
	// host the admin allowlist validated, not a full clone URL.
	BaseURL string `json:"base_url"`
	// Owner is the normalized owner path; GitLab subgroups stay one owner
	// segment ("group/subgroup").
	Owner string `json:"owner"`
	// Name is the repository name.
	Name string `json:"name"`
	// Path is the normalized workspace-relative target under the provider
	// root (e.g. "github/acme/api", "gitlab/group/subgroup/tool").
	Path string `json:"path"`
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
	// SessionTarget resolves the address of a session's running IDE
	// (spec s10a-b2 §2). It returns ErrSessionTargetNotReady (wrapped) until
	// the pod is Running with a ready container, an assigned PodIP and a
	// session port that accepts connections — the handshake must not mint an
	// IDE credential for a pod that cannot serve one. Implementations never
	// dial an empty host.
	SessionTarget(ctx context.Context, namespace, pod string) (SessionTarget, error)
}

// SessionTarget is the resolved, reachable address of a session's IDE
// (spec s10a-b2 §2). It is a pair of coordinates and nothing more: the API —
// not the domain, and certainly not the runner — turns it into the
// HTTP/WebSocket URL the proxy dials, so no URL scheme leaks into the
// runner seam.
type SessionTarget struct {
	// Host is the session pod's IP (PodStatus.PodIP); never empty on
	// success.
	Host string
	// Port is the IDE port the session pod listens on
	// (SessionConfig.SessionPort).
	Port int
}

// ErrSessionTargetNotReady is the sentinel every SessionTarget rejection
// wraps (spec s10a-b2 §2): the pod is missing, not Running, has no PodIP yet,
// its container is not ready, or its IDE port is not (yet) accepting
// connections. Callers retry against errors.Is inside a bounded startup
// window instead of parsing error text — a not-ready target is a transient
// boot state, not a failure.
var ErrSessionTargetNotReady = errors.New("session target not ready")

// ErrSessionPodBusy is the bounded-wait rejection of the delete-then-create
// and stop paths (plan §2): the previous pod is still present — Terminating,
// or holding an RWO attachment that is not yet released — so the workspace
// volume cannot be re-attached and no replacement pod may be created. It is
// retryable: the caller retries once the old pod is actually gone, and no
// lease/coordinates are released early on this error.
var ErrSessionPodBusy = errors.New("session pod still terminating")

// ErrSessionCloneStartupFailed is the typed failure of the bounded clone
// startup gate (plan §5): with at least one repo to clone, the pod either
// never became Ready inside the startup window, its session container
// terminated (a clone/ref/auth failure), or it disappeared. The runner stops
// and awaits the pod before returning, so the domain can mark the session
// 'error' — a failed clone is never left presented as a running session with
// an empty workspace.
var ErrSessionCloneStartupFailed = errors.New("session clone startup failed")

// SessionIngressPeer identifies the control-plane release allowed to reach a
// session's IDE (spec s10a-b2 §3). It is a triple, not a pair: the peer is
// rendered as ONE NetworkPolicy peer carrying a namespace selector AND a pod
// selector, so a half-specified peer cannot be expressed at all (config.Load
// rejects a partial peer for the same reason).
//
// All three parts matter for isolation: the namespace keeps two pacwai
// installations apart, app.kubernetes.io/name keeps other charts' pods out,
// and app.kubernetes.io/instance keeps two releases of THIS chart — sharing a
// namespace — from reaching each other's IDEs. The pod-side component label
// (app.kubernetes.io/component=server) is not configuration: it is the chart's
// own server-pod label, pinned by the builder.
type SessionIngressPeer struct {
	// Namespace is the release namespace the control plane runs in
	// (rendered from Helm's .Release.Namespace).
	Namespace string
	// Name is the chart name (app.kubernetes.io/name — Helm's
	// "pacwai.name", i.e. nameOverride when set). Never .Release.Name: the
	// instance label below is the release-aware one.
	Name string
	// Instance is the release name (app.kubernetes.io/instance).
	Instance string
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
	// SessionPort is the port the session pod's IDE listens on and the proxy
	// dials (PACWAI_K8S_SESSION_PORT). Zero means "unset" and falls back to
	// defaultSessionPort; it is never read off the pod's container ports,
	// which the session image does not declare. One resolved value, three
	// consumers — the pod's PACWAI_SESSION_PORT env, the SessionTarget dial
	// and the ingress policy's port — so they cannot drift.
	SessionPort int
	// SessionIngressPeer is the control-plane release allowed to reach the
	// session IDE (spec s10a-b2 §3). Nil means "nothing is allowed in": the
	// reconciled ingress policy then selects the session pods and grants no
	// peer at all, an explicit deny-all rather than an omission.
	SessionIngressPeer *SessionIngressPeer
	// SessionIngressCIDRs are ADDITIONAL explicit ingress peers for an
	// out-of-cluster control plane (PACWAI_K8S_SESSION_INGRESS_CIDRS). They
	// never replace SessionIngressPeer and are never widened to a general
	// range: every listed host can reach an IDE that runs with
	// --without-connection-token. config.Load rejects blanket prefixes.
	SessionIngressCIDRs []string
}

// sessionContainerName is the single container the session pod runs — the
// workspace process (openvscode-server in S10a, the agent TUI later).
// SessionTarget keys its readiness check off it.
const sessionContainerName = "session"

// The session pod's identity labels. buildSessionPod sets them; the S11b
// workspace API checks them before EVERY pods/exec (see
// verifySessionExecTarget), because a cluster-wide exec grant is only safe if
// the control plane can prove the pod it is about to run a command in is
// actually a pacwai session pod — and the right one.
const (
	// sessionAppLabel is the app label every session pod carries.
	sessionAppLabel = "pacwai-session"
	// sessionIDLabel ties a pod to the session it serves. Its value is the pod
	// name (sessionPodName of the session id), which is exactly the coordinate
	// a workspace call carries.
	sessionIDLabel = "session-id"
)

// defaultSessionPort is the IDE port the session pod listens on when
// PACWAI_K8S_SESSION_PORT is unset (spec s10a-b2 §2).
const defaultSessionPort = 3000

// resolveSessionPort is the ONE place the session port is defaulted: the pod's
// PACWAI_SESSION_PORT env, the SessionTarget dial and the ingress policy all
// read through it, so a configuration mistake cannot leave the listener, the
// dial and the allow-rule disagreeing (spec s10a-b2 §2: "one value, three
// consumers, no fallback drift"). A value outside the TCP port range is treated
// as unset — an unusable port would otherwise surface as a non-sentinel dial
// error the handshake cannot retry, hiding a configuration mistake behind a
// 503, and as a NetworkPolicy port the API server would reject.
func resolveSessionPort(port int) int {
	if port < 1 || port > 65535 {
		return defaultSessionPort
	}
	return port
}

// sessionTargetDialTimeout bounds the readiness dial. The handshake must
// answer "is the IDE listening?" quickly: a black-holed PodIP (the pod is
// Running but the CNI or the ingress policy swallowed the SYN) must not
// stall the HTTP handler. The domain's bounded startup retry re-enters
// SessionTarget after it, so a short timeout costs nothing but latency.
const sessionTargetDialTimeout = 2 * time.Second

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
	// restConfig is the SAME *rest.Config the clientset was built from. The
	// clientset cannot exec: pods/exec needs the raw config to negotiate a
	// SPDY/WebSocket upgrade, so the workspace file API (SessionWorkspaceRunner)
	// dials through it. Nil until a caller supplies one — every workspace
	// operation then fails closed with ErrSessionWorkspaceNotReady rather than
	// silently falling back to the clientset's REST base URL.
	restConfig *rest.Config
	// execFn replaces the transport when set. It exists so a test can observe
	// the exact argument arrays the workspace API builds without a cluster; the
	// pod guard still runs in front of it, so injecting a transport never skips
	// the identity check.
	execFn workspaceExecFunc
}

// NewK8sSession builds the K8s session runner. cfg comes from PACWAI_K8S_*
// configuration (main.go wires it next to the stage runner).
//
// The lifecycle half of the contract (StartSession/StopSession/SessionTarget)
// needs only the clientset, so this constructor stays usable everywhere it was
// before. The workspace file API needs the REST config as well; use
// NewK8sSessionWithConfig where the caller has one.
func NewK8sSession(client kubernetes.Interface, cfg SessionConfig) *K8sSession {
	return &K8sSession{client: client, cfg: cfg}
}

// NewK8sSessionWithConfig builds the K8s session runner AND hands it the
// *rest.Config the clientset was built from, which is what makes the S11b
// workspace file API possible: pods/exec is a streaming subresource, so the
// runner must build its own SPDY executor from the raw config (same
// credentials, CA and proxy as the clientset — never a second, divergent
// connection). main.go retains that config precisely for this call.
func NewK8sSessionWithConfig(client kubernetes.Interface, restConfig *rest.Config, cfg SessionConfig) *K8sSession {
	return &K8sSession{client: client, cfg: cfg, restConfig: restConfig}
}

// sessionPodName derives the deterministic pod name from a session id
// ("ses_ab12…" → "ses-ab12"): the same "_"→"-" sanitization the stage runner
// applies to run ids. Session ids are "<prefix>_<12 hex>", so the result is
// a valid DNS-1123 label.
func sessionPodName(sessionID string) string {
	return strings.ReplaceAll(sessionID, "_", "-")
}

// buildSessionPod builds the session's workspace pod: ONE hardened container
// running cfg.SessionImage, the session id + resolved IDE port + the user's
// decrypted PATs injected as env, the tokenless PACWAI_WORKSPACE_REPOS
// manifest when the project has repo links, a writable /workspace (the
// historical emptyDir, or the deterministic per-(user, project) RWO PVC for
// a persistent session), and no
// service-account token. RestartPolicy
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
		// The IDE port, resolved once through resolveSessionPort and shared
		// with the SessionTarget dial and the ingress policy's port: the image
		// entrypoint hands it to openvscode-server's --port, so listener, dial
		// and allow-rule cannot drift apart (spec s10a-b2 §2).
		{Name: "PACWAI_SESSION_PORT", Value: strconv.Itoa(resolveSessionPort(cfg.SessionPort))},
		// The user's own credentials — the interactive session runs AS the
		// user (design m2-plan S10). Injected as env vars for S11a-ii; moving
		// them to a Secret resource is a documented hardening follow-up.
		{Name: "PACWAI_GIT_TOKEN", Value: req.GitToken},
		{Name: "PACWAI_PROVIDER_TOKEN", Value: req.ProviderToken},
		// The emptyDir is owned by root while the hardened pod runs as
		// UID/GID 65534. Git's safe.directory check otherwise rejects the
		// repository after the entrypoint initializes it. Supply this through
		// the pod environment (not a global config file in the workspace) so
		// the entrypoint, pods/exec runner and the IDE terminal all inherit it.
		{Name: "GIT_CONFIG_COUNT", Value: "1"},
		{Name: "GIT_CONFIG_KEY_0", Value: "safe.directory"},
		{Name: "GIT_CONFIG_VALUE_0", Value: workspaceMount},
		// The entrypoint maintains ONE global git config at this fixed path
		// (plan §6): per-clone safe.directory entries land there, never in a
		// repo's own .git/config. Exporting it through the pod environment —
		// not only inside the entrypoint's shell — is what makes the file
		// visible to the pods/exec runner and the IDE terminal, which never
		// pass through the entrypoint's exports.
		{Name: "GIT_CONFIG_GLOBAL", Value: workspaceMount + "/.config/git/config"},
	}
	if req.PreferredAgent != "" {
		env = append(env, corev1.EnvVar{Name: "PACWAI_PREFERRED_AGENT", Value: req.PreferredAgent})
	}
	if req.Ref != "" {
		env = append(env, corev1.EnvVar{Name: "PACWAI_GIT_REF", Value: req.Ref})
	}
	if req.OpenCodeConfig != "" {
		env = append(env, corev1.EnvVar{Name: "PACWAI_OPENCODE_CONFIG", Value: req.OpenCodeConfig})
	}
	if len(req.Repos) > 0 {
		// The tokenless multi-repo manifest (plan §3): every linked repo's
		// sanitized metadata as one JSON array, in the domain's stable order.
		// Every SessionRepo field is a string, so this marshal cannot fail —
		// and StartSession pre-checks the same marshal and fails closed before
		// the pod is built, so the error branch is unreachable.
		manifest, _ := sessionReposManifest(req.Repos)
		env = append(env, corev1.EnvVar{Name: workspaceReposManifestEnv, Value: string(manifest)})
		// The non-secret host allowlist (plan §3): comma-joined, hosts only,
		// never a credential. StartSession refuses an empty or malformed list
		// when repos are present, so this join only ever runs over validated
		// exact hosts; the runner never invents hosts.
		env = append(env, corev1.EnvVar{Name: "PACWAI_GIT_ALLOWED_HOSTS", Value: strings.Join(req.AllowedHosts, ",")})
	}
	// The workspace volume: the historical emptyDir, or — for a persistent
	// session — the deterministic per-(user, project) RWO PVC (plan §1).
	// StartSession get-or-creates that claim (ownership-checked, grow-only)
	// before submitting this pod, so the mount always names a claim that
	// exists and belongs to this pair.
	workspaceSource := corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}
	if req.PersistentStorage {
		workspaceSource = corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
			ClaimName: sessionPVCName(req.UserID, req.ProjectID),
		}}
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      podName,
			Namespace: ns,
			Labels: map[string]string{
				"app":          sessionAppLabel,
				sessionIDLabel: podName,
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
				Name:            sessionContainerName,
				Image:           cfg.SessionImage,
				Env:             env,
				VolumeMounts:    []corev1.VolumeMount{{Name: workspaceVolume, MountPath: workspaceMount}},
				SecurityContext: containerSC,
			}},
			Volumes: []corev1.Volume{{
				Name:         workspaceVolume,
				VolumeSource: workspaceSource,
			}},
		},
	}
}

// StartSession implements SessionRunner: resolve the workspace namespace,
// get-or-create it and reconcile its three network policies (run egress,
// additive session egress, session ingress), then last-write the deterministically
// named pod and return its coordinates. Delete-then-create keeps re-Start
// idempotent (one pod, never a duplicate) even if a previous pod lingered.
//
// The persistent-storage slice adds three bounded gates around that core
// (plan §1/§2/§5):
//
//   - the previous pod must be CONFIRMED ABSENT before the workspace volume
//     is touched or a replacement pod is created — a lingering (Terminating)
//     pod returns ErrSessionPodBusy instead of racing the RWO attachment;
//   - a persistent session get-or-creates its per-(user, project) PVC
//     (ownership-checked adoption, grow-only size protocol) BEFORE the pod is
//     created, so a rejected size never leaves a pod behind;
//   - a session with repos to clone waits, bounded, for the pod to become
//     Ready or a container to fail — and stops/awaits the pod on failure, so
//     a failed clone is never presented as a running session.
func (s *K8sSession) StartSession(ctx context.Context, req SessionRequest) (string, string, error) {
	ns, err := namespaceFor(s.cfg.NamespacePrefix, req.WorkspaceSlug)
	if err != nil {
		return "", "", fmt.Errorf("k8s session runner: %w", err)
	}
	if req.PersistentStorage && (req.UserID == "" || req.ProjectID == "") {
		// The claim name and its ownership markers are derived from the pair;
		// a pair-less persistent session could never be attributed, so it is
		// refused fail-closed rather than sharing a degenerate claim.
		return "", "", fmt.Errorf("k8s session runner: persistent storage requires both a user and a project identity")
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
	// The THIRD policy (spec s10a-b2 §3): the session pods' ingress boundary.
	// It is ingress-only and separately named, so reconciling it can never
	// disturb the egress allowances above; the port it allows is the same one
	// the pod is told to listen on (PACWAI_SESSION_PORT) and the proxy dials.
	if err := ensureSessionIngressNetworkPolicy(ctx, s.client, ns,
		resolveSessionPort(s.cfg.SessionPort), s.cfg.SessionIngressPeer, s.cfg.SessionIngressCIDRs); err != nil {
		return "", "", err
	}
	podName := sessionPodName(req.SessionID)
	// Fail closed before anything is created: a session that cannot transport
	// its repo manifest must not start without it — the manifest is what tells
	// the entrypoint what to clone.
	if _, err := sessionReposManifest(req.Repos); err != nil {
		return "", "", fmt.Errorf("k8s session runner: workspace repos manifest: %w", err)
	}
	if len(req.Repos) > 0 {
		// The host allowlist is a security decision (plan §3): the PAT reaches
		// the pod only for an exact allowlisted host, so a missing or malformed
		// list refuses the start BEFORE any pod is created.
		if err := validateSessionAllowedHosts(req.AllowedHosts); err != nil {
			return "", "", fmt.Errorf("k8s session runner: %w", err)
		}
	}
	pod := buildSessionPod(req, ns, podName, s.cfg)
	// Bounded delete-then-create: the previous pod (if any) must be gone
	// before the workspace volume is re-attached or a replacement pod created
	// (plan §2). ErrSessionPodBusy on a lingering pod is retryable.
	if err := deletePod(ctx, s.client, ns, podName); err != nil {
		return "", "", err
	}
	if err := waitForPodAbsent(ctx, s.client, ns, podName); err != nil {
		return "", "", err
	}
	if req.PersistentStorage {
		// Get-or-create the per-(user, project) PVC and run the size protocol
		// BEFORE the pod exists: a shrink, an ownership mismatch or a failed
		// growth must not leave a pod behind (plan §1).
		if _, err := s.ensureSessionPVC(ctx, ns, req); err != nil {
			return "", "", err
		}
	}
	if _, err := s.client.CoreV1().Pods(ns).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		return "", "", fmt.Errorf("k8s session runner: create pod %q in %q: %w", podName, ns, err)
	}
	if len(req.Repos) > 0 {
		// The clone startup gate (plan §5): a pending pod is not success. On
		// any failure the pod is stopped and its disappearance awaited before
		// the error reaches the domain, which marks the session 'error'.
		if err := s.waitForSessionCloneReady(ctx, ns, podName); err != nil {
			s.abandonFailedClonePod(ctx, ns, podName)
			return "", "", err
		}
	}
	return ns, podName, nil
}

// StopSession implements SessionRunner: delete the session's workspace pod,
// tolerating NotFound (already gone — the caller gets the stopped session it
// asked for), then wait — bounded by ctx — for the pod to be CONFIRMED ABSENT
// (plan §2). A persistent session's PVC is never touched here: stop retains
// it for the next start of the same (user, project) pair. A pod still present
// after the wait returns ErrSessionPodBusy (retryable) instead of pretending
// the stop succeeded while an RWO attachment may still be held.
func (s *K8sSession) StopSession(ctx context.Context, ns, pod string) error {
	if err := deletePod(ctx, s.client, ns, pod); err != nil {
		return err
	}
	return waitForPodAbsent(ctx, s.client, ns, pod)
}

// sessionPodWaitBackstop bounds the pod-presence and clone-readiness waits
// even when the caller passes a context without a deadline. The domain bounds
// every start to the plan's 2-minute startup window (plan §2), so this
// backstop only ever fires for callers that did not bound their context — it
// exists so the runner can never hang forever on a pod that is Terminating or
// never becomes Ready. An earlier caller deadline always wins.
const sessionPodWaitBackstop = 2 * time.Minute

// sessionPodPresencePollInterval is how often the bounded waits re-check pod
// presence / readiness: short enough to react promptly, long enough not to
// hammer the API server.
const sessionPodPresencePollInterval = 250 * time.Millisecond

// waitForPodAbsent polls until the pod is confirmed gone (NotFound) or the
// wait window closes. A still-present pod at the deadline returns
// ErrSessionPodBusy (wrapped with the context error): retryable, and the
// caller must NOT treat the pod as released — no early lease release and no
// RWO re-attach race (plan §2).
func waitForPodAbsent(ctx context.Context, client kubernetes.Interface, ns, pod string) error {
	waitCtx, cancel := context.WithTimeout(ctx, sessionPodWaitBackstop)
	defer cancel()
	for {
		_, err := client.CoreV1().Pods(ns).Get(waitCtx, pod, metav1.GetOptions{})
		if err == nil {
			// Still present: bounded wait, then the retryable rejection below.
		} else if apierrors.IsNotFound(err) {
			return nil
		} else if waitCtx.Err() == nil {
			return fmt.Errorf("k8s session runner: watch pod %q in %q: %w", pod, ns, err)
		}
		select {
		case <-waitCtx.Done():
			return fmt.Errorf("k8s session runner: pod %q in %q is still present: %w: %w", pod, ns, waitCtx.Err(), ErrSessionPodBusy)
		case <-time.After(sessionPodPresencePollInterval):
		}
	}
}

// sessionReposManifest renders the PACWAI_WORKSPACE_REPOS payload: the full
// ordered tokenless manifest as one JSON array. An empty list renders no
// manifest — the historical local-baseline behavior.
func sessionReposManifest(repos []SessionRepo) ([]byte, error) {
	if len(repos) == 0 {
		return nil, nil
	}
	return json.Marshal(repos)
}

// validateSessionAllowedHosts is the runner's own fail-closed gate on the
// host allowlist (plan §3): with repo links present the list must be
// non-empty, and every entry must be ONE canonical exact host. The domain
// validated these entries before the call; this re-check is what refuses a
// missing or malformed list BEFORE any pod exists — the entrypoint's
// fail-closed clone check is the second gate, not the first. The rules mirror
// the domain's canonical exact-host form so the two cannot drift into
// disagreeing about what a host is.
func validateSessionAllowedHosts(hosts []string) error {
	if len(hosts) == 0 {
		return fmt.Errorf("git host allowlist is required when a session has repo links")
	}
	for i, host := range hosts {
		if err := validateSessionAllowedHost(host); err != nil {
			return fmt.Errorf("git host allowlist entry %d: %w", i, err)
		}
	}
	return nil
}

// validateSessionAllowedHost enforces the canonical exact-host form of one
// allowlist entry: "host" or "host:port", and nothing else. No scheme, no
// wildcard, no path or trailing slash, no credentials, no whitespace — the
// allowlist decides where the personal PAT may be sent, so anything ambiguous
// is rejected (plan §1: canonical exact hosts, never a wildcard or a suffix).
// Bracketed IPv6 literals are accepted; a bare IPv6 address is not (it is
// indistinguishable from a host:port pair).
//
// The comma is rejected on top of the domain's rules: it is the transport
// separator of PACWAI_GIT_ALLOWED_HOSTS, so an entry carrying one would
// forge additional hosts inside the joined value the entrypoint parses.
func validateSessionAllowedHost(entry string) error {
	invalid := func(reason string) error {
		return fmt.Errorf("entry %q is not a canonical exact host (%s)", entry, reason)
	}
	if entry == "" {
		return invalid("empty entry")
	}
	if strings.ContainsAny(entry, " \t\r\n") {
		return invalid("whitespace")
	}
	if strings.Contains(entry, ",") {
		return invalid("comma (reserved as the transport separator)")
	}
	if strings.ContainsAny(entry, "/\\?#") {
		return invalid("path, query or scheme")
	}
	if strings.Contains(entry, "@") {
		return invalid("credentials")
	}
	if strings.Contains(entry, "*") {
		return invalid("wildcard")
	}
	host, port := entry, ""
	if i := strings.LastIndex(entry, ":"); i >= 0 {
		host, port = entry[:i], entry[i+1:]
		if p, err := strconv.Atoi(port); err != nil || p < 1 || p > 65535 {
			return invalid("port must be a number in 1..65535")
		}
	}
	if host == "" {
		return invalid("empty host")
	}
	if strings.HasPrefix(host, "[") {
		if !strings.HasSuffix(host, "]") || net.ParseIP(host[1:len(host)-1]) == nil {
			return invalid("expected a bracketed IPv6 literal")
		}
		return nil
	}
	if strings.Contains(host, ":") {
		return invalid("bare IPv6 literal (bracket it)")
	}
	return nil
}

// waitForSessionCloneReady implements the plan §5 startup gate: with at least
// one repo to clone, the pod must become Ready (Running, PodReady condition,
// session container ready) or a session container failure ends the wait with
// a typed error. A pending pod is NOT success. The wait is bounded by ctx and
// by sessionPodWaitBackstop.
func (s *K8sSession) waitForSessionCloneReady(ctx context.Context, ns, pod string) error {
	waitCtx, cancel := context.WithTimeout(ctx, sessionPodWaitBackstop)
	defer cancel()
	for {
		podObj, err := s.client.CoreV1().Pods(ns).Get(waitCtx, pod, metav1.GetOptions{})
		if err != nil {
			switch {
			case apierrors.IsNotFound(err):
				return fmt.Errorf("k8s session runner: session pod %q in %q disappeared during clone startup: %w", pod, ns, ErrSessionCloneStartupFailed)
			case waitCtx.Err() != nil:
				// The window closed while watching: fall through to the
				// bounded rejection below.
			default:
				return fmt.Errorf("k8s session runner: watch clone startup of pod %q in %q: %w: %w", pod, ns, err, ErrSessionCloneStartupFailed)
			}
		} else {
			if reason, failed := sessionContainerFailure(podObj); failed {
				return fmt.Errorf("k8s session runner: clone startup of pod %q in %q failed (%s): %w", pod, ns, reason, ErrSessionCloneStartupFailed)
			}
			if sessionPodCloneReady(podObj) {
				return nil
			}
		}
		select {
		case <-waitCtx.Done():
			return fmt.Errorf("k8s session runner: pod %q in %q was not Ready before the clone startup window closed: %w: %w", pod, ns, waitCtx.Err(), ErrSessionCloneStartupFailed)
		case <-time.After(sessionPodPresencePollInterval):
		}
	}
}

// sessionContainerFailure reports whether the session container has terminated
// — the clone/ref/auth failure signal the plan §5 watches for — and renders a
// bounded reason. A terminated session container, whatever its exit code,
// ends the clone startup gate: with RestartPolicy Always the kubelet would
// restart it into a CrashLoopBackOff, exactly the state the plan forbids
// leaving a "running" session in.
func sessionContainerFailure(pod *corev1.Pod) (string, bool) {
	for i := range pod.Status.ContainerStatuses {
		c := &pod.Status.ContainerStatuses[i]
		if c.Name != sessionContainerName || c.State.Terminated == nil {
			continue
		}
		reason := strings.TrimSpace(c.State.Terminated.Reason)
		if msg := strings.TrimSpace(c.State.Terminated.Message); msg != "" {
			if reason != "" {
				reason += ": "
			}
			reason += msg
		}
		if reason == "" {
			reason = "session container terminated"
		}
		return reason, true
	}
	if pod.Status.Phase == corev1.PodFailed {
		return "pod phase Failed without a terminated session-container status", true
	}
	return "", false
}

// sessionPodCloneReady reports the Ready state the clone gate accepts: the pod
// Running, the PodReady condition true, and the session container ready. The
// IDE port is NOT dialled here — that is SessionTarget's job during the
// handshake; this gate only proves the clone startup ended well.
func sessionPodCloneReady(pod *corev1.Pod) bool {
	if pod.Status.Phase != corev1.PodRunning {
		return false
	}
	ready := false
	for _, cond := range pod.Status.Conditions {
		if cond.Type == corev1.PodReady && cond.Status == corev1.ConditionTrue {
			ready = true
			break
		}
	}
	if !ready {
		return false
	}
	for i := range pod.Status.ContainerStatuses {
		if c := &pod.Status.ContainerStatuses[i]; c.Name == sessionContainerName && c.Ready {
			return true
		}
	}
	return false
}

// sessionCloneCleanupTimeout bounds the post-failure pod cleanup: the failed
// clone pod is deleted and its disappearance awaited on a context detached
// from the (possibly already expired) startup context, so the domain can mark
// the session 'error' knowing no pod survives the failure (plan §5).
const sessionCloneCleanupTimeout = 2 * time.Minute

// abandonFailedClonePod is best-effort cleanup after a clone startup failure:
// delete the pod and await its absence. The caller already holds the failure
// error and must not have it masked by a cleanup problem; the domain owns the
// session row and the retry/lease rules (plan §5), and a cleanup that cannot
// complete is surfaced by the next lifecycle call against the same
// coordinates, never by swallowing the original failure.
func (s *K8sSession) abandonFailedClonePod(ctx context.Context, ns, pod string) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sessionCloneCleanupTimeout)
	defer cancel()
	if err := deletePod(cleanupCtx, s.client, ns, pod); err != nil {
		return
	}
	_ = waitForPodAbsent(cleanupCtx, s.client, ns, pod)
}

// SessionTarget implements SessionRunner (spec s10a-b2 §2): read the pod,
// require it to be genuinely reachable, and return its address.
//
// "Genuinely reachable" is three checks deep, because each layer can be true
// while the IDE still is not serving: the pod must be Running (a Pending pod
// has no address yet), its session container must report Ready, and the
// resolved PodIP:SessionPort must actually accept a connection — openvscode-
// server takes a moment to bind after the container flips ready. Every
// rejection wraps ErrSessionTargetNotReady so the handshake retries on
// errors.Is alone and never mints a credential for a dead-end target.
func (s *K8sSession) SessionTarget(ctx context.Context, ns, pod string) (SessionTarget, error) {
	podObj, err := s.client.CoreV1().Pods(ns).Get(ctx, pod, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			// Never started, already stopped, or reaped by the GC.
			return SessionTarget{}, fmt.Errorf("k8s session runner: session pod %q in %q not found: %w", pod, ns, ErrSessionTargetNotReady)
		}
		return SessionTarget{}, fmt.Errorf("k8s session runner: get session pod %q in %q: %w: %w", pod, ns, err, ErrSessionTargetNotReady)
	}
	host, err := sessionPodHost(podObj)
	if err != nil {
		return SessionTarget{}, err
	}
	port := s.sessionPort()
	if err := dialSessionPort(ctx, host, port); err != nil {
		return SessionTarget{}, fmt.Errorf("k8s session runner: session pod %q in %q is not listening on %s:%d: %w: %w",
			pod, ns, host, port, err, ErrSessionTargetNotReady)
	}
	return SessionTarget{Host: host, Port: port}, nil
}

// sessionPort resolves the IDE port to probe: the configured
// PACWAI_K8S_SESSION_PORT, or the documented default when it is unset. The
// defaulting rule lives in resolveSessionPort so the pod's env, this dial and
// the ingress policy's port can never disagree.
func (s *K8sSession) sessionPort() int {
	return resolveSessionPort(s.cfg.SessionPort)
}

// sessionPodHost extracts the dialable host of a session pod, rejecting
// every state in which the IDE cannot be reached: not Running, no PodIP
// (assigned late by the CNI, or absent on a dual-stack pod that only has a
// non-IP status), or a session container that is not ready. Each rejection
// wraps ErrSessionTargetNotReady.
func sessionPodHost(pod *corev1.Pod) (string, error) {
	if pod.Status.Phase != corev1.PodRunning {
		return "", fmt.Errorf("k8s session runner: session pod %q is not Running (phase %q): %w", pod.Name, pod.Status.Phase, ErrSessionTargetNotReady)
	}
	// Guard before any dial: an empty host would make the proxy mint a URL
	// like "http://:3000/" and the handshake would dial the wrong place.
	if pod.Status.PodIP == "" {
		return "", fmt.Errorf("k8s session runner: session pod %q has no PodIP yet: %w", pod.Name, ErrSessionTargetNotReady)
	}
	ready := false
	for i := range pod.Status.ContainerStatuses {
		if c := &pod.Status.ContainerStatuses[i]; c.Name == sessionContainerName && c.Ready {
			ready = true
			break
		}
	}
	if !ready {
		return "", fmt.Errorf("k8s session runner: container %q of session pod %q is not ready: %w", sessionContainerName, pod.Name, ErrSessionTargetNotReady)
	}
	return pod.Status.PodIP, nil
}

// dialSessionPort proves the IDE port is actually listening, closing the
// connection it just opened (the same shape as a Kubernetes tcpSocket probe).
// The dial is bounded by both ctx and sessionTargetDialTimeout, so a pod
// whose traffic is swallowed by the egress policy fails fast instead of
// hanging the handshake. JoinHostPort keeps a dual-stack PodIP valid.
func dialSessionPort(ctx context.Context, host string, port int) error {
	// Backstop for the invariant this function exists to protect: sessionPodHost
	// already rejects an empty PodIP, so this is unreachable today — it stays
	// because net.Dial reads ":3000" as a wildcard and would connect to the
	// control plane's own loopback instead of failing, silently minting a
	// target that points at pacwai itself.
	if host == "" {
		return fmt.Errorf("k8s session runner: refusing to dial an empty session host: %w", ErrSessionTargetNotReady)
	}
	conn, err := (&net.Dialer{Timeout: sessionTargetDialTimeout}).DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		return err
	}
	return conn.Close()
}

// sessionStorageKey identifies one persistent workspace: the (user, project)
// pair the RWO PVC belongs to. The mock mirrors the Kubernetes contract —
// persistent state survives pod replacement for the pair, ephemeral state
// does not.
type sessionStorageKey struct {
	userID    string
	projectID string
}

// MockSession is the in-process session runner for dev/CI/smoke (no cluster).
// Its lifecycle half is coordinate-only: StartSession returns deterministic
// synthetic coordinates ("pacwai-mock" namespace, the session's pod name) and
// SessionTarget always reports not ready, because the mock has no pod and
// cannot serve a real IDE.
//
// Its S11b workspace half keeps one in-memory workspace per (namespace, pod)
// (see session_workspace.go). That is the only mutable state, every access
// holds mu, and StartSession resets an EPHEMERAL session's workspace while
// StopSession clears its coordinate entry — so a stopped ephemeral session's
// files cannot be read back through stale coordinates. A PERSISTENT session
// (req.PersistentStorage) instead re-attaches the (user, project)'s retained
// workspace: StopSession never discards it and the pair's next StartSession
// mounts the very same state — the mock's observable model of the PVC
// retention contract (plan §1/§5).
type MockSession struct {
	// mu guards started, sessions, persistent and persistentPod.
	mu sync.Mutex
	// started is the set of (namespace, pod) coordinates StartSession has
	// handed out and StopSession has not taken back. It decides whether the
	// mock can serve workspace operations AT ALL: a namespace with no live
	// session has no workspace to serve, which is the same "not ready" answer
	// the Kubernetes runner gives for a pod that is missing or not Running.
	started map[sessionKey]struct{}
	// sessions holds one workspace per (namespace, pod) coordinate — the file
	// state, isolated per session so two sessions never see each other's files.
	// A persistent coordinate's entry aliases the pair's retained workspace.
	sessions map[sessionKey]*mockSessionWorkspace
	// persistent holds one workspace per (user, project) for PERSISTENT
	// sessions. It is the mock's model of the RWO PVC: StopSession never
	// discards it, and the next StartSession for the same pair re-attaches
	// the very same workspace object — files written before a stop are
	// readable after a restart (plan §1 retention).
	persistent map[sessionStorageKey]*mockSessionWorkspace
	// persistentPod maps a live coordinate to the persistent workspace it
	// holds, so StopSession knows the coordinate is backed by retained state.
	persistentPod map[sessionKey]sessionStorageKey
}

// NewMockSession builds the mock session runner.
func NewMockSession() *MockSession {
	return &MockSession{
		started:       map[sessionKey]struct{}{},
		sessions:      map[sessionKey]*mockSessionWorkspace{},
		persistent:    map[sessionStorageKey]*mockSessionWorkspace{},
		persistentPod: map[sessionKey]sessionStorageKey{},
	}
}

// StartSession implements SessionRunner: return deterministic synthetic
// coordinates. An EPHEMERAL session resets its in-memory workspace — a re-Start
// is a new session lifetime, so whatever the previous one left behind is gone.
// A PERSISTENT session re-attaches the (user, project)'s retained workspace,
// creating it on first use: the mock's observable model of the PVC mount.
func (m *MockSession) StartSession(_ context.Context, req SessionRequest) (string, string, error) {
	ns, pod := "pacwai-mock", sessionPodName(req.SessionID)
	key := sessionKey{namespace: ns, pod: pod}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.started == nil {
		m.started = map[sessionKey]struct{}{}
	}
	if m.sessions == nil {
		m.sessions = map[sessionKey]*mockSessionWorkspace{}
	}
	if m.persistent == nil {
		m.persistent = map[sessionStorageKey]*mockSessionWorkspace{}
	}
	if m.persistentPod == nil {
		m.persistentPod = map[sessionKey]sessionStorageKey{}
	}
	m.started[key] = struct{}{}
	if req.PersistentStorage {
		if req.UserID == "" || req.ProjectID == "" {
			// Same fail-closed identity rule as the Kubernetes runner: the
			// retained state is keyed by the pair, so a pair-less persistent
			// session could never be attributed.
			return "", "", fmt.Errorf("mock session runner: persistent storage requires both a user and a project identity")
		}
		storageKey := sessionStorageKey{userID: req.UserID, projectID: req.ProjectID}
		ws, ok := m.persistent[storageKey]
		if !ok {
			ws = newMockSessionWorkspace()
			m.persistent[storageKey] = ws
		}
		m.sessions[key] = ws
		m.persistentPod[key] = storageKey
		// The retained workspace presents the CURRENT start's repo tree — the
		// mock's model of the manifest the new pod is started with.
		ws.repoRoots = sessionWorkspaceRepoRoots(req.Repos)
		return ns, pod, nil
	}
	// Ephemeral: reset, never merge, and never touch the retained pair state.
	delete(m.persistentPod, key)
	ws := newMockSessionWorkspace()
	ws.repoRoots = sessionWorkspaceRepoRoots(req.Repos)
	m.sessions[key] = ws
	return ns, pod, nil
}

// StopSession implements SessionRunner: treat the pod as gone (idempotent by
// construction — the caller asked for a stopped session and gets one) and drop
// its coordinate workspace entry. A PERSISTENT session's workspace is NOT
// discarded: the (user, project) entry in m.persistent survives, so the pair's
// next start re-attaches it (the mock's model of the retained PVC — plan §1).
// When the last session of a namespace stops, that namespace's leftover
// coordinate workspaces go with it; retained persistent workspaces are keyed
// by pair, not by namespace, and are never swept here.
func (m *MockSession) StopSession(_ context.Context, ns, pod string) error {
	key := sessionKey{namespace: ns, pod: pod}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.started, key)
	delete(m.sessions, key)
	delete(m.persistentPod, key)
	if !m.namespaceStarted(ns) {
		for existing := range m.sessions {
			if existing.namespace == ns {
				delete(m.sessions, existing)
			}
		}
	}
	return nil
}

// namespaceStarted reports whether the mock has a live session in ns. It is
// called under mu.
func (m *MockSession) namespaceStarted(ns string) bool {
	for key := range m.started {
		if key.namespace == ns {
			return true
		}
	}
	return false
}

// SessionTarget implements SessionRunner: the mock has no pod and cannot
// serve a real IDE, so it always reports not ready (spec s10a-b2 §2). That
// is its only honest answer — the API's handshake retries a not-ready target
// and eventually surfaces a retryable 503, which is what the smoke test
// asserts rather than a successful IDE connection.
func (m *MockSession) SessionTarget(_ context.Context, _, _ string) (SessionTarget, error) {
	return SessionTarget{}, fmt.Errorf("mock session runner: no IDE to serve: %w", ErrSessionTargetNotReady)
}
