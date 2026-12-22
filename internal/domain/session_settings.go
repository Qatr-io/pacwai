// Instance-admin settings for the session persistent-storage slice (plan
// "Sessions VS Code — PVC persistant et clonage multi-dépôts", §1;
// migration 0017).
//
// Two settings, two DEDICATED routes — there is deliberately no generic
// key/value settings API. The instance_setting table (one jsonb row per
// key) is only their persistence:
//
//   - session_storage: {enabled,min_storage_size,max_storage_size} — the
//     instance policy for persistent session volumes. There is NO fixed
//     global threshold: the admin fixes the whole interval. Deactivation
//     erases no PVC and touches no pod; it refuses future persistent
//     starts (including reattach) until re-enabled with explicit bounds.
//   - git_clone: {allowed_hosts} — the HTTPS host allowlist for cloning
//     with the personal PAT. Fail-closed: the initial list is EMPTY, so no
//     host may receive the PAT until an admin has authorized it.
//
// Both values are validated and normalized HERE, before the row is
// written: quantities go through resource.Quantity (never compared as
// strings), allowlist entries through the canonical exact-host rule. The
// lifecycle slice consumes these getters; nothing here starts or touches a
// pod.
package domain

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
)

// The instance_setting keys (migration 0017). Internal addressing only —
// the API surface is the two dedicated routes, never these keys.
const (
	instanceSettingSessionStorage = "session_storage"
	instanceSettingGitClone       = "git_clone"
)

// GetInstanceSessionStorageSettings returns the instance's persistent-
// session storage policy. A fresh installation (no row yet) reports the
// INITIAL state: enabled=false with both bounds null — a GET never
// resurrects fixed defaults (plan §1). A stored disabled row normalizes to
// the same {false, null, null} shape (the disabled invariant: bounds are
// null, whatever a row written outside the API may carry). An ENABLED row
// with malformed bounds fails closed with an error rather than inventing a
// range: the lifecycle gates read this and refuse persistent starts on any
// error.
func (s *Service) GetInstanceSessionStorageSettings(ctx context.Context) (*models.InstanceSessionStorageSettings, error) {
	var raw []byte
	err := s.pool.QueryRow(ctx, `
		SELECT value FROM instance_setting WHERE key=$1`, instanceSettingSessionStorage).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return &models.InstanceSessionStorageSettings{Enabled: false}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get instance session-storage settings: %w", err)
	}
	var out models.InstanceSessionStorageSettings
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("decode instance session-storage settings: %w", err)
	}
	if !out.Enabled {
		// The disabled invariant: null bounds, always.
		return &models.InstanceSessionStorageSettings{Enabled: false}, nil
	}
	// An enabled row must carry a valid, normalized interval. Re-validate
	// and re-normalize on read so a value written outside the API can never
	// authorize an out-of-policy volume.
	minQ, err := parseStorageQuantity("min_storage_size", out.MinStorageSize)
	if err != nil {
		return nil, fmt.Errorf("instance session-storage settings are malformed: %w", err)
	}
	maxQ, err := parseStorageQuantity("max_storage_size", out.MaxStorageSize)
	if err != nil {
		return nil, fmt.Errorf("instance session-storage settings are malformed: %w", err)
	}
	if minQ.Cmp(maxQ) > 0 {
		return nil, fmt.Errorf("instance session-storage settings are malformed: min_storage_size %s is above max_storage_size %s",
			minQ.String(), maxQ.String())
	}
	minNorm, maxNorm := minQ.String(), maxQ.String()
	return &models.InstanceSessionStorageSettings{
		Enabled:        true,
		MinStorageSize: &minNorm,
		MaxStorageSize: &maxNorm,
	}, nil
}

