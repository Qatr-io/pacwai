// Postgres-backed tests for the Git-credentials domain slice: the workspace
// repo registry with token_access + stage_permissions (migration 0016),
// project↔repo links with optional encrypted per-project token overrides,
// and the fail-closed ResolveRepoAccess resolver.
//
// OPT-IN like the other domain PG suites: skips unless PACWAI_TEST_DB_URL is
// set to a disposable database, e.g.
//
//	PACWAI_TEST_DB_URL='postgres://pacwai:pacwai@127.0.0.1:55432/pacwai_m3_test?sslmode=disable' \
//	    go test ./internal/domain/ -run TestRepoAccess -v
//
// Fixture: every test reuses newProviderPGService, which creates a freshly
// migrated, uniquely named schema (search_path isolated, dropped CASCADE on
// cleanup) seeded with usr-alice/bob/carol, ws-alpha/ws-beta, team-alpha/
// team-beta and prj-one/prj-two (ws-alpha), prj-beta (ws-beta). The
// application database is never touched. Direct SQL appears only where tests
// deliberately corrupt at-rest state or bypass the domain to prove the
// resolver re-validates (house pattern: provider_session_test.go).
package domain

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Qatr-io/pacwai/internal/crypto"
	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
)

// ---------- helpers ----------

const raBaseURL = "https://git.example.com"

// raCorruptBlob is long enough to pass the Decrypt length check but fails
// GCM authentication: any implementation that reads it must error out
// instead of silently succeeding.
var raCorruptBlob = []byte("ra-corrupted-blob-not-a-valid-gcm-ciphertext")

// raCreateRepo creates a workspace repo with an explicit credential access.
func raCreateRepo(t *testing.T, svc *Service, wsID, owner, name, token, access string) *models.Repo {
	t.Helper()
	r, err := svc.CreateRepoWithAccess(context.Background(), wsID, models.RepoProviderGitea, raBaseURL, owner, name, token, access, pgTestUserAlice)
	if err != nil {
		t.Fatalf("CreateRepoWithAccess(ws=%s %s/%s access=%q): %v", wsID, owner, name, access, err)
	}
	return r
}

// raSetPolicy replaces the full stage-permission matrix (atomic replacement).
func raSetPolicy(t *testing.T, svc *Service, repoID string, policy map[string]string) *models.Repo {
	t.Helper()
	r, err := svc.PatchRepoWithAccess(context.Background(), repoID, nil, nil, nil, &policy)
	if err != nil {
		t.Fatalf("PatchRepoWithAccess(repo=%s stage_permissions=%v): %v", repoID, policy, err)
	}
	return r
}

// raRepoWithPolicy creates a repo and gives it a stage-permission matrix.
func raRepoWithPolicy(t *testing.T, svc *Service, wsID, owner, name, token, access string, policy map[string]string) *models.Repo {
	t.Helper()
	r := raCreateRepo(t, svc, wsID, owner, name, token, access)
	return raSetPolicy(t, svc, r.ID, policy)
}

// raLink links a workspace repo to a project (inheritance: no override).
func raLink(t *testing.T, svc *Service, projectID, repoID string) {
	t.Helper()
	if err := svc.LinkProjectRepo(context.Background(), projectID, repoID); err != nil {
		t.Fatalf("LinkProjectRepo(project=%s repo=%s): %v", projectID, repoID, err)
	}
}

// raSetOverride creates or replaces the encrypted project token override.
func raSetOverride(t *testing.T, svc *Service, projectID, repoID, token, access string) {
	t.Helper()
	if err := svc.SetProjectRepoToken(context.Background(), projectID, repoID, token, access); err != nil {
		t.Fatalf("SetProjectRepoToken(project=%s repo=%s access=%q): %v", projectID, repoID, access, err)
	}
}

// raResolve resolves access and requires success.
func raResolve(t *testing.T, svc *Service, projectID, repoID, stage, operation string) *models.RepoAccess {
	t.Helper()
	acc, err := svc.ResolveRepoAccess(context.Background(), projectID, repoID, stage, operation)
	if err != nil {
		t.Fatalf("ResolveRepoAccess(project=%s repo=%s stage=%s op=%s): %v", projectID, repoID, stage, operation, err)
	}
	if acc == nil {
		t.Fatalf("ResolveRepoAccess(project=%s repo=%s stage=%s op=%s): nil result, nil error", projectID, repoID, stage, operation)
	}
	return acc
}

// raRequireErr fails the test when err is nil.
func raRequireErr(t *testing.T, err error, label string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: expected error, got nil", label)
	}
}

// raRepoTokenAtRest reads the workspace credential blob directly (at-rest
// assertions only).
func raRepoTokenAtRest(t *testing.T, pool *pgxpool.Pool, repoID string) []byte {
	t.Helper()
	var blob []byte
	if err := pool.QueryRow(context.Background(),
		`SELECT secrets_encrypted FROM repo WHERE id=$1`, repoID).Scan(&blob); err != nil {
		t.Fatalf("read repo token blob: %v", err)
	}
	return blob
}

// raOverrideBlobAtRest reads the project override blob directly.
func raOverrideBlobAtRest(t *testing.T, pool *pgxpool.Pool, projectID, repoID string) []byte {
	t.Helper()
	var blob []byte
	if err := pool.QueryRow(context.Background(),
		`SELECT token_encrypted FROM project_repo WHERE project_id=$1 AND repo_id=$2`,
		projectID, repoID).Scan(&blob); err != nil {
		t.Fatalf("read override blob: %v", err)
	}
	return blob
}

// raCorruptRepoTokenAtRest corrupts the workspace credential blob.
func raCorruptRepoTokenAtRest(t *testing.T, pool *pgxpool.Pool, repoID string) {
	t.Helper()
	tag, err := pool.Exec(context.Background(),
		`UPDATE repo SET secrets_encrypted=$2 WHERE id=$1`, repoID, raCorruptBlob)
	if err != nil {
		t.Fatalf("corrupt repo token blob: %v", err)
	}
	if tag.RowsAffected() != 1 {
		t.Fatalf("corrupt repo token blob: %d rows affected, want 1", tag.RowsAffected())
	}
}

// raCorruptOverrideAtRest corrupts the project override blob.
func raCorruptOverrideAtRest(t *testing.T, pool *pgxpool.Pool, projectID, repoID string) {
	t.Helper()
	tag, err := pool.Exec(context.Background(),
		`UPDATE project_repo SET token_encrypted=$2 WHERE project_id=$1 AND repo_id=$3`,
		projectID, raCorruptBlob, repoID)
	if err != nil {
		t.Fatalf("corrupt override blob: %v", err)
	}
	if tag.RowsAffected() != 1 {
		t.Fatalf("corrupt override blob: %d rows affected, want 1", tag.RowsAffected())
	}
}

