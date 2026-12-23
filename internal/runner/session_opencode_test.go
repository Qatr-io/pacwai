package runner

// Planned-feature contract (docs/provider-models-plan.md, "Contrat retenu" +
// the Runner row of "Test Design"): the domain serialises the resolved OpenCode
// configuration into SessionRequest.OpenCodeConfig, and the session pod carries
// it to the container as PACWAI_OPENCODE_CONFIG. The image entrypoint writes it
// atomically (temp + mv) to /workspace/.config/opencode/opencode.json — over
// whatever the checkout left there — and exports the same JSON as
// OPENCODE_CONFIG_CONTENT. With NO configuration the variable is absent, and
// the file on disk is left alone.
//
// Two properties carry the whole runner slice:
//
//   - transport. The runner is a pure carrier: it injects the string verbatim,
//     and it injects nothing when the field is empty. It never re-serialises,
//     trims, validates or rewrites the JSON — building the configuration is the
//     domain's job (plan step 2), and a runner that "fixed up" the JSON would
//     silently diverge from what the domain validated and from what OpenCode
//     2.6.6 was checked against.
//   - no plaintext key in the JSON (plan: « Le JSON ne contient jamais la clé
//     en clair »). The configuration references the credential through
//     OpenCode's own {env:PACWAI_PROVIDER_TOKEN} placeholder, so the secret
//     reaches the pod only through PACWAI_PROVIDER_TOKEN and is expanded
//     inside the container. Inlining the token here would bake it into a file
//     that the repository checkout and every process of the same UID can read —
//     exactly the leak the placeholder exists to prevent.
//
// No cluster needed: buildSessionPod is a pure function and StartSession is
// pinned against client-go's fake clientset, the house pattern of
// TestBuildSessionPod / TestK8sSessionStart.

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// openCodeEnvVar is the env var the session image entrypoint reads to place the
// OpenCode configuration.
const openCodeEnvVar = "PACWAI_OPENCODE_CONFIG"

// openCodeTokenPlaceholder is OpenCode's env-expansion syntax. The domain emits
// it only when an effective key exists; a keyless provider (or a `cleared`
// override) omits settings.apiKey and the matching env entry instead of
// referencing an empty variable. The runner must not resolve it.
const openCodeTokenPlaceholder = "{env:PACWAI_PROVIDER_TOKEN}"

// providerTokenEnvVar is the pre-existing credential channel. It is named here
// so the "unchanged" assertions below say what they pin.
const providerTokenEnvVar = "PACWAI_PROVIDER_TOKEN"

// sampleOpenCodeConfig is a realistic domain-produced configuration, shaped the
// way the plan specifies: a pacwai-prefixed provider (never a built-in slug, so
// the built-in catalogue stays unselectable), an explicit model catalogue with
// one disabled entry, root model/small_model defaults, and the credential
// referenced by placeholder rather than inlined.
//
// Pretty-printed with a deliberately non-alphabetical key order: the runner
// must transport the string as-is, and a re-marshal (or a trim of the
// surrounding whitespace) could not reproduce it byte for byte.
const sampleOpenCodeConfig = `{
  "model": "pacwai-anthropic/claude-sonnet-4-5",
  "small_model": "pacwai-anthropic/claude-sonnet-4-5",
  "providers": {
    "pacwai-anthropic": {
      "package": "@opencode/ai/providers/anthropic",
      "env": ["PACWAI_PROVIDER_TOKEN"],
      "settings": {
        "baseURL": "https://api.anthropic.com/v1",
        "apiKey": "{env:PACWAI_PROVIDER_TOKEN}"
      },
      "models": {
        "claude-sonnet-4-5": { "modelID": "claude-sonnet-4-5" },
        "claude-3-5-sonnet": { "modelID": "claude-3-5-sonnet", "disabled": true }
      }
    }
  }
}`

// sampleProviderToken stands in for the user's decrypted provider key. It is
// deliberately distinctive so any leak of it into the configuration is
// unmistakable.
const sampleProviderToken = "sk-ant-api03-PACWAI-LEAK-CHECK-9f3a1c"

// TestBuildSessionPodInjectsOpenCodeConfig pins that a resolved configuration
// reaches the container as PACWAI_OPENCODE_CONFIG with exactly the bytes the
// request carried — passthrough, not a rebuild. The domain owns serialisation
// and validation; the runner owns the injection.
func TestBuildSessionPodInjectsOpenCodeConfig(t *testing.T) {
	req := SessionRequest{
		SessionID:      "ses_ocfg_1",
		WorkspaceSlug:  "acme",
		ProviderToken:  sampleProviderToken,
		PreferredAgent: "opencode",
		OpenCodeConfig: sampleOpenCodeConfig,
	}
	pod := buildSessionPod(req, "pacwai-acme", "ses-ocfg-1", sessionTestCfg())
	c := containerByName(t, pod.Spec.Containers, sessionContainerName)

	got, ok := envValue(c, openCodeEnvVar)
	if !ok {
		t.Fatalf("env %s is missing — the entrypoint cannot write the session's OpenCode configuration", openCodeEnvVar)
	}
	if got != req.OpenCodeConfig {
		t.Errorf("env %s is not the request's configuration verbatim:\n got: %s\nwant: %s", openCodeEnvVar, got, req.OpenCodeConfig)
	}
}