// PutInstanceSessionStorageSettings validates and persists the instance
// policy as a FULL ATOMIC REPLACEMENT (plan §1):
//
//   - enabled=true requires both bounds non-null, positive, and
//     min <= max — all compared as resource.Quantity values, never as
//     strings; both are normalized ("10240Mi" stores and returns as
//     "10Gi") before the row is written;
//   - enabled=false requires both bounds absent/null and stores
//     {false, null, null}.
//
// Any validation failure is rejected as a whole (422) and leaves the
// stored value untouched — a disabled PUT never half-applies, and neither
// a lowering of the maximum nor a deactivation modifies an existing PVC.
func (s *Service) PutInstanceSessionStorageSettings(ctx context.Context, enabled bool, minStorageSize, maxStorageSize *string) (*models.InstanceSessionStorageSettings, error) {
	out := &models.InstanceSessionStorageSettings{Enabled: enabled}
	if enabled {
		if minStorageSize == nil {
			return nil, org.ErrInvalidf("min_storage_size is required when persistence is enabled")
		}
		if maxStorageSize == nil {
			return nil, org.ErrInvalidf("max_storage_size is required when persistence is enabled")
		}
		minQ, err := parseStorageQuantityValue("min_storage_size", *minStorageSize)
		if err != nil {
			return nil, err
		}
		maxQ, err := parseStorageQuantityValue("max_storage_size", *maxStorageSize)
		if err != nil {
			return nil, err
		}
		if minQ.Cmp(maxQ) > 0 {
			return nil, org.ErrInvalidf("min_storage_size %s must be less than or equal to max_storage_size %s",
				minQ.String(), maxQ.String())
		}
		minNorm, maxNorm := minQ.String(), maxQ.String()
		out.MinStorageSize, out.MaxStorageSize = &minNorm, &maxNorm
	} else {
		if minStorageSize != nil || maxStorageSize != nil {
			return nil, org.ErrInvalidf("min_storage_size and max_storage_size must be absent or null when persistence is disabled")
		}
	}
	if err := s.putInstanceSetting(ctx, instanceSettingSessionStorage, out); err != nil {
		return nil, err
	}
	return out, nil
}

// GetInstanceGitCloneSettings returns the HTTPS host allowlist for cloning
// with the personal PAT. A fresh installation (no row yet) reports the
// EMPTY, non-nil list: the allowlist is fail-closed until an admin has
// authorized a host (plan §1). Stored entries are re-validated on read —
// an allowlist is a security decision, so a value written outside the API
// that no longer validates fails closed instead of authorizing a PAT
// recipient.
func (s *Service) GetInstanceGitCloneSettings(ctx context.Context) (*models.InstanceGitCloneSettings, error) {
	var raw []byte
	err := s.pool.QueryRow(ctx, `
		SELECT value FROM instance_setting WHERE key=$1`, instanceSettingGitClone).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return &models.InstanceGitCloneSettings{AllowedHosts: []string{}}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get instance git-clone settings: %w", err)
	}
	var out models.InstanceGitCloneSettings
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("decode instance git-clone settings: %w", err)
	}
	if out.AllowedHosts == nil {
		out.AllowedHosts = []string{}
	}
	for _, host := range out.AllowedHosts {
		if err := validateAllowedHost(host); err != nil {
			return nil, fmt.Errorf("instance git-clone allowlist is malformed: %w", err)
		}
	}
	return &out, nil
}

// PutInstanceGitCloneSettings replaces the allowlist atomically with a
// validated list. Every entry must be a canonical EXACT host ("host" or
// "host:port" — no wildcard, no scheme, no path, no credentials, no
// whitespace): an entry decides where the user's personal PAT may travel,
// so anything ambiguous is rejected (plan §1/§3). An empty list is a valid
// atomic fail-closed replacement. Order is preserved — the admin's list is
// stored exactly as validated, with no silent normalization or expansion.
func (s *Service) PutInstanceGitCloneSettings(ctx context.Context, allowedHosts []string) (*models.InstanceGitCloneSettings, error) {
	hosts := make([]string, 0, len(allowedHosts))
	for _, host := range allowedHosts {
		if err := validateAllowedHost(host); err != nil {
			return nil, err
		}
		hosts = append(hosts, host)
	}
	out := &models.InstanceGitCloneSettings{AllowedHosts: hosts}
	if err := s.putInstanceSetting(ctx, instanceSettingGitClone, out); err != nil {
		return nil, err
	}
	return out, nil
}