// raSetRawPolicyAtRest writes a stage_permissions matrix that bypasses the
// API validation (the DB constraint is jsonb_typeof=object only, so any JSON
// object lands): the resolver must validate the shape on read.
func raSetRawPolicyAtRest(t *testing.T, pool *pgxpool.Pool, repoID, matrixJSON string) {
	t.Helper()
	tag, err := pool.Exec(context.Background(),
		`UPDATE repo SET stage_permissions=$2::jsonb WHERE id=$1`, repoID, matrixJSON)
	if err != nil {
		t.Fatalf("corrupt stage_permissions (%s): %v", matrixJSON, err)
	}
	if tag.RowsAffected() != 1 {
		t.Fatalf("corrupt stage_permissions (%s): %d rows affected, want 1", matrixJSON, tag.RowsAffected())
	}
}

// raInsertCrossWorkspaceLinkAtRest inserts a project_repo row directly,
// bypassing the domain's workspace-isolation join check.
func raInsertCrossWorkspaceLinkAtRest(t *testing.T, pool *pgxpool.Pool, projectID, repoID string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO project_repo (project_id, repo_id) VALUES ($1,$2)`, projectID, repoID); err != nil {
		t.Fatalf("insert cross-workspace link row: %v", err)
	}
}

// raDecryptWithFixtureKey decrypts an at-rest blob with the fixture service
// key (newProviderPGService builds the Service with providerPGTestSecret).
func raDecryptWithFixtureKey(t *testing.T, blob []byte) string {
	t.Helper()
	key, err := crypto.KeyFromSecret(providerPGTestSecret)
	if err != nil {
		t.Fatalf("derive fixture key: %v", err)
	}
	plain, err := crypto.Decrypt(key, blob)
	if err != nil {
		t.Fatalf("decrypt at-rest blob with fixture key: %v", err)
	}
	return plain
}

// raLinkRowCount counts the project_repo rows for one (project, repo) pair
// directly (at-rest assertions only).
func raLinkRowCount(t *testing.T, pool *pgxpool.Pool, projectID, repoID string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM project_repo WHERE project_id=$1 AND repo_id=$2`,
		projectID, repoID).Scan(&n); err != nil {
		t.Fatalf("count project_repo rows (project=%s repo=%s): %v", projectID, repoID, err)
	}
	return n
}

// raPatchProject patches a project and requires success. label identifies
// the patch in the failure message (PatchProject's fields are pointers and
// print as addresses).
func raPatchProject(t *testing.T, svc *Service, projectID, label string, f PatchProject) *models.Project {
	t.Helper()
	p, err := svc.PatchProject(context.Background(), projectID, f)
	if err != nil {
		t.Fatalf("PatchProject(project=%s, %s): %v", projectID, label, err)
	}
	if p == nil {
		t.Fatalf("PatchProject(project=%s, %s): nil project, nil error", projectID, label)
	}
	return p
}

// raGetProject loads a project and requires success.
func raGetProject(t *testing.T, svc *Service, projectID string) *models.Project {
	t.Helper()
	p, err := svc.GetProject(context.Background(), projectID)
	if err != nil {
		t.Fatalf("GetProject(%s): %v", projectID, err)
	}
	return p
}

// ---------- creation & policy persistence ----------

// TestRepoAccessPGCreatePersistsAccessAndPolicy pins that CreateRepoWithAccess
// stores the declared credential access, that PatchRepoWithAccess replaces the
// stage matrix atomically (and treats nil as "unchanged"), and that both
// survive a reload.
func TestRepoAccessPGCreatePersistsAccessAndPolicy(t *testing.T) {
	svc, _ := newProviderPGService(t)
	ctx := context.Background()

	r := raCreateRepo(t, svc, pgTestWsAlpha, "acme", "registry", "ws-token", "read_write")
	if r.TokenAccess != "read_write" {
		t.Errorf("created repo token_access = %q, want %q", r.TokenAccess, "read_write")
	}

	policy := map[string]string{models.StageExecute: "read_write", models.StageMerge: "read"}
	got := raSetPolicy(t, svc, r.ID, policy)
	if len(got.StagePermissions) != 2 ||
		got.StagePermissions[models.StageExecute] != "read_write" ||
		got.StagePermissions[models.StageMerge] != "read" {
		t.Errorf("patched stage_permissions = %v, want {execute:read_write, merge:read}", got.StagePermissions)
	}

	// All-nil patch = no change.
	noop, err := svc.PatchRepoWithAccess(ctx, r.ID, nil, nil, nil, nil)
	if err != nil {
		t.Fatalf("PatchRepoWithAccess(all nil): %v", err)
	}
	if noop.TokenAccess != "read_write" || len(noop.StagePermissions) != 2 {
		t.Errorf("all-nil patch changed the repo: token_access=%q stage_permissions=%v",
			noop.TokenAccess, noop.StagePermissions)
	}

	reloaded, err := svc.GetRepo(ctx, r.ID)
	if err != nil {
		t.Fatalf("GetRepo: %v", err)
	}
	if reloaded.TokenAccess != "read_write" {
		t.Errorf("reloaded token_access = %q, want %q", reloaded.TokenAccess, "read_write")
	}
	if reloaded.StagePermissions[models.StageExecute] != "read_write" ||
		reloaded.StagePermissions[models.StageMerge] != "read" {
		t.Errorf("reloaded stage_permissions = %v", reloaded.StagePermissions)
	}
}

// ---------- inheritance & the stage matrix ----------

// TestRepoAccessPGInheritResolve verifies the inherited path: the link without
// an override resolves the workspace credential (source=workspace, decrypted
// token), the stage matrix gates access, and an absent stage denies.
func TestRepoAccessPGInheritResolve(t *testing.T) {
	svc, pool := newProviderPGService(t)
	ctx := context.Background()

	repo := raRepoWithPolicy(t, svc, pgTestWsAlpha, "acme", "inherit", "ws-token-1", "read_write",
		map[string]string{models.StageExecute: "read_write", models.StageMerge: "read"})
	raLink(t, svc, pgTestPrjOne, repo.ID)

	acc := raResolve(t, svc, pgTestPrjOne, repo.ID, models.StageExecute, "read")
	if acc.RepoID != repo.ID {
		t.Errorf("resolved repo_id = %q, want %q", acc.RepoID, repo.ID)
	}
	if acc.Source != "workspace" {
		t.Errorf("source = %q, want %q", acc.Source, "workspace")
	}
	if acc.Permission != "read_write" {
		t.Errorf("permission = %q, want %q", acc.Permission, "read_write")
	}
	if acc.Token != "ws-token-1" {
		t.Errorf("token = %q, want %q", acc.Token, "ws-token-1")
	}

	// read_write succeeds when both policy and credential allow it.
	acc = raResolve(t, svc, pgTestPrjOne, repo.ID, models.StageExecute, "read_write")
	if acc.Token != "ws-token-1" {
		t.Errorf("execute read_write token = %q, want %q", acc.Token, "ws-token-1")
	}

	// merge policy is read-only: read works, read_write is refused.
	raResolve(t, svc, pgTestPrjOne, repo.ID, models.StageMerge, "read")
	_, err := svc.ResolveRepoAccess(ctx, pgTestPrjOne, repo.ID, models.StageMerge, "read_write")
	raRequireErr(t, err, "merge read_write with read stage policy")

	// Stages absent from the matrix deny, fail closed.
	_, err = svc.ResolveRepoAccess(ctx, pgTestPrjOne, repo.ID, models.StageIdeate, "read")
	raRequireErr(t, err, "ideate absent from stage_permissions")
	_, err = svc.ResolveRepoAccess(ctx, pgTestPrjOne, repo.ID, models.StagePlan, "read_write")
	raRequireErr(t, err, "plan absent from stage_permissions")

	// At rest: the workspace token is encrypted, never plaintext.
	blob := raRepoTokenAtRest(t, pool, repo.ID)
	if string(blob) == "ws-token-1" {
		t.Error("workspace token stored as plaintext at rest")
	}
	if plain := raDecryptWithFixtureKey(t, blob); plain != "ws-token-1" {
		t.Errorf("decrypted workspace token = %q, want %q", plain, "ws-token-1")
	}
}

