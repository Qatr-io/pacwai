package api

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/Qatr-io/pacwai/internal/config"
	"github.com/Qatr-io/pacwai/internal/domain"
	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
)

const (
	modelDiscoveryTimeout               = 10 * time.Second
	modelDiscoveryDialTimeout           = 5 * time.Second
	modelDiscoveryMaxResponseSize       = 1 << 20
	modelDiscoveryMaxIDs                = 512
	modelDiscoveryMaxResponseHeaderSize = 64 << 10
	modelDiscoveryAnthropicVersion      = "2026-10-21"
)

const (
	modelDiscoveryCodeDisabled        = "discovery_disabled"
	modelDiscoveryCodeUnavailable     = "discovery_unavailable"
	modelDiscoveryCodeNotAllowlisted  = "discovery_not_allowlisted"
	modelDiscoveryCodeInvalidEndpoint = "invalid_provider_endpoint"
	modelDiscoveryCodeUpstreamStatus  = "upstream_status"
	modelDiscoveryCodeInvalidResponse = "invalid_response"
	modelDiscoveryCodeTooLarge        = "response_too_large"
	modelDiscoveryCodeTimeout         = "discovery_timeout"
)

// modelDiscoveryResult is deliberately the complete success wire shape. It
// contains no provider metadata, credential, upstream header or upstream body.
type modelDiscoveryResult struct {
	Models    []string `json:"models"`
	Skipped   int      `json:"skipped"`
	Truncated bool     `json:"truncated"`
}

// modelDiscoveryError carries a stable public code and a static message. The
// cause is available to Go callers through Unwrap, but Error never includes it:
// upstream bodies, URLs with credentials and decrypted keys must not leak via
// an API error response.
type modelDiscoveryError struct {
	code    string
	message string
	cause   error
}

func (e *modelDiscoveryError) Error() string { return e.message }
func (e *modelDiscoveryError) Unwrap() error { return e.cause }

func newModelDiscoveryError(code string, cause error) error {
	return &modelDiscoveryError{code: code, message: modelDiscoveryMessage(code), cause: cause}
}

func modelDiscoveryMessage(code string) string {
	switch code {
	case modelDiscoveryCodeDisabled:
		return "model discovery is disabled"
	case modelDiscoveryCodeUnavailable:
		return "model discovery is unavailable"
	case modelDiscoveryCodeNotAllowlisted:
		return "provider endpoint is not allowlisted"
	case modelDiscoveryCodeInvalidEndpoint:
		return "provider endpoint is invalid"
	case modelDiscoveryCodeUpstreamStatus:
		return "upstream model list request failed"
	case modelDiscoveryCodeInvalidResponse:
		return "upstream model list response is invalid"
	case modelDiscoveryCodeTooLarge:
		return "upstream model list response is too large"
	case modelDiscoveryCodeTimeout:
		return "model discovery timed out"
	default:
		return "model discovery failed"
	}
}

// modelDiscoveryClient is the only component in the API package that sends a
// decrypted provider credential upstream. Each Discover call builds a fresh
// transport so no connection or credential can be reused for another target.
type modelDiscoveryClient struct {
	cfg      *config.Config
	lookupIP func(context.Context, string) ([]net.IPAddr, error)
	dialer   *net.Dialer
}

func newModelDiscoveryClient(cfg *config.Config) *modelDiscoveryClient {
	return &modelDiscoveryClient{
		cfg:      cfg,
		lookupIP: net.DefaultResolver.LookupIPAddr,
		dialer:   &net.Dialer{Timeout: modelDiscoveryDialTimeout, KeepAlive: 30 * time.Second},
	}
}

