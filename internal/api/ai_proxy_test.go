package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Qatr-io/pacwai/internal/auth"
)

func TestParseAIProxyToken(t *testing.T) {
	const hex64 = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	validToken := auth.AIPrefix + hex64

	cases := []struct {
		name          string
		authorization []string
		apiKey        []string
		wantToken     string
		wantOK        bool
	}{
		{
			name:          "valid bearer credential",
			authorization: []string{"Bearer " + validToken},
			wantToken:     validToken,
			wantOK:        true,
		},
		{
			name:      "valid API key credential",
			apiKey:    []string{validToken},
			wantToken: validToken,
			wantOK:    true,
		},
		{name: "missing credentials"},
		{name: "empty Authorization header", authorization: []string{""}},
		{name: "empty X-Api-Key header", apiKey: []string{""}},
		{
			name:          "both credential headers valid",
			authorization: []string{"Bearer " + validToken},
			apiKey:        []string{validToken},
		},
		{
			name:          "empty Authorization header blocks valid API key",
			authorization: []string{""},
			apiKey:        []string{validToken},
		},
		{
			name:          "empty X-Api-Key header blocks valid Authorization",
			authorization: []string{"Bearer " + validToken},
			apiKey:        []string{""},
		},
		{
			name:          "malformed Authorization blocks valid API key",
			authorization: []string{"Bearer " + strings.Repeat("A", 64)},
			apiKey:        []string{validToken},
		},
		{
			name:          "malformed API key blocks valid Authorization",
			authorization: []string{"Bearer " + validToken},
			apiKey:        []string{strings.Repeat("A", 64)},
		},
		{
			name:          "multiple Authorization values",
			authorization: []string{"Bearer " + validToken, "Bearer " + validToken},
		},
		{
			name:          "multiple Authorization values with empty value",
			authorization: []string{"Bearer " + validToken, ""},
		},
		{
			name:   "multiple X-Api-Key values",
			apiKey: []string{validToken, validToken},
		},
		{
			name:   "multiple X-Api-Key values with empty value",
			apiKey: []string{validToken, ""},
		},

		{name: "Authorization without Bearer scheme", authorization: []string{validToken}},
		{name: "Authorization wrong scheme", authorization: []string{"Basic " + validToken}},
		{name: "Bearer without credential", authorization: []string{"Bearer "}},
		{name: "Bearer without separating space", authorization: []string{"Bearer" + validToken}},
		{name: "Bearer with extra separating space", authorization: []string{"Bearer  " + validToken}},
		{name: "Bearer with leading whitespace", authorization: []string{" Bearer " + validToken}},
		{name: "Bearer credential with trailing whitespace", authorization: []string{"Bearer " + validToken + " "}},
		{name: "Bearer credential with tab", authorization: []string{"Bearer\t" + validToken}},
		{name: "Bearer credential with comma", authorization: []string{"Bearer " + validToken + "," + validToken}},
		{name: "Bearer credential with composite value", authorization: []string{"Bearer " + validToken + " " + validToken}},

		{name: "AI prefix only", authorization: []string{"Bearer " + auth.AIPrefix}},
		{name: "uppercase AI token", authorization: []string{"Bearer " + auth.AIPrefix + strings.ToUpper(hex64)}},
		{name: "short AI token", authorization: []string{"Bearer " + auth.AIPrefix + hex64[:len(hex64)-1]}},
		{name: "long AI token", authorization: []string{"Bearer " + auth.AIPrefix + hex64 + "0"}},
		{name: "non-hex AI token", authorization: []string{"Bearer " + auth.AIPrefix + strings.Replace(hex64, "a", "g", 1)}},
		{name: "bare JWT", authorization: []string{"Bearer eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJ1c2VyIn0.signature"}},
		{name: "PAT token", authorization: []string{"Bearer " + auth.PATPrefix + hex64}},
		{name: "GSA token", authorization: []string{"Bearer " + auth.GSAPrefix + hex64}},
		{name: "IDE token", authorization: []string{"Bearer " + auth.IDEPrefix + hex64}},

		{name: "API key without AI prefix", apiKey: []string{hex64}},
		{name: "API key wrong prefix", apiKey: []string{"pk_" + hex64}},
		{name: "API key uppercase token", apiKey: []string{auth.AIPrefix + strings.ToUpper(hex64)}},
		{name: "API key short token", apiKey: []string{auth.AIPrefix + hex64[:len(hex64)-1]}},
		{name: "API key long token", apiKey: []string{auth.AIPrefix + hex64 + "0"}},
		{name: "API key with leading whitespace", apiKey: []string{" " + validToken}},
		{name: "API key with trailing whitespace", apiKey: []string{validToken + " "}},
		{name: "API key comma composite", apiKey: []string{validToken + "," + validToken}},
		{name: "API key bare JWT", apiKey: []string{"eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJ1c2VyIn0.signature"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/api/v1/ai-proxy/messages", nil)
			for _, value := range tc.authorization {
				r.Header.Add("Authorization", value)
			}
			for _, value := range tc.apiKey {
				r.Header.Add("X-Api-Key", value)
			}

			gotToken, gotOK := parseAIProxyToken(r)
			if gotToken != tc.wantToken || gotOK != tc.wantOK {
				t.Fatalf("parseAIProxyToken() = (%q, %t), want (%q, %t)", gotToken, gotOK, tc.wantToken, tc.wantOK)
			}
		})
	}
}

