// Postgres-backed tests for the targeted effective-provider lookup used by
// secure model discovery (docs/provider-models-plan.md, "Découverte dynamique").
//
// These tests are OPT-IN: they skip unless PACWAI_TEST_DB_URL names a dedicated
// disposable database such as pacwai_m3_test. For example:
//
//	PACWAI_TEST_DB_URL='postgres://pacwai:pacwai@127.0.0.1:55432/pacwai_m3_test?sslmode=disable' \
//	    go test ./internal/domain/ -run TestProviderDiscoveryPG -v
//
// They reuse providers_pg_test.go's isolated-schema fixture and provider_session_test.go's
// corruption fixture. No production database or hardcoded DSN is used.
package domain

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
)

// pdpGetEffective performs the targeted read under test.
func pdpGetEffective(t *testing.T, svc *Service, providerID string, c ProviderContext) *models.EffectiveModelProvider {
	t.Helper()
	got, err := svc.GetEffectiveModelProviderInContext(context.Background(), providerID, c)
	if err != nil {
		t.Fatalf("GetEffectiveModelProviderInContext(%s, %+v): %v", providerID, c, err)
	}
	if got == nil {
		t.Fatalf("GetEffectiveModelProviderInContext(%s, %+v) returned nil without an error", providerID, c)
	}
	return got
}

// pdpAssertSameEffective pins the targeted read to the public effective-list
// merge: identity, origin/inheritance metadata, catalog, key metadata, and the
// winning encrypted blob must all agree.
func pdpAssertSameEffective(t *testing.T, want models.EffectiveModelProvider, got *models.EffectiveModelProvider, label string) {
	t.Helper()
	if got == nil {
		t.Fatalf("%s: targeted result is nil, want %s", label, want.ID)
	}
	if got.ID != want.ID || got.Name != want.Name || got.Slug != want.Slug || got.BaseURL != want.BaseURL ||
		got.OriginScope != want.OriginScope || got.Inherited != want.Inherited {
		t.Errorf("%s: targeted=%+v, effective-list=%+v", label, *got, want)
	}
	if !reflect.DeepEqual(got.Models, want.Models) {
		t.Errorf("%s: models=%+v, want %+v", label, got.Models, want.Models)
	}
	if got.APIKeySet != want.APIKeySet || got.KeySource != want.KeySource {
		t.Errorf("%s: key metadata=%t/%q, want %t/%q", label,
			got.APIKeySet, got.KeySource, want.APIKeySet, want.KeySource)
	}
	if !bytes.Equal(got.APIKeyEncrypted, want.APIKeyEncrypted) {
		t.Errorf("%s: targeted winning encrypted blob differs from effective-list blob", label)
	}
}

