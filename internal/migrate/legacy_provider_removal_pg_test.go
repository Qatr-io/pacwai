package migrate

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// TestLegacyProviderRemovalMigrationIsRegistered pins the 0019 migration as a
// single versioned up/down pair after the existing AI-proxy migration.
func TestLegacyProviderRemovalMigrationIsRegistered(t *testing.T) {
	migrations, err := load()
	if err != nil {
		t.Fatalf("load migrations: %v", err)
	}

	counts := map[int]int{}
	indices := map[int]int{}
	for i, migration := range migrations {
		counts[migration.Version]++
		indices[migration.Version] = i
	}
	if counts[19] != 1 {
		t.Fatalf("migration 0019 registration count = %d, want exactly 1", counts[19])
	}
	aiIndex, aiOK := indices[18]
	legacyIndex := indices[19]
	if !aiOK || legacyIndex <= aiIndex {
		t.Fatalf("migration 0019 is not registered after migration 0018 (0018 present=%t, indices 0018=%d 0019=%d)", aiOK, aiIndex, legacyIndex)
	}

	migration := migrations[legacyIndex]
	if migration.Name != "remove_legacy_provider_secret" {
		t.Errorf("migration 0019 name = %q, want %q", migration.Name, "remove_legacy_provider_secret")
	}
	if strings.TrimSpace(migration.UpSQL) == "" || strings.TrimSpace(migration.DownSQL) == "" {
		t.Fatal("migration 0019 must provide both up and down SQL")
	}
	up := normalizeSQL(migration.UpSQL)
	down := normalizeSQL(migration.DownSQL)
	lockIndex := strings.Index(up, "lock table user_secret in access exclusive mode")
	deleteIndex := strings.Index(up, "delete from user_secret")
	if lockIndex < 0 || deleteIndex < 0 || lockIndex > deleteIndex {
		t.Error("0019 up SQL must lock user_secret against legacy writers before deleting rows")
	}
	if !strings.Contains(up, "delete from user_secret") || !strings.Contains(up, "kind = 'provider'") {
		t.Error("migration 0019 up SQL must delete user_secret rows whose kind is provider")
	}
	if !strings.Contains(up, "drop constraint if exists user_secret_kind_check") {
		t.Error("migration 0019 up SQL must drop the exact user_secret_kind_check constraint")
	}
	if !strings.Contains(up, "add constraint user_secret_kind_check check (kind = 'git')") {
		t.Error("migration 0019 up SQL must recreate user_secret_kind_check as Git-only")
	}
	if !strings.Contains(down, "drop constraint if exists user_secret_kind_check") {
		t.Error("migration 0019 down SQL must drop the exact user_secret_kind_check constraint")
	}
	if !strings.Contains(down, "add constraint user_secret_kind_check check (kind in ('git','provider'))") {
		t.Error("migration 0019 down SQL must widen user_secret_kind_check back to ('git','provider')")
	}
}

