package api

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestValidIDEBPathRejectsEmptySessionAndBackslash(t *testing.T) {
	const sessionID = "ses_123"
	base := ideBasePath(sessionID)
	for _, tc := range []struct {
		name      string
		path      string
		sessionID string
	}{
		{name: "empty session", path: "/api/v1/vscode/", sessionID: ""},
		{name: "raw parent backslash", path: base + "/..\\secret", sessionID: sessionID},
		{name: "raw nested backslash", path: base + "/stable\\account", sessionID: sessionID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if validIDEBPath(tc.path, tc.sessionID) {
				t.Fatalf("validIDEBPath(%q, %q) = true, want false", tc.path, tc.sessionID)
			}
		})
	}
}

func TestPublicOriginHonorsForwardedHTTPS(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "http://public.example/api/v1/vscode/ses_123/", nil)
	r.Host = "public.example"
	r.Header.Set("X-Forwarded-Proto", "https")
	if got, want := publicOrigin(r), "https://public.example"; got != want {
		t.Fatalf("publicOrigin() = %q, want %q", got, want)
	}
}

func TestIdeCheckOriginRejectsMalformedOrCrossSchemeOrigin(t *testing.T) {
	for _, origin := range []string{
		"//public.example",
		"https://public.example/path",
		"https://public.example",
		"null",
	} {
		t.Run(origin, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "http://public.example/api/v1/vscode/ses_123/ws", nil)
			r.Host = "public.example"
			r.Header.Set("Origin", origin)
			if ideCheckOrigin(r) {
				t.Fatalf("ideCheckOrigin accepted Origin %q", origin)
			}
		})
	}
}

func TestRewriteIDELocationRejectsTraversal(t *testing.T) {
	const (
		base   = "/api/v1/vscode/ses_123"
		origin = "http://public.example"
	)
	for _, location := range []string{
		"/../secret",
		"/%2e%2e/secret",
		"/%2E%2E/secret",
		"/..%5csecret",
		"../secret",
		"https://pod.internal/../secret",
		"https://pod.internal/%2e%2e/secret",
	} {
		t.Run(location, func(t *testing.T) {
			if mapped, ok := rewriteIDELocation(location, base, origin); ok {
				t.Fatalf("rewriteIDELocation(%q) = %q, true; want unsafe redirect rejected", location, mapped)
			}
		})
	}
}

func TestRewriteIDELocationMapsRootAndAbsolutePaths(t *testing.T) {
	const (
		base   = "/api/v1/vscode/ses_123"
		origin = "http://public.example"
	)
	for _, tc := range []struct {
		location string
		want     string
	}{
		{location: "/stable/a?x=1", want: origin + base + "/stable/a?x=1"},
		{location: "https://pod.internal/stable/a?x=1", want: origin + base + "/stable/a?x=1"},
		{location: "https://pod.internal" + base + "/stable/a?x=1", want: origin + base + "/stable/a?x=1"},
	} {
		t.Run(tc.location, func(t *testing.T) {
			got, ok := rewriteIDELocation(tc.location, base, origin)
			if !ok || got != tc.want {
				t.Fatalf("rewriteIDELocation(%q) = (%q, %v), want (%q, true)", tc.location, got, ok, tc.want)
			}
		})
	}
}

func TestProxyIDEHTTPReplacesForwardingMetadata(t *testing.T) {
	const (
		sessionID  = "ses_123"
		publicHost = "public.example:8443"
	)
	base := ideBasePath(sessionID)
	captured := make(chan http.Header, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		captured <- r.Header.Clone()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()
	target, err := targetFromServer(upstream)
	if err != nil {
		t.Fatalf("targetFromServer: %v", err)
	}

	r := httptest.NewRequest(http.MethodGet, "http://"+publicHost+base+"/", nil)
	r.Host = publicHost
	for name, value := range map[string]string{
		"X-Original-Host":    "evil.example",
		"X-Forwarded-Host":   "evil.example",
		"X-Forwarded-Port":   "443",
		"X-Forwarded-Prefix": "/evil",
		"X-Forwarded-Proto":  "https",
		"X-Forwarded-For":    "192.0.2.99",
	} {
		r.Header.Set(name, value)
	}
	rec := httptest.NewRecorder()
	proxyIDEHTTP(rec, r, target, base, func() {})
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", rec.Code)
	}
	got := <-captured
	for _, name := range []string{"X-Original-Host", "X-Forwarded-Port", "X-Forwarded-Prefix"} {
		if value := got.Get(name); value != "" {
			t.Errorf("upstream %s = %q, want removed", name, value)
		}
	}
	if value := got.Get("X-Forwarded-Host"); value != publicHost {
		t.Errorf("upstream X-Forwarded-Host = %q, want %q", value, publicHost)
	}
	if value := got.Get("X-Forwarded-Proto"); value != "https" {
		t.Errorf("upstream X-Forwarded-Proto = %q, want https", value)
	}
}

func TestProxyIDEHTTPRejectsTraversalBeforeUpstream(t *testing.T) {
	const sessionID = "ses_123"
	base := ideBasePath(sessionID)
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()
	target, err := targetFromServer(upstream)
	if err != nil {
		t.Fatalf("targetFromServer: %v", err)
	}

	r := httptest.NewRequest(http.MethodGet, "http://public.example"+base+"/%2e%2e/secret", nil)
	r.Host = "public.example"
	rec := httptest.NewRecorder()
	proxyIDEHTTP(rec, r, target, base, func() {})
	if rec.Code != http.StatusBadRequest && rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 400 or 404", rec.Code)
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("upstream hits = %d, want 0", got)
	}
}
