package migrate

import (
	"context"
	"errors"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// requireGitCredentialsTestDatabase rejects any database other than the
// disposable migration-test database named by the plan. The tests below create
// their own timestamped schema, but this guard prevents an accidentally
// misconfigured PACWAI_TEST_DB_URL from targeting the normal pacwai database.
func requireGitCredentialsTestDatabase(t *testing.T) {
	t.Helper()
	dsn := os.Getenv("PACWAI_TEST_DB_URL")
	if dsn == "" {
		t.Skip("set PACWAI_TEST_DB_URL to a disposable Postgres database for migration integration tests")
	}
	u, err := url.Parse(dsn)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		t.Fatal("PACWAI_TEST_DB_URL must be a postgres:// or postgresql:// URL")
	}
	if database := strings.TrimPrefix(u.Path, "/"); database != "pacwai_m3_test" {
		t.Fatalf("refusing to run migration tests against database %q; PACWAI_TEST_DB_URL must target pacwai_m3_test", database)
	}
	if host := u.Hostname(); host != "127.0.0.1" && host != "::1" && host != "localhost" {
		t.Fatalf("refusing to run migration tests against remote host %q", host)
	}
}

func newGitCredentialsMigrationTestSchemaBase(t *testing.T) *pgxpool.Pool {
	t.Helper()
	requireGitCredentialsTestDatabase(t)
	return newProviderMigrationTestSchemaBase(t)
}

// newGitCredentialsMigrationFixture returns an isolated database schema at
// migration 0015, with the minimum tenant needed by the repository linkage.
func newGitCredentialsMigrationFixture(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool := newGitCredentialsMigrationTestSchemaBase(t)
	applyProviderMigrationsUpTo(t, pool, 15)
	seedGitCredentialsTenant(t, pool)
	return pool
}

func seedGitCredentialsTenant(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	statements := []string{
		`INSERT INTO users (id,email,password_hash,display_name,org_role) VALUES ('u1','u1@example.com','hash','User 1','admin')`,
		`INSERT INTO workspace (id,slug,name,created_by) VALUES ('w1','git-credentials-ws','Git Credentials Workspace','u1')`,
		`INSERT INTO team (id,workspace_id,slug,name,created_by) VALUES ('t1','w1','git-credentials-team','Git Team','u1')`,
		`INSERT INTO project (id,workspace_id,team_id,name,slug,created_by) VALUES ('p1','w1','t1','Project 1','project-1','u1')`,
	}
	for _, statement := range statements {
		if _, err := pool.Exec(ctx, statement); err != nil {
			t.Fatalf("seed git credentials tenant: %v", err)
		}
	}
}

func insertGitCredentialsRepoBefore0016(t *testing.T, pool *pgxpool.Pool, id string) {
	t.Helper()
	_, err := pool.Exec(context.Background(), `
		INSERT INTO repo
			(id,workspace_id,provider,base_url,owner,name,secrets_encrypted,created_by)
		VALUES ($1,'w1','gitea','https://git.example.com','acme','legacy','existing-token','u1')`, id)
	if err != nil {
		t.Fatalf("insert pre-0016 repo %q: %v", id, err)
	}
}

func insertGitCredentialsLink(t *testing.T, pool *pgxpool.Pool, projectID, repoID string, encrypted []byte, access *string) {
	t.Helper()
	_, err := pool.Exec(context.Background(), `
		INSERT INTO project_repo (project_id,repo_id,token_encrypted,token_access)
		VALUES ($1,$2,$3,$4)`, projectID, repoID, encrypted, access)
	if err != nil {
		t.Fatalf("insert project_repo link (%q,%q): %v", projectID, repoID, err)
	}
}

func gitCredentialsColumnMetadata(t *testing.T, pool *pgxpool.Pool, table, column string) (dataType, nullable string, def string) {
	t.Helper()
	err := pool.QueryRow(context.Background(), `
		SELECT data_type, is_nullable, COALESCE(column_default, '')
		FROM information_schema.columns
		WHERE table_schema=current_schema() AND table_name=$1 AND column_name=$2`,
		table, column).Scan(&dataType, &nullable, &def)
	if err != nil {
		t.Fatalf("read %s.%s metadata: %v", table, column, err)
	}
	return dataType, nullable, def
}

