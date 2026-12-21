// Postgres-backed tests for the hierarchical model-provider implementation
// (internal/domain/providers.go + migration 0013).
//
// These tests are OPT-IN: they skip unless PACWAI_TEST_DB_URL is set to a
// DSN for a dedicated test database, e.g.
//
//	PACWAI_TEST_DB_URL='postgres://pacwai:pacwai@127.0.0.1:5432/pacwai_prov_pg_test?sslmode=disable' \
//	    go test ./internal/domain/ -run TestProviderPG -v
//
// Fixture design: every top-level test gets its own freshly migrated,
// uniquely named schema (search_path = <schema>, public) inside the DSN's
// database, seeded with real users/workspaces/teams/projects and dropped
// with CASCADE on cleanup. The application database is never touched: all
// objects are created inside the per-test schema and removed afterwards.
// The citext extension required by migration 0001 must exist in the target
// database (pre-install it once: CREATE EXTENSION IF NOT EXISTS citext).
package domain

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Qatr-io/pacwai/internal/crypto"
	"github.com/Qatr-io/pacwai/internal/migrate"
	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
)

const providerPGTestSecret = "pacwai-providers-pg-test-secret-key-0123456789"

// Fixture row IDs (seeded per test schema by seedProviderPGFixtures).
const (
	pgTestUserAlice = "usr-alice"
	pgTestUserBob   = "usr-bob"
	pgTestUserCarol = "usr-carol"
	pgTestWsAlpha   = "ws-alpha"
	pgTestWsBeta    = "ws-beta"
	pgTestPrjOne    = "prj-one"
	pgTestPrjTwo    = "prj-two"
	pgTestPrjBeta   = "prj-beta"
)

// newProviderPGService builds an isolated, migrated Postgres fixture for one
// test and returns the domain service plus the raw pool (used for direct
// at-rest assertions). It skips the test when PACWAI_TEST_DB_URL is unset.
func newProviderPGService(t *testing.T) (*Service, *pgxpool.Pool) {
	t.Helper()
	dsn := os.Getenv("PACWAI_TEST_DB_URL")
	if dsn == "" {
		t.Skip("PACWAI_TEST_DB_URL not set; skipping Postgres-backed provider tests")
	}
	ctx := context.Background()

	schema := fmt.Sprintf("provtest_%d_%d", os.Getpid(), time.Now().UnixNano())
	schemaSQL := pgx.Identifier{schema}.Sanitize()
	// citext (migration 0001) resolves via public; all unqualified objects
	// land in the per-test schema.
	searchPath := schemaSQL + ", public"

	// Bootstrap connection: create the schema before any pool exists.
	boot, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect to PACWAI_TEST_DB_URL: %v", err)
	}
	if _, err := boot.Exec(ctx, "CREATE SCHEMA "+schemaSQL); err != nil {
		boot.Close(ctx)
		t.Fatalf("create test schema %s: %v", schema, err)
	}
	boot.Close(ctx)

	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse PACWAI_TEST_DB_URL: %v", err)
	}
	cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, "SET search_path TO "+searchPath)
		return err
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("open test pool: %v", err)
	}
	t.Cleanup(func() {
		pool.Close()
		conn, err := pgx.Connect(ctx, dsn)
		if err != nil {
			t.Errorf("reconnect to drop test schema %s: %v", schema, err)
			return
		}
		defer conn.Close(ctx)
		if _, err := conn.Exec(ctx, "DROP SCHEMA IF EXISTS "+schemaSQL+" CASCADE"); err != nil {
			t.Errorf("drop test schema %s: %v", schema, err)
		}
	})

	if err := migrate.Run(ctx, pool); err != nil {
		t.Fatalf("run migrations in test schema %s: %v", schema, err)
	}
	seedProviderPGFixtures(ctx, t, pool)

	svc, err := New(pool, providerPGTestSecret)
	if err != nil {
		t.Fatalf("build domain service: %v", err)
	}
	return svc, pool
}

func seedProviderPGFixtures(ctx context.Context, t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	const stmts = `
	INSERT INTO users (id, email, password_hash, display_name) VALUES
		('usr-alice', 'alice@providers.test', 'not-a-real-hash', 'Alice'),
		('usr-bob',   'bob@providers.test',   'not-a-real-hash', 'Bob'),
		('usr-carol', 'carol@providers.test', 'not-a-real-hash', 'Carol');
	INSERT INTO workspace (id, slug, name) VALUES
		('ws-alpha', 'ws-alpha', 'Alpha'),
		('ws-beta',  'ws-beta',  'Beta');
	INSERT INTO team (id, workspace_id, slug, name) VALUES
		('team-alpha', 'ws-alpha', 'team-alpha', 'Alpha Team'),
		('team-beta',  'ws-beta',  'team-beta',  'Beta Team');
	INSERT INTO project (id, workspace_id, team_id, name, slug, visibility, created_by) VALUES
		('prj-one',  'ws-alpha', 'team-alpha', 'One',          'prj-one',  'workspace', 'usr-alice'),
		('prj-two',  'ws-alpha', 'team-alpha', 'Two',          'prj-two',  'private',   'usr-alice'),
		('prj-beta', 'ws-beta',  'team-beta',  'Beta Project', 'prj-beta', 'workspace', 'usr-alice');
	`
	if _, err := pool.Exec(ctx, stmts); err != nil {
		t.Fatalf("seed provider test fixtures: %v", err)
	}
}

func pgKey(s string) *string { return &s }

func pgCreateProvider(t *testing.T, svc *Service, creator string, scope models.ProviderScope, in CreateModelProviderInput) *models.ModelProvider {
	t.Helper()
	p, err := svc.CreateModelProviderInScope(context.Background(), scope, in, creator)
	if err != nil {
		t.Fatalf("CreateModelProviderInScope(slug=%q, scope=%s): %v", in.Slug, scope.Name(), err)
	}
	return p
}

func pgEffective(t *testing.T, svc *Service, c ProviderContext, id string) models.EffectiveModelProvider {
	t.Helper()
	list, err := svc.ListEffectiveModelProviders(context.Background(), c)
	if err != nil {
		t.Fatalf("ListEffectiveModelProviders(%+v): %v", c, err)
	}
	for _, e := range list {
		if e.ID == id {
			return e
		}
	}
	t.Fatalf("provider %s not visible in context %+v", id, c)
	return models.EffectiveModelProvider{}
}

func pgAssertKey(t *testing.T, svc *Service, c ProviderContext, id string, wantSet bool, wantSource string) {
	t.Helper()
	e := pgEffective(t, svc, c, id)
	if e.APIKeySet != wantSet || e.KeySource != wantSource {
		t.Errorf("provider %s in context %+v: api_key_set=%t key_source=%q; want api_key_set=%t key_source=%q",
			id, c, e.APIKeySet, e.KeySource, wantSet, wantSource)
	}
}