// Discover performs one bounded GET for the effective provider's model list.
// The provider base and the final target are both checked against the exact
// operator allowlist before DNS or dialing starts.
func (c *modelDiscoveryClient) Discover(ctx context.Context, provider *models.ModelProvider, apiKey string) (modelDiscoveryResult, error) {
	if c == nil || c.cfg == nil || !c.cfg.ModelDiscoveryEnabled {
		return modelDiscoveryResult{}, newModelDiscoveryError(modelDiscoveryCodeDisabled, nil)
	}
	if len(c.cfg.ModelDiscoveryAllowlist) == 0 {
		return modelDiscoveryResult{}, newModelDiscoveryError(modelDiscoveryCodeUnavailable, errors.New("discovery allowlist is empty"))
	}
	if provider == nil {
		return modelDiscoveryResult{}, newModelDiscoveryError(modelDiscoveryCodeInvalidEndpoint, errors.New("provider is required"))
	}

	base, err := config.ModelDiscoveryBaseURL(provider.BaseURL)
	if err != nil {
		return modelDiscoveryResult{}, newModelDiscoveryError(modelDiscoveryCodeInvalidEndpoint, errors.New("invalid provider base URL"))
	}
	target, err := config.ModelDiscoveryTargetURL(base.String())
	if err != nil {
		return modelDiscoveryResult{}, newModelDiscoveryError(modelDiscoveryCodeInvalidEndpoint, errors.New("invalid provider discovery target"))
	}
	if !c.allowsTarget(base, target) {
		return modelDiscoveryResult{}, newModelDiscoveryError(modelDiscoveryCodeNotAllowlisted, nil)
	}
	internal, err := parseModelDiscoveryInternalCIDRs(c.cfg.ModelDiscoveryAllowInternalCIDRs)
	if err != nil {
		return modelDiscoveryResult{}, newModelDiscoveryError(modelDiscoveryCodeUnavailable, err)
	}
	return c.fetch(ctx, target, internal, apiKey, provider.ProviderType)
}

// allowsTarget requires both an exact canonical base match and an exact
// canonical final-target match. In particular, a root base and a /v1 base are
// not interchangeable merely because they can produce the same endpoint.
func (c *modelDiscoveryClient) allowsTarget(base, target *url.URL) bool {
	for _, raw := range c.cfg.ModelDiscoveryAllowlist {
		allowedBase, err := config.ModelDiscoveryBaseURL(raw)
		if err != nil || allowedBase.String() != base.String() {
			continue
		}
		allowedTarget, err := config.ModelDiscoveryTargetURL(raw)
		if err == nil && allowedTarget.String() == target.String() {
			return true
		}
	}
	return false
}

func parseModelDiscoveryInternalCIDRs(values []string) ([]netip.Prefix, error) {
	prefixes := make([]netip.Prefix, 0, len(values))
	for _, raw := range values {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		prefix, err := netip.ParsePrefix(raw)
		if err != nil {
			return nil, fmt.Errorf("invalid discovery internal CIDR: %w", err)
		}
		if prefix.Bits() == 0 {
			return nil, errors.New("blanket discovery internal CIDR is not allowed")
		}
		prefixes = append(prefixes, prefix.Masked())
	}
	return prefixes, nil
}

