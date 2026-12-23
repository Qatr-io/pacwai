package api

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"reflect"
	"syscall"
	"testing"
	"time"
)

// Pins from the aiProxyTransport spec. They are spelled out locally rather than
// referenced from production so the test fails loudly if a constant drifts.
const (
	aiProxyTransportTestDialerTimeout          = 10 * time.Second
	aiProxyTransportTestTLSHandshakeTimeout    = 10 * time.Second
	aiProxyTransportTestResponseHeaderTimeout  = 30 * time.Second
	aiProxyTransportTestMaxResponseHeaderBytes = int64(64 << 10)

	// aiProxyTransportTestDialTimeout bounds the loopback dial assertions so a
	// refusal that is implemented as a hang still fails instead of wedging CI.
	aiProxyTransportTestDialTimeout = 5 * time.Second

	// aiProxyTransportTestTLSTimeout bounds the full RoundTrip through a local
	// TLS handshake; the client's own TLSHandshakeTimeout fires first in
	// practice, so this only has to exceed it to keep failures attributable.
	aiProxyTransportTestTLSTimeout = 10 * time.Second
)

func aiProxyTransportTestNew(t *testing.T, internal []string) *aiProxyTransport {
	t.Helper()
	tr, err := newAIProxyTransport(internal)
	if err != nil {
		t.Fatalf("newAIProxyTransport(%#v) = %v, want nil", internal, err)
	}
	if tr == nil {
		t.Fatalf("newAIProxyTransport(%#v) = nil, want a transport", internal)
	}
	return tr
}