func TestParseAIProxyRoute(t *testing.T) {
	const (
		messages    = "/api/v1/ai-proxy/messages"
		responses   = "/api/v1/ai-proxy/responses"
		completions = "/api/v1/ai-proxy/chat/completions"
	)

	cases := []struct {
		name   string
		method string
		target string
		want   string
		wantOK bool
	}{
		{name: "messages", method: http.MethodPost, target: messages, want: "messages", wantOK: true},
		{name: "responses", method: http.MethodPost, target: responses, want: "responses", wantOK: true},
		{name: "chat completions", method: http.MethodPost, target: completions, want: "chat/completions", wantOK: true},

		{name: "GET messages", method: http.MethodGet, target: messages},
		{name: "PUT messages", method: http.MethodPut, target: messages},
		{name: "PATCH messages", method: http.MethodPatch, target: messages},
		{name: "DELETE messages", method: http.MethodDelete, target: messages},
		{name: "HEAD messages", method: http.MethodHead, target: messages},
		{name: "OPTIONS messages", method: http.MethodOptions, target: messages},
		{name: "TRACE messages", method: http.MethodTrace, target: messages},
		{name: "CONNECT messages", method: http.MethodConnect, target: messages},
		{name: "lowercase post method", method: "post", target: messages},

		{name: "messages trailing slash", method: http.MethodPost, target: messages + "/"},
		{name: "responses trailing slash", method: http.MethodPost, target: responses + "/"},
		{name: "chat completions trailing slash", method: http.MethodPost, target: completions + "/"},
		{name: "proxy root", method: http.MethodPost, target: "/api/v1/ai-proxy"},
		{name: "proxy wildcard", method: http.MethodPost, target: "/api/v1/ai-proxy/*"},
		{name: "unknown route", method: http.MethodPost, target: "/api/v1/ai-proxy/other"},
		{name: "messages suffix", method: http.MethodPost, target: messages + "/extra"},
		{name: "chat completions singular", method: http.MethodPost, target: "/api/v1/ai-proxy/chat/completion"},
		{name: "bare v1 route", method: http.MethodPost, target: "/v1/ai-proxy/messages"},
		{name: "doubly api v1 prefixed route", method: http.MethodPost, target: "/api/v1/api/v1/ai-proxy/messages"},

		{name: "encoded messages segment", method: http.MethodPost, target: "/api/v1/ai-proxy/%6dessages"},
		{name: "encoded slash in messages path", method: http.MethodPost, target: "/api/v1/ai-proxy/%2Fmessages"},
		{name: "encoded slash after messages", method: http.MethodPost, target: messages + "%2F"},
		{name: "backslash before messages", method: http.MethodPost, target: `/api/v1/ai-proxy\messages`},
		{name: "backslash after messages", method: http.MethodPost, target: messages + `\`},
		{name: "current directory segment", method: http.MethodPost, target: "/api/v1/ai-proxy/./messages"},
		{name: "parent directory segment", method: http.MethodPost, target: "/api/v1/ai-proxy/../ai-proxy/messages"},
		{name: "current directory in completions", method: http.MethodPost, target: "/api/v1/ai-proxy/chat/./completions"},
		{name: "repeated slash after v1", method: http.MethodPost, target: "/api/v1//ai-proxy/messages"},
		{name: "repeated slash in route", method: http.MethodPost, target: "/api/v1/ai-proxy//messages"},
		{name: "repeated slash in completions", method: http.MethodPost, target: "/api/v1/ai-proxy/chat//completions"},

		{name: "messages query", method: http.MethodPost, target: messages + "?stream=true"},
		{name: "responses empty query", method: http.MethodPost, target: responses + "?"},
		{name: "completions force query", method: http.MethodPost, target: completions + "?"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(tc.method, tc.target, nil)
			gotRoute, gotOK := parseAIProxyRoute(r)
			if gotRoute != tc.want || gotOK != tc.wantOK {
				t.Fatalf("parseAIProxyRoute() = (%q, %t), want (%q, %t)", gotRoute, gotOK, tc.want, tc.wantOK)
			}
		})
	}
}