func (c *modelDiscoveryClient) fetch(ctx context.Context, target *url.URL, internal []netip.Prefix, apiKey, providerType string) (modelDiscoveryResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	callCtx, cancel := context.WithTimeout(ctx, modelDiscoveryTimeout)
	defer cancel()

	lookupIP := c.lookupIP
	if lookupIP == nil {
		lookupIP = net.DefaultResolver.LookupIPAddr
	}
	dialer := c.dialer
	if dialer == nil {
		dialer = &net.Dialer{Timeout: modelDiscoveryDialTimeout}
	}
	transport := &http.Transport{
		Proxy: nil, // never use HTTP_PROXY/HTTPS_PROXY for credentialed egress
		DialContext: func(dialCtx context.Context, network, address string) (net.Conn, error) {
			return dialModelDiscoveryVerified(dialCtx, dialer, lookupIP, network, address, target.Scheme, internal)
		},
		TLSClientConfig:        &tls.Config{MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout:    modelDiscoveryDialTimeout,
		ResponseHeaderTimeout:  modelDiscoveryDialTimeout,
		MaxResponseHeaderBytes: modelDiscoveryMaxResponseHeaderSize,
		ExpectContinueTimeout:  time.Second,
		DisableCompression:     true,
		DisableKeepAlives:      true,
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Transport: transport,
		Timeout:   modelDiscoveryTimeout,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	req, err := http.NewRequestWithContext(callCtx, http.MethodGet, target.String(), nil)
	if err != nil {
		return modelDiscoveryResult{}, newModelDiscoveryError(modelDiscoveryCodeInvalidEndpoint, err)
	}
	req.Header.Set("Accept", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	if providerType == models.ProviderTypeAnthropic {
		req.Header.Set("anthropic-version", modelDiscoveryAnthropicVersion)
	}

	resp, err := client.Do(req)
	if err != nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		return modelDiscoveryResult{}, modelDiscoveryRequestError(callCtx, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return modelDiscoveryResult{}, newModelDiscoveryError(modelDiscoveryCodeUpstreamStatus, fmt.Errorf("upstream returned HTTP status %d", resp.StatusCode))
	}
	if resp.ContentLength > modelDiscoveryMaxResponseSize {
		return modelDiscoveryResult{}, newModelDiscoveryError(modelDiscoveryCodeTooLarge, nil)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, modelDiscoveryMaxResponseSize+1))
	if err != nil {
		return modelDiscoveryResult{}, modelDiscoveryRequestError(callCtx, err)
	}
	if len(body) > modelDiscoveryMaxResponseSize {
		return modelDiscoveryResult{}, newModelDiscoveryError(modelDiscoveryCodeTooLarge, nil)
	}
	return decodeModelDiscoveryResponse(body)
}

func modelDiscoveryRequestError(ctx context.Context, err error) error {
	var netErr net.Error
	isTimeout := errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) ||
		(errors.As(err, &netErr) && netErr.Timeout())
	if isTimeout {
		return newModelDiscoveryError(modelDiscoveryCodeTimeout, err)
	}
	return newModelDiscoveryError(modelDiscoveryCodeUnavailable, err)
}

// dialModelDiscoveryVerified resolves the hostname itself and dials only an
// IP that passed the policy immediately before the dial. The original URL
// hostname remains in the HTTP request, so Host and TLS ServerName are not
// replaced by the numeric address.
func dialModelDiscoveryVerified(ctx context.Context, dialer *net.Dialer, lookupIP func(context.Context, string) ([]net.IPAddr, error), network, address, scheme string, internal []netip.Prefix) (net.Conn, error) {
	return dialResolvedIPVerified(ctx, dialer, lookupIP, network, address, scheme, internal, modelDiscoveryDialTimeout)
}

// dialResolvedIPVerified is the shared resolved-IP dial gate. lookupTimeout is
// deliberately separate from the dialer timeout: discovery keeps its existing
// bounds while credentialed AI streams use their own configured bounds.
func dialResolvedIPVerified(ctx context.Context, dialer *net.Dialer, lookupIP func(context.Context, string) ([]net.IPAddr, error), network, address, scheme string, internal []netip.Prefix, lookupTimeout time.Duration) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, fmt.Errorf("invalid upstream dial address: %w", err)
	}
	lookupCtx, cancelLookup := context.WithTimeout(ctx, lookupTimeout)
	defer cancelLookup()
	ips, err := lookupIP(lookupCtx, host)
	if err != nil {
		return nil, fmt.Errorf("resolve upstream host: %w", err)
	}
	if len(ips) == 0 {
		return nil, errors.New("upstream host resolved to no addresses")
	}

	var lastErr error
	allowed := 0
	for _, ipAddr := range ips {
		if ipAddr.Zone != "" {
			continue
		}
		addr, ok := netip.AddrFromSlice(ipAddr.IP)
		if !ok {
			continue
		}
		addr = addr.Unmap()
		if !modelDiscoveryIPAllowed(addr, scheme, internal) {
			continue
		}
		allowed++
		conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(addr.String(), port))
		if err == nil {
			return conn, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			break
		}
	}
	if allowed == 0 {
		return nil, errors.New("upstream resolved to no allowed IP addresses")
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, errors.New("upstream dial failed")
}

// modelDiscoveryIPAllowed implements the egress policy after DNS resolution.
// Public HTTPS is allowed by default; private/special addresses require an
// explicit internal CIDR. Plain HTTP additionally requires such an explicit
// internal CIDR, so a credential is never sent to a public HTTP endpoint.
func modelDiscoveryIPAllowed(addr netip.Addr, scheme string, internal []netip.Prefix) bool {
	if !addr.IsValid() {
		return false
	}
	addr = addr.Unmap()
	for _, prefix := range internal {
		if prefix.Contains(addr) {
			return true
		}
	}
	if scheme == "http" {
		return false
	}
	return isPublicModelDiscoveryIP(addr)
}

var modelDiscoverySpecialPrefixes = mustModelDiscoveryPrefixes([]string{
	"0.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16",
	"172.16.0.0/12", "192.0.0.0/24", "192.0.2.0/24", "192.31.196.0/24",
	"192.52.193.0/24", "192.88.99.0/24", "192.168.0.0/16", "192.175.48.0/24",
	"198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "224.0.0.0/4",
	"240.0.0.0/4", "64:ff9b::/96", "64:ff9b:1::/48", "100::/64",
	"2001::/32", "2001:2::/48", "2001:10::/28", "2001:db8::/32",
	"2002::/16", "3ffe::/16", "fc00::/7", "fe80::/10", "ff00::/8",
})

