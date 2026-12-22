// Postgres-backed tests for provider model catalog persistence
// (docs/provider-models-plan.md: migration 0015_provider_models +
// internal/domain/providers.go).
//
// These tests are OPT-IN: they skip unless PACWAI_TEST_DB_URL is set to a DSN
// for a dedicated test database, e.g.
//
//	PACWAI_TEST_DB_URL='postgres://pacwai:pacwai@127.0.0.1:5432/pacwai_prov_pg_test?sslmode=disable' \
//	    go test ./internal/domain/ -run TestProviderPGModels -v
//
// Fixtures come from providers_pg_test.go: every test runs inside its own
// freshly migrated, uniquely named schema that is dropped on cleanup. The
// application database is never touched.
package domain

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Qatr-io/pacwai/internal/crypto"
	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
)

// providerModelRow mirrors the documented jsonb entry shape
// ({id, enabled, is_default}) so at-rest assertions do not depend on the JSON
// tags of models.ProviderModel.
type providerModelRow struct {
	ID        string `json:"id"`
	Enabled   bool   `json:"enabled"`
	IsDefault bool   `json:"is_default"`
}

// pmStoredRows reads the raw model_provider.models column and decodes it with
// the documented entry shape.
func pmStoredRows(t *testing.T, pool *pgxpool.Pool, providerID string) []providerModelRow {
	t.Helper()
	var raw []byte
	err := pool.QueryRow(context.Background(), `SELECT models FROM model_provider WHERE id=$1`, providerID).Scan(&raw)
	if err != nil {
		t.Fatalf("read stored models of %s: %v", providerID, err)
	}
	var rows []providerModelRow
	if err := json.Unmarshal(raw, &rows); err != nil {
		t.Fatalf("stored models %s are not a jsonb array of {id,enabled,is_default}: %v", raw, err)
	}
	return rows
}

// pmAssertStoredModels asserts the persisted catalog, in order.
func pmAssertStoredModels(t *testing.T, pool *pgxpool.Pool, providerID string, want []models.ProviderModel) {
	t.Helper()
	got := pmStoredRows(t, pool, providerID)
	if len(got) != len(want) {
		t.Errorf("stored catalog of %s = %+v (%d entries), want %+v", providerID, got, len(got), want)
		return
	}
	for i := range want {
		if got[i].ID != want[i].ID || got[i].Enabled != want[i].Enabled || got[i].IsDefault != want[i].IsDefault {
			t.Errorf("stored model %d of %s = %+v, want %+v", i, providerID, got[i], want[i])
		}
	}
}

func pmGet(t *testing.T, svc *Service, providerID string) *models.ModelProvider {
	t.Helper()
	p, err := svc.GetModelProvider(context.Background(), providerID)
	if err != nil {
		t.Fatalf("GetModelProvider(%s): %v", providerID, err)
	}
	return p
}

func pmSet(t *testing.T, svc *Service, providerID string, entries ...models.ProviderModel) *models.ModelProvider {
	t.Helper()
	p, err := svc.SetModelProviderModels(context.Background(), providerID, entries)
	if err != nil {
		t.Fatalf("SetModelProviderModels(%s, %+v): %v", providerID, entries, err)
	}
	return p
}

func pmEffectiveIDs(list []models.EffectiveModelProvider) []string {
	out := make([]string, 0, len(list))
	for _, e := range list {
		out = append(out, e.ID)
	}
	return out
}

