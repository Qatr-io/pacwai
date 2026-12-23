package runner

import (
	"context"
	"errors"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestBuildSessionPodAIProxyEnvironmentIsConditional(t *testing.T) {
	legacy := buildSessionPod(SessionRequest{SessionID: "ses_legacy", WorkspaceSlug: "acme"}, "pacwai-acme", "ses-legacy", sessionTestCfg())
	for _, name := range []string{"PACWAI_AI_PROXY_URL", "PACWAI_AI_PROXY_TOKEN"} {
		if _, ok := envValue(legacy.Spec.Containers[0], name); ok {
			t.Errorf("legacy pod unexpectedly contains %s", name)
		}
	}

	req := SessionRequest{
		SessionID:      "ses_proxy",
		WorkspaceSlug:  "acme",
		AIProxyURL:     "http://pacwai.pacwai-deploy.svc:8080/api/v1/ai-proxy",
		AIProxyToken:   "ai_0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		OpenCodeConfig: `{"providers":{"pacwai-test":{"settings":{"baseURL":"http://pacwai.pacwai-deploy.svc:8080/api/v1/ai-proxy","apiKey":"{env:PACWAI_AI_PROXY_TOKEN}"}}}}`,
	}
	pod := buildSessionPod(req, "pacwai-acme", "ses-proxy", sessionTestCfg())
	container := pod.Spec.Containers[0]
	for name, want := range map[string]string{
		"PACWAI_AI_PROXY_URL":   req.AIProxyURL,
		"PACWAI_AI_PROXY_TOKEN": req.AIProxyToken,
		"PACWAI_PROVIDER_TOKEN": "",
	} {
		got, ok := envValue(container, name)
		if !ok || got != want {
			t.Errorf("env %s = (%q, %t), want (%q, true)", name, got, ok, want)
		}
	}
	if strings.Contains(req.OpenCodeConfig, req.AIProxyToken) {
		t.Fatal("test fixture accidentally contains the AI token")
	}
}

func TestK8sSessionStartRejectsInvalidAIProxyCredentialCombinationBeforeCreate(t *testing.T) {
	tests := []struct {
		name string
		req  SessionRequest
	}{
		{
			name: "URL without token",
			req: SessionRequest{
				SessionID: "ses_proxy_url", WorkspaceSlug: "acme",
				AIProxyURL: "http://pacwai.pacwai-deploy.svc:8080/api/v1/ai-proxy",
			},
		},
		{
			name: "token without URL",
			req: SessionRequest{
				SessionID: "ses_proxy_token", WorkspaceSlug: "acme",
				AIProxyToken: "ai_test",
			},
		},
		{
			name: "upstream provider credential cannot accompany proxy mode",
			req: SessionRequest{
				SessionID: "ses_proxy_upstream", WorkspaceSlug: "acme",
				AIProxyURL:    "http://pacwai.pacwai-deploy.svc:8080/api/v1/ai-proxy",
				AIProxyToken:  "ai_test",
				ProviderToken: "upstream-secret-must-not-reach-pod",
			},
		},
		{
			name: "proxy mode requires explicit OpenCode configuration",
			req: SessionRequest{
				SessionID: "ses_proxy_no_config", WorkspaceSlug: "acme",
				AIProxyURL:   "http://pacwai.pacwai-deploy.svc:8080/api/v1/ai-proxy",
				AIProxyToken: "ai_test",
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client := fake.NewSimpleClientset()
			s := NewK8sSession(client, sessionTestCfg())
			_, _, err := s.StartSession(context.Background(), tc.req)
			if err == nil {
				t.Fatal("StartSession = nil error, want fail-closed validation error")
			}
			namespaces, listErr := client.CoreV1().Namespaces().List(context.Background(), metav1.ListOptions{})
			if listErr != nil {
				t.Fatalf("list namespaces: %v", listErr)
			}
			if len(namespaces.Items) != 0 {
				t.Errorf("created %d namespaces before rejecting invalid proxy request", len(namespaces.Items))
			}
			pods, listErr := client.CoreV1().Pods("pacwai-acme").List(context.Background(), metav1.ListOptions{})
			if listErr != nil {
				t.Fatalf("list pods: %v", listErr)
			}
			if len(pods.Items) != 0 {
				t.Errorf("created %d pods before rejecting invalid proxy request", len(pods.Items))
			}
		})
	}
}

// TestMockSessionStartAIProxyValidation pins the same fail-closed credential
// boundary as K8sSession.StartSession, without requiring a cluster. Rejected
// requests must not leave synthetic lifecycle or workspace state behind; a
// complete proxy request remains usable through the mock workspace API.
func TestMockSessionStartAIProxyValidation(t *testing.T) {
	const (
		proxyURL      = "http://pacwai.pacwai-deploy.svc:8080/api/v1/ai-proxy"
		proxyConfig   = `{"providers":{"pacwai-test":{"settings":{"baseURL":"` + proxyURL + `","apiKey":"{env:PACWAI_AI_PROXY_TOKEN}"}}}}`
		mockNamespace = "pacwai-mock"
	)
	tests := []struct {
		name        string
		req         SessionRequest
		wantErr     bool
		wantPodName string
	}{
		{
			name: "URL without token",
			req: SessionRequest{
				SessionID: "ses_mock_proxy_url", WorkspaceSlug: "acme",
				AIProxyURL: proxyURL,
			},
			wantErr: true,
		},
		{
			name: "token without URL",
			req: SessionRequest{
				SessionID: "ses_mock_proxy_token", WorkspaceSlug: "acme",
				AIProxyToken: "ai_test", OpenCodeConfig: proxyConfig,
			},
			wantErr: true,
		},
		{
			name: "upstream provider credential cannot accompany proxy mode",
			req: SessionRequest{
				SessionID: "ses_mock_proxy_upstream", WorkspaceSlug: "acme",
				AIProxyURL: proxyURL, AIProxyToken: "ai_test",
				ProviderToken: "upstream-secret-must-not-reach-workspace", OpenCodeConfig: proxyConfig,
			},
			wantErr: true,
		},
		{
			name: "proxy mode requires explicit OpenCode configuration",
			req: SessionRequest{
				SessionID: "ses_mock_proxy_no_config", WorkspaceSlug: "acme",
				AIProxyURL: proxyURL, AIProxyToken: "ai_test",
			},
			wantErr: true,
		},
		{
			name: "valid proxy request with explicit OpenCode configuration",
			req: SessionRequest{
				SessionID: "ses_mock_proxy_valid", WorkspaceSlug: "acme",
				AIProxyURL: proxyURL, AIProxyToken: "ai_test", OpenCodeConfig: proxyConfig,
			},
			wantPodName: "ses-mock-proxy-valid",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			s := NewMockSession()
			ns, pod, err := s.StartSession(ctx, tc.req)

			if tc.wantErr {
				if err == nil {
					t.Fatal("StartSession = nil error, want fail-closed validation error")
				}
				if ns != "" || pod != "" {
					t.Errorf("rejected StartSession returned coordinates (%q, %q), want empty coordinates", ns, pod)
				}

				s.mu.Lock()
				started, sessions := len(s.started), len(s.sessions)
				persistent, persistentPod := len(s.persistent), len(s.persistentPod)
				s.mu.Unlock()
				if started != 0 || sessions != 0 || persistent != 0 || persistentPod != 0 {
					t.Errorf("rejected StartSession created state: started=%d sessions=%d persistent=%d persistentPod=%d, want all zero",
						started, sessions, persistent, persistentPod)
				}

				wantPod := sessionPodName(tc.req.SessionID)
				_, err = s.ListSessionFiles(ctx, mockNamespace, wantPod, ".")
				if !errors.Is(err, ErrSessionWorkspaceNotReady) {
					t.Errorf("ListSessionFiles after rejected StartSession = %v, want errors.Is ErrSessionWorkspaceNotReady", err)
				}
				return
			}

			if err != nil {
				t.Fatalf("StartSession = %v, want nil", err)
			}
			if ns != mockNamespace || pod != tc.wantPodName {
				t.Fatalf("StartSession = (%q, %q), want (%q, %q)", ns, pod, mockNamespace, tc.wantPodName)
			}
			entries, err := s.ListSessionFiles(ctx, ns, pod, ".")
			if err != nil {
				t.Fatalf("ListSessionFiles after valid StartSession = %v, want nil", err)
			}
			if len(entries) != 0 {
				t.Errorf("new workspace entries = %d, want 0", len(entries))
			}
		})
	}
}