func mustModelDiscoveryPrefixes(values []string) []netip.Prefix {
	prefixes := make([]netip.Prefix, 0, len(values))
	for _, value := range values {
		prefix, err := netip.ParsePrefix(value)
		if err != nil {
			panic(err)
		}
		prefixes = append(prefixes, prefix)
	}
	return prefixes
}

func isPublicModelDiscoveryIP(addr netip.Addr) bool {
	if !addr.IsGlobalUnicast() || addr.IsPrivate() || addr.IsLoopback() ||
		addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() || addr.IsUnspecified() {
		return false
	}
	for _, prefix := range modelDiscoverySpecialPrefixes {
		if prefix.Contains(addr) {
			return false
		}
	}
	return true
}

// decodeModelDiscoveryResponse accepts only the OpenAI/Anthropic data array
// shape. Invalid IDs within an otherwise valid array are skipped and counted;
// malformed JSON shapes fail the whole response rather than looking like an
// empty catalog.
func decodeModelDiscoveryResponse(body []byte) (modelDiscoveryResult, error) {
	invalid := func(err error) (modelDiscoveryResult, error) {
		return modelDiscoveryResult{}, newModelDiscoveryError(modelDiscoveryCodeInvalidResponse, err)
	}
	if !utf8.Valid(body) {
		return invalid(errors.New("upstream response is not valid UTF-8"))
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	var envelope map[string]json.RawMessage
	if err := decoder.Decode(&envelope); err != nil {
		return invalid(err)
	}
	if envelope == nil {
		return invalid(errors.New("upstream response must be a JSON object"))
	}
	var extra json.RawMessage
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return invalid(errors.New("upstream response contains multiple JSON values"))
		}
		return invalid(err)
	}
	dataRaw, ok := envelope["data"]
	if !ok || bytes.Equal(bytes.TrimSpace(dataRaw), []byte("null")) {
		return invalid(errors.New("upstream response data must be an array"))
	}
	var entries []json.RawMessage
	if err := json.Unmarshal(dataRaw, &entries); err != nil {
		return invalid(err)
	}
	if entries == nil {
		return invalid(errors.New("upstream response data must be an array"))
	}
	hasMore := false
	if rawHasMore, ok := envelope["has_more"]; ok {
		if bytes.Equal(bytes.TrimSpace(rawHasMore), []byte("null")) || json.Unmarshal(rawHasMore, &hasMore) != nil {
			return invalid(errors.New("upstream has_more must be a boolean"))
		}
	}

	result := modelDiscoveryResult{Models: make([]string, 0)}
	seen := make(map[string]struct{})
	for _, rawEntry := range entries {
		var entry map[string]json.RawMessage
		if err := json.Unmarshal(rawEntry, &entry); err != nil || entry == nil {
			return invalid(errors.New("upstream data entries must be objects"))
		}
		rawID, ok := entry["id"]
		if !ok {
			return invalid(errors.New("upstream data entry is missing id"))
		}
		var idValue any
		if err := json.Unmarshal(rawID, &idValue); err != nil {
			return invalid(err)
		}
		rawIDString, ok := idValue.(string)
		if !ok {
			return invalid(errors.New("upstream model id must be a string"))
		}
		id, err := domain.NormalizeDiscoveredProviderModelID(rawIDString)
		if err != nil {
			result.Skipped++
			continue
		}
		if _, duplicate := seen[id]; duplicate {
			result.Skipped++
			continue
		}
		seen[id] = struct{}{}
		if len(result.Models) >= modelDiscoveryMaxIDs {
			result.Truncated = true
			continue
		}
		result.Models = append(result.Models, id)
	}
	if hasMore {
		result.Truncated = true
	}
	return result, nil
}

// modelDiscoveryContextForProvider derives the credential context exclusively
// from the provider's local scope. Query parameters are deliberately not
// consulted: an instance provider must never acquire a workspace/project key.
func (h *Handler) modelDiscoveryContextForProvider(r *http.Request, provider *models.ModelProvider) (domain.ProviderContext, error) {
	if provider == nil || !provider.Scope().Valid() {
		return domain.ProviderContext{}, org.ErrInvalidf("invalid model provider scope")
	}
	providerContext := domain.ProviderContext{UserID: actorID(r)}
	switch {
	case provider.ProjectID != nil:
		_, projectWithRole, err := h.projectScope(r, *provider.ProjectID)
		if err != nil {
			return domain.ProviderContext{}, err
		}
		providerContext.WorkspaceID = projectWithRole.Project.WorkspaceID
		providerContext.ProjectID = *provider.ProjectID
	case provider.WorkspaceID != nil:
		providerContext.WorkspaceID = *provider.WorkspaceID
	}
	return providerContext, nil
}