// TestProviderPGModelsRoundTripThroughGetListAndEffective covers the write
// path and every read path: the normalized return value, Get, the scope list,
// the effective view and the jsonb column at rest.
func TestProviderPGModelsRoundTripThroughGetListAndEffective(t *testing.T) {
	svc, pool := newProviderPGService(t)
	ctx := context.Background()
	scope := models.ProviderScope{OwnerUserID: providerScopeString(pgTestUserAlice)}
	p := pgCreateProvider(t, svc, pgTestUserAlice, scope, CreateModelProviderInput{
		Name: "Models Round Trip", Slug: "models-round-trip", BaseURL: "https://models.example.com/v1",
		APIKey: "round-trip-key",
	})

	// A definition nobody configured keeps an empty catalog and no default.
	if fresh := pmGet(t, svc, p.ID); len(fresh.Models) != 0 || fresh.DefaultModel() != "" {
		t.Errorf("fresh provider = models %+v default %q, want an empty catalog and no default", fresh.Models, fresh.DefaultModel())
	}

	in := []models.ProviderModel{
		pmModel("  claude-sonnet-4-5  ", true, false),
		pmModel("gpt-5", true, true),
		pmModel("llama-3-70b", false, false),
	}
	want := []models.ProviderModel{
		pmModel("claude-sonnet-4-5", true, false),
		pmModel("gpt-5", true, true),
		pmModel("llama-3-70b", false, false),
	}
	got := pmSet(t, svc, p.ID, in...)
	if !reflect.DeepEqual(got.Models, want) {
		t.Errorf("SetModelProviderModels returned models %+v,\n\twant %+v", got.Models, want)
	}
	if got.DefaultModel() != "gpt-5" {
		t.Errorf("SetModelProviderModels DefaultModel() = %q, want %q", got.DefaultModel(), "gpt-5")
	}
	// Writing a catalog must not touch the rest of the definition.
	if got.Name != p.Name || got.Slug != p.Slug || got.BaseURL != p.BaseURL ||
		got.ProviderType != p.ProviderType || got.IsDefault != p.IsDefault {
		t.Errorf("catalog write changed the definition: name=%q slug=%q base_url=%q type=%q is_default=%t",
			got.Name, got.Slug, got.BaseURL, got.ProviderType, got.IsDefault)
	}

	stored := pmGet(t, svc, p.ID)
	if !reflect.DeepEqual(stored.Models, want) {
		t.Errorf("GetModelProvider models = %+v,\n\twant %+v", stored.Models, want)
	}
	if stored.DefaultModel() != "gpt-5" {
		t.Errorf("GetModelProvider DefaultModel() = %q, want %q", stored.DefaultModel(), "gpt-5")
	}
	dec, err := crypto.Decrypt(svc.encKey, stored.APIKeyEncrypted)
	if err != nil {
		t.Fatalf("decrypt the provider key after a catalog write: %v", err)
	}
	if dec != "round-trip-key" {
		t.Errorf("stored key = %q after a catalog write, want %q", dec, "round-trip-key")
	}

	list, err := svc.ListModelProvidersInScope(ctx, scope)
	if err != nil {
		t.Fatalf("ListModelProvidersInScope: %v", err)
	}
	found := false
	for _, lp := range list {
		if lp.ID != p.ID {
			continue
		}
		found = true
		if !reflect.DeepEqual(lp.Models, want) {
			t.Errorf("ListModelProvidersInScope models = %+v,\n\twant %+v", lp.Models, want)
		}
		if lp.DefaultModel() != "gpt-5" {
			t.Errorf("ListModelProvidersInScope DefaultModel() = %q, want %q", lp.DefaultModel(), "gpt-5")
		}
	}
	if !found {
		t.Errorf("provider %s missing from ListModelProvidersInScope", p.ID)
	}

	e := pgEffective(t, svc, ProviderContext{UserID: pgTestUserAlice}, p.ID)
	if !reflect.DeepEqual(e.Models, want) {
		t.Errorf("effective models = %+v,\n\twant %+v", e.Models, want)
	}
	if e.DefaultModel() != "gpt-5" {
		t.Errorf("effective DefaultModel() = %q, want %q", e.DefaultModel(), "gpt-5")
	}

	pmAssertStoredModels(t, pool, p.ID, want)
}