func pgRequireErrKind(t *testing.T, err error, kind org.Kind, label string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: expected error, got nil", label)
	}
	var e *org.Error
	if !errors.As(err, &e) {
		t.Fatalf("%s: expected *org.Error, got %T: %v", label, err, err)
	}
	if e.Kind != kind {
		t.Fatalf("%s: error kind = %d, want %d (%v)", label, e.Kind, kind, err)
	}
}

// TestProviderPGKeylessCreationAllScopes covers keyless provider creation at
// instance/workspace/project/user scopes, at-rest encryption of keyed providers,
// and sanitized key metadata.
func TestProviderPGKeylessCreationAllScopes(t *testing.T) {
	svc, _ := newProviderPGService(t)
	ctx := context.Background()

	scopes := []struct {
		name  string
		scope models.ProviderScope
	}{
		{"instance", models.ProviderScope{}},
		{"workspace", models.ProviderScope{WorkspaceID: providerScopeString(pgTestWsAlpha)}},
		{"project", models.ProviderScope{ProjectID: providerScopeString(pgTestPrjOne)}},
		{"user", models.ProviderScope{OwnerUserID: providerScopeString(pgTestUserAlice)}},
	}
	for _, tt := range scopes {
		t.Run(tt.name+" scope stores a keyless provider", func(t *testing.T) {
			p := pgCreateProvider(t, svc, pgTestUserAlice, tt.scope, CreateModelProviderInput{
				Name: "Keyless " + tt.name, Slug: "keyless-" + tt.name, BaseURL: "https://gw.example.com/v1",
			})
			if p.APIKeyEncrypted != nil {
				t.Errorf("keyless provider stored a non-NULL api_key_encrypted blob")
			}
			if p.ProviderType != models.ProviderTypeOther {
				t.Errorf("provider_type = %q, want %q default", p.ProviderType, models.ProviderTypeOther)
			}
			if p.CreatedBy == nil || *p.CreatedBy != pgTestUserAlice {
				t.Errorf("created_by = %v, want %q", p.CreatedBy, pgTestUserAlice)
			}
			// Scope fields echoed exactly (no silent widening).
			if (p.WorkspaceID == nil) != (tt.scope.WorkspaceID == nil) ||
				(p.ProjectID == nil) != (tt.scope.ProjectID == nil) ||
				(p.OwnerUserID == nil) != (tt.scope.OwnerUserID == nil) {
				t.Errorf("provider scope = (%v,%v,%v), want (%v,%v,%v)",
					p.WorkspaceID, p.ProjectID, p.OwnerUserID, tt.scope.WorkspaceID, tt.scope.ProjectID, tt.scope.OwnerUserID)
			}

			got, err := svc.GetModelProvider(ctx, p.ID)
			if err != nil {
				t.Fatalf("GetModelProvider(%s): %v", p.ID, err)
			}
			if got.APIKeyEncrypted != nil {
				t.Errorf("reloaded keyless provider has an encrypted blob")
			}
			list, err := svc.ListModelProvidersInScope(ctx, tt.scope)
			if err != nil {
				t.Fatalf("ListModelProvidersInScope(%s): %v", tt.name, err)
			}
			found := false
			for _, lp := range list {
				if lp.ID == p.ID {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("provider %s missing from ListModelProvidersInScope(%s)", p.ID, tt.name)
			}
		})
	}

	t.Run("keyed provider stores an encrypted blob, never plaintext", func(t *testing.T) {
		plaintext := "sk-encrypted-metadata-test-0123456789"
		p := pgCreateProvider(t, svc, pgTestUserAlice, models.ProviderScope{OwnerUserID: providerScopeString(pgTestUserAlice)},
			CreateModelProviderInput{
				Name: "Keyed Meta", Slug: "keyed-meta", BaseURL: "https://keyed.example.com/v1",
				APIKey: plaintext,
			})
		if len(p.APIKeyEncrypted) == 0 {
			t.Fatal("keyed provider stored no encrypted blob")
		}
		if bytes.Contains(p.APIKeyEncrypted, []byte(plaintext)) {
			t.Error("plaintext API key leaked into the stored blob")
		}
		dec, err := crypto.Decrypt(svc.encKey, p.APIKeyEncrypted)
		if err != nil {
			t.Fatalf("decrypt stored blob with service key: %v", err)
		}
		if dec != plaintext {
			t.Errorf("decrypted key = %q, want %q", dec, plaintext)
		}
	})

	t.Run("effective metadata is sanitized", func(t *testing.T) {
		plaintext := "sk-sanitized-metadata-xyz"
		pgCreateProvider(t, svc, pgTestUserAlice, models.ProviderScope{OwnerUserID: providerScopeString(pgTestUserAlice)},
			CreateModelProviderInput{
				Name: "Sanitized Meta", Slug: "sanitized-meta", BaseURL: "https://sanitized.example.com/v1",
				APIKey: plaintext,
			})
		list, err := svc.ListEffectiveModelProviders(ctx, ProviderContext{UserID: pgTestUserAlice})
		if err != nil {
			t.Fatalf("ListEffectiveModelProviders: %v", err)
		}
		var keyed models.EffectiveModelProvider
		for _, e := range list {
			if e.Slug == "sanitized-meta" {
				keyed = e
			}
		}
		if keyed.ID == "" {
			t.Fatal("keyed provider not visible in effective list")
		}
		if !keyed.APIKeySet || keyed.KeySource != "own" {
			t.Errorf("sanitized metadata = api_key_set:%t key_source:%q; want true/own", keyed.APIKeySet, keyed.KeySource)
		}
		// The encrypted blob and the plaintext must never serialize.
		blob, err := json.Marshal(list)
		if err != nil {
			t.Fatalf("marshal effective list: %v", err)
		}
		if bytes.Contains(blob, []byte(plaintext)) {
			t.Error("effective-list JSON contains the plaintext API key")
		}
		if bytes.Contains(blob, []byte("api_key_encrypted")) {
			t.Error("effective-list JSON contains the api_key_encrypted field")
		}
	})

	t.Run("get and delete of a missing provider are 404s", func(t *testing.T) {
		_, err := svc.GetModelProvider(ctx, "mp-missing")
		pgRequireErrKind(t, err, org.ErrNotFound, "GetModelProvider(missing)")
		if err := svc.DeleteModelProvider(ctx, "mp-missing"); err == nil || !org.IsNotFound(err) {
			t.Errorf("DeleteModelProvider(missing) = %v, want not-found", err)
		}
	})
}

// TestProviderPGEffectiveInheritanceAndIsolation covers effective-listing
// inheritance, ordering, nearest-default election, and cross-user /
// cross-project / cross-workspace isolation.
func TestProviderPGEffectiveInheritanceAndIsolation(t *testing.T) {
	svc, _ := newProviderPGService(t)
	ctx := context.Background()

	inst := pgCreateProvider(t, svc, pgTestUserAlice, models.ProviderScope{}, CreateModelProviderInput{
		Name: "Instance Gateway", Slug: "inst-gw", BaseURL: "https://inst.example.com/v1",
		ProviderType: models.ProviderTypeOpenAICompatible, APIKey: "inst-key", IsDefault: true,
	})
	ws := pgCreateProvider(t, svc, pgTestUserAlice, models.ProviderScope{WorkspaceID: providerScopeString(pgTestWsAlpha)}, CreateModelProviderInput{
		Name: "Workspace Gateway", Slug: "ws-gw", BaseURL: "https://ws.example.com/v1",
		APIKey: "ws-key", IsDefault: true,
	})
	prj := pgCreateProvider(t, svc, pgTestUserAlice, models.ProviderScope{ProjectID: providerScopeString(pgTestPrjOne)}, CreateModelProviderInput{
		Name: "Project Gateway", Slug: "prj-gw", BaseURL: "https://prj.example.com/v1", // keyless
		IsDefault: true,
	})
	usrAlice := pgCreateProvider(t, svc, pgTestUserAlice, models.ProviderScope{OwnerUserID: providerScopeString(pgTestUserAlice)}, CreateModelProviderInput{
		Name: "Alice Personal", Slug: "alice-gw", BaseURL: "https://alice.example.com/v1",
		APIKey: "alice-key", // deliberately NOT a default: keeps per-scope default election unambiguous
	})
	usrBob := pgCreateProvider(t, svc, pgTestUserBob, models.ProviderScope{OwnerUserID: providerScopeString(pgTestUserBob)}, CreateModelProviderInput{
		Name: "Bob Personal", Slug: "bob-gw", BaseURL: "https://bob.example.com/v1",
		APIKey: "bob-key", IsDefault: true,
	})
	beta := pgCreateProvider(t, svc, pgTestUserAlice, models.ProviderScope{WorkspaceID: providerScopeString(pgTestWsBeta)}, CreateModelProviderInput{
		Name: "Beta Gateway", Slug: "beta-gw", BaseURL: "https://beta.example.com/v1", APIKey: "beta-key",
	})
	two := pgCreateProvider(t, svc, pgTestUserAlice, models.ProviderScope{ProjectID: providerScopeString(pgTestPrjTwo)}, CreateModelProviderInput{
		Name: "Two Gateway", Slug: "two-gw", BaseURL: "https://two.example.com/v1", APIKey: "two-key",
	})

	t.Run("user-only context sees personal and instance definitions", func(t *testing.T) {
		c := ProviderContext{UserID: pgTestUserAlice}
		list, err := svc.ListEffectiveModelProviders(ctx, c)
		if err != nil {
			t.Fatalf("ListEffectiveModelProviders: %v", err)
		}
		// Ordered nearest-scope-first: personal (3), instance (0). Workspace
		// and project definitions are NOT visible without their anchors.
		if len(list) != 2 || list[0].ID != usrAlice.ID || list[1].ID != inst.ID {
			t.Fatalf("visibility = [%s %s], want [%s %s]", list[0].ID, list[1].ID, usrAlice.ID, inst.ID)
		}
		if list[1].OriginScope != models.ProviderScopeInstance || !list[1].Inherited {
			t.Errorf("instance provider in user context: origin=%q inherited=%t; want instance/true", list[1].OriginScope, list[1].Inherited)
		}
		if !list[1].APIKeySet || list[1].KeySource != "inherited" {
			t.Errorf("instance provider key metadata = %t/%q; want true/inherited", list[1].APIKeySet, list[1].KeySource)
		}
		if !list[1].IsEffectiveDefault {
			t.Error("instance default is not the effective default in a user-only context")
		}
		if list[0].OriginScope != models.ProviderScopeUser || list[0].Inherited || list[0].IsEffectiveDefault {
			t.Errorf("personal provider metadata wrong: origin=%q inherited=%t effectiveDefault=%t", list[0].OriginScope, list[0].Inherited, list[0].IsEffectiveDefault)
		}
	})

	t.Run("workspace context adds the workspace default", func(t *testing.T) {
		c := ProviderContext{UserID: pgTestUserAlice, WorkspaceID: pgTestWsAlpha}
		list, err := svc.ListEffectiveModelProviders(ctx, c)
		if err != nil {
			t.Fatalf("ListEffectiveModelProviders: %v", err)
		}
		// personal (3), workspace (1), instance (0)
		if len(list) != 3 || list[0].ID != usrAlice.ID || list[1].ID != ws.ID || list[2].ID != inst.ID {
			t.Fatalf("visibility/order wrong: %v", providerPGIDs(list))
		}
		if list[1].OriginScope != models.ProviderScopeWorkspace || list[1].Inherited || !list[1].IsEffectiveDefault {
			t.Errorf("workspace provider: origin=%q inherited=%t effectiveDefault=%t; want workspace/false/true", list[1].OriginScope, list[1].Inherited, list[1].IsEffectiveDefault)
		}
		if !list[1].APIKeySet || list[1].KeySource != "own" {
			t.Errorf("workspace provider key metadata = %t/%q; want true/own", list[1].APIKeySet, list[1].KeySource)
		}
		e, err := svc.ResolveModelProviderForContext(ctx, c)
		if err != nil {
			t.Fatalf("ResolveModelProviderForContext: %v", err)
		}
		if e.ID != ws.ID {
			t.Errorf("resolved default = %s, want workspace %s", e.ID, ws.ID)
		}
	})

	t.Run("project context adds the project default", func(t *testing.T) {
		c := ProviderContext{UserID: pgTestUserAlice, WorkspaceID: pgTestWsAlpha, ProjectID: pgTestPrjOne}
		list, err := svc.ListEffectiveModelProviders(ctx, c)
		if err != nil {
			t.Fatalf("ListEffectiveModelProviders: %v", err)
		}
		// personal (3), project (2), workspace (1), instance (0)
		if len(list) != 4 {
			t.Fatalf("visibility wrong: %v", providerPGIDs(list))
		}
		if list[1].ID != prj.ID || list[1].OriginScope != models.ProviderScopeProject {
			t.Errorf("second entry = %s/%q, want project %s", list[1].ID, list[1].OriginScope, prj.ID)
		}
		if !list[1].IsEffectiveDefault {
			t.Error("project default is not the effective default in its own project context")
		}
		if list[1].Inherited {
			t.Error("project definition in its own project context is marked inherited")
		}
		// The keyless project definition reports no key at all.
		if list[1].APIKeySet || list[1].KeySource != "none" {
			t.Errorf("keyless project provider: api_key_set=%t key_source=%q; want false/none", list[1].APIKeySet, list[1].KeySource)
		}
		if list[2].ID != ws.ID || !list[2].Inherited || list[2].IsEffectiveDefault {
			t.Errorf("workspace entry wrong: inherited=%t effectiveDefault=%t", list[2].Inherited, list[2].IsEffectiveDefault)
		}
		e, err := svc.ResolveModelProviderForContext(ctx, c)
		if err != nil {
			t.Fatalf("ResolveModelProviderForContext: %v", err)
		}
		if e.ID != prj.ID {
			t.Errorf("resolved default = %s, want project %s", e.ID, prj.ID)
		}
	})

	t.Run("cross-user isolation", func(t *testing.T) {
		c := ProviderContext{UserID: pgTestUserBob, WorkspaceID: pgTestWsAlpha}
		list, err := svc.ListEffectiveModelProviders(ctx, c)
		if err != nil {
			t.Fatalf("ListEffectiveModelProviders: %v", err)
		}
		// Bob sees the instance default, the ws-alpha workspace definition
		// (workspace definitions serve every anchored context), and his own
		// personal provider — but NOT Alice's personal provider and not the
		// prj-one project definition (his context has no project anchor).
		if len(list) != 3 || list[0].ID != usrBob.ID || list[1].ID != ws.ID || list[2].ID != inst.ID {
			t.Fatalf("bob visibility = %v, want [%s %s %s]", providerPGIDs(list), usrBob.ID, ws.ID, inst.ID)
		}
		for _, e := range list {
			if e.ID == usrAlice.ID || e.ID == prj.ID {
				t.Errorf("definition %s leaked into bob's context", e.ID)
			}
		}
		e, err := svc.ResolveModelProviderForContext(ctx, c)
		if err != nil {
			t.Fatalf("ResolveModelProviderForContext: %v", err)
		}
		if e.ID != usrBob.ID {
			t.Errorf("bob resolved default = %s, want his personal %s", e.ID, usrBob.ID)
		}
	})

	t.Run("cross-workspace isolation", func(t *testing.T) {
		c := ProviderContext{UserID: pgTestUserAlice, WorkspaceID: pgTestWsBeta, ProjectID: pgTestPrjBeta}
		list, err := svc.ListEffectiveModelProviders(ctx, c)
		if err != nil {
			t.Fatalf("ListEffectiveModelProviders: %v", err)
		}
		// personal (3), ws-beta (1), instance (0) — ws-alpha/prj-one definitions stay out.
		if len(list) != 3 || list[1].ID != beta.ID || list[2].ID != inst.ID {
			t.Fatalf("beta visibility = %v, want [%s %s %s]", providerPGIDs(list), usrAlice.ID, beta.ID, inst.ID)
		}
		for _, e := range list {
			if e.ID == ws.ID || e.ID == prj.ID {
				t.Errorf("ws-alpha definition %s leaked into ws-beta context", e.ID)
			}
		}
		e, err := svc.ResolveModelProviderForContext(ctx, c)
		if err != nil {
			t.Fatalf("ResolveModelProviderForContext: %v", err)
		}
		if e.ID != inst.ID {
			t.Errorf("beta resolved default = %s, want instance %s (beta is not a default)", e.ID, inst.ID)
		}
	})

	t.Run("cross-project isolation", func(t *testing.T) {
		c := ProviderContext{UserID: pgTestUserAlice, WorkspaceID: pgTestWsAlpha, ProjectID: pgTestPrjTwo}
		list, err := svc.ListEffectiveModelProviders(ctx, c)
		if err != nil {
			t.Fatalf("ListEffectiveModelProviders: %v", err)
		}
		// personal (3), prj-two (2), ws-alpha (1), instance (0); prj-one's
		// definition must not leak into prj-two.
		if len(list) != 4 || list[1].ID != two.ID || list[2].ID != ws.ID || list[3].ID != inst.ID {
			t.Fatalf("prj-two visibility = %v, want [%s %s %s %s]", providerPGIDs(list), usrAlice.ID, two.ID, ws.ID, inst.ID)
		}
		e, err := svc.ResolveModelProviderForContext(ctx, c)
		if err != nil {
			t.Fatalf("ResolveModelProviderForContext: %v", err)
		}
		if e.ID != ws.ID {
			t.Errorf("prj-two resolved default = %s, want workspace %s", e.ID, ws.ID)
		}
	})

	t.Run("context validation", func(t *testing.T) {
		_, err := svc.ListEffectiveModelProviders(ctx, ProviderContext{})
		pgRequireErrKind(t, err, org.ErrInvalid, "empty context")

		_, err = svc.ListEffectiveModelProviders(ctx, ProviderContext{UserID: pgTestUserAlice, ProjectID: pgTestPrjOne})
		pgRequireErrKind(t, err, org.ErrInvalid, "project without workspace")

		_, err = svc.ListEffectiveModelProviders(ctx, ProviderContext{UserID: pgTestUserAlice, WorkspaceID: pgTestWsBeta, ProjectID: pgTestPrjOne})
		pgRequireErrKind(t, err, org.ErrInvalid, "project from another workspace")

		_, err = svc.ListEffectiveModelProviders(ctx, ProviderContext{UserID: pgTestUserAlice, WorkspaceID: pgTestWsAlpha, ProjectID: "prj-missing"})
		pgRequireErrKind(t, err, org.ErrNotFound, "missing project")
	})
}

// TestProviderPGOverridePriorityChain walks one instance definition through
// the full override chain (workspace key → project cleared → user key → user
// cleared → deletes) and asserts that the nearest scope wins, that cleared
// stops inheritance, that deletes resume inheritance one level at a time,
// and that overrides never leak across users, workspaces, or projects.
func TestProviderPGOverridePriorityChain(t *testing.T) {
	svc, pool := newProviderPGService(t)
	ctx := context.Background()

	p := pgCreateProvider(t, svc, pgTestUserAlice, models.ProviderScope{}, CreateModelProviderInput{
		Name: "Shared Gateway", Slug: "shared-gw", BaseURL: "https://shared.example.com/v1",
		APIKey: "instance-key", IsDefault: true,
	})
	full := ProviderContext{UserID: pgTestUserAlice, WorkspaceID: pgTestWsAlpha, ProjectID: pgTestPrjOne}
	wsOnly := ProviderContext{UserID: pgTestUserAlice, WorkspaceID: pgTestWsAlpha}
	userScope := models.ProviderScope{OwnerUserID: providerScopeString(pgTestUserAlice)}

	// Baseline: the instance's own key is inherited at the user anchor.
	pgAssertKey(t, svc, full, p.ID, true, "inherited")

	// Workspace override beats the instance key everywhere in the workspace.
	if _, err := svc.UpsertModelProviderKeyOverride(ctx, p.ID, models.ProviderScope{WorkspaceID: providerScopeString(pgTestWsAlpha)}, pgKey("ws-key"), false); err != nil {
		t.Fatalf("upsert workspace override: %v", err)
	}
	pgAssertKey(t, svc, full, p.ID, true, "override")
	pgAssertKey(t, svc, wsOnly, p.ID, true, "override")

	// Project cleared override beats the workspace key inside the project
	// (nearest wins) but not outside it.
	if _, err := svc.UpsertModelProviderKeyOverride(ctx, p.ID, models.ProviderScope{ProjectID: providerScopeString(pgTestPrjOne)}, nil, true); err != nil {
		t.Fatalf("upsert project cleared override: %v", err)
	}
	pgAssertKey(t, svc, full, p.ID, false, "none")
	pgAssertKey(t, svc, wsOnly, p.ID, true, "override")

	// User override beats the project's cleared override for its owner.
	if _, err := svc.UpsertModelProviderKeyOverride(ctx, p.ID, userScope, pgKey("user-key"), false); err != nil {
		t.Fatalf("upsert user override: %v", err)
	}
	pgAssertKey(t, svc, full, p.ID, true, "override")

	// Re-upserting the same scope replaces the override in place (conflict →
	// DO UPDATE): flipping to cleared stops inheritance again.
	if _, err := svc.UpsertModelProviderKeyOverride(ctx, p.ID, userScope, nil, true); err != nil {
		t.Fatalf("re-upsert user override as cleared: %v", err)
	}
	pgAssertKey(t, svc, full, p.ID, false, "none")
	var userRows int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM model_provider_key_override WHERE provider_id=$1 AND owner_user_id=$2`, p.ID, pgTestUserAlice).Scan(&userRows); err != nil {
		t.Fatalf("count user override rows: %v", err)
	}
	if userRows != 1 {
		t.Errorf("user override rows = %d, want 1 (upsert must replace, not duplicate)", userRows)
	}

	// Deleting the user override resumes inheritance one level at a time:
	// the project's cleared override still shadows the workspace key.
	if err := svc.DeleteModelProviderKeyOverride(ctx, p.ID, userScope); err != nil {
		t.Fatalf("delete user override: %v", err)
	}
	pgAssertKey(t, svc, full, p.ID, false, "none")

	if err := svc.DeleteModelProviderKeyOverride(ctx, p.ID, models.ProviderScope{ProjectID: providerScopeString(pgTestPrjOne)}); err != nil {
		t.Fatalf("delete project override: %v", err)
	}
	pgAssertKey(t, svc, full, p.ID, true, "override") // workspace key wins again

	if err := svc.DeleteModelProviderKeyOverride(ctx, p.ID, models.ProviderScope{WorkspaceID: providerScopeString(pgTestWsAlpha)}); err != nil {
		t.Fatalf("delete workspace override: %v", err)
	}
	pgAssertKey(t, svc, full, p.ID, true, "inherited") // back to the instance key

	if err := svc.DeleteModelProviderKeyOverride(ctx, p.ID, models.ProviderScope{ProjectID: providerScopeString(pgTestPrjTwo)}); err == nil || !org.IsNotFound(err) {
		t.Errorf("delete non-existent override = %v, want not-found", err)
	}

	// Overrides never leak across users.
	p2 := pgCreateProvider(t, svc, pgTestUserAlice, models.ProviderScope{}, CreateModelProviderInput{
		Name: "Solo Gateway", Slug: "solo-gw", BaseURL: "https://solo.example.com/v1", APIKey: "solo-key",
	})
	bobCtx := ProviderContext{UserID: pgTestUserBob, WorkspaceID: pgTestWsAlpha, ProjectID: pgTestPrjOne}
	if _, err := svc.UpsertModelProviderKeyOverride(ctx, p2.ID, models.ProviderScope{OwnerUserID: providerScopeString(pgTestUserBob)}, nil, true); err != nil {
		t.Fatalf("bob user override: %v", err)
	}
	pgAssertKey(t, svc, full, p2.ID, true, "inherited") // Alice unaffected
	pgAssertKey(t, svc, bobCtx, p2.ID, false, "none")   // Bob's cleared applies to Bob
	if _, err := svc.UpsertModelProviderKeyOverride(ctx, p2.ID, userScope, pgKey("alice-key"), false); err != nil {
		t.Fatalf("alice user override: %v", err)
	}
	pgAssertKey(t, svc, full, p2.ID, true, "override")
	pgAssertKey(t, svc, bobCtx, p2.ID, false, "none") // Bob still sees only his own

	// Overrides never leak across workspaces or projects.
	p3 := pgCreateProvider(t, svc, pgTestUserAlice, models.ProviderScope{}, CreateModelProviderInput{
		Name: "Edge Gateway", Slug: "edge-gw", BaseURL: "https://edge.example.com/v1", APIKey: "edge-key",
	})
	betaCtx := ProviderContext{UserID: pgTestUserAlice, WorkspaceID: pgTestWsBeta, ProjectID: pgTestPrjBeta}
	twoCtx := ProviderContext{UserID: pgTestUserAlice, WorkspaceID: pgTestWsAlpha, ProjectID: pgTestPrjTwo}
	if _, err := svc.UpsertModelProviderKeyOverride(ctx, p3.ID, models.ProviderScope{ProjectID: providerScopeString(pgTestPrjOne)}, nil, true); err != nil {
		t.Fatalf("prj-one override: %v", err)
	}
	pgAssertKey(t, svc, full, p3.ID, false, "none")
	pgAssertKey(t, svc, twoCtx, p3.ID, true, "inherited")  // other project unaffected
	pgAssertKey(t, svc, betaCtx, p3.ID, true, "inherited") // other workspace unaffected

	if _, err := svc.UpsertModelProviderKeyOverride(ctx, p3.ID, models.ProviderScope{WorkspaceID: providerScopeString(pgTestWsAlpha)}, nil, true); err != nil {
		t.Fatalf("ws-alpha override: %v", err)
	}
	pgAssertKey(t, svc, betaCtx, p3.ID, true, "inherited") // ws-beta unaffected
	pgAssertKey(t, svc, twoCtx, p3.ID, false, "none")      // ws-alpha override matches any prj-one... any ws-alpha context
}

// TestProviderPGOverrideScopeRules covers the domain guards on key-override
// creation, invalid api_key/cleared combinations, and scope-local slug
// conflicts.
func TestProviderPGOverrideScopeRules(t *testing.T) {
	svc, pool := newProviderPGService(t)
	ctx := context.Background()

	inst := pgCreateProvider(t, svc, pgTestUserAlice, models.ProviderScope{}, CreateModelProviderInput{
		Name: "Rule Inst", Slug: "rule-inst", BaseURL: "https://rule-inst.example.com/v1", APIKey: "inst-key",
	})
	wsProv := pgCreateProvider(t, svc, pgTestUserAlice, models.ProviderScope{WorkspaceID: providerScopeString(pgTestWsAlpha)}, CreateModelProviderInput{
		Name: "Rule WS", Slug: "rule-ws", BaseURL: "https://rule-ws.example.com/v1", APIKey: "ws-key",
	})
	prjProv := pgCreateProvider(t, svc, pgTestUserAlice, models.ProviderScope{ProjectID: providerScopeString(pgTestPrjOne)}, CreateModelProviderInput{
		Name: "Rule Prj", Slug: "rule-prj", BaseURL: "https://rule-prj.example.com/v1", APIKey: "prj-key",
	})
	aliceProv := pgCreateProvider(t, svc, pgTestUserAlice, models.ProviderScope{OwnerUserID: providerScopeString(pgTestUserAlice)}, CreateModelProviderInput{
		Name: "Rule Alice", Slug: "rule-alice", BaseURL: "https://rule-alice.example.com/v1", APIKey: "alice-key",
	})

	t.Run("override cannot be created above the definition scope", func(t *testing.T) {
		_, err := svc.UpsertModelProviderKeyOverride(ctx, prjProv.ID, models.ProviderScope{}, pgKey("k"), false)
		pgRequireErrKind(t, err, org.ErrInvalid, "instance override of project definition")

		_, err = svc.UpsertModelProviderKeyOverride(ctx, wsProv.ID, models.ProviderScope{}, pgKey("k"), false)
		pgRequireErrKind(t, err, org.ErrInvalid, "instance override of workspace definition")

		// Same scope is allowed.
		if _, err := svc.UpsertModelProviderKeyOverride(ctx, prjProv.ID, models.ProviderScope{ProjectID: providerScopeString(pgTestPrjOne)}, pgKey("k"), false); err != nil {
			t.Errorf("project override of project definition: %v", err)
		}
		// Instance definitions accept any override scope.
		if _, err := svc.UpsertModelProviderKeyOverride(ctx, inst.ID, models.ProviderScope{WorkspaceID: providerScopeString(pgTestWsBeta)}, pgKey("k"), false); err != nil {
			t.Errorf("workspace override of instance definition: %v", err)
		}
		if _, err := svc.UpsertModelProviderKeyOverride(ctx, inst.ID, models.ProviderScope{OwnerUserID: providerScopeString(pgTestUserBob)}, pgKey("k"), false); err != nil {
			t.Errorf("user override of instance definition: %v", err)
		}
	})

	t.Run("personal providers can only be overridden by their owner", func(t *testing.T) {
		_, err := svc.UpsertModelProviderKeyOverride(ctx, aliceProv.ID, models.ProviderScope{OwnerUserID: providerScopeString(pgTestUserBob)}, pgKey("k"), false)
		pgRequireErrKind(t, err, org.ErrInvalid, "bob overriding alice's personal provider")

		_, err = svc.UpsertModelProviderKeyOverride(ctx, aliceProv.ID, models.ProviderScope{ProjectID: providerScopeString(pgTestPrjOne)}, pgKey("k"), false)
		pgRequireErrKind(t, err, org.ErrInvalid, "project override of personal provider")

		_, err = svc.UpsertModelProviderKeyOverride(ctx, aliceProv.ID, models.ProviderScope{WorkspaceID: providerScopeString(pgTestWsAlpha)}, pgKey("k"), false)
		pgRequireErrKind(t, err, org.ErrInvalid, "workspace override of personal provider")

		if _, err := svc.UpsertModelProviderKeyOverride(ctx, aliceProv.ID, models.ProviderScope{OwnerUserID: providerScopeString(pgTestUserAlice)}, pgKey("k"), false); err != nil {
			t.Errorf("owner user override: %v", err)
		}
	})

	t.Run("project overrides stay in the same project", func(t *testing.T) {
		_, err := svc.UpsertModelProviderKeyOverride(ctx, prjProv.ID, models.ProviderScope{ProjectID: providerScopeString(pgTestPrjTwo)}, pgKey("k"), false)
		pgRequireErrKind(t, err, org.ErrInvalid, "cross-project override")
	})

	t.Run("project overrides of workspace definitions stay in that workspace", func(t *testing.T) {
		_, err := svc.UpsertModelProviderKeyOverride(ctx, wsProv.ID, models.ProviderScope{ProjectID: providerScopeString(pgTestPrjBeta)}, pgKey("k"), false)
		pgRequireErrKind(t, err, org.ErrInvalid, "cross-workspace project override")

		if _, err := svc.UpsertModelProviderKeyOverride(ctx, wsProv.ID, models.ProviderScope{ProjectID: providerScopeString(pgTestPrjOne)}, pgKey("k"), false); err != nil {
			t.Errorf("in-workspace project override: %v", err)
		}

		_, err = svc.UpsertModelProviderKeyOverride(ctx, wsProv.ID, models.ProviderScope{ProjectID: providerScopeString("prj-missing")}, pgKey("k"), false)
		pgRequireErrKind(t, err, org.ErrNotFound, "override referencing a missing project")
	})

	t.Run("missing project is a not-found error for instance definitions", func(t *testing.T) {
		_, err := svc.UpsertModelProviderKeyOverride(ctx, inst.ID, models.ProviderScope{ProjectID: providerScopeString("prj-missing")}, pgKey("k"), false)
		pgRequireErrKind(t, err, org.ErrNotFound, "instance provider override referencing a missing project")
	})

	t.Run("base URL cannot change while an override exists", func(t *testing.T) {
		endpointProv := pgCreateProvider(t, svc, pgTestUserAlice, models.ProviderScope{OwnerUserID: providerScopeString(pgTestUserAlice)}, CreateModelProviderInput{
			Name: "Endpoint Rule", Slug: "endpoint-rule", BaseURL: "https://endpoint-rule.example.com/v1",
		})
		scope := models.ProviderScope{OwnerUserID: providerScopeString(pgTestUserAlice)}
		if _, err := svc.UpsertModelProviderKeyOverride(ctx, endpointProv.ID, scope, pgKey("override-key"), false); err != nil {
			t.Fatalf("create override: %v", err)
		}
		newBase := "https://redirect.example.com/v1"
		_, err := svc.PatchModelProviderInScope(ctx, endpointProv.ID, nil, &newBase, nil, nil, nil)
		pgRequireErrKind(t, err, org.ErrConflict, "base URL change with override")
		got, err := svc.GetModelProvider(ctx, endpointProv.ID)
		if err != nil {
			t.Fatalf("reload provider: %v", err)
		}
		if got.BaseURL != endpointProv.BaseURL {
			t.Errorf("base URL changed despite override: %q", got.BaseURL)
		}
		if err := svc.DeleteModelProviderKeyOverride(ctx, endpointProv.ID, scope); err != nil {
			t.Fatalf("delete override: %v", err)
		}
		updated, err := svc.PatchModelProviderInScope(ctx, endpointProv.ID, nil, &newBase, nil, nil, nil)
		if err != nil {
			t.Fatalf("base URL change after override deletion: %v", err)
		}
		if updated.BaseURL != newBase {
			t.Errorf("base URL after override deletion = %q, want %q", updated.BaseURL, newBase)
		}
	})

	t.Run("invalid api_key/cleared combinations", func(t *testing.T) {
		scope := models.ProviderScope{OwnerUserID: providerScopeString(pgTestUserCarol)}
		_, err := svc.UpsertModelProviderKeyOverride(ctx, inst.ID, scope, nil, false)
		pgRequireErrKind(t, err, org.ErrInvalid, "neither key nor cleared")

		_, err = svc.UpsertModelProviderKeyOverride(ctx, inst.ID, scope, pgKey(""), false)
		pgRequireErrKind(t, err, org.ErrInvalid, "empty key without cleared")

		_, err = svc.UpsertModelProviderKeyOverride(ctx, inst.ID, scope, pgKey("k"), true)
		pgRequireErrKind(t, err, org.ErrInvalid, "key together with cleared")

		o, err := svc.UpsertModelProviderKeyOverride(ctx, inst.ID, scope, nil, true)
		if err != nil {
			t.Fatalf("cleared-only override: %v", err)
		}
		if !o.Cleared || o.APIKeyEncrypted != nil {
			t.Errorf("cleared override = cleared:%t blob:%v; want true/nil", o.Cleared, o.APIKeyEncrypted != nil)
		}
	})

	t.Run("override for an unknown provider is 404", func(t *testing.T) {
		_, err := svc.UpsertModelProviderKeyOverride(ctx, "mp-missing", models.ProviderScope{}, pgKey("k"), false)
		pgRequireErrKind(t, err, org.ErrNotFound, "unknown provider")
	})

	t.Run("slug conflicts are scope-local", func(t *testing.T) {
		mk := func(creator string, scope models.ProviderScope, slug string) error {
			_, err := svc.CreateModelProviderInScope(ctx, scope, CreateModelProviderInput{
				Name: "Dup " + slug, Slug: slug, BaseURL: "https://dup.example.com/v1",
			}, creator)
			return err
		}
		// The same slug coexists across different scopes.
		if err := mk(pgTestUserAlice, models.ProviderScope{OwnerUserID: providerScopeString(pgTestUserAlice)}, "dup-slug"); err != nil {
			t.Fatalf("alice dup-slug: %v", err)
		}
		if err := mk(pgTestUserBob, models.ProviderScope{OwnerUserID: providerScopeString(pgTestUserBob)}, "dup-slug"); err != nil {
			t.Fatalf("bob dup-slug (different user scope): %v", err)
		}
		if err := mk(pgTestUserAlice, models.ProviderScope{WorkspaceID: providerScopeString(pgTestWsAlpha)}, "dup-slug"); err != nil {
			t.Fatalf("ws dup-slug (different scope): %v", err)
		}
		if err := mk(pgTestUserAlice, models.ProviderScope{ProjectID: providerScopeString(pgTestPrjOne)}, "dup-slug"); err != nil {
			t.Fatalf("prj dup-slug (different scope): %v", err)
		}
		// The same slug in the SAME scope conflicts.
		err := mk(pgTestUserAlice, models.ProviderScope{OwnerUserID: providerScopeString(pgTestUserAlice)}, "dup-slug")
		pgRequireErrKind(t, err, org.ErrConflict, "duplicate slug in same scope")
	})

	t.Run("upsert conflict replaces the stored key in place", func(t *testing.T) {
		scope := models.ProviderScope{OwnerUserID: providerScopeString(pgTestUserAlice)}
		if _, err := svc.UpsertModelProviderKeyOverride(ctx, inst.ID, scope, pgKey("first-key"), false); err != nil {
			t.Fatalf("first upsert: %v", err)
		}
		if _, err := svc.UpsertModelProviderKeyOverride(ctx, inst.ID, scope, pgKey("second-key"), false); err != nil {
			t.Fatalf("second upsert (conflict target): %v", err)
		}
		var blob []byte
		var cleared bool
		err := pool.QueryRow(ctx, `SELECT api_key_encrypted, cleared FROM model_provider_key_override WHERE provider_id=$1 AND owner_user_id=$2`,
			inst.ID, pgTestUserAlice).Scan(&blob, &cleared)
		if err != nil {
			t.Fatalf("read override row: %v", err)
		}
		if cleared {
			t.Error("override row is cleared after a keyed upsert")
		}
		dec, err := crypto.Decrypt(svc.encKey, blob)
		if err != nil {
			t.Fatalf("decrypt overridden key: %v", err)
		}
		if dec != "second-key" {
			t.Errorf("stored override key = %q, want %q (latest upsert must win)", dec, "second-key")
		}
	})
}

// TestProviderPGNearestDefaultWins covers effective-default election: with
// defaults at all four scopes, the nearest scope wins and deletion falls
// through to the next-nearest.
func TestProviderPGNearestDefaultWins(t *testing.T) {
	svc, _ := newProviderPGService(t)
	ctx := context.Background()
	c := ProviderContext{UserID: pgTestUserAlice, WorkspaceID: pgTestWsAlpha, ProjectID: pgTestPrjOne}

	inst := pgCreateProvider(t, svc, pgTestUserAlice, models.ProviderScope{}, CreateModelProviderInput{
		Name: "Def Inst", Slug: "def-inst", BaseURL: "https://def-inst.example.com/v1", APIKey: "k", IsDefault: true,
	})
	ws := pgCreateProvider(t, svc, pgTestUserAlice, models.ProviderScope{WorkspaceID: providerScopeString(pgTestWsAlpha)}, CreateModelProviderInput{
		Name: "Def WS", Slug: "def-ws", BaseURL: "https://def-ws.example.com/v1", APIKey: "k", IsDefault: true,
	})
	prj := pgCreateProvider(t, svc, pgTestUserAlice, models.ProviderScope{ProjectID: providerScopeString(pgTestPrjOne)}, CreateModelProviderInput{
		Name: "Def Prj", Slug: "def-prj", BaseURL: "https://def-prj.example.com/v1", APIKey: "k", IsDefault: true,
	})
	usr := pgCreateProvider(t, svc, pgTestUserAlice, models.ProviderScope{OwnerUserID: providerScopeString(pgTestUserAlice)}, CreateModelProviderInput{
		Name: "Def Usr", Slug: "def-usr", BaseURL: "https://def-usr.example.com/v1", APIKey: "k", IsDefault: true,
	})

	resolveWant := func(want *models.ModelProvider, label string) {
		t.Helper()
		e, err := svc.ResolveModelProviderForContext(ctx, c)
		if err != nil {
			t.Fatalf("%s: ResolveModelProviderForContext: %v", label, err)
		}
		if e.ID != want.ID {
			t.Errorf("%s: resolved default = %s (%s), want %s", label, e.ID, e.Name, want.Name)
		}
		if !e.IsEffectiveDefault {
			t.Errorf("%s: resolved provider is not marked IsEffectiveDefault", label)
		}
	}

	resolveWant(usr, "all four defaults")

	// Exactly one effective default, and it sorts first (nearest scope first).
	list, err := svc.ListEffectiveModelProviders(ctx, c)
	if err != nil {
		t.Fatalf("ListEffectiveModelProviders: %v", err)
	}
	count := 0
	for _, e := range list {
		if e.IsEffectiveDefault {
			count++
		}
	}
	if count != 1 {
		t.Errorf("IsEffectiveDefault count = %d, want 1", count)
	}
	if len(list) == 0 || list[0].ID != usr.ID {
		t.Errorf("first entry = %v, want personal default %s", providerPGIDs(list), usr.ID)
	}

	// Deleting each default falls through to the next-nearest scope.
	for _, step := range []struct {
		del  *models.ModelProvider
		want *models.ModelProvider
	}{
		{usr, prj},
		{prj, ws},
		{ws, inst},
	} {
		if err := svc.DeleteModelProvider(ctx, step.del.ID); err != nil {
			t.Fatalf("delete %s: %v", step.del.Name, err)
		}
		resolveWant(step.want, "after deleting "+step.del.Name)
	}

	if err := svc.DeleteModelProvider(ctx, inst.ID); err != nil {
		t.Fatalf("delete instance default: %v", err)
	}
	_, err = svc.ResolveModelProviderForContext(ctx, c)
	pgRequireErrKind(t, err, org.ErrConflict, "resolve with no defaults left")
}

func TestProviderPGTargetedContextVisibility(t *testing.T) {
	svc, _ := newProviderPGService(t)
	ctx := context.Background()
	instance := pgCreateProvider(t, svc, pgTestUserAlice, models.ProviderScope{}, CreateModelProviderInput{
		Name: "Visible instance", Slug: "visible-instance", BaseURL: "https://visible-instance.example.com/v1",
	})
	workspace := pgCreateProvider(t, svc, pgTestUserAlice, models.ProviderScope{WorkspaceID: providerScopeString(pgTestWsAlpha)}, CreateModelProviderInput{
		Name: "Visible workspace", Slug: "visible-workspace", BaseURL: "https://visible-workspace.example.com/v1",
	})
	project := pgCreateProvider(t, svc, pgTestUserAlice, models.ProviderScope{ProjectID: providerScopeString(pgTestPrjOne)}, CreateModelProviderInput{
		Name: "Visible project", Slug: "visible-project", BaseURL: "https://visible-project.example.com/v1",
	})
	foreign := pgCreateProvider(t, svc, pgTestUserAlice, models.ProviderScope{WorkspaceID: providerScopeString(pgTestWsBeta)}, CreateModelProviderInput{
		Name: "Foreign workspace", Slug: "foreign-workspace", BaseURL: "https://foreign-workspace.example.com/v1",
	})
	providerContext := ProviderContext{UserID: pgTestUserAlice, WorkspaceID: pgTestWsAlpha, ProjectID: pgTestPrjOne}
	for _, want := range []*models.ModelProvider{instance, workspace, project} {
		got, err := svc.GetModelProviderInContext(ctx, want.ID, providerContext)
		if err != nil {
			t.Fatalf("visible provider %s: %v", want.ID, err)
		}
		if got.ID != want.ID {
			t.Errorf("visible provider = %s, want %s", got.ID, want.ID)
		}
	}
	for _, id := range []string{foreign.ID, "mp-missing"} {
		_, err := svc.GetModelProviderInContext(ctx, id, providerContext)
		pgRequireErrKind(t, err, org.ErrNotFound, "targeted provider visibility")
	}
}

func TestProviderPGConcurrentDefaultPromotions(t *testing.T) {
	svc, _ := newProviderPGService(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	first := pgCreateProvider(t, svc, pgTestUserAlice, models.ProviderScope{}, CreateModelProviderInput{
		Name: "Concurrent One", Slug: "concurrent-one", BaseURL: "https://one.example.com/v1", IsDefault: true,
	})
	second := pgCreateProvider(t, svc, pgTestUserAlice, models.ProviderScope{}, CreateModelProviderInput{
		Name: "Concurrent Two", Slug: "concurrent-two", BaseURL: "https://two.example.com/v1",
	})
	start := make(chan struct{})
	errs := make(chan error, 2)
	promote := true
	for _, provider := range []*models.ModelProvider{first, second} {
		go func(provider *models.ModelProvider) {
			<-start
			_, err := svc.PatchModelProviderInScope(ctx, provider.ID, nil, nil, nil, nil, &promote)
			errs <- err
		}(provider)
	}
	close(start)
	for range 2 {
		if err := <-errs; err != nil {
			// The partial unique index is the final backstop: a promotion can
			// lose the race and receive a conflict, but must never corrupt the
			// one-default invariant or surface a server error.
			var providerErr *org.Error
			if !errors.As(err, &providerErr) || providerErr.Kind != org.ErrConflict {
				t.Errorf("concurrent default promotion: %v", err)
			}
		}
	}

	list, err := svc.ListEffectiveModelProviders(ctx, ProviderContext{UserID: pgTestUserAlice})
	if err != nil {
		t.Fatalf("list providers after concurrent promotions: %v", err)
	}
	defaults := 0
	for _, provider := range list {
		if provider.IsDefault {
			defaults++
		}
	}
	if defaults != 1 {
		t.Errorf("default count after concurrent promotions = %d, want 1", defaults)
	}
}

func TestProviderPGConcurrentEndpointAndOverride(t *testing.T) {
	svc, pool := newProviderPGService(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	scope := models.ProviderScope{OwnerUserID: providerScopeString(pgTestUserAlice)}

	for i := 0; i < 20; i++ {
		provider := pgCreateProvider(t, svc, pgTestUserAlice, scope, CreateModelProviderInput{
			Name: fmt.Sprintf("Race %d", i), Slug: fmt.Sprintf("race-%d", i),
			BaseURL: fmt.Sprintf("https://before-%d.example.com/v1", i), APIKey: "definition-key",
		})
		newBase := fmt.Sprintf("https://after-%d.example.com/v1", i)
		start := make(chan struct{})
		patchResult := make(chan error, 1)
		overrideResult := make(chan error, 1)
		go func(providerID, baseURL string) {
			<-start
			_, err := svc.PatchModelProviderInScope(ctx, providerID, nil, &baseURL, nil, nil, nil)
			patchResult <- err
		}(provider.ID, newBase)
		go func(providerID string) {
			<-start
			_, err := svc.UpsertModelProviderKeyOverride(ctx, providerID, scope, pgKey("override-key"), false)
			overrideResult <- err
		}(provider.ID)
		close(start)

		patchErr := <-patchResult
		overrideErr := <-overrideResult
		if overrideErr != nil {
			t.Fatalf("concurrent override %d: %v", i, overrideErr)
		}
		if patchErr != nil {
			pgRequireErrKind(t, patchErr, org.ErrConflict, "concurrent endpoint patch")
		}

		var baseURL string
		var overrideCount int
		if err := pool.QueryRow(ctx, `
			SELECT base_url, (SELECT count(*) FROM model_provider_key_override WHERE provider_id=$1)
			FROM model_provider WHERE id=$1`, provider.ID).Scan(&baseURL, &overrideCount); err != nil {
			t.Fatalf("read race %d result: %v", i, err)
		}
		if overrideCount != 1 {
			t.Fatalf("race %d override count = %d, want 1", i, overrideCount)
		}
		if patchErr != nil && baseURL != provider.BaseURL {
			t.Errorf("race %d: rejected patch changed base URL to %q", i, baseURL)
		}
		if patchErr == nil && baseURL != newBase {
			t.Errorf("race %d: committed patch base URL = %q, want %q", i, baseURL, newBase)
		}
	}
}

func providerPGIDs(list []models.EffectiveModelProvider) []string {
	out := make([]string, 0, len(list))
	for _, e := range list {
		out = append(out, e.ID)
	}
	return out
}
