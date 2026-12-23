package config

import "net/url"

// CanonicalAIBaseURL returns the canonical base URL for an AI provider
// endpoint, sharing the model-discovery canonicalization core
// (normalizeBaseURL): lowercase scheme and host, default port stripped,
// trailing slashes removed, and no userinfo, query, fragment, percent
// escape, backslash, or "."/".." path segments.
//
// Unlike model discovery bases, an AI endpoint base must be HTTPS and may
// end in /models — an endpoint may target the models collection directly.
// The returned URL is idempotent: passing its String() back through
// CanonicalAIBaseURL yields the same canonical value.
func CanonicalAIBaseURL(raw string) (*url.URL, error) {
	return normalizeBaseURL(raw, baseURLPolicy{allowModelsSuffix: true})
}
