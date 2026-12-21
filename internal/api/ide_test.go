package api

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/Qatr-io/pacwai/internal/runner"
)

// These compile-time assertions pin the exact package-level API requested by
// S10a/B2. The implementations are expected to live in internal/api/ide.go.
var (
	_ func(string) string                                                                        = ideCookieName
	_ func(string, string) bool                                                                  = validIDEBPath
	_ func(*http.Request) string                                                                 = publicOrigin
	_ func(http.ResponseWriter, *http.Request, runner.SessionTarget, string, func())             = proxyIDEHTTP
	_ func(http.ResponseWriter, *http.Request, runner.SessionTarget, string, *ideWebSocketHooks) = proxyIDEWebSocketWithHooks
)

func TestIDECookieName(t *testing.T) {
	for _, sessionID := range []string{"ses_123", "abc-def", "0123456789"} {
		t.Run(sessionID, func(t *testing.T) {
			want := "pacwai_ide_" + sessionID
			if got := ideCookieName(sessionID); got != want {
				t.Fatalf("ideCookieName(%q) = %q, want %q", sessionID, got, want)
			}
		})
	}
}

func TestValidIDEBPath(t *testing.T) {
	const sessionID = "ses_123"
	base := "/api/v1/vscode/" + sessionID

	cases := []struct {
		name string
		path string
		want bool
	}{
		{"exact base", base, true},
		{"base with optional trailing slash", base + "/", true},
		{"nested asset path", base + "/stable-1.82.3/out/vs/workbench/workbench.html", true},
		{"nested deep path", base + "/stable/a/b/c", true},
		{"cross-session", "/api/v1/vscode/ses_456/stable/a", false},
		{"session prefix collision", base + "-extra/stable", false},
		{"parent traversal", base + "/../secret", false},
		{"encoded parent traversal", base + "/%2e%2e/secret", false},
		{"uppercase encoded parent traversal", base + "/%2E%2E/secret", false},
		{"encoded slash", base + "/%2fstable/a", false},
		{"encoded slash in nested path", base + "/stable/%2faccount", false},
		{"outside base", "/api/v1/vscode-other/" + sessionID, false},
		{"empty path", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := validIDEBPath(tc.path, sessionID); got != tc.want {
				t.Fatalf("validIDEBPath(%q, %q) = %v, want %v", tc.path, sessionID, got, tc.want)
			}
		})
	}
}

func TestPublicOrigin(t *testing.T) {
	t.Run("plain HTTP host with port", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodGet, "http://public.example:8443/api/v1/vscode/ses_123/", nil)
		r.Host = "public.example:8443"
		if got := publicOrigin(r); got != "http://public.example:8443" {
			t.Fatalf("publicOrigin() = %q, want %q", got, "http://public.example:8443")
		}
	})

	t.Run("TLS host", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodGet, "https://public.example/api/v1/vscode/ses_123/", nil)
		r.Host = "public.example"
		r.TLS = &tls.ConnectionState{}
		if got := publicOrigin(r); got != "https://public.example" {
			t.Fatalf("publicOrigin() = %q, want %q", got, "https://public.example")
		}
	})
}

type capturedIDEHTTP struct {
	method   string
	path     string
	rawQuery string
	host     string
	origin   string
	cookie   string
	auth     string
}

func TestProxyIDEHTTPForwardsSafelyAndRewritesLocation(t *testing.T) {
	const (
		sessionID  = "ses_123"
		publicHost = "public.example:8443"
	)
	base := "/api/v1/vscode/" + sessionID
	requestPath := base + "/stable-1.82.3/out/vs/workbench/workbench.html"
	rawQuery := "token=a%20b&next=/safe"

	var captured chan capturedIDEHTTP
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		captured <- capturedIDEHTTP{
			method:   r.Method,
			path:     r.URL.Path,
			rawQuery: r.URL.RawQuery,
			host:     r.Host,
			origin:   r.Header.Get("Origin"),
			cookie:   r.Header.Get("Cookie"),
			auth:     r.Header.Get("Authorization"),
		}
		w.Header().Add("Set-Cookie", "ide_internal=secret; Path=/")
		w.Header().Add("Set-Cookie", "upstream_session=also-secret; Path=/")
		w.Header().Set("Location", "http://"+r.Host+requestPath+"?login=redirect&next=/safe")
		w.WriteHeader(http.StatusFound)
	}))
	defer upstream.Close()

	target, err := targetFromServer(upstream)
	if err != nil {
		t.Fatalf("build upstream target: %v", err)
	}
	captured = make(chan capturedIDEHTTP, 1)

	downstream := httptest.NewRequest(http.MethodGet, "http://"+publicHost+requestPath+"?"+rawQuery, nil)
	downstream.Host = publicHost
	downstream.Header.Set("Origin", "https://evil.example")
	downstream.AddCookie(&http.Cookie{Name: "pacwai_session", Value: "login-secret"})
	downstream.Header.Set("Authorization", "Bearer login-secret")
	rec := httptest.NewRecorder()

	proxyIDEHTTP(rec, downstream, target, base, func() {
		t.Error("onError must not be called for a successful upstream response")
	})

	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusFound)
	}
	if got := rec.Header().Values("Set-Cookie"); len(got) != 0 {
		t.Fatalf("upstream Set-Cookie leaked to client: %v", got)
	}
	wantLocation := "http://" + publicHost + requestPath + "?login=redirect&next=/safe"
	if got := rec.Header().Get("Location"); got != wantLocation {
		t.Fatalf("Location = %q, want %q", got, wantLocation)
	}

	select {
	case got := <-captured:
		if got.method != http.MethodGet {
			t.Errorf("upstream method = %q, want %q", got.method, http.MethodGet)
		}
		if got.path != requestPath {
			t.Errorf("upstream path = %q, want %q", got.path, requestPath)
		}
		if got.rawQuery != rawQuery {
			t.Errorf("upstream raw query = %q, want %q", got.rawQuery, rawQuery)
		}
		if got.host != publicHost {
			t.Errorf("upstream Host = %q, want public Host %q", got.host, publicHost)
		}
		if want := "http://" + publicHost; got.origin != want {
			t.Errorf("upstream Origin = %q, want safe Origin %q", got.origin, want)
		}
		if got.cookie != "" {
			t.Errorf("incoming Cookie was forwarded: %q", got.cookie)
		}
		if got.auth != "" {
			t.Errorf("incoming Authorization was forwarded: %q", got.auth)
		}
	default:
		t.Fatal("proxy did not reach the upstream server")
	}
}

