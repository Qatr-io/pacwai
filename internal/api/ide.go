package api

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"github.com/Qatr-io/pacwai/internal/runner"
)

// This file implements the low-level IDE proxy seam for S10a/B2 §4: the
// HTTP/WebSocket reverse proxy that puts one openvscode-server pod per
// interactive agent session behind the public /api/v1/vscode/{sessionId} base
// path. Everything here is transport plumbing — path confinement, credential
// stripping, origin safety, redirect re-anchoring, bounded streaming and clean
// shutdown. Authentication, IDE-cookie verification, target resolution/caching
// and the live-connection registry live in the higher-level handler that calls
// into these functions (see ideWebSocketHooks).

const (
	// ideRoutePrefix is the fixed public base-path prefix. The session id is
	// the single segment that follows it, so a session's base path is
	// ideRoutePrefix + sessionID and every proxied path must sit under it.
	ideRoutePrefix = "/api/v1/vscode/"

	// ideCookiePrefix names the per-session HttpOnly cookie that guards the
	// proxy. It is scoped to the session base path by the handshake handler.
	ideCookiePrefix = "pacwai_ide_"

	// ideWSReadLimit bounds a single WebSocket message in either direction.
	// openvscode-server frames editor/terminal traffic in small chunks, so a
	// few MiB is generous; the bound exists so a malformed or hostile peer
	// cannot make the proxy buffer an unbounded message.
	ideWSReadLimit = 4 << 20

	// ideWSReadTimeout is the idle read deadline. It is reset on traffic and on
	// pings/pongs; expiry means the peer went silent despite keepalive pings,
	// so the connection is reaped (Gorilla marks a timed-out connection corrupt).
	ideWSReadTimeout = 75 * time.Second

	// ideWSWriteTimeout bounds each individual write (data frames and control
	// frames) so a stalled peer cannot block a pump goroutine indefinitely.
	ideWSWriteTimeout = 10 * time.Second

	// ideWSPingInterval is the keepalive ping cadence. It is comfortably below
	// ideWSReadTimeout so a live peer pongs several times before the read
	// deadline could expire, while a dead peer is reaped after ~2 missed pings.
	ideWSPingInterval = 25 * time.Second

	// ideWSHandshakeTimeout bounds both the downstream upgrade write and the
	// upstream dial, so a stuck peer cannot hold a handler goroutine.
	ideWSHandshakeTimeout = 10 * time.Second

	// ideWSDefaultValidateInterval is the period between full-access
	// validations when ideWebSocketHooks.ValidateInterval is zero. It is capped
	// by the scheduler interval so revocation propagates promptly.
	ideWSDefaultValidateInterval = 15 * time.Second

	// ideHTTPDialTimeout bounds connecting to a session pod. The target was
	// already readiness-checked by the runner, so this only guards a pod that
	// died between resolution and the request.
	ideHTTPDialTimeout = 10 * time.Second
)

// ideHTTPTransport is the shared RoundTripper for proxyIDEHTTP. It is a
// package-level value so connections to session pods are pooled across
// requests; the dial timeout is the only hard bound (no response-header
// timeout, so a slow-but-live asset response is never truncated).
var ideHTTPTransport = &http.Transport{
	DialContext: (&net.Dialer{
		Timeout:   ideHTTPDialTimeout,
		KeepAlive: 30 * time.Second,
	}).DialContext,
	TLSHandshakeTimeout:   ideHTTPDialTimeout,
	ExpectContinueTimeout: 1 * time.Second,
	MaxIdleConns:          256,
	MaxIdleConnsPerHost:   64,
	IdleConnTimeout:       90 * time.Second,
}

// ideCookieName returns the name of the per-session IDE cookie. The session id
// is embedded so a cookie minted for one session is never sent to another.
func ideCookieName(sessionID string) string {
	return ideCookiePrefix + sessionID
}