func TestAIProxyTransportConstructorAcceptsValidCIDRsAndPinsTransport(t *testing.T) {
	t.Run("accepts no CIDRs", func(t *testing.T) {
		for name, cidrs := range map[string][]string{
			"nil slice":   nil,
			"empty slice": {},
		} {
			t.Run(name, func(t *testing.T) {
				tr := aiProxyTransportTestNew(t, cidrs)
				if len(tr.internal) != 0 {
					t.Errorf("internal = %v, want no prefixes", tr.internal)
				}
			})
		}
	})

	t.Run("accepts valid explicit CIDRs", func(t *testing.T) {
		cidrs := []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "fc00::/7"}
		tr := aiProxyTransportTestNew(t, cidrs)
		if len(tr.internal) != len(cidrs) {
			t.Fatalf("len(internal) = %d, want %d", len(tr.internal), len(cidrs))
		}
		// Asserted by containment so the check survives either masked or
		// unmasked storage, and proves the CIDRs were actually kept.
		representative := map[string]string{
			"10.0.0.0/8":     "10.1.2.3",
			"172.16.0.0/12":  "172.20.1.1",
			"192.168.0.0/16": "192.168.4.4",
			"fc00::/7":       "fd12:3456::1",
		}
		for _, cidr := range cidrs {
			addr, err := netip.ParseAddr(representative[cidr])
			if err != nil {
				t.Fatalf("parse representative address for %q: %v", cidr, err)
			}
			found := false
			for _, prefix := range tr.internal {
				if prefix.Contains(addr) {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("internal = %v, has no prefix containing %s for CIDR %q", tr.internal, addr, cidr)
			}
		}
	})

	t.Run("rejects malformed CIDRs", func(t *testing.T) {
		cases := []string{
			"not-a-cidr",
			"10.0.0.0",          // missing prefix length
			"10.0.0.0/33",       // v4 prefix length out of range
			"::1/129",           // v6 prefix length out of range
			"10.0.0.0/8/8",      // two slashes
			"10.0.0.256/8",      // octet out of range
			"fc00::/7/ffff",     // malformed v6
			"http://10.0.0.0/8", // not a CIDR at all
		}
		for _, cidr := range cases {
			cidr := cidr
			t.Run(fmt.Sprintf("rejects %q", cidr), func(t *testing.T) {
				if _, err := newAIProxyTransport([]string{cidr}); err == nil {
					t.Errorf("newAIProxyTransport(%q) = nil error, want an error", cidr)
				}
			})
		}
	})

	t.Run("rejects blanket CIDRs", func(t *testing.T) {
		for _, cidr := range []string{"0.0.0.0/0", "::/0"} {
			cidr := cidr
			t.Run(fmt.Sprintf("rejects %q", cidr), func(t *testing.T) {
				if _, err := newAIProxyTransport([]string{cidr}); err == nil {
					t.Errorf("newAIProxyTransport(%q) = nil error, want an error", cidr)
				}
				// A blanket CIDR must not be accepted alongside a valid one.
				if _, err := newAIProxyTransport([]string{"10.0.0.0/8", cidr}); err == nil {
					t.Errorf("newAIProxyTransport with %q mixed in = nil error, want an error", cidr)
				}
			})
		}
	})

	t.Run("pins the underlying http.Transport", func(t *testing.T) {
		tr := aiProxyTransportTestNew(t, []string{"10.0.0.0/8"})
		transport := tr.transport
		if transport == nil {
			t.Fatal("aiProxyTransport.transport is nil, want an *http.Transport")
		}

		if transport.Proxy != nil {
			t.Error("Proxy is non-nil, want nil (HTTP_PROXY/HTTPS_PROXY must never carry proxy credentials)")
		}
		if transport.TLSClientConfig == nil {
			t.Fatal("TLSClientConfig is nil, want a *tls.Config")
		} else if transport.TLSClientConfig.MinVersion != tls.VersionTLS12 {
			t.Errorf("TLSClientConfig.MinVersion = %v (%[1]d), want tls.VersionTLS12 (%d)",
				transport.TLSClientConfig.MinVersion, tls.VersionTLS12)
		}
		if transport.TLSHandshakeTimeout != aiProxyTransportTestTLSHandshakeTimeout {
			t.Errorf("TLSHandshakeTimeout = %v, want %v",
				transport.TLSHandshakeTimeout, aiProxyTransportTestTLSHandshakeTimeout)
		}
		if transport.ResponseHeaderTimeout != aiProxyTransportTestResponseHeaderTimeout {
			t.Errorf("ResponseHeaderTimeout = %v, want %v",
				transport.ResponseHeaderTimeout, aiProxyTransportTestResponseHeaderTimeout)
		}
		if transport.MaxResponseHeaderBytes != aiProxyTransportTestMaxResponseHeaderBytes {
			t.Errorf("MaxResponseHeaderBytes = %d, want %d",
				transport.MaxResponseHeaderBytes, aiProxyTransportTestMaxResponseHeaderBytes)
		}
		if transport.DisableKeepAlives {
			t.Error("DisableKeepAlives = true, want false (streaming responses need pooled connections)")
		}
		if tr.dialer == nil {
			t.Error("dialer is nil, want a *net.Dialer")
		} else if tr.dialer.Timeout != aiProxyTransportTestDialerTimeout {
			t.Errorf("dialer.Timeout = %v, want %v", tr.dialer.Timeout, aiProxyTransportTestDialerTimeout)
		}
		if tr.lookupIP == nil {
			t.Error("lookupIP is nil, want a resolver func so DNS can be pinned and overridden")
		}
	})

	t.Run("is a RoundTripper with no total client timeout", func(t *testing.T) {
		tr := aiProxyTransportTestNew(t, nil)

		// Compile-time proof the value is usable as a bare RoundTripper. A
		// total timeout only exists on *http.Client, which has no RoundTrip
		// timeout of its own beyond cancelling the request context.
		var rt http.RoundTripper = tr
		if rt == nil {
			t.Fatal("aiProxyTransport does not satisfy http.RoundTripper")
		}

		clientType := reflect.TypeOf(&http.Client{})
		value := reflect.ValueOf(tr).Elem()
		for i := range value.NumField() {
			field := value.Type().Field(i)
			if field.Type == clientType {
				t.Errorf("field %s is an *http.Client; a client-level Timeout would cut off long-lived streaming responses", field.Name)
			}
		}
		if got := value.FieldByName("transport"); got.IsValid() && got.Type() != reflect.TypeOf(&http.Transport{}) {
			t.Errorf("transport field type = %v, want *http.Transport", got.Type())
		}
	})
}

// aiProxyTransportTestRoundTrip calls RoundTrip and converts a panic into a
// returned value. The underlying transport is deliberately nil in these tests,
// so reaching it is itself the bug: rejection must happen before any
// dereference or network call.
func aiProxyTransportTestRoundTrip(tr *aiProxyTransport, req *http.Request) (resp *http.Response, err error, panicValue any) {
	defer func() {
		if recovered := recover(); recovered != nil {
			panicValue = recovered
		}
	}()
	resp, err = tr.RoundTrip(req)
	return resp, err, nil
}

func aiProxyTransportTestRequest(t *testing.T, u *url.URL) *http.Request {
	t.Helper()
	if u == nil {
		return nil
	}
	req := &http.Request{
		Method: http.MethodPost,
		URL:    u,
		Host:   u.Host,
		Header: make(http.Header),
	}
	req.Proto = "HTTP/1.1"
	return req
}

