package api

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/Qatr-io/pacwai/internal/runner"
)

func ideProxyDialer(t *testing.T, server *httptest.Server) websocket.Dialer {
	t.Helper()
	host, err := hostPort(server.URL)
	if err != nil {
		t.Fatalf("hostPort: %v", err)
	}
	return websocket.Dialer{
		NetDial: func(_, _ string) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(testContext(t), "tcp", host)
		},
	}
}

func TestProxyIDEWebSocketRejectsInvalidTargetBeforeUpgrade(t *testing.T) {
	const (
		sessionID = "ses_123"
		wsPath    = "/api/v1/vscode/ses_123/ws"
	)
	var errorCalls atomic.Int32
	downstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyIDEWebSocketWithHooks(w, r, runner.SessionTarget{}, ideBasePath(sessionID), &ideWebSocketHooks{
			OnError: func() { errorCalls.Add(1) },
		})
	}))
	defer downstream.Close()

	dialer := ideProxyDialer(t, downstream)
	header := http.Header{"Origin": []string{"http://public.example"}}
	conn, resp, err := dialer.Dial("ws://public.example"+wsPath, header)
	if conn != nil {
		_ = conn.Close()
		t.Fatal("WebSocket with an empty target upgraded successfully")
	}
	if err == nil || resp == nil || resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("dial error = %v, response = %+v; want 503", err, resp)
	}
	if resp.Body != nil {
		_ = resp.Body.Close()
	}
	if got := errorCalls.Load(); got != 1 {
		t.Fatalf("OnError calls = %d, want 1", got)
	}
}

func TestProxyIDEWebSocketPropagatesSelectedSubprotocol(t *testing.T) {
	const (
		sessionID = "ses_123"
		wsPath    = "/api/v1/vscode/ses_123/ws"
	)
	upstreamProtocols := make(chan string, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamProtocols <- r.Header.Get("Sec-WebSocket-Protocol")
		upgrader := websocket.Upgrader{
			Subprotocols: []string{"chat"},
			CheckOrigin:  func(*http.Request) bool { return true },
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		if err := conn.WriteMessage(websocket.TextMessage, []byte("ok")); err != nil {
			return
		}
		_, _, _ = conn.NextReader()
	}))
	defer upstream.Close()
	target, err := targetFromServer(upstream)
	if err != nil {
		t.Fatalf("targetFromServer: %v", err)
	}

	downstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyIDEWebSocketWithHooks(w, r, target, ideBasePath(sessionID), nil)
	}))
	defer downstream.Close()
	dialer := ideProxyDialer(t, downstream)
	dialer.Subprotocols = []string{"chat"}
	header := http.Header{"Origin": []string{"http://public.example"}}
	conn, _, err := dialer.Dial("ws://public.example"+wsPath, header)
	if err != nil {
		t.Fatalf("WebSocket dial: %v", err)
	}
	defer conn.Close()
	if got := conn.Subprotocol(); got != "chat" {
		t.Fatalf("downstream subprotocol = %q, want chat", got)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	messageType, message, err := conn.ReadMessage()
	if err != nil || messageType != websocket.TextMessage || string(message) != "ok" {
		t.Fatalf("read = (%d, %q, %v), want text ok", messageType, message, err)
	}
	select {
	case got := <-upstreamProtocols:
		if got != "chat" {
			t.Fatalf("upstream subprotocol header = %q, want chat", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("upstream did not receive the subprotocol")
	}
}

func TestProxyIDEWebSocketValidationRevokesSocket(t *testing.T) {
	const (
		sessionID = "ses_123"
		wsPath    = "/api/v1/vscode/ses_123/ws"
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			if _, _, err := conn.NextReader(); err != nil {
				return
			}
		}
	}))
	defer upstream.Close()
	target, err := targetFromServer(upstream)
	if err != nil {
		t.Fatalf("targetFromServer: %v", err)
	}

	var validations atomic.Int32
	downstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyIDEWebSocketWithHooks(w, r, target, ideBasePath(sessionID), &ideWebSocketHooks{
			ValidateInterval: 20 * time.Millisecond,
			Validate: func(_ context.Context) error {
				validations.Add(1)
				return errors.New("access revoked")
			},
		})
	}))
	defer downstream.Close()
	dialer := ideProxyDialer(t, downstream)
	header := http.Header{"Origin": []string{"http://public.example"}}
	conn, _, err := dialer.Dial("ws://public.example"+wsPath, header)
	if err != nil {
		t.Fatalf("WebSocket dial: %v", err)
	}
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, _, err := conn.NextReader(); err == nil {
		t.Fatal("socket remained open after access validation failed")
	}
	if got := validations.Load(); got == 0 {
		t.Fatal("periodic validator was never called")
	}
}