// validIDEBPath reports whether path is confined to the session's base path
// "/api/v1/vscode/"+sessionID: the exact base, the base with one optional
// trailing slash, or a nested path beneath it.
//
// The check is deliberately performed on the ESCAPED path (callers pass
// r.URL.EscapedPath()), because a decoded-path check can be fooled by percent
// encoding. Any "%" is rejected outright: an encoded dot (%2e/%2E), slash
// (%2f) or backslash (%5c) can smuggle a traversal or a cross-session hop past
// a router that cleans the decoded form, and no legitimate asset path under the
// base needs encoding. Case-insensitivity is therefore moot — every "%" is
// refused. The remaining forms are rejected structurally: a different session
// id or a prefix collision (…/ses_123-extra/…) fails the base-prefix test, and
// unclean paths (".", "..", repeated slashes) fail path.Clean.
func validIDEBPath(rawPath, sessionID string) bool {
	if !validIDESessionID(sessionID) || rawPath == "" || !strings.HasPrefix(rawPath, "/") {
		return false
	}
	// Reject every percent-encoded path segment. In addition to traversal,
	// encoded slashes and backslashes can be decoded differently by chi and the
	// upstream server. No openvscode asset beneath this base needs encoding.
	if strings.ContainsAny(rawPath, "%\\?#") || strings.ContainsFunc(rawPath, func(r rune) bool {
		return r < 0x20 || r == 0x7f
	}) {
		return false
	}
	base := ideRoutePrefix + sessionID
	if rawPath != base && !strings.HasPrefix(rawPath, base+"/") {
		return false
	}
	// Strip at most one trailing slash, then require the path to already be
	// cleaned: this rejects "..", "." and "//" segments without punishing the
	// single optional trailing slash the base allows.
	candidate := strings.TrimSuffix(rawPath, "/")
	if candidate == "" {
		candidate = base
	}
	return path.Clean(candidate) == candidate
}

// validIDESessionID keeps the session id to one safe URL path segment. Session
// ids are generated by pacwai, but validating the input here also protects the
// low-level proxy if it is ever called with a hand-built base path.
func validIDESessionID(sessionID string) bool {
	if sessionID == "" || sessionID == "." || sessionID == ".." || strings.ContainsAny(sessionID, "/\\%?#") {
		return false
	}
	return !strings.ContainsFunc(sessionID, func(r rune) bool { return r < 0x20 || r == 0x7f })
}

// ideSessionIDFromBase extracts the session id from a base path of the form
// "/api/v1/vscode/{sessionId}". It returns "" when the base does not use the
// fixed prefix or contains more than one segment, so callers fail closed on a
// misconfigured route.
func ideSessionIDFromBase(basePath string) string {
	if !strings.HasPrefix(basePath, ideRoutePrefix) {
		return ""
	}
	sessionID := strings.TrimSuffix(strings.TrimPrefix(basePath, ideRoutePrefix), "/")
	if !validIDESessionID(sessionID) {
		return ""
	}
	return sessionID
}

func publicHost(r *http.Request) string {
	if r.Host != "" {
		return r.Host
	}
	if r.URL != nil {
		return r.URL.Host
	}
	return ""
}

func publicScheme(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil || (r.URL != nil && r.URL.Scheme == "https") {
		scheme = "https"
	}
	if r.TLS == nil && r.Header != nil {
		if values := r.Header.Values("X-Forwarded-Proto"); len(values) == 1 {
			forwarded := strings.ToLower(strings.TrimSpace(values[0]))
			if forwarded == "http" || forwarded == "https" {
				scheme = forwarded
			}
		}
	}
	return scheme
}

// publicOrigin returns the scheme://host origin a client actually used to reach
// the API. r.Host is preferred (it is the public host as seen by the client).
// A single X-Forwarded-Proto value is honoured only when the request did not
// arrive directly over TLS; this keeps the public https origin correct behind
// the usual TLS-terminating ingress without trusting arbitrary forwarded hosts.
func publicOrigin(r *http.Request) string {
	return publicScheme(r) + "://" + publicHost(r)
}

// ideCheckOrigin is the safe downstream-upgrade origin check. A browser always
// sends Origin on a WebSocket handshake; it must be a well-formed HTTP(S)
// origin with the same scheme and host as the public request origin. Non-browser
// clients that omit Origin are allowed (they hold the IDE cookie regardless).
func ideCheckOrigin(r *http.Request) bool {
	origins := r.Header.Values("Origin")
	if len(origins) == 0 {
		return true
	}
	if len(origins) != 1 {
		return false
	}
	u, err := url.Parse(strings.TrimSpace(origins[0]))
	if err != nil || u.Scheme == "" || u.Host == "" || u.User != nil || u.Opaque != "" ||
		(u.Scheme != "http" && u.Scheme != "https") || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	public, err := url.Parse(publicOrigin(r))
	if err != nil || public.Host == "" {
		return false
	}
	return strings.EqualFold(u.Host, public.Host) && u.Scheme == public.Scheme
}

