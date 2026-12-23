package domain

import (
	"bytes"
	"errors"
	"testing"

	"github.com/Qatr-io/pacwai/internal/crypto"
	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
)

func TestCredentialUnavailableErrorCanWrapDomainCauseWithoutExposingMessage(t *testing.T) {
	cause := org.ErrConflictf("sensitive reservation expired")
	err := credentialUnavailable(cause)
	if got, want := err.Error(), ErrCredentialUnavailable.Error(); got != want {
		t.Fatalf("Error() = %q, want fixed sentinel message %q", got, want)
	}
	if !errors.Is(err, ErrCredentialUnavailable) {
		t.Fatal("wrapped credential error does not match ErrCredentialUnavailable")
	}
	var domainErr *org.Error
	if !errors.As(err, &domainErr) {
		t.Fatal("wrapped credential error lost its diagnostic *org.Error cause")
	}
}

func TestResolveCredentialStateUsesWinningRawOverride(t *testing.T) {
	userID := "usr_alice"
	workspaceID := "wsp_alpha"
	projectID := "prj_one"
	definition := models.ModelProvider{
		ID:              "mp_definition",
		OwnerUserID:     &userID,
		APIKeyEncrypted: []byte("definition-key"),
	}
	context := ProviderContext{UserID: userID, WorkspaceID: workspaceID, ProjectID: projectID}

	tests := []struct {
		name       string
		definition models.ModelProvider
		overrides  []models.ModelProviderKeyOverride
		wantState  credentialState
		wantBlob   []byte
	}{
		{
			name:       "definition without key is keyless",
			definition: models.ModelProvider{ID: "mp_keyless"},
			wantState:  credentialStateKeyAbsent,
		},
		{
			name:       "definition key is usable",
			definition: definition,
			wantState:  credentialStateUsable,
			wantBlob:   []byte("definition-key"),
		},
		{
			name:       "cleared winning override revokes definition key",
			definition: definition,
			overrides: []models.ModelProviderKeyOverride{{
				ProviderID: definition.ID, OwnerUserID: &userID, Cleared: true,
			}},
			wantState: credentialStateCleared,
		},
		{
			name:       "winning override key replaces definition key",
			definition: definition,
			overrides: []models.ModelProviderKeyOverride{{
				ProviderID: definition.ID, OwnerUserID: &userID, APIKeyEncrypted: []byte("override-key"),
			}},
			wantState: credentialStateUsable,
			wantBlob:  []byte("override-key"),
		},
		{
			name:       "empty non-cleared override is corrupt rather than keyless",
			definition: definition,
			overrides: []models.ModelProviderKeyOverride{{
				ProviderID: definition.ID, OwnerUserID: &userID,
			}},
			wantState: credentialStateCorrupt,
		},
		{
			name: "override below definition scope is ignored",
			definition: models.ModelProvider{
				ID: "mp_project", ProjectID: &projectID, APIKeyEncrypted: []byte("project-key"),
			},
			overrides: []models.ModelProviderKeyOverride{{
				ProviderID: "mp_project", WorkspaceID: &workspaceID, APIKeyEncrypted: []byte("workspace-key"),
			}},
			wantState: credentialStateUsable,
			wantBlob:  []byte("project-key"),
		},
		{
			name:       "override outside context is ignored",
			definition: definition,
			overrides: []models.ModelProviderKeyOverride{{
				ProviderID: definition.ID, OwnerUserID: stringPointer("usr_bob"), APIKeyEncrypted: []byte("bob-key"),
			}},
			wantState: credentialStateUsable,
			wantBlob:  []byte("definition-key"),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveCredentialState(tc.definition, tc.overrides, context)
			if got.State != tc.wantState {
				t.Fatalf("state = %v, want %v", got.State, tc.wantState)
			}
			if !bytes.Equal(got.Encrypted, tc.wantBlob) {
				t.Errorf("encrypted blob = %q, want %q", got.Encrypted, tc.wantBlob)
			}
		})
	}
}