func TestGitCredentialsMigrationIsRegisteredAfterProviderModels(t *testing.T) {
	migrations, err := load()
	if err != nil {
		t.Fatalf("load migrations: %v", err)
	}

	indices := make(map[int]int, len(migrations))
	versions := make(map[int]int, len(migrations))
	for i, migration := range migrations {
		indices[migration.Version] = i
		versions[migration.Version]++
	}
	providerIndex, providerOK := indices[15]
	gitIndex, gitOK := indices[16]
	if !providerOK {
		t.Fatal("migration 0015_provider_models is missing")
	}
	if !gitOK || versions[16] != 1 {
		t.Fatalf("migration 0016 registration = present:%t count:%d, want exactly one", gitOK, versions[16])
	}
	if migrations[gitIndex].Version != 16 {
		t.Fatalf("migration after 0015 has version %d, want 16", migrations[gitIndex].Version)
	}
	if gitIndex <= providerIndex {
		t.Errorf("migration 0016 is at index %d, after 0015 at index %d", gitIndex, providerIndex)
	}
	if strings.TrimSpace(migrations[gitIndex].UpSQL) == "" || strings.TrimSpace(migrations[gitIndex].DownSQL) == "" {
		t.Error("migration 0016 must provide both up and down SQL")
	}
}

func TestGitCredentialsMigrationAddsRepoDefaultsAndConstraints(t *testing.T) {
	pool := newGitCredentialsMigrationFixture(t)
	ctx := context.Background()
	insertGitCredentialsRepoBefore0016(t, pool, "r_existing")

	if err := Run(ctx, pool); err != nil {
		t.Fatalf("Run() after 0015: %v", err)
	}

	tests := []struct {
		table        string
		column       string
		wantType     string
		wantNullable string
		wantDefault  string
	}{
		{table: "repo", column: "token_access", wantType: "text", wantNullable: "NO", wantDefault: "'read'::text"},
		{table: "repo", column: "stage_permissions", wantType: "jsonb", wantNullable: "NO", wantDefault: "'{}'::jsonb"},
		{table: "project_repo", column: "token_encrypted", wantType: "bytea", wantNullable: "YES"},
		{table: "project_repo", column: "token_access", wantType: "text", wantNullable: "YES"},
	}
	for _, tt := range tests {
		t.Run(tt.table+"."+tt.column, func(t *testing.T) {
			dataType, nullable, def := gitCredentialsColumnMetadata(t, pool, tt.table, tt.column)
			if dataType != tt.wantType || nullable != tt.wantNullable || (tt.wantDefault != "" && def != tt.wantDefault) {
				t.Errorf("%s.%s = type %q nullable %q default %q, want type %q nullable %q default %q",
					tt.table, tt.column, dataType, nullable, def, tt.wantType, tt.wantNullable, tt.wantDefault)
			}
		})
	}

	var existingAccess string
	var existingPermissions []byte
	if err := pool.QueryRow(ctx, `
		SELECT token_access, stage_permissions FROM repo WHERE id='r_existing'
	`).Scan(&existingAccess, &existingPermissions); err != nil {
		t.Fatalf("read upgraded existing repo: %v", err)
	}
	if existingAccess != "read" || string(existingPermissions) != "{}" {
		t.Errorf("existing repo credentials = access %q permissions %s, want read/{}", existingAccess, existingPermissions)
	}

	if _, err := pool.Exec(ctx, `
		INSERT INTO repo
			(id,workspace_id,provider,base_url,owner,name,secrets_encrypted,created_by)
		VALUES ('r_new_defaults','w1','github','https://github.com','acme','new','new-token','u1')
	`); err != nil {
		t.Fatalf("insert repo relying on 0016 defaults: %v", err)
	}
	var newAccess string
	var newPermissions []byte
	if err := pool.QueryRow(ctx, `
		SELECT token_access, stage_permissions FROM repo WHERE id='r_new_defaults'
	`).Scan(&newAccess, &newPermissions); err != nil {
		t.Fatalf("read new repo: %v", err)
	}
	if newAccess != "read" || string(newPermissions) != "{}" {
		t.Errorf("new repo credentials = access %q permissions %s, want read/{}", newAccess, newPermissions)
	}

	invalid := []struct {
		name   string
		access any
		skills []byte
	}{
		{name: "null token access", access: nil, skills: []byte(`{}`)},
		{name: "invalid token access", access: "write", skills: []byte(`{}`)},
		{name: "non-object permissions", access: "read", skills: []byte(`[]`)},
	}
	for _, tt := range invalid {
		t.Run("rejects "+tt.name, func(t *testing.T) {
			_, err := pool.Exec(ctx, `
				INSERT INTO repo
					(id,workspace_id,provider,base_url,owner,name,secrets_encrypted,created_by,token_access,stage_permissions)
				VALUES ($1,'w1','gitea','https://git.example.com','acme',$2,'token','u1',$3,$4::jsonb)`,
				"r_invalid_"+strings.ReplaceAll(tt.name, " ", "_"), tt.name, tt.access, tt.skills)
			if err == nil {
				t.Fatal("0016 accepted an invalid repo credential value")
			}
		})
	}

	if _, err := pool.Exec(ctx, `
		UPDATE repo
		SET token_access='read_write', stage_permissions='{"execute":"read_write"}'::jsonb
		WHERE id='r_existing'
	`); err != nil {
		t.Fatalf("write valid repo credential policy: %v", err)
	}
}