// TestRepoAccessPGInheritedAccessCaps verifies that the SELECTED (inherited)
// credential's token_access caps the effective permission: a read-only
// workspace credential turns a read_write stage policy into read-only access.
func TestRepoAccessPGInheritedAccessCaps(t *testing.T) {
	svc, _ := newProviderPGService(t)
	ctx := context.Background()

	repo := raRepoWithPolicy(t, svc, pgTestWsAlpha, "acme", "capcred", "ws-token", "read",
		map[string]string{models.StageExecute: "read_write"})
	raLink(t, svc, pgTestPrjOne, repo.ID)

	acc := raResolve(t, svc, pgTestPrjOne, repo.ID, models.StageExecute, "read")
	if acc.Permission != "read" {
		t.Errorf("permission = %q, want %q (credential token_access caps the stage policy)", acc.Permission, "read")
	}
	if acc.Token != "ws-token" {
		t.Errorf("token = %q, want %q", acc.Token, "ws-token")
	}

	_, err := svc.ResolveRepoAccess(ctx, pgTestPrjOne, repo.ID, models.StageExecute, "read_write")
	raRequireErr(t, err, "execute read_write with read-only inherited credential")
}

// TestRepoAccessPGStagePolicyWriteValidation pins the write-time stage matrix
// contract: the five known stage keys, read|read_write values, and the fixed
// stage caps (ideate/plan/review are read-only; execute/merge may be
// read_write). Replacement is atomic: old keys disappear.
func TestRepoAccessPGStagePolicyWriteValidation(t *testing.T) {
	svc, _ := newProviderPGService(t)
	ctx := context.Background()

	repo := raCreateRepo(t, svc, pgTestWsAlpha, "acme", "caps", "tok", "read_write")
	raSetPolicy(t, svc, repo.ID, map[string]string{models.StageExecute: "read"})
	raLink(t, svc, pgTestPrjOne, repo.ID)

	invalid := []struct {
		name   string
		policy map[string]string
	}{
		{"read_write on ideate", map[string]string{models.StageIdeate: "read_write"}},
		{"read_write on plan", map[string]string{models.StagePlan: "read_write"}},
		{"read_write on review", map[string]string{models.StageReview: "read_write"}},
		{"unknown stage key", map[string]string{"deploy": "read"}},
		{"unknown value", map[string]string{models.StageExecute: "write"}},
	}
	for _, tt := range invalid {
		policy := tt.policy
		_, err := svc.PatchRepoWithAccess(ctx, repo.ID, nil, nil, nil, &policy)
		if err == nil {
			t.Errorf("%s: PatchRepoWithAccess(%v) accepted, want error", tt.name, policy)
			continue
		}
		pgRequireErrKind(t, err, org.ErrInvalid, tt.name)
	}

	// A rejected patch must not have touched the matrix.
	reloaded, err := svc.GetRepo(ctx, repo.ID)
	if err != nil {
		t.Fatalf("GetRepo: %v", err)
	}
	if len(reloaded.StagePermissions) != 1 || reloaded.StagePermissions[models.StageExecute] != "read" {
		t.Errorf("stage_permissions after rejected patches = %v, want {execute:read}", reloaded.StagePermissions)
	}

	// Atomic full replacement: the old key is gone, and an empty matrix is a
	// valid state that denies every stage.
	raSetPolicy(t, svc, repo.ID, map[string]string{models.StageExecute: "read_write", models.StageMerge: "read_write"})
	raSetPolicy(t, svc, repo.ID, map[string]string{models.StageExecute: "read"})
	reloaded, err = svc.GetRepo(ctx, repo.ID)
	if err != nil {
		t.Fatalf("GetRepo: %v", err)
	}
	if len(reloaded.StagePermissions) != 1 || reloaded.StagePermissions[models.StageExecute] != "read" {
		t.Errorf("stage_permissions after replacement = %v, want {execute:read}", reloaded.StagePermissions)
	}

	empty := map[string]string{}
	raSetPolicy(t, svc, repo.ID, empty)
	_, err = svc.ResolveRepoAccess(ctx, pgTestPrjOne, repo.ID, models.StageExecute, "read")
	raRequireErr(t, err, "execute read with empty stage matrix")
}

// TestRepoAccessPGStageCapsEnforcedAtRead verifies the resolver-side cap for
// out-of-API corruption: even a matrix granting read_write to a read-only
// stage is clamped to read at resolve time.
func TestRepoAccessPGStageCapsEnforcedAtRead(t *testing.T) {
	svc, pool := newProviderPGService(t)
	ctx := context.Background()

	repo := raRepoWithPolicy(t, svc, pgTestWsAlpha, "acme", "capread", "tok", "read_write", map[string]string{})
	raSetRawPolicyAtRest(t, pool, repo.ID,
		`{"ideate":"read_write","plan":"read_write","review":"read_write","execute":"read_write","merge":"read_write"}`)
	raLink(t, svc, pgTestPrjOne, repo.ID)

	for _, stage := range []string{models.StageIdeate, models.StagePlan, models.StageReview} {
		acc := raResolve(t, svc, pgTestPrjOne, repo.ID, stage, "read")
		if acc.Permission != "read" {
			t.Errorf("stage %s: permission = %q, want %q (stage cap applied at read)", stage, acc.Permission, "read")
		}
		_, err := svc.ResolveRepoAccess(ctx, pgTestPrjOne, repo.ID, stage, "read_write")
		raRequireErr(t, err, "stage "+stage+" read_write beyond the fixed stage cap")
	}

	// execute/merge keep read_write (read remains possible there too).
	raResolve(t, svc, pgTestPrjOne, repo.ID, models.StageExecute, "read_write")
	raResolve(t, svc, pgTestPrjOne, repo.ID, models.StageExecute, "read")
	raResolve(t, svc, pgTestPrjOne, repo.ID, models.StageMerge, "read_write")
}

// ---------- project overrides ----------