func TestResolveCredentialForProxyDistinguishesDecryptionFailures(t *testing.T) {
	const secret = "provider-secret"
	svc := &Service{encKey: mustCredentialTestKey(t)}
	encrypted, err := crypto.Encrypt(svc.encKey, secret)
	if err != nil {
		t.Fatalf("encrypt credential: %v", err)
	}
	emptyEncrypted, err := crypto.Encrypt(svc.encKey, "")
	if err != nil {
		t.Fatalf("encrypt empty credential: %v", err)
	}

	tests := []struct {
		name            string
		definition      models.ModelProvider
		overrides       []models.ModelProviderKeyOverride
		wantKey         string
		wantKeyless     bool
		wantError       bool
		wantUnavailable bool
		wantDomainError bool
	}{
		{
			name:        "keyless is allowed only by this resolver and still requires the caller grant",
			definition:  models.ModelProvider{ID: "mp_keyless"},
			wantKeyless: true,
		},
		{
			name:       "usable key decrypts",
			definition: models.ModelProvider{ID: "mp_usable", APIKeyEncrypted: encrypted},
			wantKey:    secret,
		},
		{
			name:            "cleared override is a domain refusal",
			definition:      models.ModelProvider{ID: "mp_cleared", APIKeyEncrypted: encrypted},
			overrides:       []models.ModelProviderKeyOverride{{ProviderID: "mp_cleared", Cleared: true}},
			wantError:       true,
			wantDomainError: true,
		},
		{
			name:            "corrupt blob is infrastructure failure",
			definition:      models.ModelProvider{ID: "mp_corrupt", APIKeyEncrypted: []byte("not-a-gcm-blob")},
			wantError:       true,
			wantUnavailable: true,
		},
		{
			name:            "empty winning override is infrastructure failure",
			definition:      models.ModelProvider{ID: "mp_empty_override", APIKeyEncrypted: encrypted},
			overrides:       []models.ModelProviderKeyOverride{{ProviderID: "mp_empty_override"}},
			wantError:       true,
			wantUnavailable: true,
		},
		{
			name:            "decrypted empty plaintext is corrupt",
			definition:      models.ModelProvider{ID: "mp_empty", APIKeyEncrypted: emptyEncrypted},
			wantError:       true,
			wantUnavailable: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			key, keyless, err := svc.resolveCredentialForProxy(tc.definition, tc.overrides, ProviderContext{UserID: "usr_alice"})
			if (err != nil) != tc.wantError {
				t.Fatalf("error = %v, wantError %t", err, tc.wantError)
			}
			if key != tc.wantKey || keyless != tc.wantKeyless {
				t.Errorf("credential = (%q, %t), want (%q, %t)", key, keyless, tc.wantKey, tc.wantKeyless)
			}
			// The explicit revocation stays a client domain conflict; every
			// unreadable credential state is infrastructure, never both.
			if got := errors.Is(err, ErrCredentialUnavailable); got != tc.wantUnavailable {
				t.Errorf("errors.Is(err, ErrCredentialUnavailable) = %t, want %t (error: %v)", got, tc.wantUnavailable, err)
			}
			var domainErr *org.Error
			if gotDomainError := errors.As(err, &domainErr); gotDomainError != tc.wantDomainError {
				t.Errorf("domain error = %t, want %t (error: %v)", gotDomainError, tc.wantDomainError, err)
			}
		})
	}
}

func TestResolveCredentialForProxyMissingEncryptionKeyIsInfrastructure(t *testing.T) {
	svc := &Service{}
	_, _, err := svc.resolveCredentialForProxy(models.ModelProvider{
		ID: "mp_missing_key", APIKeyEncrypted: []byte("encrypted"),
	}, nil, ProviderContext{UserID: "usr_alice"})
	if err == nil {
		t.Fatal("resolveCredentialForProxy succeeded without an encryption key")
	}
	if !errors.Is(err, ErrCredentialUnavailable) {
		t.Errorf("errors.Is(err, ErrCredentialUnavailable) = false, want true (error: %v)", err)
	}
	var domainErr *org.Error
	if errors.As(err, &domainErr) {
		t.Fatalf("missing encryption key must not be a client domain error: %v", err)
	}
}

