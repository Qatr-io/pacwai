package api

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/runner"
)

// ideTargetCacheKey identifies one concrete session generation. Pod names are
// deterministic across stop/start, so coordinates alone could reuse a stale
// PodIP; UpdatedAt changes whenever the session lifecycle changes.
func ideTargetCacheKey(sess *models.AgentSession) string {
	if sess == nil || sess.K8sNamespace == nil || sess.K8sPod == nil {
		return ""
	}
	return fmt.Sprintf("%s\x00%s\x00%s\x00%s", sess.ID, *sess.K8sNamespace, *sess.K8sPod, ideUpdatedAtKey(sess.UpdatedAt))
}

func ideUpdatedAtKey(value any) string {
	switch v := value.(type) {
	case time.Time:
		return v.UTC().Format(time.RFC3339Nano)
	case *time.Time:
		if v != nil {
			return v.UTC().Format(time.RFC3339Nano)
		}
	}
	return fmt.Sprintf("%T:%v", value, value)
}

// setIDECookie writes the per-session credential used by the IDE proxy. It is
// deliberately a browser-session cookie: the JWT has no fixed expiry because
// every request reloads the session/access state.
func setIDECookie(w http.ResponseWriter, sessionID, token string, secure bool) {
	http.SetCookie(w, &http.Cookie{
		Name:     ideCookieName(sessionID),
		Value:    token,
		Path:     ideBasePath(sessionID),
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteStrictMode,
	})
}

// clearIDECookies expires every IDE cookie presented on a logout request. A
// request Cookie header does not retain the response cookie's Path, so both
// the historical root path and the session-scoped path are expired. This is
// deliberately limited to pacwai_ide_* names: the login cookie is cleared by
// auth.ClearSessionCookie and unrelated cookies must survive.
func clearIDECookies(w http.ResponseWriter, r *http.Request, secure bool) {
	if r == nil {
		return
	}
	const prefix = ideCookiePrefix
	for _, cookie := range r.Cookies() {
		if !strings.HasPrefix(cookie.Name, prefix) {
			continue
		}
		expireIDECookie(w, cookie.Name, "/", secure)
		sessionID := strings.TrimPrefix(cookie.Name, prefix)
		if sessionID != "" {
			expireIDECookieForSession(w, sessionID, secure)
		}
	}
}

// expireIDECookieForSession expires the cookie at the exact path used when it
// was minted. Logout calls this for the actor's server-side session inventory;
// request cookies alone cannot reach this path-scoped credential.
func expireIDECookieForSession(w http.ResponseWriter, sessionID string, secure bool) {
	expireIDECookie(w, ideCookieName(sessionID), ideBasePath(sessionID), secure)
}

func expireIDECookiesForSessions(w http.ResponseWriter, sessionIDs []string, secure bool) {
	for _, sessionID := range sessionIDs {
		expireIDECookieForSession(w, sessionID, secure)
	}
}

func expireIDECookie(w http.ResponseWriter, name, path string, secure bool) {
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    "",
		Path:     path,
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteStrictMode,
	})
}

// ideTargetCache bounds Kubernetes reads during an IDE asset burst. Access
// revocation deliberately does not use this cache: the session row is still
// reloaded on every request.
type ideTargetCache struct {
	mu      sync.Mutex
	ttl     time.Duration
	now     func() time.Time
	entries map[string]ideTargetCacheEntry
}

type ideTargetCacheEntry struct {
	target  runner.SessionTarget
	expires time.Time
}

func newIDETargetCache(ttl time.Duration) *ideTargetCache {
	if ttl <= 0 {
		ttl = 10 * time.Second
	}
	return &ideTargetCache{ttl: ttl, now: time.Now, entries: make(map[string]ideTargetCacheEntry)}
}

func (c *ideTargetCache) get(key string) (runner.SessionTarget, bool) {
	if c == nil || key == "" {
		return runner.SessionTarget{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok {
		return runner.SessionTarget{}, false
	}
	if !c.now().Before(entry.expires) {
		delete(c.entries, key)
		return runner.SessionTarget{}, false
	}
	return entry.target, true
}

func (c *ideTargetCache) put(key string, target runner.SessionTarget) {
	if c == nil || key == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	// Generation keys make old entries easy to accumulate after restarts or
	// edits. Sweep expired generations on writes so a long-lived replica does
	// not retain an unbounded map; live entries remain bounded by the TTL.
	for existingKey, entry := range c.entries {
		if !now.Before(entry.expires) {
			delete(c.entries, existingKey)
		}
	}
	c.entries[key] = ideTargetCacheEntry{target: target, expires: now.Add(c.ttl)}
}

func (c *ideTargetCache) invalidate(key string) {
	if c == nil || key == "" {
		return
	}
	c.mu.Lock()
	delete(c.entries, key)
	c.mu.Unlock()
}

// ideSocketRegistry is best-effort and replica-local. Logout closes the
// sockets held by this replica immediately; the per-socket validator bounds
// access revocation on other replicas. Stateless logout itself is not a
// distributed login-session revocation mechanism.
type ideSocketRegistry struct {
	mu      sync.Mutex
	sockets map[*websocket.Conn]ideSocketMetadata
}

type ideSocketMetadata struct {
	userID    string
	sessionID string
	projectID string
}

func newIDESocketRegistry() *ideSocketRegistry {
	return &ideSocketRegistry{sockets: make(map[*websocket.Conn]ideSocketMetadata)}
}

func (r *ideSocketRegistry) add(conn *websocket.Conn, metadata ideSocketMetadata) {
	if r == nil || conn == nil {
		return
	}
	r.mu.Lock()
	r.sockets[conn] = metadata
	r.mu.Unlock()
}

func (r *ideSocketRegistry) remove(conn *websocket.Conn) {
	if r == nil || conn == nil {
		return
	}
	r.mu.Lock()
	delete(r.sockets, conn)
	r.mu.Unlock()
}

func (r *ideSocketRegistry) closeUser(userID string) {
	if userID == "" {
		return
	}
	r.closeMatching(func(metadata ideSocketMetadata) bool { return metadata.userID == userID })
}

// closeSession evicts one session immediately on stop/delete. Cross-replica
// revocation still relies on the periodic full-access validator.
func (r *ideSocketRegistry) closeSession(sessionID string) {
	if sessionID == "" {
		return
	}
	r.closeMatching(func(metadata ideSocketMetadata) bool { return metadata.sessionID == sessionID })
}

func (r *ideSocketRegistry) closeMatching(match func(ideSocketMetadata) bool) {
	if r == nil {
		return
	}
	r.mu.Lock()
	toClose := make([]*websocket.Conn, 0)
	for conn, metadata := range r.sockets {
		if match(metadata) {
			toClose = append(toClose, conn)
			delete(r.sockets, conn)
		}
	}
	r.mu.Unlock()
	for _, conn := range toClose {
		_ = conn.Close()
	}
}