// validIDETargetHost rejects URL delimiters and whitespace before a target is
// turned into a network address. PodIPs, including IPv6, and ordinary DNS names
// remain supported; bracketed IPv6 is not a runner SessionTarget representation.
func validIDETargetHost(host string) bool {
	if host == "" || strings.ContainsAny(host, "/\\@?#[]% \t\r\n") {
		return false
	}
	return !strings.Contains(host, ":") || net.ParseIP(host) != nil
}

// cleanIDEDecodedPath returns the canonical decoded path used on the upstream
// wire. A single trailing slash is preserved because openvscode treats the base
// directory and its slash form differently.
func cleanIDEDecodedPath(rawPath string) string {
	cleaned := path.Clean(rawPath)
	if strings.HasSuffix(rawPath, "/") && cleaned != "/" && !strings.HasSuffix(cleaned, "/") {
		cleaned += "/"
	}
	return cleaned
}

// proxyIDEHTTP reverse-proxies one HTTP request to the session pod at target,
// preserving the request path and query while stripping everything that must
// not cross the proxy boundary. onError is invoked exactly once when the
// upstream cannot be reached, and the client receives 502.
//
// Security posture (S10a/B2 §4):
//   - The public r.Host is preserved so openvscode-server emits Location and
//     asset URLs under the public origin, and a safe Origin derived from it
//     replaces any client-supplied one.
//   - Incoming Cookie and Authorization (the pacwai login credential) are
//     never forwarded; the IDE authenticates via its own scoped cookie only.
//   - Upstream Set-Cookie is dropped so pod-internal cookies never reach the
//     browser.
//   - Absolute/root-relative Location values are re-anchored onto the session
//     base path and public origin so a redirect cannot leak the pod address or
//     drop the scoped cookie; values that cannot be mapped safely are dropped.
//   - The outbound RawPath is cleared so the wire form can never retain an
//     encoded traversal (%2e%2e, %2f) even if an unvalidated path reached here.
func proxyIDEHTTP(w http.ResponseWriter, r *http.Request, target runner.SessionTarget, basePath string, onError func()) {
	sessionID := ideSessionIDFromBase(basePath)
	if sessionID == "" || !validIDEBPath(r.URL.Path, sessionID) || !validIDEBPath(r.URL.EscapedPath(), sessionID) {
		http.Error(w, "invalid IDE path", http.StatusBadRequest)
		return
	}
	if err := validateIDESessionTarget(target); err != nil {
		if onError != nil {
			onError()
		}
		http.Error(w, "IDE upstream unavailable", http.StatusServiceUnavailable)
		return
	}
	origin := publicOrigin(r)
	targetHost := net.JoinHostPort(target.Host, strconv.Itoa(target.Port))

	proxy := &httputil.ReverseProxy{
		Transport: ideHTTPTransport,
		Director: func(outreq *http.Request) {
			outreq.URL.Scheme = "http"
			outreq.URL.Host = targetHost
			// Forward only the canonical decoded path. Clearing RawPath is
			// essential: RequestURI() would otherwise reuse an encoded path.
			outreq.URL.Path = cleanIDEDecodedPath(r.URL.Path)
			outreq.URL.RawPath = ""
			outreq.Host = publicHost(r)
			stripIDEHopByHopHeaders(outreq.Header)
			stripIDEForwardingHeaders(outreq.Header)
			// Never forward pacwai credentials or the browser's untrusted Origin.
			outreq.Header.Del("Cookie")
			outreq.Header.Del("Authorization")
			// Replace, rather than trust, forwarding metadata so openvscode
			// generates public absolute URLs behind a TLS terminator too.
			outreq.Header.Set("X-Forwarded-Host", publicHost(r))
			outreq.Header.Set("X-Forwarded-Proto", publicScheme(r))
			outreq.Header.Set("Origin", origin)
		},
		ModifyResponse: func(res *http.Response) error {
			// The IDE cookie is scoped to pacwai; pod-internal cookies must not
			// reach the browser.
			res.Header.Del("Set-Cookie")
			if locs := res.Header.Values("Location"); len(locs) > 0 {
				res.Header.Del("Location")
				// Location is a singleton header. Ambiguous duplicates and
				// unsafe values are dropped rather than forwarded.
				if len(locs) == 1 {
					if mapped, ok := rewriteIDELocation(locs[0], basePath, origin); ok {
						res.Header.Set("Location", mapped)
					}
				}
			}
			return nil
		},
		ErrorHandler: func(rw http.ResponseWriter, _ *http.Request, _ error) {
			if onError != nil {
				onError()
			}
			http.Error(rw, "IDE upstream unavailable", http.StatusBadGateway)
		},
	}
	proxy.ServeHTTP(w, r)
}