func TestGitCredentialsProjectRepoRequiresCompositeKey(t *testing.T) {
	pool := newGitCredentialsMigrationFixture(t)
	ctx := context.Background()
	if err := Run(ctx, pool); err != nil {
		t.Fatalf("Run() after 0015: %v", err)
	}
	for _, repoID := range []string{"r_one", "r_two", "r_three"} {
		if _, err := pool.Exec(ctx, `
			INSERT INTO repo
				(id,workspace_id,provider,base_url,owner,name,secrets_encrypted,created_by)
			VALUES ($1,'w1','gitea','https://git.example.com','acme',$1,'token','u1')`, repoID); err != nil {
			t.Fatalf("seed repo %q: %v", repoID, err)
		}
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO project (id,workspace_id,team_id,name,slug,created_by)
		VALUES ('p2','w1','t1','Project 2','project-2','u1')
	`); err != nil {
		t.Fatalf("seed second project: %v", err)
	}

	var keyColumns string
	if err := pool.QueryRow(ctx, `
		SELECT pg_get_constraintdef(oid)
		FROM pg_constraint
		WHERE conrelid='project_repo'::regclass AND contype='p'
	`).Scan(&keyColumns); err != nil {
		t.Fatalf("read project_repo primary key: %v", err)
	}
	if !strings.Contains(keyColumns, "(project_id, repo_id)") && !strings.Contains(keyColumns, "(project_id,repo_id)") {
		t.Errorf("project_repo primary key = %q, want composite (project_id, repo_id)", keyColumns)
	}

	insertGitCredentialsLink(t, pool, "p1", "r_one", nil, nil)
	if _, err := pool.Exec(ctx, `
		INSERT INTO project_repo (project_id,repo_id) VALUES ('p1','r_one')
	`); err == nil {
		t.Error("project_repo accepted a duplicate (project_id, repo_id)")
	}
	// A workspace repository may be linked to multiple projects, while one
	// project may link multiple workspace repositories.
	insertGitCredentialsLink(t, pool, "p1", "r_two", nil, nil)
	insertGitCredentialsLink(t, pool, "p2", "r_one", nil, nil)
}

func TestGitCredentialsProjectRepoTokenPairCheck(t *testing.T) {
	pool := newGitCredentialsMigrationFixture(t)
	ctx := context.Background()
	if err := Run(ctx, pool); err != nil {
		t.Fatalf("Run() after 0015: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO repo
			(id,workspace_id,provider,base_url,owner,name,secrets_encrypted,created_by)
		VALUES ('r_pair','w1','gitea','https://git.example.com','acme','pair','token','u1')
	`); err != nil {
		t.Fatalf("seed pair repo: %v", err)
	}

	tests := []struct {
		name      string
		encrypted []byte
		access    *string
		wantError bool
	}{
		{name: "inherit when both are null"},
		{name: "read override", encrypted: []byte("encrypted-read"), access: stringPointer("read")},
		{name: "read-write override", encrypted: []byte("encrypted-write"), access: stringPointer("read_write")},
		{name: "encrypted without access", encrypted: []byte("encrypted"), wantError: true},
		{name: "access without encrypted", access: stringPointer("read"), wantError: true},
		{name: "invalid override access", encrypted: []byte("encrypted"), access: stringPointer("write"), wantError: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Each case is independent of the composite key and of links left
			// behind by an unexpected successful invalid insert.
			if _, err := pool.Exec(ctx, `DELETE FROM project_repo WHERE project_id='p1' AND repo_id='r_pair'`); err != nil {
				t.Fatalf("clear prior pair link: %v", err)
			}
			_, err := pool.Exec(ctx, `
				INSERT INTO project_repo (project_id,repo_id,token_encrypted,token_access)
				VALUES ('p1','r_pair',$1,$2)`, tt.encrypted, tt.access)
			if tt.wantError && err == nil {
				t.Fatal("project_repo accepted a partial or invalid token override")
			}
			if !tt.wantError && err != nil {
				t.Fatalf("valid token override case failed: %v", err)
			}
		})
	}
}

