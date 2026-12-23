package api

import (
	"errors"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"strings"
)

const aiProxyMaxBodyBytes = 8 << 20

// aiProxyUpstreamState is the server-side, per-request resolution result. It
// deliberately contains no client-supplied destination and no token: the
// credential is used only to construct the upstream request in this package.
type aiProxyUpstreamState struct {
	BaseURL      string
	ProviderType string
	Credential   string
	Keyless      bool
}

// serveAIProxy proxies one already authorized request. Authorization and
// session/provider revalidation belong to requireAIProxy; this function pins
// the route, destination, protocol and credential state before dialing.
func serveAIProxy(w http.ResponseWriter, r *http.Request, state *aiProxyUpstreamState, transport http.RoundTripper) {
	if state == nil || transport == nil {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	route, ok := parseAIProxyRoute(r)
	if !ok {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	target, err := buildAIProxyUpstreamURL(state.BaseURL, route, state.ProviderType)
	if err != nil {
		// The route is client-controlled, but the pinned destination and
		// credential state are server configuration. Do not misreport a broken
		// provider as a client error that OpenCode will not retry.
		slog.Error("AI proxy upstream destination refused", "route", route, "err", err)
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	headers, err := prepareAIProxyUpstreamHeaders(r.Header, state.ProviderType, state.Credential, state.Keyless)
	if err != nil {
		slog.Error("AI proxy upstream credential state refused", "route", route, "err", err)
		w.WriteHeader(http.StatusBadGateway)
		return
	}

	if r.Body == nil {
		r.Body = http.NoBody
	}
	r.Body = http.MaxBytesReader(w, r.Body, aiProxyMaxBodyBytes)

	proxy := &httputil.ReverseProxy{
		Transport: &aiProxySanitizingTransport{
			base:         transport,
			providerType: state.ProviderType,
			credential:   state.Credential,
			keyless:      state.Keyless,
		},
		Director: func(outreq *http.Request) {
			// target is freshly built for this request, so replacing the whole
			// URL also clears any inbound User/Opaque fields instead of leaving
			// a field-by-field copy that can drift as net/url evolves.
			outreq.URL = target
			outreq.Host = target.Host
			outreq.Header = headers.Clone()
		},
		ModifyResponse: func(res *http.Response) error {
			res.Header.Del("Set-Cookie")
			if res.StatusCode == http.StatusSwitchingProtocols ||
				(res.StatusCode >= http.StatusMultipleChoices && res.StatusCode < http.StatusBadRequest) {
				res.Header.Del("Location")
				return errors.New("AI proxy redirect or protocol upgrade refused")
			}
			return nil
		},
		FlushInterval: -1,
		ErrorHandler: func(rw http.ResponseWriter, _ *http.Request, err error) {
			var maxBytes *http.MaxBytesError
			if errors.As(err, &maxBytes) {
				rw.WriteHeader(http.StatusRequestEntityTooLarge)
				return
			}
			rw.WriteHeader(http.StatusBadGateway)
		},
	}
	proxy.ServeHTTP(w, r)
}

// aiProxySanitizingTransport runs after ReverseProxy has added its own
// forwarding metadata. It removes that metadata and all hop-by-hop headers at
// the final egress boundary. Authentication is then re-established only from
// the server-resolved state: an inbound Authorization or X-Api-Key can never
// survive this layer, including when a future Director broadens its allowlist.
// The credential is held only by this per-request wrapper, never by the pooled
// upstream transport.
type aiProxySanitizingTransport struct {
	base         http.RoundTripper
	providerType string
	credential   string
	keyless      bool
}

func (t *aiProxySanitizingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	if clone.Body == nil {
		clone.Body = http.NoBody
	}
	clone.Header = req.Header.Clone()
	stripIDEHopByHopHeaders(clone.Header)
	stripIDEForwardingHeaders(clone.Header)
	deleteAIProxyHeader(clone.Header, "Cookie")
	deleteAIProxyHeader(clone.Header, "Host")
	deleteAIProxyHeader(clone.Header, "Authorization")
	deleteAIProxyHeader(clone.Header, "X-Api-Key")
	if !t.keyless && t.credential != "" {
		if t.providerType == "anthropic" {
			clone.Header.Set("X-Api-Key", t.credential)
		} else {
			clone.Header.Set("Authorization", "Bearer "+t.credential)
		}
	}
	return t.base.RoundTrip(clone)
}

// deleteAIProxyHeader removes every casing of a header. http.Header.Del only
// canonicalizes its argument, while a request constructed by another layer can
// contain a non-canonical map key.
func deleteAIProxyHeader(header http.Header, name string) {
	for key := range header {
		if strings.EqualFold(key, name) {
			delete(header, key)
		}
	}
}
