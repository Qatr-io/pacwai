package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// aiProxyReverseTestRequestTimeout bounds the end-to-end assertion of the
// real-server proxy tests so a hung hijacked connection fails the test
// instead of wedging CI.
const aiProxyReverseTestRequestTimeout = 5 * time.Second

type aiProxyReverseRoundTripperFunc func(*http.Request) (*http.Response, error)

func (fn aiProxyReverseRoundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

type capturedAIProxyRequest struct {
	method string
	URL    string
	Host   string
	Header http.Header
	Body   string
}

type recordingAIProxyRoundTripper struct {
	mu       sync.Mutex
	calls    int
	requests []capturedAIProxyRequest
	response func(*http.Request) (*http.Response, error)
}

func (rt *recordingAIProxyRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	rt.mu.Lock()
	rt.calls++
	body, bodyErr := io.ReadAll(req.Body)
	snapshot := capturedAIProxyRequest{
		method: req.Method,
		URL:    req.URL.String(),
		Host:   req.Host,
		Header: req.Header.Clone(),
		Body:   string(body),
	}
	rt.requests = append(rt.requests, snapshot)
	response := rt.response
	rt.mu.Unlock()

	if bodyErr != nil {
		return nil, bodyErr
	}
	return response(req)
}

func (rt *recordingAIProxyRoundTripper) snapshot() []capturedAIProxyRequest {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return append([]capturedAIProxyRequest(nil), rt.requests...)
}

func TestServeAIProxyForwardsOnlyAllowlistedHeadersAndPreservesBody(t *testing.T) {
	const (
		currentSecret   = "server-current-secret"
		incomingSecret  = "client-incoming-secret"
		requestBody     = `{"model":"test-model","messages":[{"role":"user","content":"preserve me"}]}`
		incomingForward = "203.0.113.10"
		incomingHost    = "client.example"
	)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/ai-proxy/chat/completions", strings.NewReader(requestBody))
	req.Host = incomingHost
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+incomingSecret)
	req.Header.Set("X-Api-Key", incomingSecret)
	req.Header.Set("Cookie", "session="+incomingSecret)
	req.Header.Set("Host", incomingHost)
	req.Header.Set("X-Forwarded-For", incomingForward)
	req.Header.Set("X-Forwarded-Host", incomingHost)
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("Forwarded", "for="+incomingForward+";host="+incomingHost+";proto=https")
	req.Header.Set("Connection", "X-Trace, Keep-Alive")
	req.Header.Set("X-Trace", incomingSecret)
	req.Header.Set("Keep-Alive", "timeout=5")

	rt := &recordingAIProxyRoundTripper{
		response: func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header: http.Header{
					"Content-Type": []string{"application/json"},
					"Set-Cookie":   []string{"session=response-cookie; Path=/"},
				},
				Body:          io.NopCloser(strings.NewReader(`{"ok":true}`)),
				ContentLength: int64(len(`{"ok":true}`)),
			}, nil
		},
	}
	rec := httptest.NewRecorder()

	serveAIProxy(rec, req, &aiProxyUpstreamState{
		BaseURL:      "https://upstream.example/v1",
		ProviderType: "openai_compatible",
		Credential:   currentSecret,
	}, rt)

	if rec.Code != http.StatusOK {
		t.Fatalf("serveAIProxy() status = %d, want %d; body = %q", rec.Code, http.StatusOK, rec.Body.String())
	}
	requests := rt.snapshot()
	if len(requests) != 1 {
		t.Fatalf("fake transport calls = %d, want 1", len(requests))
	}
	got := requests[0]
	wantURL := "https://upstream.example/v1/chat/completions"
	if got.URL != wantURL {
		t.Fatalf("upstream URL = %q, want %q", got.URL, wantURL)
	}
	if got.Host != "upstream.example" {
		t.Fatalf("upstream Host = %q, want %q", got.Host, "upstream.example")
	}
	if got.Header.Get("Authorization") != "Bearer "+currentSecret {
		t.Fatalf("upstream Authorization = %q, want %q", got.Header.Get("Authorization"), "Bearer "+currentSecret)
	}
	if values := got.Header.Values("X-Api-Key"); len(values) != 0 {
		t.Fatalf("upstream X-Api-Key values = %q, want none", values)
	}
	if values := got.Header.Values("Cookie"); len(values) != 0 {
		t.Fatalf("upstream Cookie values = %q, want none", values)
	}
	if got.Header.Get("X-Trace") != "" || got.Header.Get("Keep-Alive") != "" {
		t.Fatalf("Connection-nominated headers leaked: X-Trace=%q Keep-Alive=%q", got.Header.Get("X-Trace"), got.Header.Get("Keep-Alive"))
	}
	assertNoIncomingSecret(t, "upstream request", got.Header, incomingSecret)
	assertAbsentOrNotIncoming(t, got.Header.Values("X-Forwarded-For"), incomingForward)
	assertAbsentOrNotIncoming(t, got.Header.Values("X-Forwarded-Host"), incomingHost)
	assertAbsentOrNotIncoming(t, got.Header.Values("X-Forwarded-Proto"), "https")
	assertAbsentOrNotIncoming(t, got.Header.Values("Forwarded"), incomingForward)
	if got.Body != requestBody {
		t.Fatalf("upstream body = %q, want %q", got.Body, requestBody)
	}
}