func TestAIProxyTransportRoundTripRejectsInvalidRequestsBeforeDialing(t *testing.T) {
	cases := []struct {
		name string
		url  func(t *testing.T) *url.URL
	}{
		{
			name: "plain HTTP upstream",
			url: func(t *testing.T) *url.URL {
				return aiProxyTransportTestParse(t, "http://fake.example/v1/messages")
			},
		},
		{
			name: "missing scheme",
			url: func(t *testing.T) *url.URL {
				return &url.URL{Host: "fake.example", Path: "/v1/messages"}
			},
		},
		{
			name: "missing host",
			url: func(t *testing.T) *url.URL {
				return &url.URL{Scheme: "https", Path: "/v1/messages"}
			},
		},
		{
			name: "nil URL",
			url: func(_ *testing.T) *url.URL {
				return nil
			},
		},
		{
			name: "userinfo credentials",
			url: func(t *testing.T) *url.URL {
				return aiProxyTransportTestParse(t, "https://user:pass@fake.example/v1/messages")
			},
		},
		{
			name: "query string",
			url: func(t *testing.T) *url.URL {
				return aiProxyTransportTestParse(t, "https://fake.example/v1/messages?debug=1")
			},
		},
		{
			name: "forced empty query",
			url: func(t *testing.T) *url.URL {
				u := aiProxyTransportTestParse(t, "https://fake.example/v1/messages?")
				if !u.ForceQuery || u.RawQuery != "" {
					t.Fatalf("fixture %q did not produce ForceQuery with an empty RawQuery (ForceQuery=%v RawQuery=%q)", u.String(), u.ForceQuery, u.RawQuery)
				}
				return u
			},
		},
		{
			name: "fragment",
			url: func(t *testing.T) *url.URL {
				return aiProxyTransportTestParse(t, "https://fake.example/v1/messages#route")
			},
		},
		{
			name: "opaque form",
			url: func(t *testing.T) *url.URL {
				u := aiProxyTransportTestParse(t, "https:fake.example")
				if u.Opaque == "" {
					t.Fatalf("fixture did not produce an opaque URL (Opaque=%q Path=%q)", u.Opaque, u.Path)
				}
				return u
			},
		},
		{
			name: "double-slash path is ambiguous",
			url: func(t *testing.T) *url.URL {
				u := aiProxyTransportTestParse(t, "https://fake.example//evil.example/v1/messages")
				if u.Host != "fake.example" || u.Path != "//evil.example/v1/messages" {
					t.Fatalf("fixture did not produce a double-slash path (Host=%q Path=%q)", u.Host, u.Path)
				}
				return u
			},
		},
		{
			name: "encoded path segment",
			url: func(t *testing.T) *url.URL {
				u := aiProxyTransportTestParse(t, "https://fake.example/v%31/messages")
				if u.EscapedPath() == u.Path {
					t.Fatalf("fixture did not produce an escaped path (EscapedPath=%q Path=%q)", u.EscapedPath(), u.Path)
				}
				return u
			},
		},
		{
			name: "encoded dot-dot path",
			url: func(t *testing.T) *url.URL {
				u := aiProxyTransportTestParse(t, "https://fake.example/%2e%2e/admin")
				if u.EscapedPath() == u.Path {
					t.Fatalf("fixture did not produce an escaped path (EscapedPath=%q Path=%q)", u.EscapedPath(), u.Path)
				}
				return u
			},
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			// A nil underlying transport makes any attempt to reach the network
			// panic instead of silently issuing a request.
			tr := aiProxyTransportTestNew(t, []string{"10.0.0.0/8"})
			tr.transport = nil

			req := aiProxyTransportTestRequest(t, tc.url(t))

			resp, err, panicValue := aiProxyTransportTestRoundTrip(tr, req)
			if panicValue != nil {
				t.Fatalf("RoundTrip panicked (%v): the request reached the nil underlying transport, so it was not rejected first", panicValue)
			}
			if resp != nil {
				if resp.Body != nil {
					_ = resp.Body.Close()
				}
				t.Errorf("RoundTrip = response %v, want nil", resp.Status)
			}
			if err == nil {
				t.Error("RoundTrip = nil error, want an error for an invalid request")
			}
		})
	}
}

func aiProxyTransportTestParse(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("url.Parse(%q): %v", raw, err)
	}
	return u
}

