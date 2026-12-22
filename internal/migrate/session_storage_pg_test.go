package migrate

// Postgres-backed migration contract tests for the session PVC / persistent
// storage slice (plan: "Sessions VS Code — PVC persistant et clonage
// multi-dépôts", sections 1-2).
//
// The plan requires an ADDITIVE migration after 0016 that:
//   - extends agent_session with persistent_storage (bool, default false) and
//     storage_size (nullable string) — absent/false keeps the historical
//     emptyDir behaviour,
//   - creates the session_storage_lease table (PK (user_id, project_id),
//     fields session_id, namespace, pod, expires_at + timestamps) with NO
//     cascading foreign keys towards session/project/user, because lease
//     release is explicitly ordered after pod-disappearance confirmation,
//   - admits 'gitlab' to the repo provider vocabulary (models/API land in
//     lockstep with the DB constraint).
//
// These tests are OPT-IN: they skip unless PACWAI_TEST_DB_URL is set to the
// disposable migration-test database, e.g.
//
//	PACWAI_TEST_DB_URL='postgres://pacwai:pacwai@127.0.0.1:55432/pacwai_m3_test?sslmode=disable' \
//	    go test ./internal/migrate/ -run 'TestSessionStorage|TestRepoProviderGitLab' -p=1 -v
//
// Fixture: an isolated, uniquely named schema dropped CASCADE on cleanup
// (the house pattern of providers_pg_test.go / git_credentials_pg_test.go),
// guarded to pacwai_m3_test by requireGitCredentialsTestDatabase. The
// application database is never touched.

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ssIsUniqueViolation reports a Postgres unique/PK violation (SQLSTATE 23505).
func ssIsUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

// ---------- helpers ----------

// newSessionStorageMigrationFixture returns an isolated schema at the latest
// migration, seeded with the minimal tenant (u1/w1/t1/p1 + project p2 for
// pair-level lease checks).
func newSessionStorageMigrationFixture(t *testing.T) *pgxpool.Pool {
	t.Helper()
	// The guard rejects any DSN that is not the disposable pacwai_m3_test
	// database on localhost.
	requireGitCredentialsTestDatabase(t)
	pool := newProviderMigrationTestSchemaBase(t)
	if err := Run(context.Background(), pool); err != nil {
		t.Fatalf("apply migrations to temporary schema: %v", err)
	}
	seedProviderMigrationTenant(t, pool)
	if _, err := pool.Exec(context.Background(), `
		INSERT INTO project (id,workspace_id,team_id,name,slug,created_by)
		VALUES ('p2','w1','t1','Project 2','project-2','u1')`); err != nil {
		t.Fatalf("seed second project: %v", err)
	}
	return pool
}

// ssColumnMeta reads column metadata from the current schema; it fails the
// test with a contract-oriented message when the column does not exist.
func ssColumnMeta(t *testing.T, pool *pgxpool.Pool, table, column string) (dataType, isNullable, columnDefault string) {
	t.Helper()
	err := pool.QueryRow(context.Background(), `
		SELECT data_type, is_nullable, COALESCE(column_default, '')
		FROM information_schema.columns
		WHERE table_schema=current_schema() AND table_name=$1 AND column_name=$2`,
		table, column).Scan(&dataType, &isNullable, &columnDefault)
	if err != nil {
		t.Fatalf("%s.%s column not found (session-storage migration missing?): %v", table, column, err)
	}
	return dataType, isNullable, columnDefault
}

// ---------- tests ----------