// stripIDEHopByHopHeaders removes connection-scoped headers, including any
// additional fields named by Connection, before the request crosses the pod
// boundary. ReverseProxy adds its own forwarding information afterwards.
func stripIDEHopByHopHeaders(header http.Header) {
	for _, value := range header.Values("Connection") {
		for _, name := range strings.Split(value, ",") {
			header.Del(strings.TrimSpace(name))
		}
	}
	for _, name := range []string{
		"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate",
		"Proxy-Authorization", "TE", "Trailer", "Transfer-Encoding", "Upgrade",
	} {
		header.Del(name)
	}
}

// stripIDEForwardingHeaders removes all client-supplied forwarding metadata.
// openvscode gives special meaning to X-Original-Host, X-Forwarded-Port and
// X-Forwarded-Prefix; trusting any of them would let a browser influence the
// host, scheme or URLs that the IDE generates. ReverseProxy adds a fresh
// X-Forwarded-For after the Director returns, and the two safe values below
// are set explicitly by proxyIDEHTTP.
func stripIDEForwardingHeaders(header http.Header) {
	for name := range header {
		lower := strings.ToLower(name)
		if strings.HasPrefix(lower, "x-forwarded-") || lower == "x-original-host" || lower == "forwarded" {
			header.Del(name)
		}
	}
}

// rewriteIDELocation re-anchors an upstream Location header onto the public
// origin and the session base path. It returns ok=false when the value cannot
// be mapped safely (empty, unparseable, or a non-HTTP scheme such as
// javascript:), in which case the caller drops the header.
//
// Mapping rule: a path already under the base path is kept as-is; any other
// path is placed under the base path. The scheme and host are always replaced
// with the public origin, so neither the pod address nor a foreign host can
// survive into the client-visible redirect.
func rewriteIDELocation(loc, basePath, origin string) (string, bool) {
	loc = strings.TrimSpace(loc)
	sessionID := ideSessionIDFromBase(basePath)
	if loc == "" || sessionID == "" || strings.HasPrefix(loc, "//") {
		return "", false
	}
	u, err := url.Parse(loc)
	if err != nil || u.User != nil || u.Opaque != "" ||
		(u.Scheme != "" && u.Scheme != "http" && u.Scheme != "https") {
		return "", false
	}
	public, err := url.Parse(origin)
	if err != nil || public.Scheme == "" || public.Host == "" || public.User != nil || public.Path != "" {
		return "", false
	}

	// Work with both decoded and escaped forms. The final validation rejects
	// dot segments, backslashes, controls and every percent encoding, so an
	// upstream cannot smuggle a traversal through either representation.
	decodedPath := u.Path
	escapedPath := u.EscapedPath()
	if decodedPath == "" {
		decodedPath = "/"
		escapedPath = "/"
	}
	rootRelative := strings.HasPrefix(loc, "/") || u.IsAbs() || u.Host != ""
	if rootRelative {
		if !strings.HasPrefix(decodedPath, "/") || !strings.HasPrefix(escapedPath, "/") {
			return "", false
		}
	} else {
		// Relative references are anchored beneath the IDE base as well. A
		//../reference remains beneath base/../ and is rejected by the checks
		// below instead of escaping the session scope.
		decodedPath = joinIDEBPath(basePath, decodedPath)
		escapedPath = joinIDEBPath(basePath, escapedPath)
	}
	if decodedPath != basePath && !strings.HasPrefix(decodedPath, basePath+"/") {
		decodedPath = joinIDEBPath(basePath, decodedPath)
		escapedPath = joinIDEBPath(basePath, escapedPath)
	}
	if !validIDEBPath(decodedPath, sessionID) || !validIDEBPath(escapedPath, sessionID) {
		return "", false
	}

	out := *public
	out.Path = decodedPath
	out.RawPath = ""
	out.RawQuery = u.RawQuery
	out.ForceQuery = u.ForceQuery
	out.Fragment = u.Fragment
	out.RawFragment = ""
	return out.String(), true
}