func TestServeAIProxyKeylessAnthropicSendsNoCredential(t *testing.T) {
	const incomingSecret = "client-incoming-secret"

	req := httptest.NewRequest(http.MethodPost, "/api/v1/ai-proxy/messages", strings.NewReader(`{"messages":[]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+incomingSecret)
	req.Header.Set("X-Api-Key", incomingSecret)

	rt := &recordingAIProxyRoundTripper{
		response: func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode:    http.StatusOK,
				Header:        http.Header{"Content-Type": []string{"application/json"}},
				Body:          io.NopCloser(strings.NewReader(`{"ok":true}`)),
				ContentLength: int64(len(`{"ok":true}`)),
			}, nil
		},
	}
	rec := httptest.NewRecorder()

	serveAIProxy(rec, req, &aiProxyUpstreamState{
		BaseURL:      "https://upstream.example/v1",
		ProviderType: "anthropic",
		Keyless:      true,
	}, rt)

	if rec.Code != http.StatusOK {
		t.Fatalf("serveAIProxy() status = %d, want %d; body = %q", rec.Code, http.StatusOK, rec.Body.String())
	}
	requests := rt.snapshot()
	if len(requests) != 1 {
		t.Fatalf("fake transport calls = %d, want 1", len(requests))
	}
	got := requests[0]
	if values := got.Header.Values("Authorization"); len(values) != 0 {
		t.Fatalf("keyless upstream Authorization values = %q, want none", values)
	}
	if values := got.Header.Values("X-Api-Key"); len(values) != 0 {
		t.Fatalf("keyless upstream X-Api-Key values = %q, want none", values)
	}
	assertNoIncomingSecret(t, "keyless upstream request", got.Header, incomingSecret)
}

func TestServeAIProxyRefusesRedirectAndPreservesOtherUpstreamResponses(t *testing.T) {
	tests := []struct {
		name         string
		status       int
		location     string
		body         string
		wantStatus   int
		wantBody     string
		wantLocation bool
	}{
		{
			name:       "redirect is refused",
			status:     http.StatusFound,
			location:   "https://redirect.example/elsewhere",
			body:       `{"redirect":true}`,
			wantStatus: http.StatusBadGateway,
			wantBody:   "",
		},
		{
			name:       "rate limit is preserved",
			status:     http.StatusTooManyRequests,
			body:       `{"error":"rate limited"}`,
			wantStatus: http.StatusTooManyRequests,
			wantBody:   `{"error":"rate limited"}`,
		},
		{
			name:       "server error is preserved",
			status:     http.StatusInternalServerError,
			body:       `{"error":"upstream failed"}`,
			wantStatus: http.StatusInternalServerError,
			wantBody:   `{"error":"upstream failed"}`,
		},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			rt := &recordingAIProxyRoundTripper{
				response: func(*http.Request) (*http.Response, error) {
					header := http.Header{"Content-Type": []string{"application/json"}}
					if tc.location != "" {
						header.Set("Location", tc.location)
					}
					return &http.Response{
						StatusCode:    tc.status,
						Header:        header,
						Body:          io.NopCloser(strings.NewReader(tc.body)),
						ContentLength: int64(len(tc.body)),
					}, nil
				},
			}
			req := httptest.NewRequest(http.MethodPost, "/api/v1/ai-proxy/chat/completions", strings.NewReader(`{}`))
			rec := httptest.NewRecorder()

			serveAIProxy(rec, req, &aiProxyUpstreamState{
				BaseURL:      "https://upstream.example/v1",
				ProviderType: "openai_compatible",
				Credential:   "test-credential",
			}, rt)

			if rec.Code != tc.wantStatus {
				t.Fatalf("serveAIProxy() status = %d, want %d; body = %q", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if got := rec.Body.String(); got != tc.wantBody {
				t.Fatalf("serveAIProxy() body = %q, want %q", got, tc.wantBody)
			}
			if gotLocation := rec.Header().Values("Location"); tc.wantLocation {
				if len(gotLocation) == 0 {
					t.Fatal("Location header is missing from successful upstream response")
				}
			} else if len(gotLocation) != 0 {
				t.Fatalf("refused redirect returned Location values %q, want none", gotLocation)
			}
			if rt.calls != 1 {
				t.Fatalf("fake transport calls = %d, want exactly 1 (no redirect retries)", rt.calls)
			}
		})
	}
}

// aiProxyUpgradeTestBody is a body that supports both reading and writing so
// httputil.ReverseProxy can reach its 101 hijack path: Read yields the marker
// payload and then EOF, Write discards any echoed upgrade traffic.
type aiProxyUpgradeTestBody struct {
	*strings.Reader
}

func (aiProxyUpgradeTestBody) Close() error { return nil }

func (aiProxyUpgradeTestBody) Write(p []byte) (int, error) { return len(p), nil }

// TestServeAIProxyRefusesUpstreamSwitchingProtocols pins that an upstream
// 101 Switching Protocols response is refused as 502 instead of becoming a
// hijacked upgrade. A real server is required: httptest.ResponseRecorder
// cannot express a hijacked upgrade, while a real listener both permits the
// hijack and exposes it to the client.
func TestServeAIProxyRefusesUpstreamSwitchingProtocols(t *testing.T) {
	const upgradeMarker = "upgrade-marker-payload"

	rt := &recordingAIProxyRoundTripper{
		response: func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusSwitchingProtocols,
				Header: http.Header{
					"Connection": []string{"Upgrade"},
					"Upgrade":    []string{"websocket"},
				},
				Body: aiProxyUpgradeTestBody{strings.NewReader(upgradeMarker)},
			}, nil
		},
	}

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveAIProxy(w, r, &aiProxyUpstreamState{
			BaseURL:      "https://upstream.example/v1",
			ProviderType: "openai_compatible",
			Credential:   "test-credential",
		}, rt)
	}))
	t.Cleanup(upstream.Close)

	ctx, cancel := context.WithTimeout(context.Background(), aiProxyReverseTestRequestTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, upstream.URL+"/api/v1/ai-proxy/chat/completions", strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("proxy request = %v, want a refusal response", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusBadGateway {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("serveAIProxy() status = %d, want %d; the upstream 101 must be refused, not hijacked into an upgrade (body = %q)", resp.StatusCode, http.StatusBadGateway, body)
	}
	if body, err := io.ReadAll(resp.Body); err != nil {
		t.Fatalf("read refusal body: %v", err)
	} else if len(body) != 0 {
		t.Fatalf("refused upgrade leaked %q bytes of the upstream payload", body)
	}
	if got := resp.Header.Get("Upgrade"); got != "" {
		t.Errorf("refused upgrade response advertises Upgrade = %q, want none", got)
	}
	if rt.calls != 1 {
		t.Errorf("fake transport calls = %d, want exactly 1 (no upgrade retries)", rt.calls)
	}
}

func TestServeAIProxyRemovesSetCookieFromSuccessfulResponse(t *testing.T) {
	rt := &recordingAIProxyRoundTripper{
		response: func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header: http.Header{
					"Content-Type": []string{"application/json"},
					"Set-Cookie":   []string{"session=upstream-cookie; Path=/"},
				},
				Body:          io.NopCloser(strings.NewReader(`{"ok":true}`)),
				ContentLength: int64(len(`{"ok":true}`)),
			}, nil
		},
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/ai-proxy/chat/completions", strings.NewReader(`{}`))
	rec := httptest.NewRecorder()

	serveAIProxy(rec, req, &aiProxyUpstreamState{
		BaseURL:      "https://upstream.example/v1",
		ProviderType: "openai_compatible",
		Credential:   "test-credential",
	}, rt)

	if rec.Code != http.StatusOK {
		t.Fatalf("serveAIProxy() status = %d, want %d; body = %q", rec.Code, http.StatusOK, rec.Body.String())
	}
	if values := rec.Header().Values("Set-Cookie"); len(values) != 0 {
		t.Fatalf("successful response Set-Cookie values = %q, want none", values)
	}
}

func TestServeAIProxyRejectsInvalidRequestsBeforeTransport(t *testing.T) {
	const (
		currentSecret  = "server-current-secret"
		incomingSecret = "client-incoming-secret"
	)

	tests := []struct {
		name      string
		target    string
		method    string
		state     *aiProxyUpstreamState
		transport http.RoundTripper
	}{
		{
			name:   "unsupported provider",
			target: "/api/v1/ai-proxy/chat/completions",
			method: http.MethodPost,
			state: &aiProxyUpstreamState{
				BaseURL:      "https://upstream.example/v1",
				ProviderType: "unsupported-provider",
				Credential:   currentSecret,
			},
			transport: aiProxyReverseRoundTripperFunc(func(*http.Request) (*http.Response, error) {
				return nil, errors.New("transport must not be called")
			}),
		},
		{
			name:   "invalid method",
			target: "/api/v1/ai-proxy/chat/completions",
			method: http.MethodGet,
			state: &aiProxyUpstreamState{
				BaseURL:      "https://upstream.example/v1",
				ProviderType: "openai_compatible",
				Credential:   currentSecret,
			},
			transport: aiProxyReverseRoundTripperFunc(func(*http.Request) (*http.Response, error) {
				return nil, errors.New("transport must not be called")
			}),
		},
		{
			name:   "nil state",
			target: "/api/v1/ai-proxy/chat/completions",
			method: http.MethodPost,
			state:  nil,
			transport: aiProxyReverseRoundTripperFunc(func(*http.Request) (*http.Response, error) {
				return nil, errors.New("transport must not be called")
			}),
		},
		{
			name:   "nil transport",
			target: "/api/v1/ai-proxy/chat/completions",
			method: http.MethodPost,
			state: &aiProxyUpstreamState{
				BaseURL:      "https://upstream.example/v1",
				ProviderType: "openai_compatible",
				Credential:   currentSecret,
			},
			transport: nil,
		},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			var calls int
			transport := tc.transport
			if transport != nil {
				delegate := transport
				transport = aiProxyReverseRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
					calls++
					return delegate.RoundTrip(req)
				})
			}
			req := httptest.NewRequest(tc.method, tc.target, strings.NewReader(`{}`))
			req.Header.Set("Authorization", "Bearer "+incomingSecret)
			req.Header.Set("X-Api-Key", incomingSecret)
			rec := httptest.NewRecorder()

			func() {
				defer func() {
					if recovered := recover(); recovered != nil {
						t.Fatalf("serveAIProxy() panicked: %v", recovered)
					}
				}()
				serveAIProxy(rec, req, tc.state, transport)
			}()

			if calls != 0 {
				t.Fatalf("fake transport calls = %d, want 0", calls)
			}
			if rec.Code < 400 {
				t.Fatalf("serveAIProxy() status = %d, want a failure status; body = %q", rec.Code, rec.Body.String())
			}
			assertNoCredentialLeak(t, "invalid request response", rec, currentSecret, incomingSecret)
		})
	}
}

// TestServeAIProxyRefusesBadUpstreamStateWithBadGateway pins that server-side
// pinned state — BaseURL, provider, or credential — that is only discovered
// after the client route validated is a gateway fault (502), never a client
// error, and that no transport call is made for it.
func TestServeAIProxyRefusesBadUpstreamStateWithBadGateway(t *testing.T) {
	const (
		currentSecret  = "server-current-secret"
		incomingSecret = "client-incoming-secret"
	)

	tests := []struct {
		name   string
		target string
		state  *aiProxyUpstreamState
	}{
		{
			name:   "non-HTTPS BaseURL",
			target: "/api/v1/ai-proxy/chat/completions",
			state: &aiProxyUpstreamState{
				BaseURL:      "http://upstream.example/v1",
				ProviderType: "openai_compatible",
				Credential:   currentSecret,
			},
		},
		{
			name:   "unparseable BaseURL",
			target: "/api/v1/ai-proxy/chat/completions",
			state: &aiProxyUpstreamState{
				BaseURL:      "https://exa mple.example/v1",
				ProviderType: "openai_compatible",
				Credential:   currentSecret,
			},
		},
		{
			name:   "Anthropic BaseURL without a path",
			target: "/api/v1/ai-proxy/messages",
			state: &aiProxyUpstreamState{
				BaseURL:      "https://upstream.example",
				ProviderType: "anthropic",
				Credential:   currentSecret,
			},
		},
		{
			name:   "missing credential",
			target: "/api/v1/ai-proxy/chat/completions",
			state: &aiProxyUpstreamState{
				BaseURL:      "https://upstream.example/v1",
				ProviderType: "openai_compatible",
			},
		},
		{
			name:   "keyless with credential",
			target: "/api/v1/ai-proxy/chat/completions",
			state: &aiProxyUpstreamState{
				BaseURL:      "https://upstream.example/v1",
				ProviderType: "openai_compatible",
				Credential:   currentSecret,
				Keyless:      true,
			},
		},
		{
			name:   "unsupported provider",
			target: "/api/v1/ai-proxy/chat/completions",
			state: &aiProxyUpstreamState{
				BaseURL:      "https://upstream.example/v1",
				ProviderType: "unsupported-provider",
				Credential:   currentSecret,
			},
		},
		{
			name:   "route and provider mismatch",
			target: "/api/v1/ai-proxy/messages",
			state: &aiProxyUpstreamState{
				BaseURL:      "https://upstream.example/v1",
				ProviderType: "openai_compatible",
				Credential:   currentSecret,
			},
		},
		{
			name:   "empty provider",
			target: "/api/v1/ai-proxy/chat/completions",
			state: &aiProxyUpstreamState{
				BaseURL:      "https://upstream.example/v1",
				ProviderType: "",
				Credential:   currentSecret,
			},
		},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			var calls int
			transport := aiProxyReverseRoundTripperFunc(func(*http.Request) (*http.Response, error) {
				calls++
				return nil, errors.New("transport must not be called")
			})
			req := httptest.NewRequest(http.MethodPost, tc.target, strings.NewReader(`{}`))
			req.Header.Set("Authorization", "Bearer "+incomingSecret)
			rec := httptest.NewRecorder()

			func() {
				defer func() {
					if recovered := recover(); recovered != nil {
						t.Fatalf("serveAIProxy() panicked: %v", recovered)
					}
				}()
				serveAIProxy(rec, req, tc.state, transport)
			}()

			if calls != 0 {
				t.Fatalf("fake transport calls = %d, want 0: bad upstream state must be refused before any transport call", calls)
			}
			if rec.Code != http.StatusBadGateway {
				t.Fatalf("serveAIProxy() status = %d, want %d: server-side pinned state is a gateway fault, not a client error; body = %q", rec.Code, http.StatusBadGateway, rec.Body.String())
			}
			assertNoCredentialLeak(t, "bad upstream state response", rec, currentSecret, incomingSecret)
		})
	}
}

// TestServeAIProxyKeepsInvalidClientRequestsBadRequest pins the other half of
// the status split: invalid client input (unknown route, wrong method) stays
// 400 with no transport call. A route/provider mismatch is pinned with the
// server-side pinned-state failures above: the route is valid client input,
// but the authenticated session's provider cannot serve it.
func TestServeAIProxyKeepsInvalidClientRequestsBadRequest(t *testing.T) {
	tests := []struct {
		name   string
		target string
		method string
		state  *aiProxyUpstreamState
	}{
		{
			name:   "unknown route",
			target: "/api/v1/ai-proxy/unknown",
			method: http.MethodPost,
			state: &aiProxyUpstreamState{
				BaseURL:      "https://upstream.example/v1",
				ProviderType: "openai_compatible",
				Credential:   "test-credential",
			},
		},
		{
			name:   "invalid method",
			target: "/api/v1/ai-proxy/chat/completions",
			method: http.MethodGet,
			state: &aiProxyUpstreamState{
				BaseURL:      "https://upstream.example/v1",
				ProviderType: "openai_compatible",
				Credential:   "test-credential",
			},
		},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			var calls int
			transport := aiProxyReverseRoundTripperFunc(func(*http.Request) (*http.Response, error) {
				calls++
				return nil, errors.New("transport must not be called")
			})
			req := httptest.NewRequest(tc.method, tc.target, strings.NewReader(`{}`))
			rec := httptest.NewRecorder()

			serveAIProxy(rec, req, tc.state, transport)

			if calls != 0 {
				t.Fatalf("fake transport calls = %d, want 0", calls)
			}
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("serveAIProxy() status = %d, want %d for an invalid client request; body = %q", rec.Code, http.StatusBadRequest, rec.Body.String())
			}
		})
	}
}

func TestServeAIProxyCapsOversizedChunkedBody(t *testing.T) {
	const maxBodyBytes = 8 << 20
	totalBytes := maxBodyBytes + (1 << 10)

	var observedBytes int64
	var observedErr error
	transport := aiProxyReverseRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
		observedBytes, observedErr = io.Copy(io.Discard, req.Body)
		if observedErr != nil {
			return nil, observedErr
		}
		return &http.Response{
			StatusCode: http.StatusNoContent,
			Header:     http.Header{},
			Body:       http.NoBody,
		}, nil
	})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/ai-proxy/chat/completions", &repeatingBodyReader{remaining: totalBytes})
	req.ContentLength = -1
	req.TransferEncoding = []string{"chunked"}
	rec := httptest.NewRecorder()

	serveAIProxy(rec, req, &aiProxyUpstreamState{
		BaseURL:      "https://upstream.example/v1",
		ProviderType: "openai_compatible",
		Credential:   "test-credential",
	}, transport)

	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("serveAIProxy() status = %d, want %d; body = %q", rec.Code, http.StatusRequestEntityTooLarge, rec.Body.String())
	}
	if observedBytes > int64(maxBodyBytes) {
		t.Fatalf("fake transport observed %d body bytes, want no more than %d", observedBytes, maxBodyBytes)
	}
	if observedBytes >= int64(totalBytes) {
		t.Fatalf("fake transport observed the full %d-byte body", observedBytes)
	}
	if observedErr == nil {
		t.Fatal("expected the capped transport read to report an error")
	}
}

// TestServeAIProxyCapsOversizedDeclaredContentLengthBody is the declared-length
// sibling of TestServeAIProxyCapsOversizedChunkedBody: a request whose
// declared Content-Length exceeds the 8 MiB cap must yield 413 without the
// full body ever being read. The assertions tolerate either enforcement point
// (early rejection on the declared length, or the capped read during proxying)
// because both satisfy the contract; only reading the full body fails it.
func TestServeAIProxyCapsOversizedDeclaredContentLengthBody(t *testing.T) {
	const maxBodyBytes = 8 << 20
	totalBytes := maxBodyBytes + (1 << 10)

	var observedBytes int64
	var observedErr error
	transport := aiProxyReverseRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
		observedBytes, observedErr = io.Copy(io.Discard, req.Body)
		if observedErr != nil {
			return nil, observedErr
		}
		return &http.Response{
			StatusCode: http.StatusNoContent,
			Header:     http.Header{},
			Body:       http.NoBody,
		}, nil
	})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/ai-proxy/chat/completions", &repeatingBodyReader{remaining: totalBytes})
	req.ContentLength = int64(totalBytes) // declared Content-Length greater than the cap
	req.TransferEncoding = nil            // not chunked: a declared length, not chunked encoding
	rec := httptest.NewRecorder()

	serveAIProxy(rec, req, &aiProxyUpstreamState{
		BaseURL:      "https://upstream.example/v1",
		ProviderType: "openai_compatible",
		Credential:   "test-credential",
	}, transport)

	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("serveAIProxy() status = %d, want %d; body = %q", rec.Code, http.StatusRequestEntityTooLarge, rec.Body.String())
	}
	if observedBytes > int64(maxBodyBytes) {
		t.Fatalf("fake transport observed %d body bytes, want no more than %d", observedBytes, maxBodyBytes)
	}
	if observedBytes >= int64(totalBytes) {
		t.Fatalf("fake transport observed the full %d-byte body", observedBytes)
	}
}

type repeatingBodyReader struct {
	remaining int
}

func (r *repeatingBodyReader) Read(dst []byte) (int, error) {
	if r.remaining == 0 {
		return 0, io.EOF
	}
	n := len(dst)
	if n > r.remaining {
		n = r.remaining
	}
	for i := range dst[:n] {
		dst[i] = 'x'
	}
	r.remaining -= n
	return n, nil
}

func assertNoIncomingSecret(t *testing.T, context string, header http.Header, secret string) {
	t.Helper()
	for name, values := range header {
		for _, value := range values {
			if strings.Contains(value, secret) {
				t.Fatalf("%s leaked incoming secret through header %q: %q", context, name, value)
			}
		}
	}
}

func assertAbsentOrNotIncoming(t *testing.T, values []string, incoming string) {
	t.Helper()
	for _, value := range values {
		if value == incoming || strings.Contains(value, incoming) {
			t.Fatalf("forwarding header retained incoming value %q", value)
		}
	}
}

func assertNoCredentialLeak(t *testing.T, context string, rec *httptest.ResponseRecorder, secrets ...string) {
	t.Helper()
	body := rec.Body.String()
	for _, secret := range secrets {
		if strings.Contains(body, secret) {
			t.Fatalf("%s leaked a credential in response body", context)
		}
	}
	for name, values := range rec.Header() {
		for _, value := range values {
			for _, secret := range secrets {
				if strings.Contains(value, secret) {
					t.Fatalf("%s leaked a credential through header %q: %q", context, name, value)
				}
			}
		}
	}
}
