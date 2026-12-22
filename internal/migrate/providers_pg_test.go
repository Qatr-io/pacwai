package migrate

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// newProviderMigrationTestSchema creates an isolated schema on the explicitly
// supplied test database. The single connection is intentional: search_path is
// connection-local, and all migration/domain statements must see the same
// temporary schema. PACWAI_TEST_DB_URL must point to a disposable database.
func newProviderMigrationTestSchemaBase(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("PACWAI_TEST_DB_URL")
	if dsn == "" {
		t.Skip("set PACWAI_TEST_DB_URL to a disposable Postgres database for migration integration tests")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	t.Cleanup(cancel)
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse PACWAI_TEST_DB_URL: %v", err)
	}
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("open test Postgres pool: %v", err)
	}
	schema := fmt.Sprintf("pacwai_m2_migration_%d", time.Now().UnixNano())
	quotedSchema := pgx.Identifier{schema}.Sanitize()
	if _, err := pool.Exec(ctx, `CREATE SCHEMA `+quotedSchema); err != nil {
		pool.Close()
		t.Fatalf("create temporary schema: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `SET search_path TO public`)
		_, _ = pool.Exec(context.Background(), `DROP SCHEMA IF EXISTS `+quotedSchema+` CASCADE`)
		pool.Close()
	})
	if _, err := pool.Exec(ctx, `SET search_path TO `+quotedSchema+`, public`); err != nil {
		t.Fatalf("set temporary search_path: %v", err)
	}
	return pool
}

func newProviderMigrationTestSchema(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool := newProviderMigrationTestSchemaBase(t)
	if err := Run(context.Background(), pool); err != nil {
		t.Fatalf("apply migrations to temporary schema: %v", err)
	}
	return pool
}

func seedProviderMigrationTenant(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	statements := []string{
		`INSERT INTO users (id,email,password_hash,display_name,org_role) VALUES ('u1','u1@example.com','hash','User 1','admin')`,
		`INSERT INTO workspace (id,slug,name,created_by) VALUES ('w1','ws-1','Workspace 1','u1')`,
		`INSERT INTO team (id,workspace_id,slug,name,created_by) VALUES ('t1','w1','team-1','Team 1','u1')`,
		`INSERT INTO project (id,workspace_id,team_id,name,slug,created_by) VALUES ('p1','w1','t1','Project 1','project-1','u1')`,
	}
	for _, statement := range statements {
		if _, err := pool.Exec(ctx, statement); err != nil {
			t.Fatalf("seed migration tenant: %v", err)
		}
	}
}

func insertMigrationProvider(t *testing.T, pool *pgxpool.Pool, id, slug string, workspaceID, projectID, ownerID *string, key []byte) {
	t.Helper()
	_, err := pool.Exec(context.Background(), `
		INSERT INTO model_provider
			(id,workspace_id,project_id,owner_user_id,name,slug,provider_type,is_default,base_url,api_key_encrypted,created_by)
		VALUES ($1,$2,$3,$4,$5,$6,'other',false,'https://example.com/v1',$7,'u1')`,
		id, workspaceID, projectID, ownerID, id, slug, key)
	if err != nil {
		t.Fatalf("insert migration provider: %v", err)
	}
}

func migration13DownSQL(t *testing.T) string {
	t.Helper()
	migrations, err := load()
	if err != nil {
		t.Fatalf("load migrations: %v", err)
	}
	for _, migration := range migrations {
		if migration.Version == 13 {
			return migration.DownSQL
		}
	}
	t.Fatal("migration 0013 is missing")
	return ""
}