// TestProviderDiscoveryPGEffectiveOverrideContexts proves that the targeted
// effective read applies ListEffectiveModelProviders' exact override merge:
// a user-only context ignores workspace/project overrides and uses a personal
// override; a workspace context uses the workspace override; a project context
// uses the project override; and a full context keeps user as the nearest win.
func TestProviderDiscoveryPGEffectiveOverrideContexts(t *testing.T) {
	svc, _ := newProviderPGService(t)
	const (
		ownKey       = "discovery-own-key"
		workspaceKey = "discovery-workspace-key"
		projectKey   = "discovery-project-key"
		userKey      = "discovery-user-key"
	)
	p := pgCreateProvider(t, svc, pgTestUserAlice, models.ProviderScope{}, CreateModelProviderInput{
		Name: "Discovery Override Chain", Slug: "discovery-overrides", BaseURL: "https://discovery.example.com/v1",
		ProviderType: models.ProviderTypeOpenAICompatible, APIKey: ownKey,
	})
	if _, err := svc.UpsertModelProviderKeyOverride(context.Background(), p.ID,
		models.ProviderScope{WorkspaceID: providerScopeString(pgTestWsAlpha)}, pgKey(workspaceKey), false); err != nil {
		t.Fatalf("upsert workspace override: %v", err)
	}
	if _, err := svc.UpsertModelProviderKeyOverride(context.Background(), p.ID,
		models.ProviderScope{ProjectID: providerScopeString(pgTestPrjOne)}, pgKey(projectKey), false); err != nil {
		t.Fatalf("upsert project override: %v", err)
	}
	if _, err := svc.UpsertModelProviderKeyOverride(context.Background(), p.ID,
		models.ProviderScope{OwnerUserID: providerScopeString(pgTestUserAlice)}, pgKey(userKey), false); err != nil {
		t.Fatalf("upsert user override: %v", err)
	}

	for _, tt := range []struct {
		name       string
		context    ProviderContext
		wantKey    string
		wantSource string
	}{
		{
			name:       "user-only context ignores workspace and project overrides but uses personal override",
			context:    ProviderContext{UserID: pgTestUserAlice},
			wantKey:    userKey,
			wantSource: "override",
		},
		{
			name:       "workspace context uses workspace override",
			context:    ProviderContext{UserID: pgTestUserBob, WorkspaceID: pgTestWsAlpha},
			wantKey:    workspaceKey,
			wantSource: "override",
		},
		{
			name:       "project context uses project override",
			context:    ProviderContext{UserID: pgTestUserCarol, WorkspaceID: pgTestWsAlpha, ProjectID: pgTestPrjOne},
			wantKey:    projectKey,
			wantSource: "override",
		},
		{
			name:       "other workspace cannot use an Alpha override",
			context:    ProviderContext{UserID: pgTestUserBob, WorkspaceID: pgTestWsBeta},
			wantKey:    ownKey,
			wantSource: "inherited",
		},
		{
			name:       "full context keeps personal override nearest",
			context:    ProviderContext{UserID: pgTestUserAlice, WorkspaceID: pgTestWsAlpha, ProjectID: pgTestPrjOne},
			wantKey:    userKey,
			wantSource: "override",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := pdpGetEffective(t, svc, p.ID, tt.context)
			want := pgEffective(t, svc, tt.context, p.ID)
			pdpAssertSameEffective(t, want, got, tt.name)
			if got.APIKeySet != (tt.wantKey != "") || got.KeySource != tt.wantSource {
				t.Fatalf("effective key metadata = %t/%q, want %t/%q",
					got.APIKeySet, got.KeySource, tt.wantKey != "", tt.wantSource)
			}
			plain, err := svc.DecryptModelProviderCredential(got)
			if err != nil {
				t.Fatalf("DecryptModelProviderCredential: %v", err)
			}
			if plain != tt.wantKey {
				t.Errorf("effective credential = %q, want %q", plain, tt.wantKey)
			}
		})
	}
}