// TestRepoAccessPGOverrideLifecycle covers the encrypted project override end
// to end: set (encrypted at rest), precedence over the workspace credential,
// rotation, workspace-token rotation while an override exists, and clear
// (back to inheritance).
func TestRepoAccessPGOverrideLifecycle(t *testing.T) {
	svc, pool := newProviderPGService(t)
	ctx := context.Background()

	repo := raRepoWithPolicy(t, svc, pgTestWsAlpha, "acme", "lifecycle", "ws-token-1", "read",
		map[string]string{models.StageExecute: "read_write"})
	raLink(t, svc, pgTestPrjOne, repo.ID)

	// Inherited before any override.
	links, err := svc.ListProjectRepoLinks(ctx, pgTestPrjOne)
	if err != nil {
		t.Fatalf("ListProjectRepoLinks: %v", err)
	}
	if len(links) != 1 || links[0].RepoID != repo.ID {
		t.Fatalf("links = %+v, want exactly one link to %s", links, repo.ID)
	}
	if links[0].OverrideTokenSet {
		t.Error("inherited link reports override_token_set = true")
	}

	// Set the override: the workspace credential's read access must NOT cap
	// it — the override declares its own token_access.
	raSetOverride(t, svc, pgTestPrjOne, repo.ID, "override-1", "read_write")

	links, err = svc.ListProjectRepoLinks(ctx, pgTestPrjOne)
	if err != nil {
		t.Fatalf("ListProjectRepoLinks: %v", err)
	}
	if len(links) != 1 || !links[0].OverrideTokenSet {
		t.Fatalf("links after override = %+v, want override_token_set", links)
	}
	if links[0].OverrideTokenAccess == nil || *links[0].OverrideTokenAccess != "read_write" {
		t.Errorf("override_token_access = %v, want %q", links[0].OverrideTokenAccess, "read_write")
	}

	acc := raResolve(t, svc, pgTestPrjOne, repo.ID, models.StageExecute, "read_write")
	if acc.Source != "project" {
		t.Errorf("source = %q, want %q", acc.Source, "project")
	}
	if acc.Token != "override-1" {
		t.Errorf("token = %q, want %q", acc.Token, "override-1")
	}
	if acc.Permission != "read_write" {
		t.Errorf("permission = %q, want %q (override declares its own access; workspace read must not cap it)",
			acc.Permission, "read_write")
	}

	// At rest: the override blob is encrypted and the workspace blob untouched.
	ovBlob := raOverrideBlobAtRest(t, pool, pgTestPrjOne, repo.ID)
	if string(ovBlob) == "override-1" {
		t.Error("override token stored as plaintext at rest")
	}
	if plain := raDecryptWithFixtureKey(t, ovBlob); plain != "override-1" {
		t.Errorf("decrypted override = %q, want %q", plain, "override-1")
	}
	if plain := raDecryptWithFixtureKey(t, raRepoTokenAtRest(t, pool, repo.ID)); plain != "ws-token-1" {
		t.Errorf("workspace token after override = %q, want %q (override must not replace it)", plain, "ws-token-1")
	}

	// Rotate the override.
	raSetOverride(t, svc, pgTestPrjOne, repo.ID, "override-2", "read_write")
	acc = raResolve(t, svc, pgTestPrjOne, repo.ID, models.StageExecute, "read_write")
	if acc.Token != "override-2" {
		t.Errorf("token after override rotation = %q, want %q", acc.Token, "override-2")
	}

	// Rotating the workspace credential keeps the override in force.
	if _, err := svc.PatchRepoWithAccess(ctx, repo.ID, nil, pgKey("ws-token-2"), nil, nil); err != nil {
		t.Fatalf("PatchRepoWithAccess(workspace token rotation): %v", err)
	}
	acc = raResolve(t, svc, pgTestPrjOne, repo.ID, models.StageExecute, "read_write")
	if acc.Source != "project" || acc.Token != "override-2" {
		t.Errorf("after workspace rotation: source=%q token=%q, want project/override-2", acc.Source, acc.Token)
	}

	// Clear: back to inheritance, with the rotated workspace token. The
	// stage policy still grants read_write, but the SELECTED credential is
	// the workspace credential again, whose token_access=read caps the
	// effective permission (the same cap TestRepoAccessPGInheritedAccessCaps
	// pins) — the override's own read_write declaration died with the
	// override. So the post-clear resolve asks for "read", not the
	// override-era "read_write".
	if err := svc.ClearProjectRepoToken(ctx, pgTestPrjOne, repo.ID); err != nil {
		t.Fatalf("ClearProjectRepoToken: %v", err)
	}
	acc = raResolve(t, svc, pgTestPrjOne, repo.ID, models.StageExecute, "read")
	if acc.Source != "workspace" {
		t.Errorf("source after clear = %q, want %q", acc.Source, "workspace")
	}
	if acc.Token != "ws-token-2" {
		t.Errorf("token after clear = %q, want %q", acc.Token, "ws-token-2")
	}
	links, err = svc.ListProjectRepoLinks(ctx, pgTestPrjOne)
	if err != nil {
		t.Fatalf("ListProjectRepoLinks: %v", err)
	}
	if len(links) != 1 || links[0].OverrideTokenSet {
		t.Errorf("links after clear = %+v, want one link without override", links)
	}
	// Clearing an already inherited link is idempotent too.
	if err := svc.ClearProjectRepoToken(ctx, pgTestPrjOne, repo.ID); err != nil {
		t.Fatalf("ClearProjectRepoToken (already inherited): %v", err)
	}
}

