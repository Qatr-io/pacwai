package migrate

import (
	"context"
	"testing"
)

func TestProviderModelsMigrationIsOrderedAfterAudit(t *testing.T) {
	migrations, err := load()
	if err != nil {
		t.Fatalf("load migrations: %v", err)
	}
	indices := make(map[int]int, len(migrations))
	for i, migration := range migrations {
		indices[migration.Version] = i
	}

	auditIndex, ok := indices[14]
	if !ok {
		t.Fatal("migration 0014_audit is missing")
	}
	modelsMigration := migrationByVersion(t, 15)
	modelsIndex, ok := indices[modelsMigration.Version]
	if !ok {
		t.Fatalf("migration %d is missing", modelsMigration.Version)
	}
	if modelsMigration.Name != "provider_models" {
		t.Errorf("migration 0015 name = %q, want %q", modelsMigration.Name, "provider_models")
	}
	if modelsIndex <= auditIndex {
		t.Errorf("migration 0015 is at index %d, after 0014 at index %d", modelsIndex, auditIndex)
	}
}

func TestProviderModelsMigrationAddsDefaultAndDownPreservesProviders(t *testing.T) {
	pool := newProviderMigrationTestSchemaBase(t)
	ctx := context.Background()

	applyProviderMigrationsUpTo(t, pool, 14)
	seedProviderMigrationTenant(t, pool)

	workspaceID := "w1"
	insertMigrationProvider(t, pool, "mp_existing_instance", "existing-instance", nil, nil, nil, []byte("instance-key"))
	insertMigrationProvider(t, pool, "mp_existing_workspace", "existing-workspace", &workspaceID, nil, nil, []byte("workspace-key"))

	if err := Run(ctx, pool); err != nil {
		t.Fatalf("Run() after 0014: %v", err)
	}

	var columnType string
	var isNullable string
	var hasDefault string
	if err := pool.QueryRow(ctx, `
		SELECT data_type, is_nullable, column_default
		FROM information_schema.columns
		WHERE table_schema = current_schema()
		  AND table_name = 'model_provider'
		  AND column_name = 'models'
	`).Scan(&columnType, &isNullable, &hasDefault); err != nil {
		t.Fatalf("read model_provider.models column metadata: %v", err)
	}
	wantDefault := "'[]'::jsonb"
	if columnType != "jsonb" || isNullable != "NO" || hasDefault != wantDefault {
		t.Errorf("model_provider.models = type %q nullable %q default %q, want jsonb NOT NULL DEFAULT %s", columnType, isNullable, hasDefault, wantDefault)
	}

	var arrayCheckExists bool
	if err := pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM pg_constraint pc
			JOIN LATERAL unnest(pc.conkey) AS conkey(attnum) ON true
			JOIN pg_attribute pa ON pa.attrelid = pc.conrelid AND pa.attnum = conkey.attnum
			WHERE pc.conrelid = 'model_provider'::regclass
			  AND pc.contype = 'c'
			  AND pa.attname = 'models'
			  AND position('jsonb_typeof(models)' in pg_get_constraintdef(pc.oid)) > 0
		)
	`).Scan(&arrayCheckExists); err != nil {
		t.Fatalf("read model_provider.models array check: %v", err)
	}
	if !arrayCheckExists {
		t.Error("0015 up migration did not add CHECK (jsonb_typeof(models) = 'array')")
	}

	if _, err := pool.Exec(ctx, `
		INSERT INTO model_provider
			(id, workspace_id, name, slug, is_default, base_url, api_key_encrypted, created_by)
		VALUES ('mp_new_default', NULL, 'New provider', 'new-default', false, 'https://new.example.com/v1', 'new-key', 'u1')
	`); err != nil {
		t.Fatalf("insert provider relying on models default: %v", err)
	}

	var instanceModels, workspaceModels, newDefaultModels []byte
	if err := pool.QueryRow(ctx, `
		SELECT models FROM model_provider WHERE id = 'mp_existing_instance'
	`).Scan(&instanceModels); err != nil {
		t.Fatalf("read upgraded instance provider: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT models FROM model_provider WHERE id = 'mp_existing_workspace'
	`).Scan(&workspaceModels); err != nil {
		t.Fatalf("read upgraded workspace provider: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT models FROM model_provider WHERE id = 'mp_new_default'
	`).Scan(&newDefaultModels); err != nil {
		t.Fatalf("read new provider: %v", err)
	}
	if string(instanceModels) != "[]" || string(workspaceModels) != "[]" || string(newDefaultModels) != "[]" {
		t.Errorf("models = existing instance %s, existing workspace %s, new %s; want all []", instanceModels, workspaceModels, newDefaultModels)
	}

	if _, err := pool.Exec(ctx, `
		INSERT INTO model_provider
			(id, workspace_id, name, slug, is_default, base_url, api_key_encrypted, created_by, models)
		VALUES ('mp_non_array', NULL, 'Non-array provider', 'non-array', false, 'https://invalid.example.com/v1', 'invalid-key', 'u1', '{}'::jsonb)
	`); err == nil {
		t.Error("0015 up migration accepted a non-array models value")
	}

	migration := migrationByVersion(t, 15)
	if _, err := pool.Exec(ctx, migration.DownSQL); err != nil {
		t.Fatalf("apply 0015 down migration: %v", err)
	}

	var modelsColumnExists bool
	if err := pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM information_schema.columns
			WHERE table_schema = current_schema()
			  AND table_name = 'model_provider'
			  AND column_name = 'models'
		)
	`).Scan(&modelsColumnExists); err != nil {
		t.Fatalf("check model_provider.models after down migration: %v", err)
	}
	if modelsColumnExists {
		t.Error("0015 down migration left model_provider.models behind")
	}

	var arrayCheckStillExists bool
	if err := pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM pg_constraint pc
			WHERE pc.conrelid = 'model_provider'::regclass
			  AND pc.contype = 'c'
			  AND position('jsonb_typeof(models)' in pg_get_constraintdef(pc.oid)) > 0
		)
	`).Scan(&arrayCheckStillExists); err != nil {
		t.Fatalf("read model_provider.models array check after down migration: %v", err)
	}
	if arrayCheckStillExists {
		t.Error("0015 down migration left the models array check behind")
	}

	var survivingProviders int
	if err := pool.QueryRow(ctx, `
		SELECT count(*)
		FROM model_provider
		WHERE id IN ('mp_existing_instance', 'mp_existing_workspace', 'mp_new_default')
	`).Scan(&survivingProviders); err != nil {
		t.Fatalf("count providers after 0015 down migration: %v", err)
	}
	if survivingProviders != 3 {
		t.Errorf("surviving providers after 0015 down migration = %d, want 3", survivingProviders)
	}

	var auditTableExists bool
	if err := pool.QueryRow(ctx, `SELECT to_regclass('audit') IS NOT NULL`).Scan(&auditTableExists); err != nil {
		t.Fatalf("check audit table after 0015 down migration: %v", err)
	}
	if !auditTableExists {
		t.Error("0015 down migration removed the 0014 audit table")
	}
}

func TestProviderModelsMigrationDownRefusesNonEmptyCatalog(t *testing.T) {
	pool := newProviderMigrationTestSchemaBase(t)
	ctx := context.Background()
	applyProviderMigrationsUpTo(t, pool, 15)
	seedProviderMigrationTenant(t, pool)
	insertMigrationProvider(t, pool, "mp_nonempty", "nonempty", nil, nil, nil, []byte("key"))
	if _, err := pool.Exec(ctx, `
		UPDATE model_provider SET models=$1::jsonb WHERE id='mp_nonempty'
	`, `[{"id":"gpt-5","enabled":true,"is_default":true}]`); err != nil {
		t.Fatalf("seed non-empty catalog: %v", err)
	}

	migration := migrationByVersion(t, 15)
	if _, err := pool.Exec(ctx, migration.DownSQL); err == nil {
		t.Fatal("0015 down accepted a non-empty catalog, want a data-loss refusal")
	}

	var nonEmpty int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM model_provider
		WHERE id='mp_nonempty' AND jsonb_array_length(models) > 0
	`).Scan(&nonEmpty); err != nil {
		t.Fatalf("read catalog after refused down migration: %v", err)
	}
	if nonEmpty != 1 {
		t.Errorf("non-empty catalog count after refused down = %d, want 1", nonEmpty)
	}
}