// modelDiscoveryLogHost returns only a hostname for operational logs. It never
// returns the full base URL: stored endpoints can contain query data even
// though discovery itself rejects them.
func modelDiscoveryLogHost(provider *models.ModelProvider) string {
	if provider == nil {
		return ""
	}
	base, err := config.ModelDiscoveryBaseURL(provider.BaseURL)
	if err != nil {
		return ""
	}
	return base.Hostname()
}

// logModelDiscoveryFailure records a safe, correlation-friendly event without
// serializing the error cause. In particular, upstream bodies, URLs and
// decrypted credentials must not become log fields.
func logModelDiscoveryFailure(r *http.Request, provider *models.ModelProvider, err error) {
	code := modelDiscoveryCodeUnavailable
	var discoveryErr *modelDiscoveryError
	if errors.As(err, &discoveryErr) {
		code = discoveryErr.code
	}
	providerID := chi.URLParam(r, "id")
	if provider != nil && provider.ID != "" {
		providerID = provider.ID
	}
	slog.Warn("model discovery failed",
		"actor_id", actorID(r), "provider_id", providerID,
		"target_host", modelDiscoveryLogHost(provider), "code", code)
}

func logModelDiscoverySuccess(r *http.Request, provider *models.ModelProvider, result modelDiscoveryResult) {
	slog.Info("model discovery completed",
		"actor_id", actorID(r), "provider_id", provider.ID,
		"target_host", modelDiscoveryLogHost(provider),
		"models", len(result.Models), "skipped", result.Skipped,
		"truncated", result.Truncated)
}

// DiscoverModelProviderModels authorizes the exact local provider, resolves
// its effective credential in that provider's own scope, and returns only the
// sanitized discovery result. It never persists the discovered catalog.
func (h *Handler) DiscoverModelProviderModels(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	provider, canManage, err := h.providerAccess(r, chi.URLParam(r, "id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if !canManage {
		writeErr(w, org.ErrForbiddenf("model provider admin required"))
		return
	}
	providerContext, err := h.modelDiscoveryContextForProvider(r, provider)
	if err != nil {
		writeErr(w, err)
		return
	}
	effective, err := h.dom.GetEffectiveModelProviderInContext(r.Context(), provider.ID, providerContext)
	if err != nil {
		writeErr(w, err)
		return
	}
	apiKey, err := h.dom.DecryptModelProviderCredential(effective)
	if err != nil {
		discoveryErr := newModelDiscoveryError(modelDiscoveryCodeUnavailable, err)
		logModelDiscoveryFailure(r, &effective.ModelProvider, discoveryErr)
		writeModelDiscoveryError(w, discoveryErr)
		return
	}
	discoveryClient := h.modelDiscovery
	if discoveryClient == nil {
		discoveryClient = newModelDiscoveryClient(h.cfg)
	}
	result, err := discoveryClient.Discover(r.Context(), &effective.ModelProvider, apiKey)
	if err != nil {
		logModelDiscoveryFailure(r, &effective.ModelProvider, err)
		writeModelDiscoveryError(w, err)
		return
	}
	logModelDiscoverySuccess(r, &effective.ModelProvider, result)
	writeJSON(w, http.StatusOK, result)
}

func writeModelDiscoveryError(w http.ResponseWriter, err error) {
	var discoveryErr *modelDiscoveryError
	if !errors.As(err, &discoveryErr) {
		discoveryErr = newModelDiscoveryError(modelDiscoveryCodeUnavailable, err).(*modelDiscoveryError)
	}
	status := http.StatusServiceUnavailable
	switch discoveryErr.code {
	case modelDiscoveryCodeNotAllowlisted:
		status = http.StatusForbidden
	case modelDiscoveryCodeInvalidEndpoint:
		status = http.StatusUnprocessableEntity
	case modelDiscoveryCodeUpstreamStatus, modelDiscoveryCodeInvalidResponse, modelDiscoveryCodeTooLarge:
		status = http.StatusBadGateway
	case modelDiscoveryCodeTimeout:
		status = http.StatusGatewayTimeout
	}
	writeJSON(w, status, map[string]any{"error": map[string]string{
		"code": discoveryErr.code, "message": discoveryErr.message,
	}})
}