func TestGitCredentialsProjectRepoForeignKeysUsePlannedDeleteRules(t *testing.T) {
	pool := newGitCredentialsMigrationFixture(t)
	ctx := context.Background()
	if err := Run(ctx, pool); err != nil {
		t.Fatalf("Run() after 0015: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO repo
			(id,workspace_id,provider,base_url,owner,name,secrets_encrypted,created_by)
		VALUES ('r_fk','w1','gitea','https://git.example.com','acme','fk','token','u1')
	`); err != nil {
		t.Fatalf("seed FK repo: %v", err)
	}
	insertGitCredentialsLink(t, pool, "p1", "r_fk", nil, nil)

	type foreignKey struct {
		target            string
		deleteRule        string
		deferrable        bool
		initiallyDeferred bool
	}
	rows, err := pool.Query(ctx, `
		SELECT confrelid::regclass::text, confdeltype::text, condeferrable, condeferred
		FROM pg_constraint
		WHERE conrelid='project_repo'::regclass AND contype='f'
	`)
	if err != nil {
		t.Fatalf("read project_repo foreign keys: %v", err)
	}
	defer rows.Close()
	fks := make(map[string]foreignKey)
	for rows.Next() {
		var fk foreignKey
		if err := rows.Scan(&fk.target, &fk.deleteRule, &fk.deferrable, &fk.initiallyDeferred); err != nil {
			t.Fatalf("scan project_repo foreign key: %v", err)
		}
		fks[fk.target] = fk
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate project_repo foreign keys: %v", err)
	}
	if len(fks) != 2 {
		t.Fatalf("project_repo foreign keys = %d, want project and repo", len(fks))
	}
	// pg_constraint.confdeltype codes: 'a' = NO ACTION, 'c' = CASCADE,
	// 'r' = RESTRICT, 'n' = SET NULL, 'd' = SET DEFAULT. The repo FK must be
	// NO ACTION ('a'); 'n' would wrongly mean SET NULL.
	if projectFK := fks["project"]; projectFK.deleteRule != "c" {
		t.Errorf("project_repo.project_id ON DELETE = %q, want CASCADE ('c')", projectFK.deleteRule)
	}
	repoFK := fks["repo"]
	if repoFK.deleteRule != "a" {
		t.Errorf("project_repo.repo_id ON DELETE = %q, want NO ACTION ('a')", repoFK.deleteRule)
	}
	if !repoFK.deferrable || !repoFK.initiallyDeferred {
		t.Errorf("project_repo.repo_id foreign key deferrable=%t initiallyDeferred=%t, want DEFERRABLE INITIALLY DEFERRED", repoFK.deferrable, repoFK.initiallyDeferred)
	}

	// Outside a deferred transaction, deleting a linked repository must fail
	// with a foreign-key violation and leave the repository in place.
	_, err = pool.Exec(ctx, `DELETE FROM repo WHERE id='r_fk'`)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		t.Fatalf("deleting a linked repo error = %v, want *pgconn.PgError", err)
	}
	if pgErr.Code != "23503" {
		t.Errorf("deleting a linked repo SQLSTATE = %q, want 23503", pgErr.Code)
	}
	var repos int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM repo WHERE id='r_fk'`).Scan(&repos); err != nil {
		t.Fatalf("count repos after refused delete: %v", err)
	}
	if repos != 1 {
		t.Errorf("repo count after refused repo delete = %d, want 1", repos)
	}
	var links int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM project_repo WHERE repo_id='r_fk'`).Scan(&links); err != nil {
		t.Fatalf("count links after refused delete: %v", err)
	}
	if links != 1 {
		t.Errorf("links after refused repo delete = %d, want 1", links)
	}

	// The deferrable NO ACTION FK permits an atomic reorder: delete the repo,
	// remove its link, then commit together.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin deferred reorder transaction: %v", err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM repo WHERE id='r_fk'`); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("delete repo inside deferred transaction: %v", err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM project_repo WHERE repo_id='r_fk'`); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("unlink repo inside deferred transaction: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit deferred repo unlink transaction: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT
			(SELECT count(*) FROM repo WHERE id='r_fk'),
			(SELECT count(*) FROM project_repo WHERE repo_id='r_fk')
	`).Scan(&repos, &links); err != nil {
		t.Fatalf("count rows after deferred reorder: %v", err)
	}
	if repos != 0 || links != 0 {
		t.Errorf("after deferred reorder repos/links = %d/%d, want 0/0", repos, links)
	}

	// The ordinary explicit unlink-then-delete path must also succeed.
	if _, err := pool.Exec(ctx, `
		INSERT INTO repo
			(id,workspace_id,provider,base_url,owner,name,secrets_encrypted,created_by)
		VALUES ('r_fk_happy','w1','gitea','https://git.example.com','acme','fk-happy','token','u1')
	`); err != nil {
		t.Fatalf("seed explicit-unlink repo: %v", err)
	}
	insertGitCredentialsLink(t, pool, "p1", "r_fk_happy", nil, nil)
	tx, err = pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin explicit unlink transaction: %v", err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM project_repo WHERE repo_id='r_fk_happy'`); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("unlink repo before delete: %v", err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM repo WHERE id='r_fk_happy'`); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("delete unlinked repo: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit explicit unlink transaction: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT
			(SELECT count(*) FROM repo WHERE id='r_fk_happy'),
			(SELECT count(*) FROM project_repo WHERE repo_id='r_fk_happy')
	`).Scan(&repos, &links); err != nil {
		t.Fatalf("count rows after explicit unlink and delete: %v", err)
	}
	if repos != 0 || links != 0 {
		t.Errorf("after explicit unlink and delete repos/links = %d/%d, want 0/0", repos, links)
	}
}

func TestGitCredentialsProjectAndWorkspaceCascadesRemoveLinks(t *testing.T) {
	pool := newGitCredentialsMigrationFixture(t)
	ctx := context.Background()
	if err := Run(ctx, pool); err != nil {
		t.Fatalf("Run() after 0015: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO repo
			(id,workspace_id,provider,base_url,owner,name,secrets_encrypted,created_by)
		VALUES ('r_cascade','w1','gitea','https://git.example.com','acme','cascade','token','u1')
	`); err != nil {
		t.Fatalf("seed cascade repo: %v", err)
	}
	insertGitCredentialsLink(t, pool, "p1", "r_cascade", nil, nil)

	if _, err := pool.Exec(ctx, `DELETE FROM project WHERE id='p1'`); err != nil {
		t.Fatalf("delete project: %v", err)
	}
	var links, projects, repos int
	if err := pool.QueryRow(ctx, `
		SELECT
			(SELECT count(*) FROM project_repo),
			(SELECT count(*) FROM project),
			(SELECT count(*) FROM repo)
	`).Scan(&links, &projects, &repos); err != nil {
		t.Fatalf("count rows after project cascade: %v", err)
	}
	if links != 0 || projects != 0 || repos != 1 {
		t.Errorf("after project delete links/projects/repos = %d/%d/%d, want 0/0/1", links, projects, repos)
	}

	// Recreate the association so workspace deletion must cascade through both
	// parent tables while the deferred NO ACTION FK remains satisfied at commit.
	if _, err := pool.Exec(ctx, `
		INSERT INTO project (id,workspace_id,team_id,name,slug,created_by)
		VALUES ('p1','w1','t1','Project 1','project-1','u1')
	`); err != nil {
		t.Fatalf("recreate project: %v", err)
	}
	insertGitCredentialsLink(t, pool, "p1", "r_cascade", nil, nil)
	if _, err := pool.Exec(ctx, `DELETE FROM workspace WHERE id='w1'`); err != nil {
		t.Fatalf("delete workspace with linked repo: %v", err)
	}
	var workLinks, workProjects, workRepos, workspaces int
	if err := pool.QueryRow(ctx, `
		SELECT
			(SELECT count(*) FROM project_repo),
			(SELECT count(*) FROM project),
			(SELECT count(*) FROM repo),
			(SELECT count(*) FROM workspace)
	`).Scan(&workLinks, &workProjects, &workRepos, &workspaces); err != nil {
		t.Fatalf("count rows after workspace cascade: %v", err)
	}
	if workLinks != 0 || workProjects != 0 || workRepos != 0 || workspaces != 0 {
		t.Errorf("after workspace delete links/projects/repos/workspaces = %d/%d/%d/%d, want all 0", workLinks, workProjects, workRepos, workspaces)
	}
}

