package config

import (
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"
)

// ModelDiscoveryBaseURL returns the canonical base URL used for exact
// operator-allowlist matching. It is the base form of ModelDiscoveryTargetURL;
// unlike the target, it does not append /models or the root /v1 segment.
func ModelDiscoveryBaseURL(raw string) (*url.URL, error) {
	return normalizeModelDiscoveryBase(raw)
}

// ModelDiscoveryTargetURL builds the discovery target URL for a provider
// base URL (docs/provider-models-plan.md « Découverte dynamique des
// modèles »).
//
// The base must be an exact, canonical URL: an http/https scheme and host
// only — no userinfo, query, fragment, percent escape, backslash, or "."/..
// path segments. A root base targets <base>/v1/models; a base that already
// carries an API path (e.g. /v1 or /api/v1) gets /models appended without
// ever doubling the existing path; trailing slashes are normalized away. A
// base ending in /models is refused (it is a target, not a base) and
// non-default ports are preserved.
//
// The target is rebuilt with net/url from the canonicalized base, so callers
// can compare target.String() against the canonicalized allowlist entry's
// target for an exact match — there is no suffix or prefix matching.
func ModelDiscoveryTargetURL(raw string) (*url.URL, error) {
	base, err := normalizeModelDiscoveryBase(raw)
	if err != nil {
		return nil, err
	}
	path := base.Path
	if path == "" {
		path = "/v1/models"
	} else {
		path += "/models"
	}
	return &url.URL{Scheme: base.Scheme, Host: base.Host, Path: path}, nil
}

// normalizeModelDiscoveryBase parses raw under the model-discovery policy:
// http and https are both accepted (self-hosted gateways may serve plain
// HTTP) and a base ending in /models is refused.
func normalizeModelDiscoveryBase(raw string) (*url.URL, error) {
	return normalizeBaseURL(raw, baseURLPolicy{allowHTTP: true})
}

// baseURLPolicy parameterizes the shared base-URL canonicalization core.
type baseURLPolicy struct {
	// allowHTTP accepts the http scheme in addition to https. Model
	// discovery allows it for self-hosted gateways; AI endpoints require
	// HTTPS.
	allowHTTP bool
	// allowModelsSuffix accepts a base whose path ends in /models. AI
	// endpoints may target the models collection directly; model discovery
	// reserves that suffix for discovery targets and refuses it on bases.
	allowModelsSuffix bool
}

// normalizeBaseURL parses raw and returns the canonicalized URL:
// lowercase scheme and host, default port stripped, trailing slashes removed,
// and every refused shape rejected. It is the single canonicalization core
// shared by model discovery — the startup allowlist gate and the discovery
// target, which can never drift apart, so an entry that cannot be
// canonicalized can never be discovered — and by AI endpoints
// (CanonicalAIBaseURL). Only the accepted schemes and the /models suffix
// rule differ between callers, expressed by the policy.
func normalizeBaseURL(raw string, policy baseURLPolicy) (*url.URL, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, errors.New("empty URL")
	}
	// Refuse before parsing: a percent escape or a backslash can survive
	// url.Parse intact and change what the egress gate actually matches
	// against (e.g. a decoded "." segment or a browser's "\"-as-"/""
	// interpretation), and a trailing "#" is indistinguishable from no
	// fragment after parsing — so all three are refused on the raw string.
	if strings.ContainsAny(s, `%\#`) {
		return nil, fmt.Errorf("must not contain %%, #, or backslash: %q", raw)
	}
	u, err := url.Parse(s)
	if err != nil {
		return nil, fmt.Errorf("invalid URL: %w", err)
	}
	u.Scheme = strings.ToLower(u.Scheme)
	if u.Scheme != "https" && !(policy.allowHTTP && u.Scheme == "http") {
		allowed := "https"
		if policy.allowHTTP {
			allowed = "http or https"
		}
		return nil, fmt.Errorf("scheme must be %s (got %q)", allowed, u.Scheme)
	}
	if u.User != nil {
		return nil, errors.New("must not carry userinfo")
	}
	if u.Opaque != "" {
		return nil, errors.New("must not be an opaque URL")
	}
	if u.RawQuery != "" || u.ForceQuery {
		return nil, errors.New("must not carry a query")
	}
	if u.Fragment != "" {
		return nil, errors.New("must not carry a fragment")
	}
	if u.Host == "" {
		return nil, errors.New("must have a host")
	}
	for _, seg := range strings.Split(u.Path, "/") {
		if seg == "." || seg == ".." {
			return nil, fmt.Errorf("path must not contain a %q segment", seg)
		}
	}
	// Trailing slashes are normalized away first, so "/v1/models/" is
	// caught by the base check below exactly like "/v1/models".
	path := strings.TrimRight(u.Path, "/")
	// A base ending in /models is a target, not a base: refusing it here
	// keeps allowlist entries and discovery targets from being confused.
	// AI endpoints have no target/base distinction and allow the suffix.
	if !policy.allowModelsSuffix && strings.HasSuffix(path, "/models") {
		return nil, errors.New("base must not end in /models")
	}

	// Canonicalize the authority: lowercase the ASCII host (DNS is
	// case-insensitive) and strip a default port so https://h:443 and
	// https://h are the same entry. IDN hosts are rejected explicitly:
	// url.URL.String percent-escapes them, which would make the canonical
	// value impossible to normalize again and could produce a misleading
	// runtime 422 instead of a fail-fast configuration error.
	host := u.Hostname()
	if host == "" {
		return nil, errors.New("must have a hostname")
	}
	if !isASCII(host) {
		return nil, errors.New("host must be ASCII; IDN hosts are not supported")
	}
	host = strings.ToLower(host)
	if strings.Contains(host, ":") { // IPv6 literal: keep the brackets.
		host = "[" + host + "]"
	}
	if port := u.Port(); port != "" {
		portNumber, err := strconv.Atoi(port)
		if err != nil || portNumber < 1 || portNumber > 65535 {
			return nil, errors.New("port must be between 1 and 65535")
		}
		normalizedPort := strconv.Itoa(portNumber)
		if !((u.Scheme == "https" && portNumber == 443) || (u.Scheme == "http" && portNumber == 80)) {
			host += ":" + normalizedPort
		}
	}
	u.Host = host
	u.Path = path
	u.RawPath = "" // never valid here: the raw string had no percent escapes.
	// A canonical value must be accepted again by this same gate. If
	// url.URL.String had to percent-escape a path character (for example a
	// space), the next pass would reject the '%' and discovery could never
	// match an entry accepted during configuration loading.
	if strings.Contains(u.String(), "%") {
		return nil, errors.New("URL must not require percent escaping")
	}
	return u, nil
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}
