package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/Qatr-io/pacwai/internal/domain"
	"github.com/Qatr-io/pacwai/internal/org"
)

type aiProxyStateContextKey int

const aiProxyStateContext aiProxyStateContextKey = iota

// aiProxyStateFromRequest returns only the server-resolved upstream state. The
// plaintext AI token is deliberately not stored in the request context.
func aiProxyStateFromRequest(r *http.Request) (*aiProxyUpstreamState, bool) {
	if r == nil {
		return nil, false
	}
	state, ok := r.Context().Value(aiProxyStateContext).(*aiProxyUpstreamState)
	return state, ok && state != nil
}

func writeAIProxyUnauthorized(w http.ResponseWriter) {
	writeJSON(w, http.StatusUnauthorized, map[string]any{
		"error": map[string]string{"code": "unauthenticated", "message": "missing or invalid AI proxy credentials"},
	})
}

func writeAIProxyUnavailable(w http.ResponseWriter) {
	writeJSON(w, http.StatusServiceUnavailable, map[string]any{
		"error": map[string]string{"code": "unavailable", "message": "AI proxy authorization is unavailable"},
	})
}

// requireAIProxy is intentionally mounted outside the login/session and GSA
// groups. It accepts only the opaque AI credential, then resolves the current
// session, provider pins, admin policy and credential on every request. A nil
// resolver or any resolution error fails closed.
func (h *Handler) requireAIProxy(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, ok := parseAIProxyToken(r)
		if !ok {
			writeAIProxyUnauthorized(w)
			return
		}
		if h == nil || h.aiProxyResolver == nil || next == nil {
			writeAIProxyUnavailable(w)
			return
		}
		state, err := h.aiProxyResolver(r, token)
		if err != nil || state == nil {
			if err == nil {
				err = errors.New("AI proxy resolver returned no state")
			}
			// The resolver receives only the SHA-256 token hash, never the
			// plaintext credential. Log the failure without the route query or
			// token so DB outages and policy revocations remain diagnosable
			// without creating a credential log sink.
			path := ""
			if r.URL != nil {
				path = r.URL.Path
			}
			credentialUnavailable := errors.Is(err, domain.ErrCredentialUnavailable)
			if credentialUnavailable {
				// A credential error can wrap a sensitive decryption cause. Keep
				// the refusal observable without serializing that cause.
				slog.Warn("AI proxy authorization refused", "path", path)
			} else {
				slog.Warn("AI proxy authorization refused", "path", path, "err", err)
			}
			var domainErr *org.Error
			if !credentialUnavailable && errors.As(err, &domainErr) {
				// Domain refusals are authorization outcomes; do not reveal
				// whether a session, reservation, policy or credential exists.
				writeAIProxyUnauthorized(w)
			} else {
				// A raw resolver error (DB outage, malformed persisted policy,
				// or a nil state without an error) is infrastructure failure,
				// not a bad credential. Keep the response generic and fail closed.
				writeAIProxyUnavailable(w)
			}
			return
		}
		ctx := context.WithValue(r.Context(), aiProxyStateContext, state)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// AIProxy is the final handler for the three exact routes. It never accepts a
// destination or credential from the client; both come from the resolved state
// and the verified transport configured by the control plane.
func (h *Handler) AIProxy(w http.ResponseWriter, r *http.Request) {
	state, ok := aiProxyStateFromRequest(r)
	if !ok || h == nil || h.aiProxyTransport == nil {
		writeAIProxyUnavailable(w)
		return
	}
	serveAIProxy(w, r, state, h.aiProxyTransport)
}