func TestGitCredentialsMigrationDoesNotBackfillLegacyRepoURL(t *testing.T) {
	pool := newGitCredentialsMigrationFixture(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
		UPDATE project
		SET repo_url='https://legacy.example.com/acme/old.git', repo_provider='gitea'
		WHERE id='p1'
	`); err != nil {
		t.Fatalf("seed legacy project repository: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO project (id,workspace_id,team_id,name,slug,created_by)
		VALUES ('p2','w1','t1','Project 2','project-2','u1')
	`); err != nil {
		t.Fatalf("seed project without legacy repository: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO repo
			(id,workspace_id,provider,base_url,owner,name,secrets_encrypted,created_by)
		VALUES ('r_no_backfill','w1','gitea','https://git.example.com','acme','new','token','u1')
	`); err != nil {
		t.Fatalf("seed workspace repo: %v", err)
	}

	if err := Run(ctx, pool); err != nil {
		t.Fatalf("Run() after 0015: %v", err)
	}
	insertGitCredentialsLink(t, pool, "p2", "r_no_backfill", nil, nil)

	var legacyURL, legacyProvider *string
	var newURL, newProvider *string
	if err := pool.QueryRow(ctx, `
		SELECT repo_url, repo_provider FROM project WHERE id='p1'
	`).Scan(&legacyURL, &legacyProvider); err != nil {
		t.Fatalf("read legacy project repository after upgrade: %v", err)
	}
	if legacyURL == nil || *legacyURL != "https://legacy.example.com/acme/old.git" || legacyProvider == nil || *legacyProvider != "gitea" {
		t.Errorf("legacy project repository changed to url=%v provider=%v", legacyURL, legacyProvider)
	}
	if err := pool.QueryRow(ctx, `
		SELECT repo_url, repo_provider FROM project WHERE id='p2'
	`).Scan(&newURL, &newProvider); err != nil {
		t.Fatalf("read linked project repository after upgrade: %v", err)
	}
	if newURL != nil || newProvider != nil {
		t.Errorf("0016 backfilled project.repo_url/repo_provider from project_repo: url=%v provider=%v", newURL, newProvider)
	}
}

func TestGitCredentialsMigrationDownPreservesLegacyDataAndReUps(t *testing.T) {
	pool := newGitCredentialsMigrationFixture(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
		UPDATE project
		SET repo_url='https://legacy.example.com/acme/old.git', repo_provider='gitea'
		WHERE id='p1'
	`); err != nil {
		t.Fatalf("seed legacy project repository: %v", err)
	}
	insertGitCredentialsRepoBefore0016(t, pool, "r_legacy")
	if err := Run(ctx, pool); err != nil {
		t.Fatalf("Run() after 0015: %v", err)
	}

	migration := migrationByVersion(t, 16)
	if _, err := pool.Exec(ctx, migration.DownSQL); err != nil {
		t.Fatalf("apply 0016 down migration: %v", err)
	}

	var projectRepoTable, repoTokenAccess, repoStagePermissions bool
	if err := pool.QueryRow(ctx, `
		SELECT
			to_regclass('project_repo') IS NOT NULL,
			EXISTS (SELECT 1 FROM information_schema.columns WHERE table_schema=current_schema() AND table_name='repo' AND column_name='token_access'),
			EXISTS (SELECT 1 FROM information_schema.columns WHERE table_schema=current_schema() AND table_name='repo' AND column_name='stage_permissions')
	`).Scan(&projectRepoTable, &repoTokenAccess, &repoStagePermissions); err != nil {
		t.Fatalf("inspect schema after 0016 down: %v", err)
	}
	if projectRepoTable || repoTokenAccess || repoStagePermissions {
		t.Errorf("0016 down left additions behind: project_repo=%t repo.token_access=%t repo.stage_permissions=%t", projectRepoTable, repoTokenAccess, repoStagePermissions)
	}

	var repoCount int
	var repoURL, repoProvider string
	if err := pool.QueryRow(ctx, `
		SELECT
			(SELECT count(*) FROM repo WHERE id='r_legacy'),
			(SELECT repo_url FROM project WHERE id='p1'),
			(SELECT repo_provider FROM project WHERE id='p1')
	`).Scan(&repoCount, &repoURL, &repoProvider); err != nil {
		t.Fatalf("read preserved legacy data after down: %v", err)
	}
	if repoCount != 1 || repoURL != "https://legacy.example.com/acme/old.git" || repoProvider != "gitea" {
		t.Errorf("legacy data after down = repo count %d url %q provider %q, want 1/legacy values", repoCount, repoURL, repoProvider)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO repo
			(id,workspace_id,provider,base_url,owner,name,secrets_encrypted,created_by)
		VALUES ('r_old_shape','w1','github','https://github.com','acme','old-shape','token','u1')
	`); err != nil {
		t.Fatalf("pre-0016 repo write shape failed after down: %v", err)
	}

	if _, err := pool.Exec(ctx, `DELETE FROM schema_migrations WHERE version=$1`, migration.Version); err != nil {
		t.Fatalf("clear 0016 ledger row: %v", err)
	}
	if err := Run(ctx, pool); err != nil {
		t.Fatalf("Run() re-applying 0016: %v", err)
	}
	var access string
	var permissions []byte
	if err := pool.QueryRow(ctx, `
		SELECT token_access, stage_permissions FROM repo WHERE id='r_legacy'
	`).Scan(&access, &permissions); err != nil {
		t.Fatalf("read repo after 0016 re-up: %v", err)
	}
	if access != "read" || string(permissions) != "{}" {
		t.Errorf("repo after re-up = access %q permissions %s, want read/{}", access, permissions)
	}
	insertGitCredentialsLink(t, pool, "p1", "r_legacy", []byte("new-override"), stringPointer("read_write"))
}
