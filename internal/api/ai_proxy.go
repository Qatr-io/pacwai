package api

import (
	"encoding/hex"
	"net/http"
	"strings"

	"github.com/Qatr-io/pacwai/internal/auth"
)

const aiProxyRoutePrefix = "/api/v1/ai-proxy"

var aiProxyRoutePaths = map[string]string{
	aiProxyRoutePrefix + "/messages":         "messages",
	aiProxyRoutePrefix + "/responses":        "responses",
	aiProxyRoutePrefix + "/chat/completions": "chat/completions",
}

// parseAIProxyToken extracts exactly one syntactically valid opaque AI proxy
// credential. A present but malformed header never falls back to the other
// header: credential ambiguity is denied, not interpreted.
func parseAIProxyToken(r *http.Request) (string, bool) {
	if r == nil || r.Header == nil {
		return "", false
	}
	authorization, hasAuthorization := aiProxyHeaderValues(r.Header, "Authorization")
	apiKey, hasAPIKey := aiProxyHeaderValues(r.Header, "X-Api-Key")
	if hasAuthorization == hasAPIKey {
		return "", false
	}

	if hasAuthorization {
		if len(authorization) != 1 {
			return "", false
		}
		const bearerPrefix = "Bearer "
		value := authorization[0]
		if !strings.HasPrefix(value, bearerPrefix) {
			return "", false
		}
		token := value[len(bearerPrefix):]
		if !validAIProxyToken(token) {
			return "", false
		}
		return token, true
	}

	if len(apiKey) != 1 || !validAIProxyToken(apiKey[0]) {
		return "", false
	}
	return apiKey[0], true
}

// aiProxyHeaderValues gathers values case-insensitively and preserves header
// presence separately from length, so an explicitly empty header cannot be
// mistaken for an absent credential.
func aiProxyHeaderValues(header http.Header, name string) ([]string, bool) {
	var values []string
	present := false
	for key, vals := range header {
		if strings.EqualFold(key, name) {
			present = true
			values = append(values, vals...)
		}
	}
	return values, present
}

func validAIProxyToken(token string) bool {
	if !strings.HasPrefix(token, auth.AIPrefix) || len(token) != len(auth.AIPrefix)+64 {
		return false
	}
	body := token[len(auth.AIPrefix):]
	if body != strings.ToLower(body) {
		return false
	}
	_, err := hex.DecodeString(body)
	return err == nil
}

// parseAIProxyRoute accepts only the three canonical OpenCode routes. Both
// the decoded and escaped forms must be the exact same path, and no query,
// fragment, absolute URI, or opaque URI is accepted.
func parseAIProxyRoute(r *http.Request) (string, bool) {
	if r == nil || r.URL == nil || r.Method != http.MethodPost {
		return "", false
	}
	u := r.URL
	if u.Opaque != "" || u.Scheme != "" || u.Host != "" ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawFragment != "" {
		return "", false
	}
	route, ok := aiProxyRoutePaths[u.Path]
	if !ok || u.EscapedPath() != u.Path {
		return "", false
	}
	return route, true
}
