package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Qatr-io/pacwai/internal/models"
)

func TestIDETargetCacheKeyIncludesCoordinatesAndUpdatedAt(t *testing.T) {
	const (
		namespace = "pacwai-ses-alpha"
		pod       = "agent-session-alpha"
	)
	base := ideHandlerTestSession(namespace, pod, int64(1_700_000_000))

	t.Run("identical coordinates and timestamp are stable", func(t *testing.T) {
		same := ideHandlerTestSession(namespace, pod, int64(1_700_000_000))
		if got, want := ideTargetCacheKey(same), ideTargetCacheKey(base); got != want {
			t.Fatalf("ideTargetCacheKey() for identical session = %q, want stable key %q", got, want)
		}
	})

	t.Run("changing only UpdatedAt changes the key", func(t *testing.T) {
		changed := ideHandlerTestSession(namespace, pod, int64(1_700_000_001))
		if ideTargetCacheKey(changed) == ideTargetCacheKey(base) {
			t.Fatal("ideTargetCacheKey() did not change when only UpdatedAt changed")
		}
	})

	t.Run("changing only namespace changes the key", func(t *testing.T) {
		changed := ideHandlerTestSession("pacwai-ses-beta", pod, int64(1_700_000_000))
		if ideTargetCacheKey(changed) == ideTargetCacheKey(base) {
			t.Fatal("ideTargetCacheKey() did not change when only namespace changed")
		}
	})

	t.Run("changing only pod changes the key", func(t *testing.T) {
		changed := ideHandlerTestSession(namespace, "agent-session-beta", int64(1_700_000_000))
		if ideTargetCacheKey(changed) == ideTargetCacheKey(base) {
			t.Fatal("ideTargetCacheKey() did not change when only pod changed")
		}
	})

	t.Run("dynamic UpdatedAt types produce stable keys", func(t *testing.T) {
		updatedAt := time.Date(2026, time.December, 21, 12, 0, 0, 0, time.UTC)
		cases := []struct {
			name      string
			updatedAt any
		}{
			{"int64", int64(1_700_000_000)},
			{"string", "2026-12-21T12:00:00Z"},
			{"time.Time", updatedAt},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				first := ideHandlerTestSession(namespace, pod, tc.updatedAt)
				second := ideHandlerTestSession(namespace, pod, tc.updatedAt)
				got := ideTargetCacheKey(first)
				if got == "" {
					t.Fatal("ideTargetCacheKey() returned an empty key")
				}
				if again := ideTargetCacheKey(second); again != got {
					t.Fatalf("ideTargetCacheKey() was not stable: first=%q second=%q", got, again)
				}
			})
		}
	})
}

func TestSetIDECookieSetsSessionScopedSecurityAttributes(t *testing.T) {
	const sessionID = "ses_123"

	for _, secure := range []bool{false, true} {
		name := "insecure"
		if secure {
			name = "secure"
		}
		t.Run(name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			setIDECookie(rec, sessionID, "token-value", secure)

			rawCookies := rec.Header().Values("Set-Cookie")
			if len(rawCookies) != 1 {
				t.Fatalf("Set-Cookie headers = %d, want 1: %v", len(rawCookies), rawCookies)
			}

			cookies := rec.Result().Cookies()
			if len(cookies) != 1 {
				t.Fatalf("parsed cookies = %d, want 1: %v", len(cookies), rawCookies)
			}
			cookie := cookies[0]
			if cookie.Name != "pacwai_ide_"+sessionID {
				t.Errorf("cookie name = %q, want %q", cookie.Name, "pacwai_ide_"+sessionID)
			}
			if cookie.Value != "token-value" {
				t.Errorf("cookie value = %q, want %q", cookie.Value, "token-value")
			}
			if cookie.Path != "/api/v1/vscode/"+sessionID {
				t.Errorf("cookie Path = %q, want %q", cookie.Path, "/api/v1/vscode/"+sessionID)
			}
			if !cookie.HttpOnly {
				t.Error("cookie is not HttpOnly")
			}
			if cookie.Secure != secure {
				t.Errorf("cookie Secure = %v, want %v", cookie.Secure, secure)
			}

			lower := strings.ToLower(rawCookies[0])
			if !strings.Contains(lower, "samesite=strict") {
				t.Errorf("cookie does not set SameSite=Strict: %q", rawCookies[0])
			}
			if strings.Contains(lower, "max-age=") {
				t.Errorf("cookie sets Max-Age: %q", rawCookies[0])
			}
			if strings.Contains(lower, "expires=") {
				t.Errorf("cookie sets Expires: %q", rawCookies[0])
			}
		})
	}
}

