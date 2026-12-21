package api

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Qatr-io/pacwai/internal/auth"
	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
	"github.com/Qatr-io/pacwai/internal/runner"
)

// IDE request state is populated only after the normal login middleware and
// the IDE-cookie middleware have both succeeded. The proxy and the WebSocket
// validator use these immutable claims rather than trusting a route parameter
// for project or owner scope.
type ideContextKey int

const (
	ideContextClaims ideContextKey = iota
	ideContextSession
)

func ideBasePath(sessionID string) string { return ideRoutePrefix + sessionID }

func ideRequestState(r *http.Request) (*auth.IDEClaims, *models.AgentSession, bool) {
	claims, claimsOK := r.Context().Value(ideContextClaims).(*auth.IDEClaims)
	sess, sessionOK := r.Context().Value(ideContextSession).(*models.AgentSession)
	return claims, sess, claimsOK && sessionOK && claims != nil && sess != nil
}

func ideSessionInScope(sess *models.AgentSession, userID, projectID, sessionID string) bool {
	return sess != nil && sess.UserID == userID && sess.ProjectID == projectID && sess.ID == sessionID
}

func writeIDEUnauthorized(w http.ResponseWriter) {
	writeJSON(w, http.StatusUnauthorized, map[string]any{
		"error": map[string]string{"code": "unauthenticated", "message": "missing or invalid IDE credentials"},
	})
}

// requireIDE adds the second credential required by every IDE route. The
// ordinary authentication and active-actor middleware run first in the router;
// this middleware additionally binds the cookie to the route session, the
// authenticated actor, and a freshly loaded running session with current
// workspace/project memberships.
func (h *Handler) requireIDE(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sessionID := chi.URLParam(r, "sessionId")
		if sessionID == "" || !validIDEBPath(r.URL.Path, sessionID) || !validIDEBPath(r.URL.EscapedPath(), sessionID) {
			http.NotFound(w, r)
			return
		}
		cookie, err := r.Cookie(ideCookieName(sessionID))
		if err != nil || cookie.Value == "" {
			writeIDEUnauthorized(w)
			return
		}
		claims, err := h.ide.Parse(cookie.Value)
		if err != nil || claims.SessionID != sessionID || claims.UserID != actorID(r) {
			writeIDEUnauthorized(w)
			return
		}
		sess, err := h.dom.GetAgentSessionAccess(r.Context(), claims.UserID, claims.ProjectID, sessionID)
		if err != nil {
			writeErr(w, err)
			return
		}
		// The query already enforces these scopes. Keep the explicit comparison
		// as a defense-in-depth check if the query is ever refactored.
		if !ideSessionInScope(sess, claims.UserID, claims.ProjectID, sessionID) {
			writeIDEUnauthorized(w)
			return
		}
		ctx := context.WithValue(r.Context(), ideContextClaims, claims)
		ctx = context.WithValue(ctx, ideContextSession, sess)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// OpenIDE resolves a ready session target and only then mints the scoped IDE
// credential. The response contains a relative URL, never the token.
func (h *Handler) OpenIDE(w http.ResponseWriter, r *http.Request) {
	pw, err := h.sessionScope(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	sessionID := chi.URLParam(r, "sessionId")
	sess, err := h.dom.GetAgentSession(r.Context(), actorID(r), pw.Project.ID, sessionID)
	if err != nil {
		writeErr(w, err)
		return
	}
	if sess.Status != models.SessionRunning || sess.K8sNamespace == nil || sess.K8sPod == nil {
		writeErr(w, org.ErrConflictf("session is not running"))
		return
	}

	sess, _, err = h.resolveIDEHandshakeTarget(r.Context(), actorID(r), pw.Project.ID, sessionID)
	if err == nil && !ideSessionInScope(sess, actorID(r), pw.Project.ID, sessionID) {
		err = org.ErrNotFoundf("session not found")
	}
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return
		}
		if errors.Is(err, runner.ErrSessionTargetNotReady) || errors.Is(err, context.DeadlineExceeded) {
			writeIDENotReady(w)
			return
		}
		writeErr(w, err)
		return
	}
	token, err := h.ide.Mint(sessionID, sess.ProjectID, actorID(r))
	if err != nil {
		writeErr(w, err)
		return
	}
	setIDECookie(w, sessionID, token, h.cfg.CookieSecure)
	writeJSON(w, http.StatusOK, map[string]any{"url": ideBasePath(sessionID) + "/"})
}