// TestBuildSessionPodOmitsEmptyOpenCodeConfig pins the optional-field rule
// (mirroring PACWAI_GIT_REF and PACWAI_PREFERRED_AGENT): no configuration means
// NO env var. This is not cosmetic — the entrypoint only touches
// opencode.json when the variable is present, so an empty value would clobber
// the image's own configuration with an empty document.
func TestBuildSessionPodOmitsEmptyOpenCodeConfig(t *testing.T) {
	// The no-configuration path: the domain generated no configuration, so the
	// pod carries only the credential channel — the request's provider token
	// must still reach the pod unchanged.
	req := SessionRequest{
		SessionID:      "ses_ocfg_2",
		WorkspaceSlug:  "acme",
		ProviderToken:  sampleProviderToken,
		PreferredAgent: "opencode",
	}
	pod := buildSessionPod(req, "pacwai-acme", "ses-ocfg-2", sessionTestCfg())
	c := containerByName(t, pod.Spec.Containers, sessionContainerName)

	if _, ok := envValue(c, openCodeEnvVar); ok {
		t.Errorf("empty OpenCodeConfig must NOT set %s: the entrypoint would overwrite the image's opencode.json with an empty document", openCodeEnvVar)
	}
}

// TestK8sSessionStartInjectsOpenCodeConfig pins the FULL StartSession path
// against a fake API server: the configuration survives the round trip into the
// created pod's env, not just buildSessionPod in isolation.
func TestK8sSessionStartInjectsOpenCodeConfig(t *testing.T) {
	ctx := context.Background()
	client := fake.NewSimpleClientset()
	s := NewK8sSession(client, sessionTestCfg())
	req := SessionRequest{
		SessionID:      "ses_ocfg_3",
		WorkspaceSlug:  "acme",
		ProviderToken:  sampleProviderToken,
		PreferredAgent: "opencode",
		OpenCodeConfig: sampleOpenCodeConfig,
	}

	ns, podName, err := s.StartSession(ctx, req)
	if err != nil {
		t.Fatalf("StartSession = %v, want nil", err)
	}
	pod, err := client.CoreV1().Pods(ns).Get(ctx, podName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get created pod %q in %q: %v", podName, ns, err)
	}
	c := containerByName(t, pod.Spec.Containers, sessionContainerName)

	got, ok := envValue(c, openCodeEnvVar)
	if !ok {
		t.Fatalf("created pod is missing %s", openCodeEnvVar)
	}
	if got != req.OpenCodeConfig {
		t.Errorf("created pod env %s is not the request's configuration verbatim:\n got: %s\nwant: %s", openCodeEnvVar, got, req.OpenCodeConfig)
	}
}

// TestK8sSessionStartOmitsEmptyOpenCodeConfig pins the no-configuration path
// end to end: with no configuration the created pod carries no
// PACWAI_OPENCODE_CONFIG, and the pre-existing PACWAI_PROVIDER_TOKEN credential
// is still delivered unchanged (an empty token stays an empty value — see
// TestBuildSessionPodOptionalFields).
func TestK8sSessionStartOmitsEmptyOpenCodeConfigAndKeepsToken(t *testing.T) {
	ctx := context.Background()
	client := fake.NewSimpleClientset()
	s := NewK8sSession(client, sessionTestCfg())
	req := SessionRequest{
		SessionID:     "ses_ocfg_4",
		WorkspaceSlug: "acme",
		ProviderToken: sampleProviderToken,
	}

	ns, podName, err := s.StartSession(ctx, req)
	if err != nil {
		t.Fatalf("StartSession = %v, want nil", err)
	}
	pod, err := client.CoreV1().Pods(ns).Get(ctx, podName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get created pod %q in %q: %v", podName, ns, err)
	}
	c := containerByName(t, pod.Spec.Containers, sessionContainerName)

	if _, ok := envValue(c, openCodeEnvVar); ok {
		t.Errorf("created pod sets %s although no configuration was resolved", openCodeEnvVar)
	}
	if got, ok := envValue(c, providerTokenEnvVar); !ok || got != req.ProviderToken {
		t.Errorf("env %s = (%q, %v), want (%q, true) — the resolved provider credential must keep reaching the pod",
			providerTokenEnvVar, got, ok, req.ProviderToken)
	}
}