// TestProviderPGModelsInvalidWritesLeaveTheStoredCatalog covers the validation
// contract of the write path: rejected catalogs are 422s, return no provider,
// and never leave a partially written catalog behind.
func TestProviderPGModelsInvalidWritesLeaveTheStoredCatalog(t *testing.T) {
	svc, pool := newProviderPGService(t)
	ctx := context.Background()
	p := pgCreateProvider(t, svc, pgTestUserCarol, models.ProviderScope{OwnerUserID: providerScopeString(pgTestUserCarol)}, CreateModelProviderInput{
		Name: "Models Invalid", Slug: "models-invalid", BaseURL: "https://models-invalid.example.com/v1",
	})
	valid := []models.ProviderModel{pmModel("claude-sonnet-4-5", true, true), pmModel("gpt-5", true, false)}
	pmSet(t, svc, p.ID, valid...)
	before := pmStoredRows(t, pool, p.ID)

	tooManyEntries := make([]models.ProviderModel, 0, 513)
	for i := 0; i < 513; i++ {
		tooManyEntries = append(tooManyEntries, pmModel(fmt.Sprintf("model-%03d", i), true, i == 0))
	}
	invalid := []struct {
		name    string
		entries []models.ProviderModel
	}{
		{"empty ID", []models.ProviderModel{valid[0], pmModel("", true, false)}},
		{"blank ID", []models.ProviderModel{valid[0], pmModel("   ", true, false)}},
		{"leading hash", []models.ProviderModel{valid[0], pmModel("#claude-sonnet", true, false)}},
		{"hash inside the ID", []models.ProviderModel{valid[0], pmModel("claude#sonnet-4", true, false)}},
		{"newline inside the ID", []models.ProviderModel{valid[0], pmModel("gpt\n5", true, false)}},
		{"NUL inside the ID", []models.ProviderModel{valid[0], pmModel("gpt\x005", true, false)}},
		{"exact duplicate ID", []models.ProviderModel{valid[0], valid[1], valid[1]}},
		{"duplicate ID after trimming", []models.ProviderModel{valid[0], pmModel(" gpt-5 ", true, false), valid[1]}},
		{"multiple enabled explicit defaults", []models.ProviderModel{valid[0], pmModel("gpt-5", true, true)}},
		{"more than 512 entries", tooManyEntries},
		{"ID longer than 256 bytes", []models.ProviderModel{valid[0], pmModel(strings.Repeat("a", 257), true, false)}},
	}
	for _, tt := range invalid {
		t.Run(tt.name, func(t *testing.T) {
			got, err := svc.SetModelProviderModels(ctx, p.ID, tt.entries)
			pgRequireErrKind(t, err, org.ErrInvalid, "invalid catalog: "+tt.name)
			if got != nil {
				t.Errorf("rejected write returned a provider: %+v", got.Models)
			}
			if after := pmStoredRows(t, pool, p.ID); !reflect.DeepEqual(before, after) {
				t.Errorf("rejected write changed the stored catalog: %+v, want %+v", after, before)
			}
			stored := pmGet(t, svc, p.ID)
			if !reflect.DeepEqual(stored.Models, valid) {
				t.Errorf("stored catalog after a rejected write = %+v,\n\twant %+v", stored.Models, valid)
			}
			if stored.DefaultModel() != "claude-sonnet-4-5" {
				t.Errorf("DefaultModel() after a rejected write = %q, want %q", stored.DefaultModel(), "claude-sonnet-4-5")
			}
		})
	}

	_, err := svc.SetModelProviderModels(ctx, "mp-missing", valid)
	pgRequireErrKind(t, err, org.ErrNotFound, "catalog write for an unknown provider")
}