// TestProviderDiscoveryPGCredentialDecryption covers the credential-only
// contract: keyless and cleared providers yield an empty string; only the
// winning blob is decrypted; and a corrupted winning blob fails explicitly.
func TestProviderDiscoveryPGCredentialDecryption(t *testing.T) {
	svc, pool := newProviderPGService(t)
	const ownKey = "discovery-credential-own-key"
	p := pgCreateProvider(t, svc, pgTestUserAlice, models.ProviderScope{}, CreateModelProviderInput{
		Name: "Discovery Credential", Slug: "discovery-credential", BaseURL: "https://discovery-credential.example.com/v1",
		ProviderType: models.ProviderTypeOpenAICompatible, APIKey: ownKey,
	})
	userScope := models.ProviderScope{OwnerUserID: providerScopeString(pgTestUserAlice)}
	userContext := ProviderContext{UserID: pgTestUserAlice}

	// A non-winning corrupted override must not affect a user-only read.
	if _, err := svc.UpsertModelProviderKeyOverride(context.Background(), p.ID,
		models.ProviderScope{WorkspaceID: providerScopeString(pgTestWsAlpha)}, pgKey("discovery-unused-ws-key"), false); err != nil {
		t.Fatalf("upsert unused workspace override: %v", err)
	}
	psxCorruptOverrideKeyAtRest(t, pool, p.ID)
	effective := pdpGetEffective(t, svc, p.ID, userContext)
	if !effective.APIKeySet || effective.KeySource != "inherited" || !effective.Inherited {
		t.Fatalf("user-only effective metadata = %t/%q/inherited=%t, want true/inherited/inherited=true",
			effective.APIKeySet, effective.KeySource, effective.Inherited)
	}
	plain, err := svc.DecryptModelProviderCredential(effective)
	if err != nil {
		t.Fatalf("decrypt winning own key while another override is corrupt: %v", err)
	}
	if plain != ownKey {
		t.Errorf("effective credential = %q, want %q", plain, ownKey)
	}

	// The winning personal override is decrypted, but corruption fails closed.
	// Drop the non-winning workspace override first: psxCorruptOverrideKeyAtRest
	// pins itself to exactly one override row for this definition.
	if err := svc.DeleteModelProviderKeyOverride(context.Background(), p.ID,
		models.ProviderScope{WorkspaceID: providerScopeString(pgTestWsAlpha)}); err != nil {
		t.Fatalf("delete non-winning workspace override: %v", err)
	}
	if _, err := svc.UpsertModelProviderKeyOverride(context.Background(), p.ID, userScope, pgKey("discovery-winning-user-key"), false); err != nil {
		t.Fatalf("upsert winning user override: %v", err)
	}
	psxCorruptOverrideKeyAtRest(t, pool, p.ID)
	effective = pdpGetEffective(t, svc, p.ID, userContext)
	if _, err := svc.DecryptModelProviderCredential(effective); err == nil {
		t.Fatal("DecryptModelProviderCredential succeeded for a corrupted winning blob, want an error")
	}

	// A cleared winning override is valid and stops inheritance.
	if _, err := svc.UpsertModelProviderKeyOverride(context.Background(), p.ID, userScope, nil, true); err != nil {
		t.Fatalf("clear winning user override: %v", err)
	}
	effective = pdpGetEffective(t, svc, p.ID, userContext)
	if effective.APIKeySet || effective.KeySource != "none" || len(effective.APIKeyEncrypted) != 0 {
		t.Fatalf("cleared effective metadata = %t/%q/blob=%d bytes, want false/none/0",
			effective.APIKeySet, effective.KeySource, len(effective.APIKeyEncrypted))
	}
	plain, err = svc.DecryptModelProviderCredential(effective)
	if err != nil {
		t.Fatalf("DecryptModelProviderCredential(cleared): %v", err)
	}
	if plain != "" {
		t.Errorf("cleared credential = %q, want empty", plain)
	}

	// With no override, a keyless definition is also valid and empty.
	if err := svc.DeleteModelProviderKeyOverride(context.Background(), p.ID, userScope); err != nil {
		t.Fatalf("delete user override: %v", err)
	}
	if _, err := svc.PatchModelProviderInScope(context.Background(), p.ID, nil, nil, nil, pgKey(""), nil); err != nil {
		t.Fatalf("clear definition key: %v", err)
	}
	effective = pdpGetEffective(t, svc, p.ID, userContext)
	if effective.APIKeySet || effective.KeySource != "none" || len(effective.APIKeyEncrypted) != 0 {
		t.Fatalf("keyless effective metadata = %t/%q/blob=%d bytes, want false/none/0",
			effective.APIKeySet, effective.KeySource, len(effective.APIKeyEncrypted))
	}
	plain, err = svc.DecryptModelProviderCredential(effective)
	if err != nil {
		t.Fatalf("DecryptModelProviderCredential(keyless): %v", err)
	}
	if plain != "" {
		t.Errorf("keyless credential = %q, want empty", plain)
	}
}