func TestClearIDECookiesExpiresRootAndDerivedSessionPaths(t *testing.T) {
	// Request Cookie headers do not carry the original Set-Cookie Path, so a
	// coherent clear strategy is to expire the browser-wide root cookie and,
	// when the cookie name carries a nonempty session ID, the session-scoped
	// IDE path as well.
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.AddCookie(&http.Cookie{
		Name:  "pacwai_ide_ses_alpha",
		Value: "old-alpha",
	})
	r.AddCookie(&http.Cookie{
		Name:  "pacwai_ide_ses_beta",
		Value: "old-beta",
	})
	r.AddCookie(&http.Cookie{
		Name:  "pacwai_ide_",
		Value: "old-root",
	})
	r.AddCookie(&http.Cookie{
		Name:  "pacwai_session",
		Value: "must-survive",
	})
	r.AddCookie(&http.Cookie{
		Name:  "pacwai_identity",
		Value: "must-survive-too",
	})

	rec := httptest.NewRecorder()
	clearIDECookies(rec, r, true)

	rawCookies := rec.Header().Values("Set-Cookie")
	cookies := rec.Result().Cookies()
	want := []struct {
		name string
		path string
	}{
		{"pacwai_ide_ses_alpha", "/"},
		{"pacwai_ide_ses_alpha", "/api/v1/vscode/ses_alpha"},
		{"pacwai_ide_ses_beta", "/"},
		{"pacwai_ide_ses_beta", "/api/v1/vscode/ses_beta"},
		{"pacwai_ide_", "/"},
	}
	if len(rawCookies) != len(want) || len(cookies) != len(want) {
		t.Fatalf("expiration Set-Cookie headers = %d, parsed cookies = %d, want %d each: %v", len(rawCookies), len(cookies), len(want), rawCookies)
	}

	for _, cookie := range cookies {
		if !strings.HasPrefix(cookie.Name, "pacwai_ide_") {
			t.Errorf("non-IDE cookie was expired: %q", cookie.Name)
		}
	}
	for _, w := range want {
		cookie := ideHandlerFindCookieWithPath(t, cookies, w.name, w.path)
		if cookie.MaxAge >= 0 {
			t.Errorf("%q Path=%q MaxAge = %d, want a negative expiration", w.name, w.path, cookie.MaxAge)
		}
	}
}

func TestExpireIDECookiesForSessionsUsesMintedPaths(t *testing.T) {
	rec := httptest.NewRecorder()
	expireIDECookiesForSessions(rec, []string{"ses_alpha", "ses_beta"}, true)
	cookies := rec.Result().Cookies()
	if len(cookies) != 2 {
		t.Fatalf("expiration cookies = %d, want 2: %v", len(cookies), rec.Header().Values("Set-Cookie"))
	}
	for _, sessionID := range []string{"ses_alpha", "ses_beta"} {
		cookie := ideHandlerFindCookieWithPath(t, cookies, ideCookieName(sessionID), ideBasePath(sessionID))
		if cookie.MaxAge >= 0 || cookie.Value != "" || !cookie.HttpOnly || !cookie.Secure {
			t.Errorf("cookie %q was not a secure HttpOnly expiration: %+v", sessionID, cookie)
		}
	}
}

func ideHandlerTestSession(namespace, pod string, updatedAt any) *models.AgentSession {
	return &models.AgentSession{
		K8sNamespace: &namespace,
		K8sPod:       &pod,
		UpdatedAt:    updatedAt,
	}
}

func ideHandlerFindCookieWithPath(t *testing.T, cookies []*http.Cookie, name, path string) *http.Cookie {
	t.Helper()
	for _, cookie := range cookies {
		if cookie.Name == name && cookie.Path == path {
			return cookie
		}
	}
	t.Fatalf("cookie %q Path=%q not found in %v", name, path, cookies)
	return nil
}