func TestProxyIDEHTTPUpstreamFailureCallsOnErrorAndReturns502Or503(t *testing.T) {
	const sessionID = "ses_123"
	base := "/api/v1/vscode/" + sessionID

	// Close a real listener so the target address is valid but dialing fails.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	host, portString, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatalf("split target address: %v", err)
	}
	port := 0
	if _, err := fmt.Sscanf(portString, "%d", &port); err != nil {
		t.Fatalf("parse port %q: %v", portString, err)
	}
	if err := listener.Close(); err != nil {
		t.Fatalf("close listener: %v", err)
	}

	r := httptest.NewRequest(http.MethodGet, base+"/stable/a", nil)
	r.Host = "public.example"
	rec := httptest.NewRecorder()
	errorCalls := 0

	proxyIDEHTTP(rec, r, runner.SessionTarget{Host: host, Port: port}, base, func() {
		errorCalls++
	})

	if errorCalls != 1 {
		t.Fatalf("onError calls = %d, want 1", errorCalls)
	}
	if rec.Code != http.StatusBadGateway && rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 502 or 503", rec.Code)
	}
}

type capturedIDEWS struct {
	host   string
	origin string
}

type countingWriter struct {
	n int64
}

func (w *countingWriter) Write(p []byte) (int, error) {
	w.n += int64(len(p))
	return len(p), nil
}

