package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRootHandlerPreservesEscapedAPIPath(t *testing.T) {
	const rawPath = "/api/v1/vscode/ses_123/%2e%2e%2fsecret"
	var gotPath, gotRawPath string
	api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotRawPath = r.URL.RawPath
		w.WriteHeader(http.StatusNoContent)
	})
	consoleCalled := false
	console := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { consoleCalled = true })
	req := httptest.NewRequest(http.MethodGet, "http://public.example"+rawPath, nil)
	rec := httptest.NewRecorder()

	RootHandler(api, console).ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent || consoleCalled {
		t.Fatalf("status = %d, consoleCalled = %v; API dispatch failed", rec.Code, consoleCalled)
	}
	if gotPath != "/api/v1/vscode/ses_123/../secret" {
		t.Errorf("decoded path = %q", gotPath)
	}
	if gotRawPath != rawPath {
		t.Errorf("RawPath = %q, want original %q", gotRawPath, rawPath)
	}
}

func TestRootHandlerUsesConsoleOutsideAPI(t *testing.T) {
	apiCalled := false
	api := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { apiCalled = true })
	consoleCalled := false
	console := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		consoleCalled = true
		w.WriteHeader(http.StatusNoContent)
	})
	rec := httptest.NewRecorder()
	RootHandler(api, console).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://public.example/", nil))
	if rec.Code != http.StatusNoContent || apiCalled || !consoleCalled {
		t.Fatalf("status = %d, apiCalled = %v, consoleCalled = %v", rec.Code, apiCalled, consoleCalled)
	}
}