// TestSessionStorageMigrationRegisteredAfter0016 pins the plan's sequencing
// requirement: the persistent-storage slice lands as additive migration(s)
// AFTER 0016_git_credentials, each a complete up/down pair, and 0016 itself
// is untouched (still registered exactly once).
func TestSessionStorageMigrationRegisteredAfter0016(t *testing.T) {
	migrations, err := load()
	if err != nil {
		t.Fatalf("load migrations: %v", err)
	}

	counts := map[int]int{}
	maxVersion := 0
	for _, m := range migrations {
		counts[m.Version]++
		if m.Version > maxVersion {
			maxVersion = m.Version
		}
		if m.UpSQL == "" || m.DownSQL == "" {
			t.Errorf("migration %04d_%s: missing up/down SQL", m.Version, m.Name)
		}
	}
	if counts[16] != 1 {
		t.Fatalf("migration 0016_git_credentials must remain registered exactly once (got %d)", counts[16])
	}
	if maxVersion <= 16 {
		t.Fatalf("no migration registered after 0016_git_credentials (max version %d); the session-storage slice requires an additive migration", maxVersion)
	}
	for version := range counts {
		if version > 16 && counts[version] != 1 {
			t.Errorf("migration version %d registered %d times", version, counts[version])
		}
	}
}

