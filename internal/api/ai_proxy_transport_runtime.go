package api

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"
)

const (
	aiProxyDialTimeout             = 10 * time.Second
	aiProxyResponseHeaderTimeout   = 30 * time.Second
	aiProxyMaxResponseHeaderBytes  = int64(64 << 10)
	aiProxyUpstreamKeepAlivePeriod = 30 * time.Second
)

// aiProxyTransport is a credential-independent RoundTripper. The upstream
// credential lives only in the per-request header prepared by the proxy; it is
// never stored in this transport or in a pooled connection's configuration.
type aiProxyTransport struct {
	transport *http.Transport
	lookupIP  func(context.Context, string) ([]net.IPAddr, error)
	dialer    *net.Dialer
	internal  []netip.Prefix
}

func newAIProxyDialer() *net.Dialer {
	return &net.Dialer{Timeout: aiProxyDialTimeout, KeepAlive: aiProxyUpstreamKeepAlivePeriod}
}

func newAIProxyTransport(internalCIDRs []string) (*aiProxyTransport, error) {
	internal, err := parseModelDiscoveryInternalCIDRs(internalCIDRs)
	if err != nil {
		return nil, err
	}

	tr := &aiProxyTransport{
		lookupIP: net.DefaultResolver.LookupIPAddr,
		dialer:   newAIProxyDialer(),
		internal: internal,
	}
	tr.transport = &http.Transport{
		Proxy: nil, // never use HTTP_PROXY/HTTPS_PROXY for credentialed egress
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			// Read the hooks lazily so tests can pin DNS and dial behavior before
			// the first request. Production callers configure them only at setup.
			lookupIP := tr.lookupIP
			if lookupIP == nil {
				lookupIP = net.DefaultResolver.LookupIPAddr
			}
			dialer := tr.dialer
			if dialer == nil {
				dialer = newAIProxyDialer()
			}
			// DialContext does not carry the request URL scheme. AI upstreams
			// are HTTPS-only in this slice, so pass that policy explicitly.
			return dialResolvedIPVerified(ctx, dialer, lookupIP, network, address, "https", tr.internal, aiProxyDialTimeout)
		},
		TLSClientConfig:        &tls.Config{MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout:    aiProxyDialTimeout,
		ResponseHeaderTimeout:  aiProxyResponseHeaderTimeout,
		MaxResponseHeaderBytes: aiProxyMaxResponseHeaderBytes,
		DisableCompression:     true,
		DisableKeepAlives:      false,
	}
	return tr, nil
}

// RoundTrip validates the complete upstream URL before touching the underlying
// transport. This keeps malformed or ambiguous requests fail-closed even when
// a caller accidentally supplies a nil transport in a test or error path.
func (tr *aiProxyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := validateAIProxyTransportRequest(req); err != nil {
		return nil, err
	}
	if tr == nil || tr.transport == nil {
		return nil, errors.New("AI proxy transport is unavailable")
	}
	return tr.transport.RoundTrip(req)
}

func validateAIProxyTransportRequest(req *http.Request) error {
	if req == nil || req.URL == nil {
		return errors.New("AI proxy request URL is required")
	}
	u := req.URL
	if u.Scheme != "https" || u.Host == "" || u.Hostname() == "" {
		return errors.New("AI proxy upstream must be an absolute HTTPS URL with a host")
	}
	if u.User != nil || u.Opaque != "" {
		return errors.New("AI proxy upstream must not contain userinfo or an opaque URL")
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawFragment != "" {
		return errors.New("AI proxy upstream must not contain a query or fragment")
	}
	if u.RawPath != "" || u.EscapedPath() != u.Path || strings.ContainsAny(u.Path, "%\\") {
		return errors.New("AI proxy upstream path must be canonical and unescaped")
	}
	if strings.Contains(u.Path, "//") {
		return errors.New("AI proxy upstream path must not contain empty segments")
	}
	if u.Path != "" && u.Path[0] != '/' {
		return errors.New("AI proxy upstream path must be absolute")
	}
	for _, segment := range strings.Split(u.Path, "/") {
		if segment == "." || segment == ".." {
			return errors.New("AI proxy upstream path must not contain dot segments")
		}
	}
	return nil
}