func TestProxyIDEWebSocketStreamsBothWayAndClosesCleanly(t *testing.T) {
	const (
		sessionID       = "ses_123"
		publicHost      = "public.example"
		messageCount    = 3
		downstreamMsgSZ = 16 * 1024
		upstreamMsgSZ   = 16 * 1024
	)
	base := "/api/v1/vscode/" + sessionID
	wsPath := base + "/ws"
	upstreamMessage := []byte(strings.Repeat("upstream-streamed-payload-", 1024)[:upstreamMsgSZ])
	downstreamMessage := []byte(strings.Repeat("downstream-streamed-payload-", 1024)[:downstreamMsgSZ])

	captured := make(chan capturedIDEWS, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != wsPath {
			http.NotFound(w, r)
			return
		}
		upgrader := websocket.Upgrader{
			// The upstream is a test server; the proxy is responsible for
			// replacing the unsafe browser Origin before it gets here.
			CheckOrigin: func(*http.Request) bool { return true },
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upstream upgrade: %v", err)
			return
		}
		defer conn.Close()
		captured <- capturedIDEWS{host: r.Host, origin: r.Header.Get("Origin")}

		for i := 0; i < messageCount; i++ {
			messageType, reader, err := conn.NextReader()
			if err != nil {
				t.Errorf("upstream read %d: %v", i, err)
				return
			}
			if messageType != websocket.TextMessage {
				t.Errorf("upstream message type = %d, want text", messageType)
				return
			}
			// Drain the downstream frame without retaining its full payload.
			if _, err := io.CopyN(io.Discard, reader, downstreamMsgSZ); err != nil {
				t.Errorf("upstream drain %d: %v", i, err)
				return
			}
			if err := conn.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil {
				t.Errorf("upstream set write deadline: %v", err)
				return
			}
			if err := conn.WriteMessage(websocket.TextMessage, upstreamMessage); err != nil {
				t.Errorf("upstream write %d: %v", i, err)
				return
			}
		}
		_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
		if err := conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, "")); err != nil {
			t.Errorf("upstream close: %v", err)
		}
	}))
	defer upstream.Close()

	target, err := targetFromServer(upstream)
	if err != nil {
		t.Fatalf("build upstream target: %v", err)
	}

	downstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != wsPath {
			http.NotFound(w, r)
			return
		}
		proxyIDEWebSocketWithHooks(w, r, target, base, nil)
	}))
	defer downstream.Close()

	downstreamHost, err := hostPort(downstream.URL)
	if err != nil {
		t.Fatalf("parse downstream URL: %v", err)
	}
	dialer := websocket.Dialer{
		NetDial: func(_, _ string) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(testContext(t), "tcp", downstreamHost)
		},
	}
	header := http.Header{}
	header.Set("Origin", "http://"+publicHost)
	conn, resp, err := dialer.Dial("ws://"+publicHost+wsPath, header)
	if err != nil {
		body := ""
		if resp != nil {
			body = resp.Status
		}
		t.Fatalf("downstream WebSocket dial: %v (response: %q)", err, body)
	}
	defer conn.Close()

	if err := conn.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("set client write deadline: %v", err)
	}
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("set client read deadline: %v", err)
	}
	for i := 0; i < messageCount; i++ {
		if err := conn.WriteMessage(websocket.TextMessage, downstreamMessage); err != nil {
			t.Fatalf("client write %d: %v", i, err)
		}
	}
	for i := 0; i < messageCount; i++ {
		messageType, reader, err := conn.NextReader()
		if err != nil {
			t.Fatalf("client read %d: %v", i, err)
		}
		if messageType != websocket.TextMessage {
			t.Fatalf("client message type = %d, want text", messageType)
		}
		var counter countingWriter
		n, err := io.CopyN(&counter, reader, upstreamMsgSZ)
		if err != nil {
			t.Fatalf("client stream %d: %v", i, err)
		}
		if n != upstreamMsgSZ || counter.n != upstreamMsgSZ {
			t.Fatalf("client streamed %d bytes (counter %d), want %d", n, counter.n, upstreamMsgSZ)
		}
	}

	// The next read must observe the upstream's normal close, not an error or
	// an abrupt EOF. This pins a clean WebSocket shutdown through the proxy.
	_, _, err = conn.NextReader()
	if !websocket.IsCloseError(err, websocket.CloseNormalClosure) {
		t.Fatalf("close error = %v, want normal closure", err)
	}

	select {
	case got := <-captured:
		if got.host != publicHost {
			t.Errorf("upstream Host = %q, want public Host %q", got.host, publicHost)
		}
		if want := "http://" + publicHost; got.origin != want {
			t.Errorf("upstream Origin = %q, want safe Origin %q", got.origin, want)
		}
	default:
		t.Fatal("proxy did not upgrade to the upstream server")
	}
}

func TestProxyIDEWebSocketRejectsCrossOriginDownstreamUpgrade(t *testing.T) {
	const (
		sessionID  = "ses_123"
		publicHost = "public.example"
	)
	base := "/api/v1/vscode/" + sessionID
	wsPath := base + "/ws"

	upstreamHits := make(chan struct{}, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case upstreamHits <- struct{}{}:
		default:
		}
		upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		_ = conn.Close()
	}))
	defer upstream.Close()

	target, err := targetFromServer(upstream)
	if err != nil {
		t.Fatalf("build upstream target: %v", err)
	}
	downstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyIDEWebSocketWithHooks(w, r, target, base, nil)
	}))
	defer downstream.Close()

	downstreamHost, err := hostPort(downstream.URL)
	if err != nil {
		t.Fatalf("parse downstream URL: %v", err)
	}
	dialer := websocket.Dialer{
		NetDial: func(_, _ string) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(testContext(t), "tcp", downstreamHost)
		},
	}
	header := http.Header{}
	header.Set("Origin", "https://evil.example")
	conn, _, err := dialer.Dial("ws://"+publicHost+wsPath, header)
	if err == nil {
		_ = conn.Close()
		t.Fatal("cross-origin downstream upgrade succeeded, want rejection")
	}

	// Give a wrongly-permissive proxy a bounded opportunity to reveal an
	// upstream dial before the test ends; no unconditional sleep is used.
	select {
	case <-upstreamHits:
		t.Fatal("cross-origin upgrade reached the upstream IDE")
	case <-time.After(100 * time.Millisecond):
	}
}

func targetFromServer(srv *httptest.Server) (runner.SessionTarget, error) {
	host, portString, err := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		return runner.SessionTarget{}, err
	}
	var port int
	if _, err := fmt.Sscanf(portString, "%d", &port); err != nil {
		return runner.SessionTarget{}, err
	}
	return runner.SessionTarget{Host: host, Port: port}, nil
}

func hostPort(rawURL string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", err
	}
	return u.Host, nil
}

func testContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}