func joinIDEBPath(basePath, element string) string {
	if element == "" || element == "/" {
		return basePath + "/"
	}
	if strings.HasPrefix(element, "/") {
		return basePath + element
	}
	return basePath + "/" + element
}

// ideWebSocketHooks are optional callbacks the higher-level IDE handler uses to
// manage a live proxied session. All fields are optional; a nil hooks (or a nil
// field) simply disables that behavior. The hooks are invoked from the handler
// goroutine that owns the connection, so OnOpen/OnClose are always paired and
// race-free from the proxy's side.
type ideWebSocketHooks struct {
	// OnOpen is called with the downstream connection once the session is fully
	// established (downstream upgraded AND upstream dialed). The handler uses it
	// to register the live socket for logout/revocation.
	OnOpen func(*websocket.Conn)

	// OnClose is called with the same downstream connection on every exit that
	// followed OnOpen, and never otherwise — so the handler can unregister
	// without shared mutable state. It is registered as a defer immediately
	// after OnOpen runs, which guarantees the pairing on the owner goroutine.
	OnClose func(*websocket.Conn)

	// Validate re-runs the full request-time access check (actor active,
	// workspace/project membership, session owner/project, session running)
	// against the claims/session captured when the request arrived. A non-nil
	// error means the grant was revoked, so both sides are torn down.
	Validate func(context.Context) error

	// ValidateInterval is the period between Validate runs. Zero selects the
	// safe default (ideWSDefaultValidateInterval).
	ValidateInterval time.Duration

	// OnError is invoked at most once when the upstream IDE connection fails:
	// at dial time, or when the upstream stream breaks abnormally (not a clean
	// close, not a client disconnect, not the proxy's own shutdown). The handler
	// uses it to invalidate the cached target so the next request re-resolves.
	OnError func()
}