func TestAIProxyTransportRoundTripDelegatesValidRequest(t *testing.T) {
	tr := aiProxyTransportTestNew(t, []string{"127.0.0.0/8"})
	lookups := make(chan string, 4)
	tr.lookupIP = func(_ context.Context, host string) ([]net.IPAddr, error) {
		lookups <- host
		if host != "fake.example" {
			return nil, fmt.Errorf("unexpected lookup host %q, want fake.example", host)
		}
		return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
	}
	attempts, blocked := aiProxyTransportTestBlockDials(tr)
	if blocked == nil {
		t.Fatal("could not install the test dial blocker")
	}

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://fake.example/v1/messages", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Host = "fake.example"
	resp, err := tr.RoundTrip(req)
	if resp != nil {
		if resp.Body != nil {
			_ = resp.Body.Close()
		}
		t.Fatalf("RoundTrip returned response %v with a blocked dial, want nil", resp.Status)
	}
	if !errors.Is(err, blocked) {
		t.Fatalf("RoundTrip error = %v, want the sentinel blocked-dial error (delegation did not occur)", err)
	}

	select {
	case host := <-lookups:
		if host != "fake.example" {
			t.Errorf("lookupIP received host %q, want fake.example", host)
		}
	default:
		t.Error("lookupIP was not called; a valid request was rejected before DNS resolution")
	}
	select {
	case address := <-attempts:
		if want := net.JoinHostPort("127.0.0.1", "443"); address != want {
			t.Errorf("dial address = %q, want pinned resolved address %q", address, want)
		}
	default:
		t.Error("underlying transport did not reach the pinned dialer")
	}
	if req.URL.Host != "fake.example" {
		t.Errorf("RoundTrip mutated request URL host to %q", req.URL.Host)
	}
}

// aiProxyTransportTestStartListener opens a loopback listener and reports every
// accepted connection on the returned channel. The listener is the observable
// proof of whether a dial actually happened.
func aiProxyTransportTestStartListener(t *testing.T) (address string, accepted <-chan net.Conn) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen on loopback: %v", err)
	}
	address = listener.Addr().String()

	done := make(chan struct{})
	conns := make(chan net.Conn, 8)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			select {
			case conns <- conn:
			case <-done:
				_ = conn.Close()
				return
			}
		}
	}()
	t.Cleanup(func() {
		close(done)
		_ = listener.Close()
		for {
			select {
			case conn := <-conns:
				_ = conn.Close()
			default:
				return
			}
		}
	})
	return address, conns
}

// aiProxyTransportTestBlockDials intercepts net.Dialer.Control before any
// connection is established. It lets refusal tests distinguish a policy
// refusal (no dial attempt) from a dial that merely failed in the environment.
func aiProxyTransportTestBlockDials(tr *aiProxyTransport) (<-chan string, error) {
	if tr.dialer == nil {
		return nil, errors.New("test requires a non-nil dialer")
	}
	attempts := make(chan string, 8)
	blocked := errors.New("AI proxy test dial blocked")
	tr.dialer.Control = func(_, address string, _ syscall.RawConn) error {
		attempts <- address
		return blocked
	}
	return attempts, blocked
}