// TestProviderPGModelsAreScopedToTheirDefinition covers scope isolation: every
// definition keeps its own catalog, inheritance carries that catalog unchanged,
// key overrides never touch it, and no catalog leaks across users, workspaces
// or projects.
func TestProviderPGModelsAreScopedToTheirDefinition(t *testing.T) {
	svc, pool := newProviderPGService(t)
	ctx := context.Background()

	instance := pgCreateProvider(t, svc, pgTestUserAlice, models.ProviderScope{}, CreateModelProviderInput{
		Name: "Models Instance", Slug: "models-instance", BaseURL: "https://models-instance.example.com/v1", IsDefault: true,
	})
	wsAlpha := pgCreateProvider(t, svc, pgTestUserAlice, models.ProviderScope{WorkspaceID: providerScopeString(pgTestWsAlpha)}, CreateModelProviderInput{
		Name: "Models Workspace", Slug: "models-workspace", BaseURL: "https://models-ws.example.com/v1",
	})
	prjOne := pgCreateProvider(t, svc, pgTestUserAlice, models.ProviderScope{ProjectID: providerScopeString(pgTestPrjOne)}, CreateModelProviderInput{
		Name: "Models Project", Slug: "models-project", BaseURL: "https://models-prj.example.com/v1",
	})
	alice := pgCreateProvider(t, svc, pgTestUserAlice, models.ProviderScope{OwnerUserID: providerScopeString(pgTestUserAlice)}, CreateModelProviderInput{
		Name: "Models Alice", Slug: "models-alice", BaseURL: "https://models-alice.example.com/v1",
	})
	bob := pgCreateProvider(t, svc, pgTestUserBob, models.ProviderScope{OwnerUserID: providerScopeString(pgTestUserBob)}, CreateModelProviderInput{
		Name: "Models Bob", Slug: "models-bob", BaseURL: "https://models-bob.example.com/v1",
	})
	beta := pgCreateProvider(t, svc, pgTestUserAlice, models.ProviderScope{WorkspaceID: providerScopeString(pgTestWsBeta)}, CreateModelProviderInput{
		Name: "Models Beta", Slug: "models-beta", BaseURL: "https://models-beta.example.com/v1",
	})
	pmSet(t, svc, instance.ID, pmModel("inst-model", true, true))
	pmSet(t, svc, wsAlpha.ID, pmModel("ws-model", true, true))
	pmSet(t, svc, prjOne.ID, pmModel("prj-model", true, true))
	pmSet(t, svc, alice.ID, pmModel("alice-model", true, true))
	pmSet(t, svc, bob.ID, pmModel("bob-model", true, true))
	pmSet(t, svc, beta.ID, pmModel("beta-model", true, true))

	full := ProviderContext{UserID: pgTestUserAlice, WorkspaceID: pgTestWsAlpha, ProjectID: pgTestPrjOne}

	// Every definition visible in the context reports its own catalog and its
	// own derived default — inheritance never merges or replaces it.
	for _, tt := range []struct {
		provider *models.ModelProvider
		want     string
	}{
		{instance, "inst-model"},
		{wsAlpha, "ws-model"},
		{prjOne, "prj-model"},
		{alice, "alice-model"},
	} {
		e := pgEffective(t, svc, full, tt.provider.ID)
		if len(e.Models) != 1 || e.Models[0].ID != tt.want || !e.Models[0].Enabled || !e.Models[0].IsDefault {
			t.Errorf("%s in the full context = models %+v, want the single enabled default %q", tt.provider.Slug, e.Models, tt.want)
		}
		if e.DefaultModel() != tt.want {
			t.Errorf("%s effective DefaultModel() = %q, want %q", tt.provider.Slug, e.DefaultModel(), tt.want)
		}
	}

	// A key override changes the winning key, never the catalog.
	if _, err := svc.UpsertModelProviderKeyOverride(ctx, instance.ID,
		models.ProviderScope{WorkspaceID: providerScopeString(pgTestWsAlpha)}, pgKey("ws-override-key"), false); err != nil {
		t.Fatalf("upsert workspace key override: %v", err)
	}
	pgAssertKey(t, svc, full, instance.ID, true, "override")
	if e := pgEffective(t, svc, full, instance.ID); e.DefaultModel() != "inst-model" || len(e.Models) != 1 {
		t.Errorf("instance catalog after a key override = models %+v default %q", e.Models, e.DefaultModel())
	}

	// Writing one definition never touches another, at any scope.
	instanceBefore := pmStoredRows(t, pool, instance.ID)
	pmSet(t, svc, wsAlpha.ID, pmModel("ws-model-v2", true, true))
	if after := pmStoredRows(t, pool, instance.ID); !reflect.DeepEqual(instanceBefore, after) {
		t.Errorf("writing the workspace catalog changed the instance catalog: %+v, want %+v", after, instanceBefore)
	}
	if got := pmGet(t, svc, instance.ID); got.DefaultModel() != "inst-model" {
		t.Errorf("instance DefaultModel() after a workspace write = %q, want %q", got.DefaultModel(), "inst-model")
	}

	// Personal catalogs stay per user.
	if got := pmGet(t, svc, bob.ID); got.DefaultModel() != "bob-model" {
		t.Errorf("bob DefaultModel() = %q, want %q", got.DefaultModel(), "bob-model")
	}
	if got := pmGet(t, svc, alice.ID); got.DefaultModel() != "alice-model" {
		t.Errorf("alice DefaultModel() = %q, want %q", got.DefaultModel(), "alice-model")
	}

	// A user-only context sees the instance and personal definitions only,
	// each with its own catalog.
	list, err := svc.ListEffectiveModelProviders(ctx, ProviderContext{UserID: pgTestUserBob})
	if err != nil {
		t.Fatalf("ListEffectiveModelProviders(bob): %v", err)
	}
	if ids := pmEffectiveIDs(list); len(ids) != 2 {
		t.Fatalf("bob sees %q, want the instance and his own definition only", ids)
	}
	for _, e := range list {
		switch e.ID {
		case instance.ID:
			if e.DefaultModel() != "inst-model" {
				t.Errorf("instance in bob's context DefaultModel() = %q, want %q", e.DefaultModel(), "inst-model")
			}
		case bob.ID:
			if e.DefaultModel() != "bob-model" {
				t.Errorf("bob definition DefaultModel() = %q, want %q", e.DefaultModel(), "bob-model")
			}
		default:
			t.Errorf("definition %s leaked into bob's user-only context", e.Slug)
		}
	}

	// Alice's context never sees the other user, the other workspace or the
	// other project's definition.
	prjTwo := pgCreateProvider(t, svc, pgTestUserAlice, models.ProviderScope{ProjectID: providerScopeString(pgTestPrjTwo)}, CreateModelProviderInput{
		Name: "Models Project Two", Slug: "models-project-two", BaseURL: "https://models-prj-two.example.com/v1",
	})
	pmSet(t, svc, prjTwo.ID, pmModel("prj-two-model", true, true))
	aliceList, err := svc.ListEffectiveModelProviders(ctx, full)
	if err != nil {
		t.Fatalf("ListEffectiveModelProviders(alice): %v", err)
	}
	for _, e := range aliceList {
		if e.ID == bob.ID || e.ID == beta.ID || e.ID == prjTwo.ID {
			t.Errorf("definition %s leaked into alice's context", e.Slug)
		}
	}
}