// TestResolveCredentialForDirectFailsClosedOnUnreadableCredential pins the
// direct-start credential boundary. It differs from the proxy resolver on one
// state only: a winning cleared override is a valid keyless start in direct
// mode. Every other unreadable state — a corrupt blob, an empty non-cleared
// override, a blob decrypting to empty plaintext and a missing instance
// encryption key — is an infrastructure failure classified with
// ErrCredentialUnavailable and never an *org.Error, so no error-mapping layer
// can disguise a control-plane credential failure as a client 4xx. A refused
// start also reports no credential and is never keyless.
func TestResolveCredentialForDirectFailsClosedOnUnreadableCredential(t *testing.T) {
	const secret = "direct-provider-secret"
	encKey := mustCredentialTestKey(t)
	keyed := &Service{encKey: encKey}
	encrypted, err := crypto.Encrypt(encKey, secret)
	if err != nil {
		t.Fatalf("encrypt credential: %v", err)
	}
	emptyEncrypted, err := crypto.Encrypt(encKey, "")
	if err != nil {
		t.Fatalf("encrypt empty credential: %v", err)
	}

	tests := []struct {
		name            string
		svc             *Service
		definition      models.ModelProvider
		overrides       []models.ModelProviderKeyOverride
		wantKey         string
		wantKeyless     bool
		wantError       bool
		wantUnavailable bool
		wantDomainError bool
	}{
		{
			name:        "keyless definition starts keyless",
			svc:         keyed,
			definition:  models.ModelProvider{ID: "mp_direct_keyless"},
			wantKeyless: true,
		},
		{
			name:       "usable definition key decrypts",
			svc:        keyed,
			definition: models.ModelProvider{ID: "mp_direct_usable", APIKeyEncrypted: encrypted},
			wantKey:    secret,
		},
		{
			name:        "cleared winning override starts keyless and is not an infrastructure failure",
			svc:         keyed,
			definition:  models.ModelProvider{ID: "mp_direct_cleared", APIKeyEncrypted: encrypted},
			overrides:   []models.ModelProviderKeyOverride{{ProviderID: "mp_direct_cleared", Cleared: true}},
			wantKeyless: true,
		},
		{
			name:            "corrupt definition blob is an infrastructure failure",
			svc:             keyed,
			definition:      models.ModelProvider{ID: "mp_direct_corrupt", APIKeyEncrypted: []byte("not-a-gcm-blob")},
			wantError:       true,
			wantUnavailable: true,
		},
		{
			name:            "empty non-cleared winning override is an infrastructure failure",
			svc:             keyed,
			definition:      models.ModelProvider{ID: "mp_direct_empty_override", APIKeyEncrypted: encrypted},
			overrides:       []models.ModelProviderKeyOverride{{ProviderID: "mp_direct_empty_override"}},
			wantError:       true,
			wantUnavailable: true,
		},
		{
			name:            "encrypted empty plaintext is an infrastructure failure",
			svc:             keyed,
			definition:      models.ModelProvider{ID: "mp_direct_empty", APIKeyEncrypted: emptyEncrypted},
			wantError:       true,
			wantUnavailable: true,
		},
		{
			name:            "missing encryption key is an infrastructure failure",
			svc:             &Service{},
			definition:      models.ModelProvider{ID: "mp_direct_missing_key", APIKeyEncrypted: encrypted},
			wantError:       true,
			wantUnavailable: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			key, keyless, err := tc.svc.resolveCredentialForDirect(tc.definition, tc.overrides, ProviderContext{UserID: "usr_alice"})
			if (err != nil) != tc.wantError {
				t.Fatalf("error = %v, wantError %t", err, tc.wantError)
			}
			if key != tc.wantKey || keyless != tc.wantKeyless {
				t.Errorf("credential = (%q, %t), want (%q, %t)", key, keyless, tc.wantKey, tc.wantKeyless)
			}
			if got := errors.Is(err, ErrCredentialUnavailable); got != tc.wantUnavailable {
				t.Errorf("errors.Is(err, ErrCredentialUnavailable) = %t, want %t (error: %v)", got, tc.wantUnavailable, err)
			}
			var domainErr *org.Error
			if gotDomainError := errors.As(err, &domainErr); gotDomainError != tc.wantDomainError {
				t.Errorf("domain error = %t, want %t (error: %v)", gotDomainError, tc.wantDomainError, err)
			}
		})
	}
}

func stringPointer(value string) *string { return &value }

func mustCredentialTestKey(t *testing.T) []byte {
	t.Helper()
	key, err := crypto.KeyFromSecret("credential-state-test-secret-32-chars")
	if err != nil {
		t.Fatalf("KeyFromSecret: %v", err)
	}
	return key
}
