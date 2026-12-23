package config

import (
	"errors"
	"fmt"
	"net/netip"
	"strings"
)

const aiProxyInternalPath = "/api/v1/ai-proxy"

// CanonicalAIProxyURL validates the control-plane's internal proxy base. It is
// intentionally different from an upstream AI base: the pod reaches Pacwai over
// the ClusterIP service, usually over HTTP, and must target this exact route
// prefix without a trailing slash or client-selectable path.
func CanonicalAIProxyURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("empty AI proxy URL")
	}
	if strings.HasSuffix(trimmed, "/") {
		return "", errors.New("AI proxy URL must not have a trailing slash")
	}
	base, err := normalizeBaseURL(trimmed, baseURLPolicy{allowHTTP: true, allowModelsSuffix: true})
	if err != nil {
		return "", err
	}
	if base.Path != aiProxyInternalPath {
		return "", fmt.Errorf("AI proxy URL path must be exactly %s", aiProxyInternalPath)
	}
	return base.String(), nil
}

func parseAIProxyInternalCIDRs(raw string) ([]string, error) {
	var values []string
	for _, part := range strings.Split(raw, ",") {
		value := strings.TrimSpace(part)
		if value == "" {
			continue
		}
		prefix, err := netip.ParsePrefix(value)
		if err != nil {
			return nil, fmt.Errorf("invalid AI proxy internal CIDR %q: %w", value, err)
		}
		if prefix.Bits() == 0 {
			return nil, fmt.Errorf("blanket AI proxy internal CIDR %q is not allowed", value)
		}
		values = append(values, value)
	}
	return values, nil
}