// TestProviderDiscoveryPGEmptyWinningOverrideBlobIsUnavailable pins the
// discovery decryption boundary for the one credential state the effective view
// cannot express: a winning, non-cleared override whose stored blob is an empty
// (non-NULL) bytea. Such a row is neither a keyless definition nor a cleared
// override — both of which legitimately yield ("", nil) — so it must fail closed
// with ErrCredentialUnavailable. Reporting ("", nil) would let an empty
// credential reach the outbound provider request as if it were configured.
func TestProviderDiscoveryPGEmptyWinningOverrideBlobIsUnavailable(t *testing.T) {
	svc, pool := newProviderPGService(t)
	const winningKey = "discovery-empty-blob-winning-key"
	p := pgCreateProvider(t, svc, pgTestUserAlice, models.ProviderScope{}, CreateModelProviderInput{
		Name: "Discovery Empty Blob", Slug: "discovery-empty-blob", BaseURL: "https://discovery-empty-blob.example.com/v1",
		ProviderType: models.ProviderTypeOpenAICompatible, APIKey: winningKey,
	})
	userScope := models.ProviderScope{OwnerUserID: providerScopeString(pgTestUserAlice)}
	userContext := ProviderContext{UserID: pgTestUserAlice}

	// Baseline: this exact winning override decrypts while it carries a real
	// ciphertext, so the failure below is caused by the staged empty blob and
	// not by the fixture or the scope merge.
	if _, err := svc.UpsertModelProviderKeyOverride(context.Background(), p.ID, userScope, pgKey(winningKey), false); err != nil {
		t.Fatalf("upsert winning user override: %v", err)
	}
	effective := pdpGetEffective(t, svc, p.ID, userContext)
	plain, err := svc.DecryptModelProviderCredential(effective)
	if err != nil {
		t.Fatalf("decrypt winning override baseline: %v", err)
	}
	if plain != winningKey {
		t.Fatalf("baseline winning credential = %q, want %q", plain, winningKey)
	}

	// Same row, same scope, same context — only the at-rest blob is now empty.
	psxStageEmptyOverrideBlobAtRest(t, pool, p.ID)
	effective = pdpGetEffective(t, svc, p.ID, userContext)
	if effective.KeySource != "override" {
		t.Fatalf("empty-blob effective key source = %q, want %q (the staged override must win)",
			effective.KeySource, "override")
	}
	if len(effective.APIKeyEncrypted) != 0 {
		t.Fatalf("empty-blob effective blob = %d bytes, want 0", len(effective.APIKeyEncrypted))
	}

	plain, err = svc.DecryptModelProviderCredential(effective)
	if err == nil {
		t.Fatalf("DecryptModelProviderCredential returned (%q, nil) for an empty winning override blob, want an ErrCredentialUnavailable error", plain)
	}
	if !errors.Is(err, ErrCredentialUnavailable) {
		t.Errorf("DecryptModelProviderCredential error = %v (%T), want it to match ErrCredentialUnavailable", err, err)
	}
	var domainErr *org.Error
	if errors.As(err, &domainErr) {
		t.Errorf("empty winning override blob must not be a client domain error: %v", err)
	}
}