// TestRepoAccessPGOverrideAccessMatrix pins the minimum semantics: the
// effective permission is the minimum of the stage cap, the workspace stage
// policy and the SELECTED credential's token_access. The override can
// restrict or (within the workspace policy) unlock, never widen the policy.
func TestRepoAccessPGOverrideAccessMatrix(t *testing.T) {
	svc, _ := newProviderPGService(t)
	ctx := context.Background()

	// Repo A: inherited credential is read-only; the override declares read_write.
	a := raRepoWithPolicy(t, svc, pgTestWsAlpha, "acme", "matrix-a", "ws-a", "read",
		map[string]string{models.StageExecute: "read_write"})
	raLink(t, svc, pgTestPrjOne, a.ID)

	// Inherited read credential caps read_write.
	acc := raResolve(t, svc, pgTestPrjOne, a.ID, models.StageExecute, "read")
	if acc.Permission != "read" || acc.Token != "ws-a" {
		t.Errorf("inherited resolve: permission=%q token=%q, want read/ws-a", acc.Permission, acc.Token)
	}
	_, err := svc.ResolveRepoAccess(ctx, pgTestPrjOne, a.ID, models.StageExecute, "read_write")
	raRequireErr(t, err, "repo A inherited read_write with read credential")

	// Override declaring read: restricts, but the override token is still the
	// selected credential (no silent fallback to the workspace token).
	raSetOverride(t, svc, pgTestPrjOne, a.ID, "ov-a-read", "read")
	_, err = svc.ResolveRepoAccess(ctx, pgTestPrjOne, a.ID, models.StageExecute, "read_write")
	raRequireErr(t, err, "repo A read_write with read override")
	acc = raResolve(t, svc, pgTestPrjOne, a.ID, models.StageExecute, "read")
	if acc.Source != "project" || acc.Token != "ov-a-read" {
		t.Errorf("read override resolve: source=%q token=%q, want project/ov-a-read", acc.Source, acc.Token)
	}

	// Override declaring read_write: the workspace credential's read access
	// does NOT cap it — only the workspace stage policy does.
	raSetOverride(t, svc, pgTestPrjOne, a.ID, "ov-a-rw", "read_write")
	acc = raResolve(t, svc, pgTestPrjOne, a.ID, models.StageExecute, "read_write")
	if acc.Source != "project" || acc.Token != "ov-a-rw" || acc.Permission != "read_write" {
		t.Errorf("read_write override resolve: source=%q token=%q permission=%q, want project/ov-a-rw/read_write",
			acc.Source, acc.Token, acc.Permission)
	}

	// Repo B: the workspace stage policy (read) is stricter than both
	// credentials; the override can never widen the policy.
	b := raRepoWithPolicy(t, svc, pgTestWsAlpha, "acme", "matrix-b", "ws-b", "read_write",
		map[string]string{models.StageExecute: "read"})
	raLink(t, svc, pgTestPrjOne, b.ID)

	acc = raResolve(t, svc, pgTestPrjOne, b.ID, models.StageExecute, "read")
	if acc.Permission != "read" || acc.Token != "ws-b" {
		t.Errorf("repo B inherited resolve: permission=%q token=%q, want read/ws-b", acc.Permission, acc.Token)
	}
	_, err = svc.ResolveRepoAccess(ctx, pgTestPrjOne, b.ID, models.StageExecute, "read_write")
	raRequireErr(t, err, "repo B inherited read_write with read stage policy")

	raSetOverride(t, svc, pgTestPrjOne, b.ID, "ov-b-rw", "read_write")
	_, err = svc.ResolveRepoAccess(ctx, pgTestPrjOne, b.ID, models.StageExecute, "read_write")
	raRequireErr(t, err, "repo B read_write override beyond the read stage policy")
	acc = raResolve(t, svc, pgTestPrjOne, b.ID, models.StageExecute, "read")
	if acc.Source != "project" || acc.Token != "ov-b-rw" || acc.Permission != "read" {
		t.Errorf("repo B read override resolve: source=%q token=%q permission=%q, want project/ov-b-rw/read",
			acc.Source, acc.Token, acc.Permission)
	}
}

// ---------- multi-project reuse & multiple repos ----------

// TestRepoAccessPGMultiProjectReuse verifies one workspace repo linked to
// several projects: per-project override isolation, per-project listing and
// unlinking one project without affecting the others.
func TestRepoAccessPGMultiProjectReuse(t *testing.T) {
	svc, _ := newProviderPGService(t)
	ctx := context.Background()

	repo := raRepoWithPolicy(t, svc, pgTestWsAlpha, "acme", "shared", "ws-shared", "read_write",
		map[string]string{models.StageExecute: "read_write"})
	raLink(t, svc, pgTestPrjOne, repo.ID)
	raLink(t, svc, pgTestPrjTwo, repo.ID)

	// Only prj-one overrides; prj-two keeps inheriting.
	raSetOverride(t, svc, pgTestPrjOne, repo.ID, "one-token", "read_write")

	acc := raResolve(t, svc, pgTestPrjOne, repo.ID, models.StageExecute, "read_write")
	if acc.Source != "project" || acc.Token != "one-token" {
		t.Errorf("prj-one resolve: source=%q token=%q, want project/one-token", acc.Source, acc.Token)
	}
	acc = raResolve(t, svc, pgTestPrjTwo, repo.ID, models.StageExecute, "read_write")
	if acc.Source != "workspace" || acc.Token != "ws-shared" {
		t.Errorf("prj-two resolve: source=%q token=%q, want workspace/ws-shared", acc.Source, acc.Token)
	}

	links, err := svc.ListProjectRepoLinks(ctx, pgTestPrjOne)
	if err != nil {
		t.Fatalf("ListProjectRepoLinks(prj-one): %v", err)
	}
	if len(links) != 1 || !links[0].OverrideTokenSet {
		t.Errorf("prj-one links = %+v, want one link with override", links)
	}
	links, err = svc.ListProjectRepoLinks(ctx, pgTestPrjTwo)
	if err != nil {
		t.Fatalf("ListProjectRepoLinks(prj-two): %v", err)
	}
	if len(links) != 1 || links[0].OverrideTokenSet {
		t.Errorf("prj-two links = %+v, want one link without override", links)
	}

	// Unlink prj-one: prj-two is untouched, prj-one fails closed.
	if err := svc.UnlinkProjectRepo(ctx, pgTestPrjOne, repo.ID); err != nil {
		t.Fatalf("UnlinkProjectRepo: %v", err)
	}
	_, err = svc.ResolveRepoAccess(ctx, pgTestPrjOne, repo.ID, models.StageExecute, "read")
	raRequireErr(t, err, "resolve after unlink")
	acc = raResolve(t, svc, pgTestPrjTwo, repo.ID, models.StageExecute, "read")
	if acc.Token != "ws-shared" {
		t.Errorf("prj-two token after prj-one unlink = %q, want %q", acc.Token, "ws-shared")
	}
	links, err = svc.ListProjectRepoLinks(ctx, pgTestPrjOne)
	if err != nil {
		t.Fatalf("ListProjectRepoLinks after unlink: %v", err)
	}
	if len(links) != 0 {
		t.Errorf("prj-one links after unlink = %+v, want empty", links)
	}
}

// TestRepoAccessPGMultiRepo verifies several repos of one workspace linked to
// the same project: explicit resolution picks the requested repo, never "the
// first repo of the project".
func TestRepoAccessPGMultiRepo(t *testing.T) {
	svc, _ := newProviderPGService(t)
	ctx := context.Background()

	policy := map[string]string{models.StageExecute: "read_write"}
	r1 := raRepoWithPolicy(t, svc, pgTestWsAlpha, "acme", "first", "token-one", "read_write", policy)
	r2 := raRepoWithPolicy(t, svc, pgTestWsAlpha, "acme", "second", "token-two", "read_write", policy)
	raLink(t, svc, pgTestPrjOne, r1.ID)
	raLink(t, svc, pgTestPrjOne, r2.ID)
	// Relinking the same pair is idempotent and must not duplicate the link.
	raLink(t, svc, pgTestPrjOne, r1.ID)

	links, err := svc.ListProjectRepoLinks(ctx, pgTestPrjOne)
	if err != nil {
		t.Fatalf("ListProjectRepoLinks: %v", err)
	}
	if len(links) != 2 {
		t.Fatalf("links = %d, want 2", len(links))
	}
	seen := map[string]bool{}
	for _, l := range links {
		seen[l.RepoID] = true
	}
	if !seen[r1.ID] || !seen[r2.ID] {
		t.Errorf("links contain %v, want %s and %s", seen, r1.ID, r2.ID)
	}

	if acc := raResolve(t, svc, pgTestPrjOne, r1.ID, models.StageExecute, "read"); acc.Token != "token-one" {
		t.Errorf("repo one token = %q, want %q", acc.Token, "token-one")
	}
	if acc := raResolve(t, svc, pgTestPrjOne, r2.ID, models.StageExecute, "read"); acc.Token != "token-two" {
		t.Errorf("repo two token = %q, want %q", acc.Token, "token-two")
	}

	// Unlinking one repo leaves the other resolvable.
	if err := svc.UnlinkProjectRepo(ctx, pgTestPrjOne, r2.ID); err != nil {
		t.Fatalf("UnlinkProjectRepo: %v", err)
	}
	_, err = svc.ResolveRepoAccess(ctx, pgTestPrjOne, r2.ID, models.StageExecute, "read")
	raRequireErr(t, err, "resolve unlinked repo two")
	if acc := raResolve(t, svc, pgTestPrjOne, r1.ID, models.StageExecute, "read"); acc.Token != "token-one" {
		t.Errorf("repo one token after unlink = %q, want %q", acc.Token, "token-one")
	}
}