// proxyIDEWebSocketWithHooks proxies a WebSocket upgrade to the session pod at
// target and, when hooks are supplied, brackets the live session with them.
//
// Ordering is deliberate (S10a/B2 §4):
//  1. The path and target are confined and validated before any dial.
//  2. A cross-origin downstream upgrade is rejected BEFORE any upstream dial.
//  3. The upstream is dialed over ws:// with the public Host, a safe Origin,
//     no pacwai credentials, and all requested subprotocols.
//  4. The downstream is upgraded only after the upstream is ready, using the
//     subprotocol actually selected by the upstream.
//  5. Only then are the hooks opened and streaming begins.
//
// Both directions stream via NextReader/NextWriter + io.Copy (never buffering a
// whole message), under bounded read limits and reset-on-traffic deadlines, with
// keepalive pings so idle connections survive and dead peers are reaped. A
// peer close frame is propagated to the other side so a normal closure is
// observed as a clean close, and both connections are closed on every exit.
func proxyIDEWebSocketWithHooks(w http.ResponseWriter, r *http.Request, target runner.SessionTarget, basePath string, hooks *ideWebSocketHooks) {
	sessionID := ideSessionIDFromBase(basePath)
	if sessionID == "" || !validIDEBPath(r.URL.Path, sessionID) || !validIDEBPath(r.URL.EscapedPath(), sessionID) {
		http.Error(w, "invalid IDE path", http.StatusBadRequest)
		return
	}
	if err := validateIDESessionTarget(target); err != nil {
		if hooks != nil && hooks.OnError != nil {
			hooks.OnError()
		}
		http.Error(w, "IDE upstream unavailable", http.StatusServiceUnavailable)
		return
	}
	if !ideCheckOrigin(r) {
		http.Error(w, "cross-origin IDE upgrade rejected", http.StatusForbidden)
		return
	}

	// OnError fires at most once per proxied session, whether the failure is at
	// dial time or mid-stream.
	var reportUpstreamErr sync.Once
	fireOnError := func() {
		if hooks != nil && hooks.OnError != nil {
			reportUpstreamErr.Do(hooks.OnError)
		}
	}

	requestedProtocols := websocket.Subprotocols(r)
	up, err := ideDialWebSocketUpstream(r, target, strings.Join(requestedProtocols, ", "))
	if err != nil {
		fireOnError()
		http.Error(w, "IDE upstream unavailable", http.StatusBadGateway)
		return
	}

	var down *websocket.Conn
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	var closeOnce sync.Once
	closeBoth := func() {
		closeOnce.Do(func() {
			if down != nil {
				_ = down.Close()
			}
			_ = up.Close()
		})
	}
	defer closeBoth()

	selectedProtocol := up.Subprotocol()
	if selectedProtocol != "" && !ideContainsProtocol(requestedProtocols, selectedProtocol) {
		http.Error(w, "IDE upstream selected an unrequested subprotocol", http.StatusBadGateway)
		return
	}
	responseHeader := http.Header{}
	upgrader := websocket.Upgrader{
		CheckOrigin:      ideCheckOrigin,
		HandshakeTimeout: ideWSHandshakeTimeout,
	}
	if selectedProtocol != "" {
		upgrader.Subprotocols = []string{selectedProtocol}
		responseHeader.Set("Sec-WebSocket-Protocol", selectedProtocol)
	}
	down, err = upgrader.Upgrade(w, r, responseHeader)
	if err != nil {
		return // Upgrade already wrote the HTTP error response.
	}

	// Hooks bracket the streaming session. OnClose is deferred here — right
	// after OnOpen — so it runs exactly once on every exit that followed OnOpen
	// and never when OnOpen was not called.
	if hooks != nil && hooks.OnOpen != nil {
		hooks.OnOpen(down)
		defer func() {
			if hooks.OnClose != nil {
				hooks.OnClose(down)
			}
		}()
	}
	if hooks != nil && hooks.Validate != nil {
		interval := hooks.ValidateInterval
		if interval <= 0 {
			interval = ideWSDefaultValidateInterval
		}
		go ideValidateWebSocket(ctx, interval, hooks.Validate, closeBoth)
	}

	down.SetReadLimit(ideWSReadLimit)
	up.SetReadLimit(ideWSReadLimit)
	_ = down.SetReadDeadline(time.Now().Add(ideWSReadTimeout))
	_ = up.SetReadDeadline(time.Now().Add(ideWSReadTimeout))
	// A pong proves the peer is alive; refresh the idle read deadline so an idle
	// but live connection is not reaped. (Gorilla's default ping handler already
	// answers peer pings; overriding it would risk dropping that auto-pong.)
	down.SetPongHandler(ideWSPongHandler(down))
	up.SetPongHandler(ideWSPongHandler(up))

	// Keepalive pings keep idle connections alive and let a dead peer's read
	// deadline expire. The goroutine exits on ctx.Done; WriteControl is bounded
	// and fails immediately once the sockets are closed, so the wait below is
	// prompt and there is no goroutine leak.
	pingDone := make(chan struct{})
	go func() {
		defer close(pingDone)
		ticker := time.NewTicker(ideWSPingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				_ = down.WriteControl(websocket.PingMessage, nil, time.Now().Add(ideWSWriteTimeout))
				_ = up.WriteControl(websocket.PingMessage, nil, time.Now().Add(ideWSWriteTimeout))
			}
		}
	}()

	streamIDEWebSocket(down, up, fireOnError)

	// Deterministic teardown: close sockets, stop the keepalive, then reap it.
	closeBoth()
	cancel()
	<-pingDone
}

func ideContainsProtocol(protocols []string, want string) bool {
	for _, protocol := range protocols {
		if protocol == want {
			return true
		}
	}
	return false
}

// ideDialWebSocketUpstream dials the session pod's IDE over ws://, presenting
// the public Host and a safe Origin derived from it, plus the negotiated
// subprotocol when there is one. It never forwards pacwai cookies or
// Authorization headers.
func ideDialWebSocketUpstream(r *http.Request, target runner.SessionTarget, subprotocol string) (*websocket.Conn, error) {
	u := &url.URL{
		Scheme:   "ws",
		Host:     net.JoinHostPort(target.Host, strconv.Itoa(target.Port)),
		Path:     cleanIDEDecodedPath(r.URL.Path),
		RawQuery: r.URL.RawQuery,
	}
	header := http.Header{}
	header.Set("Host", publicHost(r))
	header.Set("Origin", publicOrigin(r))
	if subprotocol != "" {
		header.Set("Sec-WebSocket-Protocol", subprotocol)
	}
	dialer := websocket.Dialer{HandshakeTimeout: ideWSHandshakeTimeout}
	conn, resp, err := dialer.DialContext(r.Context(), u.String(), header)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		return nil, err
	}
	return conn, nil
}