func applyProviderMigrationsUpTo(t *testing.T, pool *pgxpool.Pool, maxVersion int) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `CREATE TABLE schema_migrations (
		version int PRIMARY KEY,
		name text NOT NULL,
		applied_at timestamptz NOT NULL DEFAULT now()
	)`); err != nil {
		t.Fatalf("create migration ledger: %v", err)
	}
	migrations, err := load()
	if err != nil {
		t.Fatalf("load migrations: %v", err)
	}
	for _, migration := range migrations {
		if migration.Version > maxVersion {
			continue
		}
		tx, err := pool.Begin(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(context.Background(), migration.UpSQL); err != nil {
			_ = tx.Rollback(context.Background())
			t.Fatalf("apply migration %d: %v", migration.Version, err)
		}
		if _, err := tx.Exec(context.Background(), `INSERT INTO schema_migrations(version,name) VALUES($1,$2)`, migration.Version, migration.Name); err != nil {
			_ = tx.Rollback(context.Background())
			t.Fatalf("record migration %d: %v", migration.Version, err)
		}
		if err := tx.Commit(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
}

func TestHierarchicalProvidersDownRefusesUnsafeDataBeforeDDL(t *testing.T) {
	tests := []struct {
		name      string
		workspace *string
		project   *string
		owner     *string
		key       []byte
		override  bool
		wantError string
	}{
		{name: "keyless instance provider", key: nil, wantError: "keyless model_provider rows"},
		{name: "project provider", project: stringPointer("p1"), key: []byte("encrypted"), wantError: "project/user providers"},
		{name: "user provider", owner: stringPointer("u1"), key: []byte("encrypted"), wantError: "project/user providers"},
		{name: "instance provider with key override", key: []byte("encrypted"), override: true, wantError: "delete key overrides first"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pool := newProviderMigrationTestSchema(t)
			seedProviderMigrationTenant(t, pool)
			insertMigrationProvider(t, pool, "mp_test", "test-provider", tt.workspace, tt.project, tt.owner, tt.key)
			if tt.override {
				if _, err := pool.Exec(context.Background(), `
					INSERT INTO model_provider_key_override
						(provider_id,workspace_id,project_id,owner_user_id,api_key_encrypted,cleared)
					VALUES ('mp_test',NULL,NULL,NULL,'encrypted',false)`); err != nil {
					t.Fatalf("seed key override: %v", err)
				}
			}

			tx, err := pool.Begin(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			_, err = tx.Exec(context.Background(), migration13DownSQL(t))
			if err == nil {
				_ = tx.Rollback(context.Background())
				t.Fatal("down migration succeeded with incompatible provider data")
			}
			if !strings.Contains(err.Error(), tt.wantError) {
				t.Fatalf("down error = %v, want substring %q", err, tt.wantError)
			}
			_ = tx.Rollback(context.Background())

			var overrideTableExists bool
			if err := pool.QueryRow(context.Background(), `SELECT to_regclass('model_provider_key_override') IS NOT NULL`).Scan(&overrideTableExists); err != nil {
				t.Fatal(err)
			}
			if !overrideTableExists {
				t.Fatal("failed down migration dropped model_provider_key_override")
			}
			var projectColumnExists bool
			if err := pool.QueryRow(context.Background(), `
				SELECT EXISTS (
					SELECT 1 FROM information_schema.columns
					WHERE table_schema=current_schema() AND table_name='model_provider' AND column_name='project_id'
				)`).Scan(&projectColumnExists); err != nil {
				t.Fatal(err)
			}
			if !projectColumnExists {
				t.Fatal("failed down migration dropped model_provider.project_id")
			}
		})
	}
}

func TestHierarchicalProvidersRunUpgradesDatabaseAt0012(t *testing.T) {
	pool := newProviderMigrationTestSchemaBase(t)
	applyProviderMigrationsUpTo(t, pool, 12)
	seedProviderMigrationTenant(t, pool)

	// Seed the actual 0012 write shape, including an instance default that the
	// 0013 index rebuild must preserve. Run() must discover and apply 0013 and
	// every later migration, including 0014_audit.
	if _, err := pool.Exec(context.Background(), `
		INSERT INTO model_provider
			(id,workspace_id,name,slug,is_default,base_url,api_key_encrypted,created_by)
		VALUES ('mp_old',NULL,'Old provider','old-provider',true,'https://old.example.com/v1','encrypted','u1')`); err != nil {
		t.Fatalf("seed 0012 provider: %v", err)
	}
	if err := Run(context.Background(), pool); err != nil {
		t.Fatalf("Run() over a database at migration 0012: %v", err)
	}

	var providerType string
	var isDefault bool
	var encryptedKey []byte
	if err := pool.QueryRow(context.Background(), `
		SELECT provider_type,is_default,api_key_encrypted FROM model_provider WHERE id='mp_old'`).Scan(&providerType, &isDefault, &encryptedKey); err != nil {
		t.Fatalf("read upgraded provider: %v", err)
	}
	if providerType != "other" || !isDefault || string(encryptedKey) != "encrypted" {
		t.Errorf("upgraded provider = type %q default %t key %q, want other/true/encrypted", providerType, isDefault, encryptedKey)
	}
	var defaultIndexExists bool
	if err := pool.QueryRow(context.Background(), `SELECT to_regclass('ux_model_provider_default_instance') IS NOT NULL`).Scan(&defaultIndexExists); err != nil {
		t.Fatal(err)
	}
	if !defaultIndexExists {
		t.Error("0013 did not recreate the instance default index")
	}
}

func TestHierarchicalProvidersDownRestoresCompatibleSchema(t *testing.T) {
	pool := newProviderMigrationTestSchema(t)
	seedProviderMigrationTenant(t, pool)
	workspaceID := "w1"
	insertMigrationProvider(t, pool, "mp_instance", "instance-provider", nil, nil, nil, []byte("encrypted"))
	insertMigrationProvider(t, pool, "mp_workspace", "workspace-provider", &workspaceID, nil, nil, []byte("encrypted"))

	tx, err := pool.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(context.Background(), migration13DownSQL(t)); err != nil {
		_ = tx.Rollback(context.Background())
		t.Fatalf("compatible down migration failed: %v", err)
	}
	if err := tx.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}

	var projectColumnExists bool
	if err := pool.QueryRow(context.Background(), `
		SELECT EXISTS (
			SELECT 1 FROM information_schema.columns
			WHERE table_schema=current_schema() AND table_name='model_provider' AND column_name='project_id'
		)`).Scan(&projectColumnExists); err != nil {
		t.Fatal(err)
	}
	if projectColumnExists {
		t.Fatal("down migration left model_provider.project_id behind")
	}
	var overrideTableExists bool
	if err := pool.QueryRow(context.Background(), `SELECT to_regclass('model_provider_key_override') IS NOT NULL`).Scan(&overrideTableExists); err != nil {
		t.Fatal(err)
	}
	if overrideTableExists {
		t.Fatal("down migration left model_provider_key_override behind")
	}
	// The old write shape must work again after the rollback.
	if _, err := pool.Exec(context.Background(), `
		INSERT INTO model_provider (id,workspace_id,name,slug,base_url,api_key_encrypted,created_by)
		VALUES ('mp_old','w1','Old provider','old-provider','https://old.example.com/v1','encrypted','u1')`); err != nil {
		t.Fatalf("old provider write shape after down migration: %v", err)
	}
}

func stringPointer(value string) *string { return &value }
