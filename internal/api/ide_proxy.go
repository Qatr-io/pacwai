package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/gorilla/websocket"

	"github.com/Qatr-io/pacwai/internal/auth"
	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/runner"
)

// ProxyIDE serves one authenticated IDE session. Access and target resolution
// happen before either protocol handler is entered; the low-level proxy never
// sees pacwai login cookies or authorization headers.
func (h *Handler) ProxyIDE(w http.ResponseWriter, r *http.Request) {
	claims, sess, ok := ideRequestState(r)
	if !ok {
		writeIDEUnauthorized(w)
		return
	}
	sessionID := chi.URLParam(r, "sessionId")
	if sessionID == "" || claims.SessionID != sessionID || !validIDEBPath(r.URL.Path, sessionID) || !validIDEBPath(r.URL.EscapedPath(), sessionID) {
		http.NotFound(w, r)
		return
	}
	target, err := h.resolveIDETarget(r, sess)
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
	basePath := ideBasePath(sessionID)
	if websocket.IsWebSocketUpgrade(r) {
		h.proxyIDEWebSocket(w, r, target, basePath, claims, sess)
		return
	}
	proxyIDEHTTP(w, r, target, basePath, func() {
		h.ideTargets.invalidate(ideTargetCacheKey(sess))
	})
}

// proxyIDEWebSocket attaches the replica-local logout registry and the
// cross-replica access validator to one upgraded connection. The validator
// deliberately checks current access, not UpdatedAt: renaming or saving a
// session must not disconnect an otherwise authorized IDE. Stop/delete also
// evict this replica's sockets immediately; pod deletion closes upstream sockets.
func (h *Handler) proxyIDEWebSocket(w http.ResponseWriter, r *http.Request, target runner.SessionTarget, basePath string, claims *auth.IDEClaims, sess *models.AgentSession) {
	metadata := ideSocketMetadata{userID: claims.UserID, sessionID: claims.SessionID, projectID: claims.ProjectID}
	hooks := &ideWebSocketHooks{
		ValidateInterval: h.ideValidatorInterval,
		OnError: func() {
			h.ideTargets.invalidate(ideTargetCacheKey(sess))
		},
		OnOpen: func(conn *websocket.Conn) {
			h.ideSockets.add(conn, metadata)
		},
		OnClose: func(conn *websocket.Conn) {
			h.ideSockets.remove(conn)
		},
		Validate: func(ctx context.Context) error {
			current, err := h.dom.GetAgentSessionAccess(ctx, metadata.userID, metadata.projectID, metadata.sessionID)
			if err != nil {
				return err
			}
			if !ideSessionInScope(current, metadata.userID, metadata.projectID, metadata.sessionID) {
				return errors.New("IDE session scope changed")
			}
			return nil
		},
	}
	proxyIDEWebSocketWithHooks(w, r, target, basePath, hooks)
}

// Keep the runner import and the target contract visible at this seam: a nil
// or malformed target must never be allowed to reach a WebSocket dialer.
func validateIDESessionTarget(target runner.SessionTarget) error {
	if target.Host == "" || !validIDETargetHost(target.Host) || target.Port < 1 || target.Port > 65535 {
		return fmt.Errorf("invalid session IDE target: %w", runner.ErrSessionTargetNotReady)
	}
	return nil
}