func TestAIProxyTransportDialContextPinsResolvedIPToPolicyAllowedAddress(t *testing.T) {
	address, accepted := aiProxyTransportTestStartListener(t)
	_, port, err := net.SplitHostPort(address)
	if err != nil {
		t.Fatalf("split listener address %q: %v", address, err)
	}

	t.Run("dials the policy-approved resolved address and keeps the hostname for lookup", func(t *testing.T) {
		// 127.0.0.0/8 is an explicit opt-in, so loopback is permitted here.
		tr := aiProxyTransportTestNew(t, []string{"127.0.0.0/8"})
		if tr.transport == nil || tr.transport.DialContext == nil {
			t.Fatal("aiProxyTransport.transport.DialContext is nil, want a DNS-pinned dialer")
		}

		lookups := make(chan string, 4)
		tr.lookupIP = func(_ context.Context, host string) ([]net.IPAddr, error) {
			lookups <- host
			if host != "fake.example" {
				return nil, fmt.Errorf("unexpected lookup host %q, want fake.example", host)
			}
			return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
		}

		ctx, cancel := context.WithTimeout(context.Background(), aiProxyTransportTestDialTimeout)
		defer cancel()

		conn, err := tr.transport.DialContext(ctx, "tcp", net.JoinHostPort("fake.example", port))
		if err != nil {
			t.Fatalf("DialContext(fake.example:%s) = %v, want a connection to the pinned loopback address", port, err)
		}
		if conn == nil {
			t.Fatal("DialContext = nil conn with nil error, want an open connection")
		}

		select {
		case host := <-lookups:
			if host != "fake.example" {
				t.Errorf("lookupIP received host %q, want %q", host, "fake.example")
			}
		default:
			t.Error("lookupIP was never called; the dial did not pin DNS through the override")
		}

		remote, ok := conn.RemoteAddr().(*net.TCPAddr)
		if !ok {
			t.Fatalf("RemoteAddr = %v, want a *net.TCPAddr", conn.RemoteAddr())
		}
		if !remote.IP.IsLoopback() {
			t.Errorf("dialled %v, want the loopback address returned by the overridden lookup", remote.IP)
		}
		if got := fmt.Sprintf("%d", remote.Port); got != port {
			t.Errorf("dialled port %q, want %q", got, port)
		}

		// Close both ends deterministically before the subtest ends.
		if err := conn.Close(); err != nil {
			t.Errorf("close client conn: %v", err)
		}
		select {
		case serverConn := <-accepted:
			if serverConn == nil {
				t.Fatal("listener accepted a nil connection")
			}
			if err := serverConn.Close(); err != nil {
				t.Errorf("close server conn: %v", err)
			}
		case <-time.After(aiProxyTransportTestDialTimeout):
			t.Fatal("listener never observed the pinned-IP connection")
		}
	})

	t.Run("refuses a private address outside the internal opt-in before dialing", func(t *testing.T) {
		// 10.0.0.1 is outside the explicitly allowed 192.168.0.0/16. The
		// Control hook blocks any accidental dial, so this test never depends
		// on a route to a real private address.
		tr := aiProxyTransportTestNew(t, []string{"192.168.0.0/16"})
		if tr.transport == nil || tr.transport.DialContext == nil {
			t.Fatal("aiProxyTransport.transport.DialContext is nil, want a DNS-pinned dialer")
		}
		tr.lookupIP = func(_ context.Context, host string) ([]net.IPAddr, error) {
			if host != "fake.example" {
				return nil, fmt.Errorf("unexpected lookup host %q, want fake.example", host)
			}
			return []net.IPAddr{{IP: net.ParseIP("10.0.0.1")}}, nil
		}
		attempts, blocked := aiProxyTransportTestBlockDials(tr)
		if blocked == nil {
			t.Fatal("could not install the test dial blocker")
		}

		ctx, cancel := context.WithTimeout(context.Background(), aiProxyTransportTestDialTimeout)
		defer cancel()

		conn, err := tr.transport.DialContext(ctx, "tcp", net.JoinHostPort("fake.example", port))
		if err == nil {
			_ = conn.Close()
			t.Fatalf("DialContext to a private 10.0.0.1 outside the opt-in = %v, want the dial refused before connecting", conn)
		}
		select {
		case address := <-attempts:
			t.Errorf("DialContext attempted %q although the resolved address was refused", address)
		default:
		}
	})

	t.Run("refuses loopback without an internal opt-in before dialing", func(t *testing.T) {
		// The loopback listener remains open for the positive case above. A
		// Control hook now makes any accidental dial observable without relying
		// on goroutine scheduling or a real connection attempt.
		tr := aiProxyTransportTestNew(t, []string{"10.0.0.0/8"})
		if tr.transport == nil || tr.transport.DialContext == nil {
			t.Fatal("aiProxyTransport.transport.DialContext is nil, want a DNS-pinned dialer")
		}
		tr.lookupIP = func(_ context.Context, host string) ([]net.IPAddr, error) {
			if host != "fake.example" {
				return nil, fmt.Errorf("unexpected lookup host %q, want fake.example", host)
			}
			return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
		}
		attempts, blocked := aiProxyTransportTestBlockDials(tr)
		if blocked == nil {
			t.Fatal("could not install the test dial blocker")
		}

		ctx, cancel := context.WithTimeout(context.Background(), aiProxyTransportTestDialTimeout)
		defer cancel()

		conn, err := tr.transport.DialContext(ctx, "tcp", net.JoinHostPort("fake.example", port))
		if err == nil {
			_ = conn.Close()
			t.Fatal("DialContext to loopback without an internal opt-in succeeded, want it refused (loopback must require opt-in)")
		}
		select {
		case address := <-attempts:
			t.Errorf("DialContext attempted %q although loopback was refused by policy", address)
		default:
		}
	})
}