// putInstanceSetting is the single write path of the settings store: one
// jsonb row per key, upserted atomically.
func (s *Service) putInstanceSetting(ctx context.Context, key string, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("encode instance setting %s: %w", key, err)
	}
	if _, err := s.pool.Exec(ctx, `
		INSERT INTO instance_setting (key, value) VALUES ($1,$2)
		ON CONFLICT (key) DO UPDATE SET value=$2, updated_at=now()`,
		key, raw); err != nil {
		return fmt.Errorf("put instance setting %s: %w", key, err)
	}
	return nil
}

// normalizeStorageQuantity parses a Kubernetes storage quantity named by
// field and returns its canonical form (resource.Quantity.String()). Zero,
// negative and unparsable values are rejected: a storage size must be a
// positive quantity, and quantities are never kept or compared as raw
// strings (plan §1).
func normalizeStorageQuantity(field, in string) (string, error) {
	q, err := parseStorageQuantityValue(field, in)
	if err != nil {
		return "", err
	}
	return q.String(), nil
}

// parseStorageQuantityValue parses a required quantity string named by
// field into its Kubernetes value form (the comparison unit — plan §1).
func parseStorageQuantityValue(field, in string) (resource.Quantity, error) {
	q, err := resource.ParseQuantity(in)
	if err != nil {
		return resource.Quantity{}, org.ErrInvalidf("%s %q is not a valid Kubernetes storage quantity", field, in)
	}
	if q.Sign() <= 0 {
		return resource.Quantity{}, org.ErrInvalidf("%s must be a positive quantity", field)
	}
	return q, nil
}

// parseStorageQuantity parses one of the settings' nullable bound pointers:
// a nil bound is "absent" (only legal while persistence is disabled), an
// empty string is never a quantity.
func parseStorageQuantity(field string, in *string) (resource.Quantity, error) {
	if in == nil {
		return resource.Quantity{}, org.ErrInvalidf("%s is required when persistence is enabled", field)
	}
	return parseStorageQuantityValue(field, *in)
}

// validateAllowedHost enforces the canonical exact-host form of one
// allowlist entry: "host" or "host:port", and nothing else. No scheme, no
// wildcard, no path or trailing slash, no credentials, no whitespace —
// the allowlist decides where the personal PAT may be sent, so anything
// ambiguous is rejected (plan §1: canonical exact hosts, never a wildcard
// or a suffix). Bracketed IPv6 literals are accepted; a bare IPv6 address
// is not (it is indistinguishable from a host:port pair).
func validateAllowedHost(entry string) error {
	invalid := func(reason string) error {
		return org.ErrInvalidf("allowed_hosts entry %q is not a canonical exact host (%s)", entry, reason)
	}
	if entry == "" {
		return invalid("empty entry")
	}
	if strings.ContainsAny(entry, " \t\r\n") {
		return invalid("whitespace")
	}
	if strings.ContainsAny(entry, "/\\?#") {
		return invalid("path, query or scheme")
	}
	if strings.Contains(entry, "@") {
		return invalid("credentials")
	}
	if strings.Contains(entry, "*") {
		return invalid("wildcard")
	}
	host, port := entry, ""
	if i := strings.LastIndex(entry, ":"); i >= 0 {
		host, port = entry[:i], entry[i+1:]
		if p, err := strconv.Atoi(port); err != nil || p < 1 || p > 65535 {
			return invalid("port must be a number in 1..65535")
		}
	}
	if host == "" {
		return invalid("empty host")
	}
	if strings.HasPrefix(host, "[") {
		if !strings.HasSuffix(host, "]") || net.ParseIP(host[1:len(host)-1]) == nil {
			return invalid("expected a bracketed IPv6 literal")
		}
		return nil
	}
	if strings.Contains(host, ":") {
		return invalid("bare IPv6 literal (bracket it)")
	}
	return nil
}