// TestProviderDiscoveryPGVisibilityMatchesEffectiveList proves that targeted
// lookup uses the same providerVisibilityPredicate as the list. Personal,
// workspace, project and foreign definitions are visible only in matching
// contexts; a denied targeted read returns not-found and never leaks an entry.
func TestProviderDiscoveryPGVisibilityMatchesEffectiveList(t *testing.T) {
	svc, _ := newProviderPGService(t)
	instance := pgCreateProvider(t, svc, pgTestUserAlice, models.ProviderScope{}, CreateModelProviderInput{
		Name: "Discovery Instance", Slug: "discovery-instance", BaseURL: "https://discovery-instance.example.com/v1",
	})
	workspace := pgCreateProvider(t, svc, pgTestUserAlice, models.ProviderScope{WorkspaceID: providerScopeString(pgTestWsAlpha)}, CreateModelProviderInput{
		Name: "Discovery Workspace", Slug: "discovery-workspace", BaseURL: "https://discovery-workspace.example.com/v1",
	})
	project := pgCreateProvider(t, svc, pgTestUserAlice, models.ProviderScope{ProjectID: providerScopeString(pgTestPrjOne)}, CreateModelProviderInput{
		Name: "Discovery Project", Slug: "discovery-project", BaseURL: "https://discovery-project.example.com/v1",
	})
	personal := pgCreateProvider(t, svc, pgTestUserAlice, models.ProviderScope{OwnerUserID: providerScopeString(pgTestUserAlice)}, CreateModelProviderInput{
		Name: "Discovery Personal", Slug: "discovery-personal", BaseURL: "https://discovery-personal.example.com/v1",
	})
	foreign := pgCreateProvider(t, svc, pgTestUserAlice, models.ProviderScope{WorkspaceID: providerScopeString(pgTestWsBeta)}, CreateModelProviderInput{
		Name: "Discovery Foreign", Slug: "discovery-foreign", BaseURL: "https://discovery-foreign.example.com/v1",
	})

	for _, tt := range []struct {
		name    string
		context ProviderContext
		visible []*models.ModelProvider
		denied  []*models.ModelProvider
	}{
		{
			name:    "other user cannot see Alice's personal definition",
			context: ProviderContext{UserID: pgTestUserBob},
			visible: []*models.ModelProvider{instance},
			denied:  []*models.ModelProvider{workspace, project, personal, foreign},
		},
		{
			name:    "workspace context sees only instance and matching workspace",
			context: ProviderContext{UserID: pgTestUserBob, WorkspaceID: pgTestWsAlpha},
			visible: []*models.ModelProvider{instance, workspace},
			denied:  []*models.ModelProvider{project, personal, foreign},
		},
		{
			name:    "project context follows instance workspace and project hierarchy",
			context: ProviderContext{UserID: pgTestUserBob, WorkspaceID: pgTestWsAlpha, ProjectID: pgTestPrjOne},
			visible: []*models.ModelProvider{instance, workspace, project},
			denied:  []*models.ModelProvider{personal, foreign},
		},
		{
			name:    "owner sees personal definition in a full context",
			context: ProviderContext{UserID: pgTestUserAlice, WorkspaceID: pgTestWsAlpha, ProjectID: pgTestPrjOne},
			visible: []*models.ModelProvider{instance, workspace, project, personal},
			denied:  []*models.ModelProvider{foreign},
		},
		{
			name:    "foreign workspace sees its own instance and workspace definitions only",
			context: ProviderContext{UserID: pgTestUserCarol, WorkspaceID: pgTestWsBeta},
			visible: []*models.ModelProvider{instance, foreign},
			denied:  []*models.ModelProvider{workspace, project, personal},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			list, err := svc.ListEffectiveModelProviders(context.Background(), tt.context)
			if err != nil {
				t.Fatalf("ListEffectiveModelProviders(%+v): %v", tt.context, err)
			}
			byID := make(map[string]models.EffectiveModelProvider, len(list))
			for _, effective := range list {
				byID[effective.ID] = effective
			}
			for _, want := range tt.visible {
				got, ok := byID[want.ID]
				if !ok {
					t.Errorf("provider %s missing from effective list", want.ID)
					continue
				}
				targeted := pdpGetEffective(t, svc, want.ID, tt.context)
				pdpAssertSameEffective(t, got, targeted, "visible "+want.Slug)
			}
			for _, want := range tt.denied {
				if _, ok := byID[want.ID]; ok {
					t.Errorf("provider %s leaked into ListEffectiveModelProviders", want.ID)
				}
				_, err := svc.GetEffectiveModelProviderInContext(context.Background(), want.ID, tt.context)
				pgRequireErrKind(t, err, org.ErrNotFound, "denied provider "+want.Slug)
			}
		})
	}

	t.Run("missing provider is not found", func(t *testing.T) {
		_, err := svc.GetEffectiveModelProviderInContext(context.Background(), "mp-missing", ProviderContext{UserID: pgTestUserAlice})
		pgRequireErrKind(t, err, org.ErrNotFound, "missing provider")
	})
}