// TestBuildSessionPodOpenCodeConfigKeepsTokenAndHardening is the regression
// guard for "pod hardening inchangé": carrying a configuration must not soften
// the pod, must not displace the session's other credentials, and must not
// change the shape the rest of the control plane depends on (labels, restart
// policy, the /workspace mount, one session container on cfg.SessionImage).
func TestBuildSessionPodOpenCodeConfigKeepsTokenAndHardening(t *testing.T) {
	cfg := sessionTestCfg()
	req := SessionRequest{
		SessionID:      "ses_ocfg_5",
		WorkspaceSlug:  "acme",
		GitToken:       "git-pat-5",
		ProviderToken:  sampleProviderToken,
		PreferredAgent: "opencode",
		Ref:            "main",
		OpenCodeConfig: sampleOpenCodeConfig,
	}
	pod := buildSessionPod(req, "pacwai-acme", "ses-ocfg-5", cfg)

	if pod.Spec.RestartPolicy != corev1.RestartPolicyAlways {
		t.Errorf("RestartPolicy = %q, want Always (a session is long-lived)", pod.Spec.RestartPolicy)
	}
	if pod.Spec.AutomountServiceAccountToken == nil || *pod.Spec.AutomountServiceAccountToken {
		t.Error("AutomountServiceAccountToken must be explicitly false")
	}
	if len(pod.Spec.Containers) != 1 {
		t.Fatalf("containers = %d, want exactly 1 (got %v)", len(pod.Spec.Containers), containerNames(pod.Spec.Containers))
	}
	c := containerByName(t, pod.Spec.Containers, sessionContainerName)
	if c.Image != cfg.SessionImage {
		t.Errorf("container image = %q, want %q", c.Image, cfg.SessionImage)
	}
	if p, ok := mountPath(c, workspaceVolume); !ok || p != workspaceMount {
		t.Errorf("%q mounted at (%q, %v), want %q", workspaceVolume, p, ok, workspaceMount)
	}

	// Every pre-existing credential channel, untouched by the new variable.
	for _, want := range []struct{ env, value string }{
		{"PACWAI_SESSION_ID", req.SessionID},
		{providerTokenEnvVar, req.ProviderToken},
		{"PACWAI_GIT_TOKEN", req.GitToken},
		{"PACWAI_PREFERRED_AGENT", req.PreferredAgent},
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
	csc := c.SecurityContext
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

// TestBuildSessionPodOpenCodeConfigDoesNotInlineProviderToken is the security
// regression this slice exists for. The configuration references the provider
// key as OpenCode's {env:PACWAI_PROVIDER_TOKEN} placeholder; the key itself
// travels only in PACWAI_PROVIDER_TOKEN, expanded inside the container. A
// runner that resolved the placeholder before injection would bake the secret
// into a JSON document the checkout and every same-UID process can read.
func TestBuildSessionPodOpenCodeConfigDoesNotInlineProviderToken(t *testing.T) {
	req := SessionRequest{
		SessionID:      "ses_ocfg_6",
		WorkspaceSlug:  "acme",
		ProviderToken:  sampleProviderToken,
		PreferredAgent: "opencode",
		OpenCodeConfig: sampleOpenCodeConfig,
	}
	pod := buildSessionPod(req, "pacwai-acme", "ses-ocfg-6", sessionTestCfg())
	c := containerByName(t, pod.Spec.Containers, sessionContainerName)

	got, ok := envValue(c, openCodeEnvVar)
	if !ok {
		t.Fatalf("env %s is missing", openCodeEnvVar)
	}
	if strings.Contains(got, req.ProviderToken) {
		t.Errorf("env %s inlines the provider key in plaintext (%q); the JSON must reference it as %s only",
			openCodeEnvVar, sampleProviderToken, openCodeTokenPlaceholder)
	}
	if !strings.Contains(got, openCodeTokenPlaceholder) {
		t.Errorf("env %s lost the %s placeholder — the credential must stay a reference the container expands, not a value baked in here",
			openCodeEnvVar, openCodeTokenPlaceholder)
	}
	// The secret has exactly one home in the pod.
	if v, ok := envValue(c, providerTokenEnvVar); !ok || v != req.ProviderToken {
		t.Errorf("env %s = (%q, %v), want (%q, true)", providerTokenEnvVar, v, ok, req.ProviderToken)
	}
}

// TestBuildSessionPodOpenCodeConfigWithoutProviderToken pins that the two
// channels are independent: a keyless provider (plan: a definition with no key,
// or a `cleared` override) is a valid configuration and is still transported,
// while PACWAI_PROVIDER_TOKEN keeps its current always-present-with-the-request's-
// value behaviour. Coupling the two would drop a valid configuration the moment
// a user clears their personal key.
func TestBuildSessionPodOpenCodeConfigWithoutProviderToken(t *testing.T) {
	req := SessionRequest{
		SessionID:      "ses_ocfg_7",
		WorkspaceSlug:  "acme",
		PreferredAgent: "opencode",
		OpenCodeConfig: sampleOpenCodeConfig,
	}
	pod := buildSessionPod(req, "pacwai-acme", "ses-ocfg-7", sessionTestCfg())
	c := containerByName(t, pod.Spec.Containers, sessionContainerName)

	if got, ok := envValue(c, openCodeEnvVar); !ok || got != req.OpenCodeConfig {
		t.Errorf("env %s = (%q, %v), want the request's configuration verbatim", openCodeEnvVar, got, ok)
	}
	if v, ok := envValue(c, providerTokenEnvVar); !ok || v != "" {
		t.Errorf("env %s = (%q, %v), want an empty value present (unchanged behaviour)", providerTokenEnvVar, v, ok)
	}
}