// ---------- workspace isolation ----------

// TestRepoAccessPGCrossWorkspace verifies that a repo of one workspace can
// never be linked to — or resolved through — a project of another workspace,
// even when a cross-workspace row is inserted behind the domain's back. The
// link refusal is indistinguishable from a missing repo (same kind AND
// exactly the same message), and the bypassed row is inert on every other
// domain surface: override set/clear and unlink refuse it, the listing never
// shows it, and the row itself stays untouched.
func TestRepoAccessPGCrossWorkspace(t *testing.T) {
	svc, pool := newProviderPGService(t)
	ctx := context.Background()

	betaRepo := raRepoWithPolicy(t, svc, pgTestWsBeta, "acme", "beta", "beta-token", "read_write",
		map[string]string{models.StageExecute: "read_write"})

	// The domain refuses the cross-workspace link with the not-found the
	// API uses for out-of-scope access.
	err := svc.LinkProjectRepo(ctx, pgTestPrjOne, betaRepo.ID)
	pgRequireErrKind(t, err, org.ErrNotFound, "cross-workspace link (prj-one@ws-alpha <- repo@ws-beta)")

	// The refusal must be indistinguishable from linking a nonexistent repo:
	// same kind AND exactly the same message — no existence leak.
	errMissing := svc.LinkProjectRepo(ctx, pgTestPrjOne, "rpo_missing")
	pgRequireErrKind(t, errMissing, org.ErrNotFound, "link nonexistent repo")
	if err.Error() != errMissing.Error() {
		t.Errorf("cross-workspace link error = %q, want exactly the missing-repo message %q",
			err.Error(), errMissing.Error())
	}

	// With no link, resolution fails too.
	_, err = svc.ResolveRepoAccess(ctx, pgTestPrjOne, betaRepo.ID, models.StageExecute, "read")
	raRequireErr(t, err, "resolve without a link")

	// A cross-workspace row inserted behind the domain's back must still fail
	// closed: the resolver re-checks workspace isolation.
	raInsertCrossWorkspaceLinkAtRest(t, pool, pgTestPrjOne, betaRepo.ID)
	_, err = svc.ResolveRepoAccess(ctx, pgTestPrjOne, betaRepo.ID, models.StageExecute, "read")
	pgRequireErrKind(t, err, org.ErrNotFound, "resolve through a cross-workspace link row")
	_, errMissingResolve := svc.ResolveRepoAccess(ctx, pgTestPrjOne, "rpo_missing", models.StageExecute, "read")
	raRequireErr(t, errMissingResolve, "resolve nonexistent repo")
	if err.Error() != errMissingResolve.Error() {
		t.Errorf("cross-workspace resolve error = %q, want exactly the missing-repo message %q",
			err.Error(), errMissingResolve.Error())
	}

	// The bypassed row is not actionable through ANY other domain surface:
	// override set/clear and unlink all refuse it with ErrNotFound and leave
	// the row present.
	pgRequireErrKind(t, svc.SetProjectRepoToken(ctx, pgTestPrjOne, betaRepo.ID, "ov-token", "read_write"),
		org.ErrNotFound, "SetProjectRepoToken on a cross-workspace link row")
	pgRequireErrKind(t, svc.ClearProjectRepoToken(ctx, pgTestPrjOne, betaRepo.ID),
		org.ErrNotFound, "ClearProjectRepoToken on a cross-workspace link row")
	pgRequireErrKind(t, svc.UnlinkProjectRepo(ctx, pgTestPrjOne, betaRepo.ID),
		org.ErrNotFound, "UnlinkProjectRepo on a cross-workspace link row")
	if n := raLinkRowCount(t, pool, pgTestPrjOne, betaRepo.ID); n != 1 {
		t.Errorf("cross-workspace link rows after refused mutations = %d, want 1 (the row must stay present)", n)
	}

	// The listing re-checks workspace isolation: the foreign project sees no
	// link at all.
	links, err := svc.ListProjectRepoLinks(ctx, pgTestPrjOne)
	if err != nil {
		t.Fatalf("ListProjectRepoLinks(prj-one) with a cross-workspace row: %v", err)
	}
	if len(links) != 0 {
		t.Errorf("prj-one links with a cross-workspace row = %+v, want empty", links)
	}

	// Sanity: the same repo works for a project of its own workspace.
	raLink(t, svc, pgTestPrjBeta, betaRepo.ID)
	acc := raResolve(t, svc, pgTestPrjBeta, betaRepo.ID, models.StageExecute, "read")
	if acc.Token != "beta-token" || acc.Source != "workspace" {
		t.Errorf("ws-beta resolve: token=%q source=%q, want beta-token/workspace", acc.Token, acc.Source)
	}
}

// ---------- fail closed: corrupt blobs & malformed matrices ----------