// TestAgentSessionStorageColumnsAdded pins the session API/model contract at
// rest: persistent_storage is a non-null boolean defaulting to false (the
// historical emptyDir behaviour), storage_size is a nullable string holding
// the effective PVC size after a successful start.
func TestAgentSessionStorageColumnsAdded(t *testing.T) {
	pool := newSessionStorageMigrationFixture(t)
	ctx := context.Background()

	dataType, isNullable, columnDefault := ssColumnMeta(t, pool, "agent_session", "persistent_storage")
	if dataType != "boolean" {
		t.Errorf("agent_session.persistent_storage data_type = %q, want boolean", dataType)
	}
	if isNullable != "NO" {
		t.Errorf("agent_session.persistent_storage is_nullable = %q, want NO (a session is either persistent or not)", isNullable)
	}
	if columnDefault == "" {
		t.Errorf("agent_session.persistent_storage has no default; existing rows and legacy inserts must default to false (emptyDir)")
	}

	_, isNullable, _ = ssColumnMeta(t, pool, "agent_session", "storage_size")
	if isNullable != "YES" {
		t.Errorf("agent_session.storage_size is_nullable = %q, want YES (nullable string; null until a persistent start records the effective size)", isNullable)
	}

	// Legacy insert semantics: a session created without the new fields
	// (the historical path) defaults to not-persistent with no size, and
	// both columns are selectable together.
	var (
		sessID     = "ses-legacy-check"
		persistent bool
		size       *string
	)
	if _, err := pool.Exec(ctx, `
		INSERT INTO agent_session (id, user_id, project_id, title, status)
		VALUES ($1,'u1','p1','legacy','created')`, sessID); err != nil {
		t.Fatalf("insert legacy-style agent_session row: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT persistent_storage, storage_size FROM agent_session WHERE id=$1`, sessID).
		Scan(&persistent, &size); err != nil {
		t.Fatalf("read agent_session storage columns: %v", err)
	}
	if persistent {
		t.Errorf("legacy agent_session row has persistent_storage = true, want false (historical emptyDir default)")
	}
	if size != nil {
		t.Errorf("legacy agent_session row storage_size = %v, want NULL", *size)
	}
}

// TestSessionStorageLeaseTableContract pins the lease schema the domain
// slice needs for exclusion: one row per (user_id, project_id) pair holding
// the owning session and pod coordinates plus an expiry, and NO cascading FK
// towards session/project/user (release is explicitly ordered after the pod
// is confirmed gone — a cascade would delete the mutex mid-teardown).
func TestSessionStorageLeaseTableContract(t *testing.T) {
	pool := newSessionStorageMigrationFixture(t)
	ctx := context.Background()

	// Table exists in the migrated schema.
	var tableCount int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM information_schema.tables
		WHERE table_schema=current_schema() AND table_name='session_storage_lease'`).Scan(&tableCount); err != nil {
		t.Fatalf("query session_storage_lease metadata: %v", err)
	}
	if tableCount != 1 {
		t.Fatalf("session_storage_lease table missing after migrations (count=%d)", tableCount)
	}

	// Plan-named columns.
	for _, column := range []string{"user_id", "project_id", "session_id", "namespace", "pod", "expires_at"} {
		ssColumnMeta(t, pool, "session_storage_lease", column)
	}

	// PK (or equivalent unique constraint) on the pair: a second lease for
	// the same pair must be rejected — that uniqueness IS the mutex.
	leaseInsert := `
		INSERT INTO session_storage_lease (user_id, project_id, session_id, namespace, pod, expires_at)
		VALUES ($1,$2,$3,$4,$5, now() + interval '5 minutes')`
	if _, err := pool.Exec(ctx, leaseInsert, "u1", "p1", "ses-a", "ns-1", "pod-a"); err != nil {
		t.Fatalf("insert first lease row: %v", err)
	}
	if _, err := pool.Exec(ctx, leaseInsert, "u1", "p1", "ses-b", "ns-1", "pod-b"); err == nil {
		t.Fatal("second lease row for the same (user_id, project_id) pair was accepted — the pair unique constraint (the mutex) is missing")
	} else if !ssIsUniqueViolation(err) {
		t.Fatalf("second lease row for the same pair failed with a non-uniqueness error (want a unique/PK violation): %v", err)
	}
	// A different project pair is independent.
	if _, err := pool.Exec(ctx, leaseInsert, "u1", "p2", "ses-c", "ns-1", "pod-c"); err != nil {
		t.Fatalf("lease row for a different (user_id, project_id) pair must be accepted: %v", err)
	}

	// No FK with ON DELETE CASCADE from the lease table: cascades towards
	// session/project/user would destroy the mutex before the ordered
	// pod-confirmed release.
	var cascadeFKs int
	err := pool.QueryRow(ctx, `
		SELECT count(*)
		FROM pg_constraint con
		JOIN pg_class rel ON rel.oid = con.conrelid
		JOIN pg_namespace n ON n.oid = rel.relnamespace AND n.nspname = current_schema()
		WHERE rel.relname = 'session_storage_lease'
		  AND con.contype = 'f'
		  AND con.confdeltype = 'c'`).Scan(&cascadeFKs)
	if err != nil {
		t.Fatalf("inspect session_storage_lease foreign keys: %v", err)
	}
	if cascadeFKs != 0 {
		t.Fatalf("session_storage_lease has %d ON DELETE CASCADE foreign key(s); lease release must be explicit, never cascaded", cascadeFKs)
	}
}

// TestRepoProviderGitLabAllowedByConstraint pins the GitLab vocabulary at
// the storage layer: the repo provider CHECK must admit 'gitlab' in lockstep
// with the domain/API (the plan sequences migration, models and UI together).
// The pre-existing vocabulary keeps working.
func TestRepoProviderGitLabAllowedByConstraint(t *testing.T) {
	pool := newSessionStorageMigrationFixture(t)
	ctx := context.Background()

	insert := func(id, provider string) error {
		_, err := pool.Exec(ctx, `
			INSERT INTO repo (id,workspace_id,provider,base_url,owner,name,secrets_encrypted,created_by)
			VALUES ($1,'w1',$2,'https://git.example.com','acme',$3,decode('0a1b2c3d0a1b2c3d','hex'),'u1')`,
			id, provider, "repo-"+id)
		return err
	}
	for _, provider := range []string{"gitea", "github", "gitlab"} {
		if err := insert("rpo-"+provider, provider); err != nil {
			t.Errorf("repo row with provider %q rejected after migrations (want accepted): %v", provider, err)
		}
	}
	// GitLab subgroup owners are first-class (owner=group/subgroup with
	// normalized paths downstream) — the owner column must accept the slash.
	if _, err := pool.Exec(ctx, `
		INSERT INTO repo (id,workspace_id,provider,base_url,owner,name,secrets_encrypted,created_by)
		VALUES ('rpo-gitlab-sub','w1','gitlab','https://gitlab.example.com','group/subgroup','api',decode('0a1b2c3d0a1b2c3d','hex'),'u1')`); err != nil {
		t.Errorf("repo row with gitlab subgroup owner 'group/subgroup' rejected: %v", err)
	}
}