// TestLegacyProviderRemovalMigrationDeletesProviderSecretsAndLimitsKinds uses
// a real schema at 0018, applies 0019 through the production runner, and
// verifies the irreversible deletion plus the final Git-only invariant. The
// down migration restores the historical two-kind CHECK without pretending the
// deleted provider credentials can be recovered.
func TestLegacyProviderRemovalMigrationDeletesProviderSecretsAndLimitsKinds(t *testing.T) {
	pool := newGitCredentialsMigrationTestSchemaBase(t)
	ctx := context.Background()
	applyProviderMigrationsUpTo(t, pool, 18)

	if _, err := pool.Exec(ctx, `
		INSERT INTO users (id,email,password_hash,display_name,org_role)
		VALUES ('u-legacy','legacy@example.com','hash','Legacy User','member')
	`); err != nil {
		t.Fatalf("seed legacy user: %v", err)
	}
	for _, secret := range []struct {
		id   string
		kind string
		blob string
	}{
		{id: "usec-legacy-provider", kind: "provider", blob: "legacy-provider-blob"},
		{id: "usec-git", kind: "git", blob: "git-blob"},
	} {
		if _, err := pool.Exec(ctx, `
			INSERT INTO user_secret (id,user_id,kind,token_encrypted)
			VALUES ($1,$2,$3,$4)
		`, secret.id, "u-legacy", secret.kind, secret.blob); err != nil {
			t.Fatalf("seed pre-0019 %s user secret: %v", secret.kind, err)
		}
	}

	if err := Run(ctx, pool); err != nil {
		t.Fatalf("Run() after 0018: %v", err)
	}
	migration := migrationByVersion(t, 19)

	var providerCount, gitCount int
	if err := pool.QueryRow(ctx, `
		SELECT
			(SELECT count(*) FROM user_secret WHERE kind='provider'),
			(SELECT count(*) FROM user_secret WHERE kind='git' AND token_encrypted='git-blob')
	`).Scan(&providerCount, &gitCount); err != nil {
		t.Fatalf("count user secrets after 0019 up: %v", err)
	}
	if providerCount != 0 || gitCount != 1 {
		t.Errorf("after 0019 up provider/git secret counts = %d/%d, want 0/1", providerCount, gitCount)
	}

	checks := userSecretKindCheckDefinition(t, pool)
	if !strings.Contains(checks, "'git'") || strings.Contains(strings.ToLower(checks), "provider") {
		t.Errorf("user_secret_kind_check after 0019 up = %q, want Git-only", checks)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO user_secret (id,user_id,kind,token_encrypted)
		VALUES ('usec-provider-rejected','u-legacy','provider','must-be-rejected')
	`); err == nil {
		t.Error("0019 accepted a new provider user secret")
	}

	// Down restores the historical schema shape. It must not resurrect deleted
	// provider secrets, but it may accept a newly written provider row again.
	if _, err := pool.Exec(ctx, migration.DownSQL); err != nil {
		t.Fatalf("apply 0019 down migration: %v", err)
	}
	checks = userSecretKindCheckDefinition(t, pool)
	if !strings.Contains(checks, "'git'") || !strings.Contains(strings.ToLower(checks), "provider") {
		t.Errorf("user_secret_kind_check after 0019 down = %q, want the historical git/provider CHECK", checks)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO user_secret (id,user_id,kind,token_encrypted)
		VALUES ('usec-provider-after-down','u-legacy','provider','provider-blob')
	`); err != nil {
		t.Fatalf("0019 down did not restore the historical provider kind: %v", err)
	}

	// Re-running up through the production ledger removes the newly inserted
	// provider row again and leaves the retained Git credential untouched.
	if _, err := pool.Exec(ctx, `DELETE FROM schema_migrations WHERE version=$1`, migration.Version); err != nil {
		t.Fatalf("clear 0019 ledger row: %v", err)
	}
	if err := Run(ctx, pool); err != nil {
		t.Fatalf("Run() re-applying 0019: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT
			(SELECT count(*) FROM user_secret WHERE kind='provider'),
			(SELECT count(*) FROM user_secret WHERE kind='git' AND token_encrypted='git-blob')
	`).Scan(&providerCount, &gitCount); err != nil {
		t.Fatalf("count user secrets after 0019 re-up: %v", err)
	}
	if providerCount != 0 || gitCount != 1 {
		t.Errorf("after 0019 re-up provider/git secret counts = %d/%d, want 0/1", providerCount, gitCount)
	}
	checks = userSecretKindCheckDefinition(t, pool)
	if !strings.Contains(checks, "'git'") || strings.Contains(strings.ToLower(checks), "provider") {
		t.Errorf("user_secret_kind_check after 0019 re-up = %q, want Git-only", checks)
	}
}

func normalizeSQL(sql string) string {
	normalized := strings.Join(strings.Fields(strings.ToLower(sql)), " ")
	return strings.ReplaceAll(normalized, " , ", ",")
}

func userSecretKindCheckDefinition(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	var checks string
	err := pool.QueryRow(context.Background(), `
		SELECT pg_get_constraintdef(oid)
		FROM pg_constraint
		WHERE conrelid='user_secret'::regclass
		  AND conname='user_secret_kind_check'
		  AND contype='c'
	`).Scan(&checks)
	if err != nil {
		t.Fatalf("read user_secret_kind_check definition: %v", err)
	}
	return checks
}