// TestRepoAccessPGFailClosedCorruptBlobs verifies that an unreadable
// credential fails closed and is NEVER substituted by the owner's personal
// git secret (user_secret.git), nor by the other credential tier.
func TestRepoAccessPGFailClosedCorruptBlobs(t *testing.T) {
	svc, pool := newProviderPGService(t)
	ctx := context.Background()

	repo := raRepoWithPolicy(t, svc, pgTestWsAlpha, "acme", "corrupt", "ws-token", "read_write",
		map[string]string{models.StageExecute: "read_write"})
	raLink(t, svc, pgTestPrjOne, repo.ID)

	// The owner has a valid personal git secret on file.
	if _, err := svc.CreateUserSecret(ctx, pgTestUserAlice, models.SecretKindGit, "personal-git-token"); err != nil {
		t.Fatalf("CreateUserSecret(git): %v", err)
	}

	// Baseline: resolution yields the workspace token, never the personal one.
	acc := raResolve(t, svc, pgTestPrjOne, repo.ID, models.StageExecute, "read")
	if acc.Token == "personal-git-token" {
		t.Fatal("resolver leaked the personal git token")
	}
	if acc.Token != "ws-token" {
		t.Errorf("token = %q, want %q", acc.Token, "ws-token")
	}

	// Corrupt workspace credential → fail closed, no personal fallback.
	raCorruptRepoTokenAtRest(t, pool, repo.ID)
	_, err := svc.ResolveRepoAccess(ctx, pgTestPrjOne, repo.ID, models.StageExecute, "read")
	raRequireErr(t, err, "corrupt workspace blob with a valid personal git secret present")

	// Corrupt override blob → fail closed, no fallback to the (valid)
	// workspace credential either.
	repo2 := raRepoWithPolicy(t, svc, pgTestWsAlpha, "acme", "corrupt2", "ws-token-2", "read_write",
		map[string]string{models.StageExecute: "read_write"})
	raLink(t, svc, pgTestPrjOne, repo2.ID)
	raSetOverride(t, svc, pgTestPrjOne, repo2.ID, "ov-token", "read_write")
	raCorruptOverrideAtRest(t, pool, pgTestPrjOne, repo2.ID)
	_, err = svc.ResolveRepoAccess(ctx, pgTestPrjOne, repo2.ID, models.StageExecute, "read")
	raRequireErr(t, err, "corrupt override blob with a valid workspace credential present")

	// Clearing the corrupt override restores inheritance.
	if err := svc.ClearProjectRepoToken(ctx, pgTestPrjOne, repo2.ID); err != nil {
		t.Fatalf("ClearProjectRepoToken after corrupt override: %v", err)
	}
	acc = raResolve(t, svc, pgTestPrjOne, repo2.ID, models.StageExecute, "read")
	if acc.Source != "workspace" || acc.Token != "ws-token-2" {
		t.Errorf("after clearing the corrupt override: source=%q token=%q, want workspace/ws-token-2",
			acc.Source, acc.Token)
	}
}

// TestRepoAccessPGFailClosedMalformedPolicy verifies that a stage matrix that
// passes the DB jsonb-object constraint but violates the domain shape
// (unknown key, unknown value, non-string value, one bad key poisoning the
// matrix) fails closed at resolve time, at ListProjectRepoLinks time, and on
// the registry GetRepo/ListRepos read paths.
func TestRepoAccessPGFailClosedMalformedPolicy(t *testing.T) {
	svc, pool := newProviderPGService(t)
	ctx := context.Background()

	repo := raRepoWithPolicy(t, svc, pgTestWsAlpha, "acme", "malformed", "tok", "read_write",
		map[string]string{models.StageExecute: "read_write"})
	raLink(t, svc, pgTestPrjOne, repo.ID)

	// Baseline: the API-written matrix resolves and lists.
	raResolve(t, svc, pgTestPrjOne, repo.ID, models.StageExecute, "read")
	if _, err := svc.ListProjectRepoLinks(ctx, pgTestPrjOne); err != nil {
		t.Fatalf("ListProjectRepoLinks with the API-written matrix: %v", err)
	}

	corruptions := []struct {
		name   string
		matrix string
	}{
		{"unknown value", `{"execute":"write"}`},
		{"non-string value", `{"execute":true}`},
		{"unknown stage key", `{"deploy":"read"}`},
		{"one bad key poisons the matrix", `{"execute":"read_write","bogus":"read"}`},
	}
	for _, c := range corruptions {
		raSetRawPolicyAtRest(t, pool, repo.ID, c.matrix)
		_, err := svc.ResolveRepoAccess(ctx, pgTestPrjOne, repo.ID, models.StageExecute, "read")
		raRequireErr(t, err, "malformed stage_permissions "+c.name+" ("+c.matrix+")")

		// The poisoned matrix must fail the LISTING path too, not just the
		// resolver: a half-decoded policy must never surface as a valid link.
		_, err = svc.ListProjectRepoLinks(ctx, pgTestPrjOne)
		raRequireErr(t, err, "ListProjectRepoLinks with malformed stage_permissions "+c.name+" ("+c.matrix+")")

		// The registry has the same fail-closed read contract as the link
		// listing and resolver; pin both entry points through scanRepo.
		_, err = svc.GetRepo(ctx, repo.ID)
		raRequireErr(t, err, "GetRepo with malformed stage_permissions "+c.name+" ("+c.matrix+")")
		_, err = svc.ListRepos(ctx, pgTestWsAlpha)
		raRequireErr(t, err, "ListRepos with malformed stage_permissions "+c.name+" ("+c.matrix+")")
	}
}

// ---------- resolver input contract ----------

// TestRepoAccessPGResolveInputValidation pins the explicit-input contract of
// ResolveRepoAccess: known stages, explicit read|read_write operations,
// existing repos and existing links — never "the first repo of the project".
func TestRepoAccessPGResolveInputValidation(t *testing.T) {
	svc, _ := newProviderPGService(t)
	ctx := context.Background()

	repo := raRepoWithPolicy(t, svc, pgTestWsAlpha, "acme", "inputs", "tok", "read",
		map[string]string{models.StageExecute: "read"})
	unlinked := raRepoWithPolicy(t, svc, pgTestWsAlpha, "acme", "unlinked", "tok2", "read",
		map[string]string{models.StageExecute: "read"})
	raLink(t, svc, pgTestPrjOne, repo.ID)

	// Unknown / empty stage.
	_, err := svc.ResolveRepoAccess(ctx, pgTestPrjOne, repo.ID, "deploy", "read")
	pgRequireErrKind(t, err, org.ErrInvalid, "unknown stage")
	_, err = svc.ResolveRepoAccess(ctx, pgTestPrjOne, repo.ID, "", "read")
	pgRequireErrKind(t, err, org.ErrInvalid, "empty stage")

	// Unknown / empty operation.
	_, err = svc.ResolveRepoAccess(ctx, pgTestPrjOne, repo.ID, models.StageExecute, "write")
	pgRequireErrKind(t, err, org.ErrInvalid, "unknown operation")
	_, err = svc.ResolveRepoAccess(ctx, pgTestPrjOne, repo.ID, models.StageExecute, "")
	pgRequireErrKind(t, err, org.ErrInvalid, "empty operation")

	// Missing repo / missing link.
	_, err = svc.ResolveRepoAccess(ctx, pgTestPrjOne, "rpo_missing", models.StageExecute, "read")
	raRequireErr(t, err, "resolve nonexistent repo")
	_, err = svc.ResolveRepoAccess(ctx, pgTestPrjOne, unlinked.ID, models.StageExecute, "read")
	raRequireErr(t, err, "resolve unlinked repo")

	// Linking an unknown repo fails.
	err = svc.LinkProjectRepo(ctx, pgTestPrjOne, "rpo_missing")
	raRequireErr(t, err, "link nonexistent repo")

	// Override on a link that does not exist fails.
	err = svc.SetProjectRepoToken(ctx, pgTestPrjOne, unlinked.ID, "tok", "read")
	raRequireErr(t, err, "override without a link")

	// Override input validation on an existing link.
	err = svc.SetProjectRepoToken(ctx, pgTestPrjOne, repo.ID, "", "read")
	pgRequireErrKind(t, err, org.ErrInvalid, "empty override token")
	err = svc.SetProjectRepoToken(ctx, pgTestPrjOne, repo.ID, "tok", "write")
	pgRequireErrKind(t, err, org.ErrInvalid, "invalid override token_access")
}

