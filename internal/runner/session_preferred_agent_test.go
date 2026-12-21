package runner

// Planned-feature contract: the session pod injects PACWAI_PREFERRED_AGENT
// from SessionRequest.PreferredAgent. The session image entrypoint keys the
// coding runtime off this env var, so the account's allow-listed preference
// (resolved by the domain, which never lets an arbitrary string through —
// see domain validatePreferredAgent) must reach the container verbatim.
//
// No cluster needed: buildSessionPod is a pure function and StartSession is
// pinned against client-go's fake clientset, the house pattern of
// TestBuildSessionPod / TestK8sSessionStart.

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// TestBuildSessionPodInjectsPreferredAgent pins that a resolved preference is
// injected as PACWAI_PREFERRED_AGENT with exactly the value the request
// carried (passthrough, not a hardcoded constant — the domain owns the
// allow-list, the runner owns the injection).
func TestBuildSessionPodInjectsPreferredAgent(t *testing.T) {
	req := SessionRequest{
		SessionID:      "ses_pref_1",
		WorkspaceSlug:  "acme",
		PreferredAgent: "opencode",
	}
	pod := buildSessionPod(req, "pacwai-acme", "ses-pref-1", sessionTestCfg())
	c := pod.Spec.Containers[0]
	got, ok := envValue(c, "PACWAI_PREFERRED_AGENT")
	if !ok {
		t.Fatal("env PACWAI_PREFERRED_AGENT is missing — the pod cannot pick its runtime")
	}
	if got != req.PreferredAgent {
		t.Errorf("env PACWAI_PREFERRED_AGENT = %q, want %q (verbatim from the request)", got, req.PreferredAgent)
	}
}

// TestBuildSessionPodOmitsEmptyPreferredAgent pins the optional-field rule
// (mirroring PACWAI_GIT_REF): an empty preference injects NO env var. The
// domain always resolves one (the users column is NOT NULL DEFAULT
// 'opencode'), so an empty value here means "not resolved" — the pod must not
// carry a blank runtime hint.
func TestBuildSessionPodOmitsEmptyPreferredAgent(t *testing.T) {
	req := SessionRequest{SessionID: "ses_pref_2", WorkspaceSlug: "acme"}
	pod := buildSessionPod(req, "pacwai-acme", "ses-pref-2", sessionTestCfg())
	c := pod.Spec.Containers[0]
	if _, ok := envValue(c, "PACWAI_PREFERRED_AGENT"); ok {
		t.Error("empty PreferredAgent must NOT set PACWAI_PREFERRED_AGENT")
	}
}

// TestK8sSessionStartInjectsPreferredAgent pins the FULL StartSession path
// against a fake API server: the preference survives the round trip into the
// created pod's env, not just buildSessionPod in isolation.
func TestK8sSessionStartInjectsPreferredAgent(t *testing.T) {
	ctx := context.Background()
	client := fake.NewSimpleClientset()
	s := NewK8sSession(client, sessionTestCfg())
	req := SessionRequest{
		SessionID:      "ses_pref_3",
		WorkspaceSlug:  "acme",
		PreferredAgent: "opencode",
	}

	ns, podName, err := s.StartSession(ctx, req)
	if err != nil {
		t.Fatalf("StartSession = %v, want nil", err)
	}
	pod, err := client.CoreV1().Pods(ns).Get(ctx, podName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get created pod %q in %q: %v", podName, ns, err)
	}
	c := pod.Spec.Containers[0]
	got, ok := envValue(c, "PACWAI_PREFERRED_AGENT")
	if !ok {
		t.Fatal("created pod is missing PACWAI_PREFERRED_AGENT")
	}
	if got != req.PreferredAgent {
		t.Errorf("created pod env PACWAI_PREFERRED_AGENT = %q, want %q", got, req.PreferredAgent)
	}
}