// aiProxyTransportTestCertificateAuthority mints a throwaway CA for the
// loopback TLS test. It is deterministic in shape but random in key material;
// nothing outside this test ever sees it.
func aiProxyTransportTestCertificateAuthority(t *testing.T) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate CA key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "pacwai AI proxy test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create CA certificate: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse CA certificate: %v", err)
	}
	return cert, key
}

// aiProxyTransportTestLeafCertificate mints a leaf valid only for hostname as
// a DNS SAN. It deliberately carries no IP subject alternative name, so a
// handshake that verified the certificate against the pinned 127.0.0.1
// address would fail: only the original hostname can succeed.
func aiProxyTransportTestLeafCertificate(t *testing.T, ca *x509.Certificate, caKey *ecdsa.PrivateKey, hostname string) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate leaf key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: hostname},
		DNSNames:     []string{hostname},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create leaf certificate: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse leaf certificate: %v", err)
	}
	return cert, key
}

// TestAIProxyTransportTLSServerNameUsesPinnedHostnameNotIPAddress pins that
// DNS pinning does not leak the resolved IP into the TLS layer: with the
// lookup pinned to 127.0.0.1, the handshake must still present and verify the
// certificate against the original hostname. The leaf certificate is valid
// only for the DNS name, so verification against the pinned IP would fail the
// RoundTrip, and the ServerName the server observes is asserted directly.
func TestAIProxyTransportTLSServerNameUsesPinnedHostnameNotIPAddress(t *testing.T) {
	const hostname = "pinned.example"

	caCert, caKey := aiProxyTransportTestCertificateAuthority(t)
	leafCert, leafKey := aiProxyTransportTestLeafCertificate(t, caCert, caKey, hostname)

	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{{
			Certificate: [][]byte{leafCert.Raw, caCert.Raw},
			PrivateKey:  leafKey,
		}},
		MinVersion: tls.VersionTLS12,
	})
	if err != nil {
		t.Fatalf("listen on loopback: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	_, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatalf("split listener address %q: %v", listener.Addr().String(), err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), aiProxyTransportTestTLSTimeout)
	defer cancel()

	sni := make(chan string, 1)
	serverErr := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			serverErr <- err
			return
		}
		tlsConn, ok := conn.(*tls.Conn)
		if !ok {
			_ = conn.Close()
			serverErr <- fmt.Errorf("accepted %T, want *tls.Conn", conn)
			return
		}
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			_ = tlsConn.Close()
			serverErr <- err
			return
		}
		// The ServerName the client presented is the observable proof of
		// which name the handshake pinned.
		sni <- tlsConn.ConnectionState().ServerName
		req, err := http.ReadRequest(bufio.NewReader(tlsConn))
		if err == nil {
			_, err = io.Copy(io.Discard, req.Body)
		}
		if err == nil {
			_ = req.Body.Close()
			_, err = tlsConn.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n"))
		}
		if err != nil {
			serverErr <- err
		}
		_ = tlsConn.Close()
	}()

	tr := aiProxyTransportTestNew(t, []string{"127.0.0.0/8"})
	tr.lookupIP = func(_ context.Context, host string) ([]net.IPAddr, error) {
		if host != hostname {
			return nil, fmt.Errorf("unexpected lookup host %q, want %q", host, hostname)
		}
		return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
	}
	rootCAs := x509.NewCertPool()
	rootCAs.AddCert(caCert)
	tr.transport.TLSClientConfig.RootCAs = rootCAs

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+hostname+":"+port+"/v1/messages", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := tr.RoundTrip(req)
	if err != nil {
		select {
		case serverFail := <-serverErr:
			t.Fatalf("RoundTrip = %v; the TLS server also failed: %v", err, serverFail)
		default:
			t.Fatalf("RoundTrip = %v, want success: certificate verification must use the hostname %q, not the pinned 127.0.0.1 address", err, hostname)
		}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("RoundTrip status = %d, want %d", resp.StatusCode, http.StatusOK)
	}

	select {
	case got := <-sni:
		if got != hostname {
			t.Fatalf("TLS ServerName = %q, want %q: DNS pinning to 127.0.0.1 must not replace the hostname in ServerName or certificate verification", got, hostname)
		}
	case <-serverErr:
		t.Fatal("TLS server failed before recording the ServerName")
	case <-time.After(aiProxyTransportTestTLSTimeout):
		t.Fatal("timed out waiting for the TLS server to record the ServerName")
	}
}