// resolveIDEHandshakeTarget retries only the runner's explicit not-ready
// sentinel. Access, authentication, and membership failures are returned
// immediately; they must not be hidden by a startup retry loop.
func (h *Handler) resolveIDEHandshakeTarget(ctx context.Context, userID, projectID, sessionID string) (*models.AgentSession, runner.SessionTarget, error) {
	return retryIDEHandshakeTarget(ctx, h.ideStartupTimeout, 250*time.Millisecond,
		func(ctx context.Context) (*models.AgentSession, runner.SessionTarget, error) {
			return h.dom.ResolveAgentSessionTarget(ctx, userID, projectID, sessionID)
		})
}

// retryIDEHandshakeTarget is kept independent of the database and runner so
// the bounded startup behavior can be tested deterministically. Polling backs
// off from the supplied interval to a two-second cap. A malformed
// successful target is treated as not-ready too: no credential is minted for a
// target that cannot be dialed safely.
func retryIDEHandshakeTarget(ctx context.Context, timeout, retryInterval time.Duration, resolve func(context.Context) (*models.AgentSession, runner.SessionTarget, error)) (*models.AgentSession, runner.SessionTarget, error) {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	if retryInterval <= 0 {
		retryInterval = 250 * time.Millisecond
	}
	retryCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var lastErr error
	delay := retryInterval
	if delay > 2*time.Second {
		delay = 2 * time.Second
	}
	for {
		sess, target, err := resolve(retryCtx)
		if err == nil {
			if sess == nil {
				err = org.ErrNotFoundf("session not found")
			} else if targetErr := validateIDESessionTarget(target); targetErr != nil {
				err = targetErr
			} else {
				return sess, target, nil
			}
		}
		lastErr = err
		if !errors.Is(err, runner.ErrSessionTargetNotReady) {
			return sess, runner.SessionTarget{}, err
		}
		timer := time.NewTimer(delay)
		select {
		case <-retryCtx.Done():
			timer.Stop()
			if ctx.Err() != nil {
				return sess, runner.SessionTarget{}, ctx.Err()
			}
			return sess, runner.SessionTarget{}, lastErr
		case <-timer.C:
		}
		if retryCtx.Err() != nil {
			return sess, runner.SessionTarget{}, lastErr
		}
		// Bound the poll rate during a slow pod boot. This is deterministic
		// (no jitter needed for correctness) and keeps the retry tests stable.
		if delay < 2*time.Second {
			delay *= 2
			if delay > 2*time.Second {
				delay = 2 * time.Second
			}
		}
	}
}

func writeIDENotReady(w http.ResponseWriter) {
	writeJSON(w, http.StatusServiceUnavailable, map[string]any{
		"error": map[string]string{"code": "session_not_ready", "message": "IDE is starting; retry shortly"},
	})
}

// resolveIDETarget uses the short-lived target cache only after the request's
// fresh access check. A failed upstream dial invalidates the entry through the
// proxy callback so the next request resolves the pod again.
func (h *Handler) resolveIDETarget(r *http.Request, sess *models.AgentSession) (runner.SessionTarget, error) {
	key := ideTargetCacheKey(sess)
	if target, ok := h.ideTargets.get(key); ok {
		if err := validateIDESessionTarget(target); err != nil {
			h.ideTargets.invalidate(key)
			return runner.SessionTarget{}, err
		}
		return target, nil
	}
	target, err := h.dom.ResolveAgentSessionTargetForSession(r.Context(), sess)
	if err != nil {
		return runner.SessionTarget{}, err
	}
	if err := validateIDESessionTarget(target); err != nil {
		return runner.SessionTarget{}, err
	}
	h.ideTargets.put(key, target)
	return target, nil
}