// ideWSPongHandler returns a pong handler that refreshes the idle read deadline
// on conn, proving the peer is alive.
func ideWSPongHandler(conn *websocket.Conn) func(string) error {
	return func(string) error {
		_ = conn.SetReadDeadline(time.Now().Add(ideWSReadTimeout))
		return nil
	}
}

// ideValidateWebSocket runs validate every interval until the session context is
// cancelled (connection closed) or validate reports a revocation, in which case
// closeBoth tears the connection down.
func ideValidateWebSocket(ctx context.Context, interval time.Duration, validate func(context.Context) error, closeBoth func()) {
	if interval <= 0 {
		interval = ideWSDefaultValidateInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := validate(ctx); err != nil {
				closeBoth()
				return
			}
		}
	}
}

// ideDeadlineReader refreshes the idle read deadline on every chunk, so a
// long but active message is not killed by a deadline set only at message start.
type ideDeadlineReader struct {
	conn   *websocket.Conn
	reader io.Reader
}

func (r *ideDeadlineReader) Read(p []byte) (int, error) {
	_ = r.conn.SetReadDeadline(time.Now().Add(ideWSReadTimeout))
	return r.reader.Read(p)
}

// ideDeadlineWriter applies the same reset-on-traffic rule to data frames.
type ideDeadlineWriter struct {
	conn   *websocket.Conn
	writer io.Writer
}

func (w *ideDeadlineWriter) Write(p []byte) (int, error) {
	_ = w.conn.SetWriteDeadline(time.Now().Add(ideWSWriteTimeout))
	return w.writer.Write(p)
}

// streamIDEWebSocket pumps messages in both directions until either side ends,
// then closes both connections and waits for both pumps to return (no goroutine
// leak). onUpstreamFailure is invoked at most once when the upstream stream
// breaks abnormally — a non-close error while the proxy has not itself begun
// shutdown — so a client disconnect or a clean close never trips it.
//
// Each connection has exactly one writer goroutine (its direction's pump),
// preserving Gorilla's one-reader/one-writer contract; close-frame propagation
// uses WriteControl, which Gorilla serializes against data writes.
func streamIDEWebSocket(down, up *websocket.Conn, onUpstreamFailure func()) {
	var shuttingDown atomic.Bool
	var wg sync.WaitGroup
	ended := make(chan struct{})
	var endOnce sync.Once
	signalEnd := func() {
		endOnce.Do(func() {
			// Mark shutdown before the other pump observes the sockets closing,
			// so a client disconnect is not reported as an upstream failure.
			shuttingDown.Store(true)
			close(ended)
		})
	}

	pump := func(src, dst *websocket.Conn, fromUpstream bool) {
		defer wg.Done()
		defer signalEnd()
		fail := func() {
			if fromUpstream && !shuttingDown.Load() && onUpstreamFailure != nil {
				onUpstreamFailure()
			}
		}
		for {
			_ = src.SetReadDeadline(time.Now().Add(ideWSReadTimeout))
			messageType, reader, err := src.NextReader()
			if err != nil {
				var closeErr *websocket.CloseError
				if errors.As(err, &closeErr) {
					// Propagate a clean close so the peer observes a normal
					// closure rather than an abrupt EOF.
					_ = dst.WriteControl(websocket.CloseMessage,
						websocket.FormatCloseMessage(closeErr.Code, closeErr.Text),
						time.Now().Add(ideWSWriteTimeout))
				} else {
					fail()
				}
				return
			}
			_ = dst.SetWriteDeadline(time.Now().Add(ideWSWriteTimeout))
			writer, err := dst.NextWriter(messageType)
			if err != nil {
				fail()
				return
			}
			_, copyErr := io.Copy(
				&ideDeadlineWriter{conn: dst, writer: writer},
				&ideDeadlineReader{conn: src, reader: reader},
			)
			closeErr := writer.Close()
			if copyErr != nil || closeErr != nil {
				_ = writer.Close()
				fail()
				return
			}
		}
	}

	wg.Add(2)
	go pump(up, down, true)
	go pump(down, up, false)

	<-ended
	_ = down.Close()
	_ = up.Close()
	wg.Wait()
}