// ---------- repo deletion & the legacy project repo fields ----------

// TestRepoAccessPGDeleteRepo pins the DeleteRepo contract: a repo still
// linked to a project cannot be deleted (409) and the refused delete leaves
// repo AND link present and functional; a missing repo is 404; an unlinked
// repo is deleted for real.
func TestRepoAccessPGDeleteRepo(t *testing.T) {
	svc, pool := newProviderPGService(t)
	ctx := context.Background()

	// Missing repo → ErrNotFound.
	pgRequireErrKind(t, svc.DeleteRepo(ctx, "rpo_missing"), org.ErrNotFound, "delete nonexistent repo")

	// Linked repo → ErrConflict, and nothing is removed.
	linked := raRepoWithPolicy(t, svc, pgTestWsAlpha, "acme", "del-linked", "tok", "read",
		map[string]string{models.StageExecute: "read"})
	raLink(t, svc, pgTestPrjOne, linked.ID)
	pgRequireErrKind(t, svc.DeleteRepo(ctx, linked.ID), org.ErrConflict, "delete linked repo")
	if _, err := svc.GetRepo(ctx, linked.ID); err != nil {
		t.Errorf("repo after refused delete: GetRepo = %v, want the repo still present", err)
	}
	if n := raLinkRowCount(t, pool, pgTestPrjOne, linked.ID); n != 1 {
		t.Errorf("link rows after refused delete = %d, want 1 (the link must stay present)", n)
	}
	if acc := raResolve(t, svc, pgTestPrjOne, linked.ID, models.StageExecute, "read"); acc.Token != "tok" {
		t.Errorf("resolve after refused delete: token = %q, want %q (the link must stay functional)", acc.Token, "tok")
	}

	// Unlinked repo → deleted.
	unlinked := raRepoWithPolicy(t, svc, pgTestWsAlpha, "acme", "del-unlinked", "tok2", "read",
		map[string]string{models.StageExecute: "read"})
	if err := svc.DeleteRepo(ctx, unlinked.ID); err != nil {
		t.Fatalf("DeleteRepo(unlinked): %v", err)
	}
	_, err := svc.GetRepo(ctx, unlinked.ID)
	pgRequireErrKind(t, err, org.ErrNotFound, "get deleted repo")
}

// TestRepoAccessPGPatchProjectLegacyGuard pins the PatchProject legacy guard:
// repo_url/repo_provider may only be patched while the project has NO
// project_repo links. With links, legacy patches — including mixed
// name+legacy ones — are refused atomically (409, no field touched); name-only
// patches stay allowed; link-less projects keep the legacy fields patchable;
// a missing project is 404.
func TestRepoAccessPGPatchProjectLegacyGuard(t *testing.T) {
	svc, _ := newProviderPGService(t)
	ctx := context.Background()

	const legacyURL = "https://legacy.example.com/acme/old"
	legacyWant := func(p *models.Project) bool {
		return p.RepoURL != nil && *p.RepoURL == legacyURL &&
			p.RepoProvider != nil && *p.RepoProvider == models.RepoProviderGitea
	}

	// Without links the legacy fields patch fine.
	p := raPatchProject(t, svc, pgTestPrjTwo, "legacy setup", PatchProject{
		RepoURL:      pgKey(legacyURL),
		RepoProvider: pgKey(models.RepoProviderGitea),
	})
	if !legacyWant(p) {
		t.Fatalf("legacy patch without links: repo_url=%v repo_provider=%v, want %s/%s",
			p.RepoURL, p.RepoProvider, legacyURL, models.RepoProviderGitea)
	}

	// A link freezes the legacy fields.
	repo := raCreateRepo(t, svc, pgTestWsAlpha, "acme", "legacy-guard", "tok", "read")
	raLink(t, svc, pgTestPrjTwo, repo.ID)

	// RepoURL-only and RepoProvider-only patches → 409, fields untouched.
	_, err := svc.PatchProject(ctx, pgTestPrjTwo,
		PatchProject{RepoURL: pgKey("https://other.example.com/acme/new")})
	pgRequireErrKind(t, err, org.ErrConflict, "patch repo_url with a link present")
	_, err = svc.PatchProject(ctx, pgTestPrjTwo,
		PatchProject{RepoProvider: pgKey(models.RepoProviderGitHub)})
	pgRequireErrKind(t, err, org.ErrConflict, "patch repo_provider with a link present")
	p = raGetProject(t, svc, pgTestPrjTwo)
	if !legacyWant(p) {
		t.Errorf("legacy fields after refused patches: repo_url=%v repo_provider=%v, want untouched %s/%s",
			p.RepoURL, p.RepoProvider, legacyURL, models.RepoProviderGitea)
	}

	// Mixed name + legacy patch is refused ATOMICALLY: neither field changes.
	_, err = svc.PatchProject(ctx, pgTestPrjTwo, PatchProject{
		Name:    pgKey("Renamed With Link"),
		RepoURL: pgKey("https://other.example.com/acme/new"),
	})
	pgRequireErrKind(t, err, org.ErrConflict, "mixed name+repo_url patch with a link present")
	p = raGetProject(t, svc, pgTestPrjTwo)
	if p.Name != "Two" {
		t.Errorf("name after refused mixed patch = %q, want %q (the patch must be atomic)", p.Name, "Two")
	}
	if !legacyWant(p) {
		t.Errorf("legacy fields after refused mixed patch: repo_url=%v repo_provider=%v, want untouched %s/%s",
			p.RepoURL, p.RepoProvider, legacyURL, models.RepoProviderGitea)
	}

	// Name-only patch with a link present remains allowed.
	p = raPatchProject(t, svc, pgTestPrjTwo, "name-only", PatchProject{Name: pgKey("Two Renamed")})
	if p.Name != "Two Renamed" {
		t.Errorf("name-only patch with a link: name = %q, want %q", p.Name, "Two Renamed")
	}
	if !legacyWant(p) {
		t.Errorf("legacy fields after name-only patch: repo_url=%v repo_provider=%v, want untouched %s/%s",
			p.RepoURL, p.RepoProvider, legacyURL, models.RepoProviderGitea)
	}

	// Missing project → ErrNotFound on both the legacy-guard path and the
	// plain update path.
	_, err = svc.PatchProject(ctx, "prj_missing", PatchProject{RepoURL: pgKey(legacyURL)})
	pgRequireErrKind(t, err, org.ErrNotFound, "legacy patch of a missing project")
	_, err = svc.PatchProject(ctx, "prj_missing", PatchProject{Name: pgKey("Ghost")})
	pgRequireErrKind(t, err, org.ErrNotFound, "name-only patch of a missing project")
}