// TestProviderPGModelsDisableAndClearDefault covers enable/disable round
// trips: disabled models stay listed, the derived default follows the enabled
// entries, and disabling everything or emptying the catalog clears it.
func TestProviderPGModelsDisableAndClearDefault(t *testing.T) {
	svc, pool := newProviderPGService(t)
	p := pgCreateProvider(t, svc, pgTestUserAlice, models.ProviderScope{}, CreateModelProviderInput{
		Name: "Models Toggle", Slug: "models-toggle", BaseURL: "https://models-toggle.example.com/v1",
	})
	ctx := ProviderContext{UserID: pgTestUserAlice}

	pmSet(t, svc, p.ID, pmModel("claude-sonnet-4-5", true, true), pmModel("gpt-5", true, false))
	if got := pmGet(t, svc, p.ID); got.DefaultModel() != "claude-sonnet-4-5" || len(got.Models) != 2 {
		t.Errorf("after enabling two models: default %q models %+v, want claude-sonnet-4-5 and 2 entries", got.DefaultModel(), got.Models)
	}

	// Disabling the default falls back to the next enabled model, and the
	// disabled model stays available in the catalog.
	pmSet(t, svc, p.ID, pmModel("claude-sonnet-4-5", false, true), pmModel("gpt-5", true, false))
	want := []models.ProviderModel{pmModel("claude-sonnet-4-5", false, false), pmModel("gpt-5", true, true)}
	got := pmGet(t, svc, p.ID)
	if !reflect.DeepEqual(got.Models, want) {
		t.Errorf("models after disabling the default = %+v,\n\twant %+v", got.Models, want)
	}
	if got.DefaultModel() != "gpt-5" {
		t.Errorf("DefaultModel() after disabling the default = %q, want %q", got.DefaultModel(), "gpt-5")
	}
	pmAssertStoredModels(t, pool, p.ID, want)

	// Disabling every model clears the derived default; the catalog survives.
	pmSet(t, svc, p.ID, pmModel("claude-sonnet-4-5", false, false), pmModel("gpt-5", false, true))
	want = []models.ProviderModel{pmModel("claude-sonnet-4-5", false, false), pmModel("gpt-5", false, false)}
	got = pmGet(t, svc, p.ID)
	if !reflect.DeepEqual(got.Models, want) {
		t.Errorf("models after disabling everything = %+v,\n\twant %+v", got.Models, want)
	}
	if got.DefaultModel() != "" {
		t.Errorf("DefaultModel() with no enabled model = %q, want an empty default", got.DefaultModel())
	}
	pmAssertStoredModels(t, pool, p.ID, want)
	if e := pgEffective(t, svc, ctx, p.ID); len(e.Models) != 2 || e.DefaultModel() != "" {
		t.Errorf("effective catalog with no enabled model = models %+v default %q, want 2 entries and no default", e.Models, e.DefaultModel())
	}

	// An empty catalog is valid and clears the default everywhere.
	pmSet(t, svc, p.ID)
	got = pmGet(t, svc, p.ID)
	if len(got.Models) != 0 {
		t.Errorf("models after an empty write = %+v, want an empty catalog", got.Models)
	}
	if got.DefaultModel() != "" {
		t.Errorf("DefaultModel() for an empty catalog = %q, want an empty default", got.DefaultModel())
	}
	pmAssertStoredModels(t, pool, p.ID, nil)
	if e := pgEffective(t, svc, ctx, p.ID); len(e.Models) != 0 || e.DefaultModel() != "" {
		t.Errorf("effective empty catalog = models %+v default %q", e.Models, e.DefaultModel())
	}
}
