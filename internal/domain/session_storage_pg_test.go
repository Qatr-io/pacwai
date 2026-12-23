package domain

// Postgres-backed tests for the session PVC / persistent-storage domain
// slice (plan: "Sessions VS Code — PVC persistant et clonage multi-dépôts",
// REVISED contract — sections 1-3 and 5).
//
// Contract pinned here, through PUBLIC domain behaviour plus direct SQL for
// at-rest state (house pattern):
//   - models.AgentSession / runner.SessionRequest carry the new contract
//     fields (persistent_storage, storage_size; UserID, ProjectID,
//     PersistentStorage, StorageSize, Repos) — inspected reflectively so the
//     suite compiles against the CURRENT code and fails at runtime until the
//     contract lands;
//   - the instance session-storage admin setting is the plan's exact shape
//     {enabled,min_storage_size,max_storage_size}. The settings GO method
//     signatures are still in flux, so fixtures seed the instance_setting
//     JSON row DIRECTLY through the pool (ssEnablePersistence /
//     ssDisablePersistence) instead of calling them — the persisted shape is
//     the contract, not the method signature;
//   - a persistent start is refused 409 BEFORE the runner while persistence
//     is disabled (a missing settings row is the initial enabled=false, and
//     an explicit disabled row stores null bounds), for a new PVC and for a
//     reattach of a retained claim — while stop/delete stay authorised;
//   - a NEW PVC with omitted storage_size uses the admin min_storage_size;
//     an explicit size must lie inside [min_storage_size,max_storage_size]
//     (bounds inclusive); an out-of-range size is 409 before the runner,
//     carrying the admin bounds;
//   - a reattach NEVER shrinks: a request below the retained size is a 409
//     carrying the retained size, the retained size record is never
//     modified, and an equal size is reuse (success), not shrink;
//   - StartAgentSession of a persistent session acquires the
//     session_storage_lease for the (user, project) pair BEFORE the runner
//     is called, hands the runner the storage fields, and records the
//     effective size on the session row;
//   - the lease is a real mutex: a second start for the same pair (also
//     under concurrency) is a 409;
//   - stop releases the lease only after the pod teardown succeeds — a
//     failing teardown keeps the lease (retryable), and stop/delete key off
//     the LEASE coordinates when the session row has none (crash window);
//   - an expired lease whose pod is gone can be taken over: the new session
//     starts and the obsolete one is marked error (quota freed);
//   - a project with repo links fails closed before the pod when the HTTPS
//     host allowlist is empty — the personal PAT is the only clone
//     credential and workspace/project credentials never substitute;
//   - the GitLab provider vocabulary is accepted (domain + DB lockstep);
//   - the provider model catalog write path is preserved untouched.
//
// OPT-IN: skips unless PACWAI_TEST_DB_URL is set to the disposable database,
// e.g.
//
//	PACWAI_TEST_DB_URL='postgres://pacwai:pacwai@127.0.0.1:55432/pacwai_m3_test?sslmode=disable' \
//	    go test ./internal/domain/ -run 'TestAgentSessionModelStorage|TestSessionRequestStorage|TestStartPersistent|TestPersistent|TestStop|TestDelete|TestExpiredLease|TestStartWithRepoLinks|TestGitLabRepoProvider|TestProviderModelCatalogWritePathPreserved' -p=1 -v
//
// Fixtures come from providers_pg_test.go (newProviderPGService): every test
// runs inside its own freshly migrated, uniquely named schema dropped on
// cleanup; the application database is never touched.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
	"github.com/Qatr-io/pacwai/internal/runner"
)

// ---------- helpers ----------

// ssRequireTestDatabase rejects any database other than the disposable
// migration-test database named by the plan (same guard as the migrate/api
// suites).
func ssRequireTestDatabase(t *testing.T) {
	t.Helper()
	dsn := os.Getenv("PACWAI_TEST_DB_URL")
	if dsn == "" {
		t.Skip("PACWAI_TEST_DB_URL not set; skipping Postgres-backed session-storage tests")
	}
	u, err := url.Parse(dsn)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		t.Fatal("PACWAI_TEST_DB_URL must be a postgres:// or postgresql:// URL")
	}
	if database := strings.TrimPrefix(u.Path, "/"); database != "pacwai_m3_test" {
		t.Fatalf("refusing to run tests against database %q; PACWAI_TEST_DB_URL must target pacwai_m3_test", database)
	}
	if host := u.Hostname(); host != "127.0.0.1" && host != "::1" && host != "localhost" {
		t.Fatalf("refusing to run tests against remote host %q", host)
	}
}

// ssService builds the isolated migrated fixture and guards the DSN.
func ssService(t *testing.T) (*Service, *pgxpool.Pool) {
	t.Helper()
	ssRequireTestDatabase(t)
	return newProviderPGService(t)
}

// ssSeedDefaultProvider seeds the local default-provider fixture required by a
// successful StartAgentSession. It is deliberately per-test: the shared
// newProviderPGService/ssService fixtures stay provider-neutral so negative
// default-provider tests remain meaningful.
func ssSeedDefaultProvider(t *testing.T, svc *Service) *models.ModelProvider {
	t.Helper()
	p := pgCreateProvider(t, svc, pgTestUserAlice, models.ProviderScope{}, CreateModelProviderInput{
		Name: "Session Storage Default", Slug: "session-storage-default", BaseURL: "https://session-storage-default.example.com/v1",
		ProviderType: models.ProviderTypeOpenAICompatible, APIKey: "session-storage-default-key", IsDefault: true,
	})
	psxSetCatalog(t, svc, p.ID, "session-storage-default-model")
	return p
}

// ssRecorder is a recording fake session runner: it captures every
// SessionRequest and StopSession call so tests can pin the domain→runner
// wire contract without a cluster. If the SessionRunner interface grows a
// pod-existence/termination seam for the lease lifecycle, this fake must
// implement it too — the default behaviour the tests assume is "pod gone".
type ssRecorder struct {
	mu       sync.Mutex
	starts   []runner.SessionRequest
	stops    [][2]string
	stopErr  error
	startErr error
}

var _ runner.SessionRunner = (*ssRecorder)(nil)

func (r *ssRecorder) StartSession(_ context.Context, req runner.SessionRequest) (string, string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.starts = append(r.starts, req)
	if r.startErr != nil {
		return "", "", r.startErr
	}
	return "ss-ns", "ss-pod-" + req.SessionID, nil
}

func (r *ssRecorder) StopSession(_ context.Context, ns, pod string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopErr != nil {
		return r.stopErr
	}
	r.stops = append(r.stops, [2]string{ns, pod})
	return nil
}

func (r *ssRecorder) SessionTarget(_ context.Context, _, _ string) (runner.SessionTarget, error) {
	return runner.SessionTarget{}, runner.ErrSessionTargetNotReady
}

func (r *ssRecorder) startCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.starts)
}

func (r *ssRecorder) lastRequest(t *testing.T) runner.SessionRequest {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.starts) == 0 {
		t.Fatal("session runner received no StartSession call")
	}
	return r.starts[len(r.starts)-1]
}

func (r *ssRecorder) stopCalls() [][2]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([][2]string(nil), r.stops...)
}

func ssWire(t *testing.T, svc *Service) *ssRecorder {
	t.Helper()
	rec := &ssRecorder{}
	svc.SetSessionRunner(rec)
	return rec
}

// ssSeedSession inserts an agent_session row directly (house pattern: the
// domain is bypassed on purpose so a test can stage rows the current public
// API cannot produce yet — e.g. a persistent session before the creation
// fields exist).
func ssSeedSession(t *testing.T, pool *pgxpool.Pool, id, userID, projectID string, persistent bool, size *string) {
	t.Helper()
	var err error
	if persistent {
		_, err = pool.Exec(context.Background(), `
			INSERT INTO agent_session (id, user_id, project_id, title, status, persistent_storage, storage_size)
			VALUES ($1,$2,$3,'seeded','created',$4,$5)`, id, userID, projectID, persistent, size)
	} else {
		_, err = pool.Exec(context.Background(), `
			INSERT INTO agent_session (id, user_id, project_id, title, status)
			VALUES ($1,$2,$3,'seeded','created')`, id, userID, projectID)
	}
	if err != nil {
		t.Fatalf("seed agent_session %s (persistent=%t size=%v): %v — does agent_session carry persistent_storage/storage_size?", id, persistent, size, err)
	}
}

func ssSize(s string) *string { return &s }

// ssPutInstanceSetting upserts one raw jsonb instance_setting row. The
// settings GO method signatures are deliberately NOT used here: they are
// still in flux under the revised contract, while the PERSISTED shape is
// pinned by the plan — {enabled,min_storage_size,max_storage_size} for the
// "session_storage" key (migration 0017). Seeding the row directly keeps the
// fixtures independent of whichever method surface the implementation lands.
func ssPutInstanceSetting(t *testing.T, pool *pgxpool.Pool, key, valueJSON string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `
		INSERT INTO instance_setting (key, value) VALUES ($1, $2::jsonb)
		ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value, updated_at = now()`,
		key, valueJSON); err != nil {
		t.Fatalf("seed instance_setting %s = %s: %v — does the instance_setting table exist?", key, valueJSON, err)
	}
}

// ssEnablePersistence seeds the session_storage setting with persistence
// enabled and an explicit admin range (plan §1: enabled=true requires both
// positive bounds). Quantities are seeded verbatim — callers pass
// already-canonical Kubernetes quantities.
func ssEnablePersistence(t *testing.T, pool *pgxpool.Pool, minSize, maxSize string) {
	t.Helper()
	ssPutInstanceSetting(t, pool, "session_storage",
		fmt.Sprintf(`{"enabled":true,"min_storage_size":%q,"max_storage_size":%q}`, minSize, maxSize))
}

// ssDisablePersistence seeds the explicit disabled shape the plan stores on
// deactivation: {enabled:false,min_storage_size:null,max_storage_size:null}.
// A MISSING row means the same initial disabled state (enabled=false, null
// bounds); this helper pins the stored-after-deactivation shape.
func ssDisablePersistence(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ssPutInstanceSetting(t, pool, "session_storage", `{"enabled":false,"min_storage_size":null,"max_storage_size":null}`)
}

// ssSeedStoppedPersistentSession stages a session that ran persistently and
// stopped: the row keeps the retained claim's effective size (the record a
// reattach compares against — "après un start réussi, storage_size contient
// la taille effective du PVC") and sits at 'stopped', the state a reattach
// starts from. Staged by SQL on purpose so settings-gating tests do not
// depend on the (still unimplemented) start/stop lifecycle to stage their
// fixture.
func ssSeedStoppedPersistentSession(t *testing.T, pool *pgxpool.Pool, id, userID, projectID, size string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `
		INSERT INTO agent_session (id, user_id, project_id, title, status, persistent_storage, storage_size)
		VALUES ($1,$2,$3,'seeded','stopped',$4,$5)`, id, userID, projectID, true, size); err != nil {
		t.Fatalf("seed stopped persistent session %s (size=%s): %v", id, size, err)
	}
}

func ssStatus(t *testing.T, pool *pgxpool.Pool, sessionID string) string {
	t.Helper()
	var status string
	if err := pool.QueryRow(context.Background(),
		`SELECT status FROM agent_session WHERE id=$1`, sessionID).Scan(&status); err != nil {
		t.Fatalf("read session %s status: %v", sessionID, err)
	}
	return status
}

func ssStorageSizeAtRest(t *testing.T, pool *pgxpool.Pool, sessionID string) *string {
	t.Helper()
	var size *string
	if err := pool.QueryRow(context.Background(),
		`SELECT storage_size FROM agent_session WHERE id=$1`, sessionID).Scan(&size); err != nil {
		t.Fatalf("read session %s storage_size: %v", sessionID, err)
	}
	return size
}

// ssLeaseRow is one session_storage_lease row.
type ssLeaseRow struct {
	SessionID string
	Namespace string
	Pod       string
	ExpiresAt time.Time
	UpdatedAt time.Time
}

// ssLeaseRows reads the pair's lease rows; a missing table fails the test
// with a contract-oriented message.
func ssLeaseRows(t *testing.T, pool *pgxpool.Pool, userID, projectID string) []ssLeaseRow {
	t.Helper()
	rows, err := pool.Query(context.Background(), `
		SELECT session_id, namespace, pod, expires_at, updated_at
		FROM session_storage_lease WHERE user_id=$1 AND project_id=$2`, userID, projectID)
	if err != nil {
		t.Fatalf("query session_storage_lease for (%s,%s): %v — does the lease table exist?", userID, projectID, err)
	}
	defer rows.Close()
	out := []ssLeaseRow{}
	for rows.Next() {
		var r ssLeaseRow
		if err := rows.Scan(&r.SessionID, &r.Namespace, &r.Pod, &r.ExpiresAt, &r.UpdatedAt); err != nil {
			t.Fatalf("scan lease row: %v", err)
		}
		out = append(out, r)
	}
	return out
}

// ssReflection helpers for the new contract fields.

func ssFieldByName(v reflect.Value, name string) (reflect.Value, bool) {
	for v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return reflect.Value{}, false
		}
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct {
		return reflect.Value{}, false
	}
	f := v.FieldByName(name)
	return f, f.IsValid()
}

func ssRequireStringField(t *testing.T, v any, name string) string {
	t.Helper()
	f, ok := ssFieldByName(reflect.ValueOf(v), name)
	if !ok {
		t.Fatalf("%T has no field %q (session-storage contract not implemented)", v, name)
		return ""
	}
	if f.Kind() != reflect.String {
		t.Fatalf("%T field %q kind = %s, want string", v, name, f.Kind())
	}
	return f.String()
}

func ssRequireBoolField(t *testing.T, v any, name string) bool {
	t.Helper()
	f, ok := ssFieldByName(reflect.ValueOf(v), name)
	if !ok {
		t.Fatalf("%T has no field %q (session-storage contract not implemented)", v, name)
		return false
	}
	if f.Kind() != reflect.Bool {
		t.Fatalf("%T field %q kind = %s, want bool", v, name, f.Kind())
	}
	return f.Bool()
}

// ---------- model / runner contract fields ----------

// TestAgentSessionModelStorageFieldsContract pins the session API/model
// contract: persistent_storage is a bool serialized as "persistent_storage",
// storage_size is a nullable string serialized as "storage_size" (null until
// a persistent start records the effective size).
func TestAgentSessionModelStorageFieldsContract(t *testing.T) {
	rt := reflect.TypeOf(models.AgentSession{})

	f, ok := rt.FieldByName("PersistentStorage")
	if !ok {
		t.Fatalf("models.AgentSession has no PersistentStorage field (session-storage contract not implemented)")
	}
	if f.Type.Kind() != reflect.Bool {
		t.Errorf("models.AgentSession.PersistentStorage kind = %s, want bool", f.Type.Kind())
	}
	if tag := strings.Split(f.Tag.Get("json"), ",")[0]; tag != "persistent_storage" {
		t.Errorf("models.AgentSession.PersistentStorage json tag = %q, want %q", tag, "persistent_storage")
	}

	f, ok = rt.FieldByName("StorageSize")
	if !ok {
		t.Fatalf("models.AgentSession has no StorageSize field (session-storage contract not implemented)")
	}
	if f.Type.Kind() != reflect.Pointer || f.Type.Elem().Kind() != reflect.String {
		t.Errorf("models.AgentSession.StorageSize type = %s, want *string (nullable)", f.Type)
	}
	if tag := strings.Split(f.Tag.Get("json"), ",")[0]; tag != "storage_size" {
		t.Errorf("models.AgentSession.StorageSize json tag = %q, want %q", tag, "storage_size")
	}

	// The serialized session always carries both keys: false / null for a
	// never-started ephemeral session.
	raw, err := json.Marshal(models.AgentSession{})
	if err != nil {
		t.Fatalf("marshal AgentSession: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal AgentSession JSON: %v", err)
	}
	if v, ok := doc["persistent_storage"]; !ok || v != false {
		t.Errorf("serialized session persistent_storage = %v (present=%t), want false", v, ok)
	}
	if v, ok := doc["storage_size"]; !ok || v != nil {
		t.Errorf("serialized session storage_size = %v (present=%t), want null", v, ok)
	}
}

// TestSessionRequestStorageAndReposFieldsContract pins the runner wire
// contract from the plan: SessionRequest adds UserID, ProjectID,
// PersistentStorage, StorageSize and Repos []SessionRepo (metadata only —
// never tokens).
func TestSessionRequestStorageAndReposFieldsContract(t *testing.T) {
	rt := reflect.TypeOf(runner.SessionRequest{})

	stringFields := []string{"UserID", "ProjectID"}
	for _, name := range stringFields {
		f, ok := rt.FieldByName(name)
		if !ok {
			t.Errorf("runner.SessionRequest has no field %q (session-storage contract not implemented)", name)
			continue
		}
		if f.Type.Kind() != reflect.String {
			t.Errorf("runner.SessionRequest.%s kind = %s, want string", name, f.Type.Kind())
		}
	}

	if f, ok := rt.FieldByName("PersistentStorage"); !ok {
		t.Errorf("runner.SessionRequest has no field %q (session-storage contract not implemented)", "PersistentStorage")
	} else if f.Type.Kind() != reflect.Bool {
		t.Errorf("runner.SessionRequest.PersistentStorage kind = %s, want bool", f.Type.Kind())
	}

	if f, ok := rt.FieldByName("StorageSize"); !ok {
		t.Errorf("runner.SessionRequest has no field %q (session-storage contract not implemented)", "StorageSize")
	} else if f.Type.Kind() != reflect.String &&
		!(f.Type.Kind() == reflect.Pointer && f.Type.Elem().Kind() == reflect.String) {
		t.Errorf("runner.SessionRequest.StorageSize type = %s, want string (or *string)", f.Type)
	}

	f, ok := rt.FieldByName("Repos")
	if !ok {
		t.Fatalf("runner.SessionRequest has no field %q (multi-repo contract not implemented)", "Repos")
	}
	if f.Type.Kind() != reflect.Slice {
		t.Fatalf("runner.SessionRequest.Repos kind = %s, want slice", f.Type.Kind())
	}
	// SessionRepo element contract: ID, Provider, BaseURL, Owner, Name and
	// the normalized relative Path — metadata only, no token field.
	elem := f.Type.Elem()
	if elem.Kind() == reflect.Pointer {
		elem = elem.Elem()
	}
	if elem.Kind() != reflect.Struct {
		t.Fatalf("runner.SessionRequest.Repos element kind = %s, want struct SessionRepo", f.Type.Elem().Kind())
	}
	for _, name := range []string{"ID", "Provider", "BaseURL", "Owner", "Name", "Path"} {
		ef, ok := elem.FieldByName(name)
		if !ok {
			t.Errorf("SessionRepo has no field %q (plan-pinned metadata)", name)
			continue
		}
		if ef.Type.Kind() != reflect.String {
			t.Errorf("SessionRepo.%s kind = %s, want string", name, ef.Type.Kind())
		}
	}
	for _, forbidden := range []string{"Token", "TokenEncrypted", "Secret", "PAT"} {
		if _, ok := elem.FieldByName(forbidden); ok {
			t.Errorf("SessionRepo must not carry credential field %q — the clone credential is the personal PAT on SessionRequest.GitToken only", forbidden)
		}
	}
}

// ---------- persistent start / lease lifecycle ----------

// TestStartPersistentSessionCarriesStorageContract pins the happy path:
// starting a persistent session hands the runner the storage fields and the
// owning (user, project) pair, acquires the lease with the returned pod
// coordinates and a future expiry, and records the effective size on the
// session row.
func TestStartPersistentSessionCarriesStorageContract(t *testing.T) {
	svc, pool := ssService(t)
	ssSeedDefaultProvider(t, svc)
	rec := ssWire(t, svc)
	ctx := context.Background()

	// Persistence enabled with an admin range that contains the requested 5Gi.
	ssEnablePersistence(t, pool, "1Gi", "50Gi")

	ssSeedSession(t, pool, "ses-persistent-1", pgTestUserAlice, pgTestPrjOne, true, ssSize("5Gi"))
	sess, err := svc.StartAgentSession(ctx, pgTestUserAlice, pgTestPrjOne, "ses-persistent-1")
	if err != nil {
		t.Fatalf("StartAgentSession(persistent): %v", err)
	}
	if sess == nil || sess.ID != "ses-persistent-1" {
		t.Fatalf("StartAgentSession returned %v, want session ses-persistent-1", sess)
	}

	req := rec.lastRequest(t)
	if got := ssRequireStringField(t, req, "UserID"); got != pgTestUserAlice {
		t.Errorf("SessionRequest.UserID = %q, want %q", got, pgTestUserAlice)
	}
	if got := ssRequireStringField(t, req, "ProjectID"); got != pgTestPrjOne {
		t.Errorf("SessionRequest.ProjectID = %q, want %q", got, pgTestPrjOne)
	}
	if got := ssRequireBoolField(t, req, "PersistentStorage"); !got {
		t.Errorf("SessionRequest.PersistentStorage = false, want true")
	}
	if got := ssRequireStringField(t, req, "StorageSize"); got != "5Gi" {
		t.Errorf("SessionRequest.StorageSize = %q, want %q", got, "5Gi")
	}

	// The session row carries the storage fields after a successful start.
	if got := ssStatus(t, pool, "ses-persistent-1"); got != models.SessionRunning {
		t.Errorf("session status = %q, want %q", got, models.SessionRunning)
	}
	if size := ssStorageSizeAtRest(t, pool, "ses-persistent-1"); size == nil || *size != "5Gi" {
		t.Errorf("agent_session.storage_size at rest = %v, want %q (effective PVC size)", size, "5Gi")
	}

	// The lease is acquired for the pair, with the runner's pod coordinates
	// and an expiry in the future.
	leases := ssLeaseRows(t, pool, pgTestUserAlice, pgTestPrjOne)
	if len(leases) != 1 {
		t.Fatalf("lease rows for (%s,%s) = %d, want 1", pgTestUserAlice, pgTestPrjOne, len(leases))
	}
	lease := leases[0]
	if lease.SessionID != "ses-persistent-1" {
		t.Errorf("lease session_id = %q, want %q", lease.SessionID, "ses-persistent-1")
	}
	if lease.Namespace == "" || lease.Pod == "" {
		t.Errorf("lease pod coordinates empty (namespace=%q pod=%q); a crash between acquisition and pod creation must stay recoverable from the lease", lease.Namespace, lease.Pod)
	}
	if !lease.ExpiresAt.After(time.Now()) {
		t.Errorf("lease expires_at = %v, want a future instant", lease.ExpiresAt)
	}
}

// TestPersistentLeaseSequentialAndConcurrent pins the lease as a real mutex:
// a second start for the same (user, project) pair is refused with 409 while
// the first lease is held — sequentially AND under concurrent acquisition
// (the plan requires atomic acquisition, not a count-then-start race).
func TestPersistentLeaseSequentialAndConcurrent(t *testing.T) {
	svc, pool := ssService(t)
	ssSeedDefaultProvider(t, svc)
	ssWire(t, svc)
	ctx := context.Background()

	// Persistence enabled for both pairs' 5Gi requests.
	ssEnablePersistence(t, pool, "1Gi", "50Gi")

	// Sequential: A holds the pair's lease; B is refused.
	ssSeedSession(t, pool, "ses-seq-a", pgTestUserAlice, pgTestPrjOne, true, ssSize("5Gi"))
	ssSeedSession(t, pool, "ses-seq-b", pgTestUserAlice, pgTestPrjOne, true, ssSize("5Gi"))
	if _, err := svc.StartAgentSession(ctx, pgTestUserAlice, pgTestPrjOne, "ses-seq-a"); err != nil {
		t.Fatalf("StartAgentSession(A): %v", err)
	}
	_, err := svc.StartAgentSession(ctx, pgTestUserAlice, pgTestPrjOne, "ses-seq-b")
	pgRequireErrKind(t, err, org.ErrConflict, "second persistent start for a held pair")

	// The lease still names A.
	leases := ssLeaseRows(t, pool, pgTestUserAlice, pgTestPrjOne)
	if len(leases) != 1 || leases[0].SessionID != "ses-seq-a" {
		t.Fatalf("lease rows = %+v, want exactly one row for ses-seq-a", leases)
	}

	// Stopping A releases the lease; B can then take over.
	if _, err := svc.StopAgentSession(ctx, pgTestUserAlice, pgTestPrjOne, "ses-seq-a"); err != nil {
		t.Fatalf("StopAgentSession(A): %v", err)
	}
	if _, err := svc.StartAgentSession(ctx, pgTestUserAlice, pgTestPrjOne, "ses-seq-b"); err != nil {
		t.Fatalf("StartAgentSession(B) after A stopped: %v", err)
	}

	// Concurrent acquisition on a fresh pair (prj-two keeps A's lease out of
	// the picture): exactly one of C/D wins, the loser gets 409.
	ssSeedSession(t, pool, "ses-con-c", pgTestUserAlice, pgTestPrjTwo, true, ssSize("5Gi"))
	ssSeedSession(t, pool, "ses-con-d", pgTestUserAlice, pgTestPrjTwo, true, ssSize("5Gi"))
	results := make(chan error, 2)
	var wg sync.WaitGroup
	for _, id := range []string{"ses-con-c", "ses-con-d"} {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			_, err := svc.StartAgentSession(ctx, pgTestUserAlice, pgTestPrjTwo, id)
			results <- err
		}(id)
	}
	wg.Wait()
	close(results)

	successes := 0
	for err := range results {
		if err == nil {
			successes++
			continue
		}
		pgRequireErrKind(t, err, org.ErrConflict, "concurrent persistent start loser")
	}
	if successes != 1 {
		t.Fatalf("concurrent persistent starts: %d successes, want exactly 1 (the lease must be acquired atomically)", successes)
	}
	leases = ssLeaseRows(t, pool, pgTestUserAlice, pgTestPrjTwo)
	if len(leases) != 1 {
		t.Errorf("lease rows for prj-two after concurrent starts = %d, want 1", len(leases))
	}
}

func TestPersistentStartReleaseSurvivesClientCancellation(t *testing.T) {
	svc, pool := ssService(t)
	ssSeedDefaultProvider(t, svc)
	ssEnablePersistence(t, pool, "1Gi", "50Gi")
	const sessionID = "ses-canceled-release"
	ssSeedSession(t, pool, sessionID, pgTestUserAlice, pgTestPrjOne, true, ssSize("5Gi"))

	ctx, cancel := context.WithCancel(context.Background())
	rec := &ssHookRecorder{}
	rec.onStart = func(runner.SessionRequest) {
		cancel()
		rec.startErr = errors.New("injected runner failure after client cancellation")
	}
	svc.SetSessionRunner(rec)

	session, err := svc.StartAgentSession(ctx, pgTestUserAlice, pgTestPrjOne, sessionID)
	if session != nil {
		t.Errorf("StartAgentSession returned session %+v, want nil", session)
	}
	if err == nil {
		t.Fatal("StartAgentSession succeeded, want injected runner failure")
	}
	if n := rec.startCount(); n != 1 {
		t.Fatalf("runner StartSession calls = %d, want 1; the cancellation path was not exercised", n)
	}
	if n := sptLeaseCount(t, pool, pgTestUserAlice, pgTestPrjOne); n != 0 {
		t.Errorf("lease rows after canceled start = %d, want 0 (release must use a detached context)", n)
	}
}

// TestStopPersistentSessionReleasesLease pins the release rule: stop deletes
// the pod, confirms it gone, moves the row to stopped and releases the
// lease.
func TestStopPersistentSessionReleasesLease(t *testing.T) {
	svc, pool := ssService(t)
	ssSeedDefaultProvider(t, svc)
	rec := ssWire(t, svc)
	ctx := context.Background()

	ssEnablePersistence(t, pool, "1Gi", "50Gi")
	ssSeedSession(t, pool, "ses-stop-1", pgTestUserAlice, pgTestPrjOne, true, ssSize("5Gi"))
	if _, err := svc.StartAgentSession(ctx, pgTestUserAlice, pgTestPrjOne, "ses-stop-1"); err != nil {
		t.Fatalf("StartAgentSession: %v", err)
	}
	if leases := ssLeaseRows(t, pool, pgTestUserAlice, pgTestPrjOne); len(leases) != 1 {
		t.Fatalf("lease rows after start = %d, want 1", len(leases))
	}

	if _, err := svc.StopAgentSession(ctx, pgTestUserAlice, pgTestPrjOne, "ses-stop-1"); err != nil {
		t.Fatalf("StopAgentSession: %v", err)
	}
	if got := ssStatus(t, pool, "ses-stop-1"); got != models.SessionStopped {
		t.Errorf("session status after stop = %q, want %q", got, models.SessionStopped)
	}
	if stops := rec.stopCalls(); len(stops) != 1 {
		t.Errorf("runner StopSession calls = %d, want 1", len(stops))
	}
	if leases := ssLeaseRows(t, pool, pgTestUserAlice, pgTestPrjOne); len(leases) != 0 {
		t.Errorf("lease rows after stop = %d, want 0 (released after pod confirmation): %+v", len(leases), leases)
	}
}

// TestStopFailureRetainsLease pins the safety rule: when the pod teardown
// fails (e.g. a Terminating pod holding the RWO volume), stop returns an
// error, the session stays running, and the lease is NOT released — a retry
// can finish the job and no other session may take the pair.
func TestStopFailureRetainsLease(t *testing.T) {
	svc, pool := ssService(t)
	ssSeedDefaultProvider(t, svc)
	rec := ssWire(t, svc)
	ctx := context.Background()

	ssEnablePersistence(t, pool, "1Gi", "50Gi")
	ssSeedSession(t, pool, "ses-stuck", pgTestUserAlice, pgTestPrjOne, true, ssSize("5Gi"))
	if _, err := svc.StartAgentSession(ctx, pgTestUserAlice, pgTestPrjOne, "ses-stuck"); err != nil {
		t.Fatalf("StartAgentSession: %v", err)
	}

	// The pod will not go away: stop must fail, not release.
	rec.mu.Lock()
	rec.stopErr = errors.New("pod stuck terminating")
	rec.mu.Unlock()

	if _, err := svc.StopAgentSession(ctx, pgTestUserAlice, pgTestPrjOne, "ses-stuck"); err == nil {
		t.Fatal("StopAgentSession with a failing pod teardown returned nil, want an error (lease must not be released early)")
	}
	if got := ssStatus(t, pool, "ses-stuck"); got != models.SessionRunning {
		t.Errorf("session status after failed stop = %q, want %q (retryable)", got, models.SessionRunning)
	}
	leases := ssLeaseRows(t, pool, pgTestUserAlice, pgTestPrjOne)
	if len(leases) != 1 || leases[0].SessionID != "ses-stuck" {
		t.Fatalf("lease rows after failed stop = %+v, want the lease retained for ses-stuck", leases)
	}

	// Another persistent session for the same pair is still refused.
	ssSeedSession(t, pool, "ses-stuck-b", pgTestUserAlice, pgTestPrjOne, true, ssSize("5Gi"))
	_, err := svc.StartAgentSession(ctx, pgTestUserAlice, pgTestPrjOne, "ses-stuck-b")
	pgRequireErrKind(t, err, org.ErrConflict, "start for a pair whose lease survived a failed stop")

	// Cleanup: with the pod gone, the retry completes.
	rec.mu.Lock()
	rec.stopErr = nil
	rec.mu.Unlock()
	if _, err := svc.StopAgentSession(ctx, pgTestUserAlice, pgTestPrjOne, "ses-stuck"); err != nil {
		t.Fatalf("retry StopAgentSession: %v", err)
	}
}

// TestExpiredLeaseTakeoverMarksOldSessionError pins crash/expiry recovery:
// an expired lease whose pod is gone can be reclaimed — the new session
// starts and the obsolete one is marked error so the quota frees up.
//
// NOTE: this test simulates "old pod absent" (the fake runner never reports
// pod existence). If the implementation adds a runner seam to verify pod
// absence before takeover, the fake must implement it with a default of
// "pod gone"; the negative case (pod still exists → no takeover) then
// belongs in the runner-level suite.
func TestExpiredLeaseTakeoverMarksOldSessionError(t *testing.T) {
	svc, pool := ssService(t)
	ssSeedDefaultProvider(t, svc)
	rec := ssWire(t, svc)
	ctx := context.Background()

	ssEnablePersistence(t, pool, "1Gi", "50Gi")
	// Crash residue (plan §2): the old session HELD a lease — pod coordinates
	// stamped — but its row never reached running: the process died between
	// lease acquisition and the row update. The lease has since expired. The
	// old row is staged NON-RUNNING on purpose: an expired lease whose owner
	// is still running refuses takeover outright (see the sibling refusal
	// test); only crash residue may be reclaimed, under the confirmed-stop
	// rules.
	ssSeedSession(t, pool, "ses-old", pgTestUserAlice, pgTestPrjOne, true, ssSize("5Gi"))
	if _, err := pool.Exec(ctx, `
		INSERT INTO session_storage_lease (user_id, project_id, session_id, namespace, pod, expires_at)
		VALUES ($1,$2,$3,'ss-old-ns','ss-old-pod', now() - interval '1 hour')`,
		pgTestUserAlice, pgTestPrjOne, "ses-old"); err != nil {
		t.Fatalf("insert crashed-residue lease for ses-old: %v", err)
	}

	// The next start reclaims the pair: the residue's pod is stopped first
	// (confirmed-absence rule) and the obsolete row is reaped to error.
	ssSeedSession(t, pool, "ses-new", pgTestUserAlice, pgTestPrjOne, true, ssSize("5Gi"))
	if _, err := svc.StartAgentSession(ctx, pgTestUserAlice, pgTestPrjOne, "ses-new"); err != nil {
		t.Fatalf("StartAgentSession(new) after lease expiry: %v", err)
	}
	if got := ssStatus(t, pool, "ses-old"); got != models.SessionError {
		t.Errorf("obsolete crashed-residue status = %q, want %q (reaped by the takeover)", got, models.SessionError)
	}
	if got := ssStatus(t, pool, "ses-new"); got != models.SessionRunning {
		t.Errorf("new session status = %q, want %q", got, models.SessionRunning)
	}
	if !sptStopContains(rec.stopCalls(), "ss-old-ns", "ss-old-pod") {
		t.Errorf("runner StopSession calls = %v, want the residue's coordinates ss-old-ns/ss-old-pod stopped before the takeover", rec.stopCalls())
	}
	leases := ssLeaseRows(t, pool, pgTestUserAlice, pgTestPrjOne)
	if len(leases) != 1 || leases[0].SessionID != "ses-new" {
		t.Errorf("lease rows after takeover = %+v, want exactly one row for ses-new", leases)
	}
}

// TestExpiredLeaseOnRunningSessionRefusesTakeover pins the TTL fail-closed
// rule: an expired lease whose session row is STILL RUNNING must never be
// taken over — the runner must not be asked to stop a live session's pod,
// and the lease must not change hands. Recovery of such a pair waits for the
// session to leave the running state (a proper stop releases the lease).
func TestExpiredLeaseOnRunningSessionRefusesTakeover(t *testing.T) {
	svc, pool := ssService(t)
	ssSeedDefaultProvider(t, svc)
	rec := ssWire(t, svc)
	ctx := context.Background()

	ssEnablePersistence(t, pool, "1Gi", "50Gi")
	ssSeedSession(t, pool, "ses-live", pgTestUserAlice, pgTestPrjOne, true, ssSize("5Gi"))
	if _, err := svc.StartAgentSession(ctx, pgTestUserAlice, pgTestPrjOne, "ses-live"); err != nil {
		t.Fatalf("StartAgentSession(live): %v", err)
	}

	// The lease expires (TTL lapse / clock skew) while its session is STILL
	// running: the intruder's takeover must refuse, fail closed.
	if _, err := pool.Exec(ctx, `
		UPDATE session_storage_lease SET expires_at = now() - interval '1 hour'
		WHERE user_id=$1 AND project_id=$2`, pgTestUserAlice, pgTestPrjOne); err != nil {
		t.Fatalf("expire the live session's lease: %v", err)
	}

	ssSeedSession(t, pool, "ses-intruder", pgTestUserAlice, pgTestPrjOne, true, ssSize("5Gi"))
	_, err := svc.StartAgentSession(ctx, pgTestUserAlice, pgTestPrjOne, "ses-intruder")
	pgRequireErrKind(t, err, org.ErrConflict, "expired lease on a running session")

	// No stop of the live pod, no takeover, neither row touched.
	if stops := rec.stopCalls(); len(stops) != 0 {
		t.Errorf("runner StopSession calls = %v, want none (a running session's pod must never be stopped by an expired-lease takeover)", stops)
	}
	leases := ssLeaseRows(t, pool, pgTestUserAlice, pgTestPrjOne)
	if len(leases) != 1 || leases[0].SessionID != "ses-live" {
		t.Errorf("lease rows after refused takeover = %+v, want the row still naming ses-live", leases)
	}
	if got := ssStatus(t, pool, "ses-live"); got != models.SessionRunning {
		t.Errorf("live session status = %q, want %q (the refusal must not touch it)", got, models.SessionRunning)
	}
	if got := ssStatus(t, pool, "ses-intruder"); got != models.SessionCreated {
		t.Errorf("intruder session status = %q, want %q (the refused start must not touch it)", got, models.SessionCreated)
	}
	if n := rec.startCount(); n != 1 {
		t.Errorf("runner StartSession calls = %d, want 1 (only the live session started; the refused intruder never reached the runner)", n)
	}
}

// TestStopUsesLeaseCoordinatesWhenSessionRowHasNone pins the crash-window
// rule: if the session row never recorded pod coordinates (crash between
// lease acquisition and the row update), stop keys off the LEASE row.
func TestStopUsesLeaseCoordinatesWhenSessionRowHasNone(t *testing.T) {
	svc, pool := ssService(t)
	rec := ssWire(t, svc)
	ctx := context.Background()

	// No instance_setting row is seeded on purpose: a missing row is the
	// initial DISABLED state (enabled=false), and "stop/delete restent
	// autorisés" when persistence is disabled (plan §1) — this test pins
	// that by running entirely without persistence enabled.
	ssSeedSession(t, pool, "ses-crash", pgTestUserAlice, pgTestPrjOne, true, ssSize("5Gi"))
	// The lease holds the deterministic coordinates; the session row has
	// none (simulated by not starting — the row stays as seeded).
	if _, err := pool.Exec(ctx, `
		INSERT INTO session_storage_lease (user_id, project_id, session_id, namespace, pod, expires_at)
		VALUES ($1,$2,$3,'ss-lease-ns','ss-lease-pod', now() + interval '5 minutes')`,
		pgTestUserAlice, pgTestPrjOne, "ses-crash"); err != nil {
		t.Fatalf("insert crash-window lease row: %v", err)
	}

	if _, err := svc.StopAgentSession(ctx, pgTestUserAlice, pgTestPrjOne, "ses-crash"); err != nil {
		t.Fatalf("StopAgentSession with lease-only coordinates: %v", err)
	}
	stops := rec.stopCalls()
	found := false
	for _, s := range stops {
		if s[0] == "ss-lease-ns" && s[1] == "ss-lease-pod" {
			found = true
		}
	}
	if !found {
		t.Errorf("runner StopSession calls = %v, want the lease coordinates (ss-lease-ns/ss-lease-pod)", stops)
	}
	if got := ssStatus(t, pool, "ses-crash"); got != models.SessionStopped {
		t.Errorf("session status = %q, want %q", got, models.SessionStopped)
	}
	if leases := ssLeaseRows(t, pool, pgTestUserAlice, pgTestPrjOne); len(leases) != 0 {
		t.Errorf("lease rows after stop = %d, want 0", len(leases))
	}
}

// TestDeleteUsesLeaseCoordinatesWhenSessionRowHasNone is the delete-side
// twin: deleting a persistent session whose row has no coordinates still
// tears the pod down via the lease and releases it.
func TestDeleteUsesLeaseCoordinatesWhenSessionRowHasNone(t *testing.T) {
	svc, pool := ssService(t)
	rec := ssWire(t, svc)
	ctx := context.Background()

	// As in the stop twin: no settings row seeded — delete of a persistent
	// session stays authorised while persistence is disabled (plan §1).
	ssSeedSession(t, pool, "ses-crash-del", pgTestUserAlice, pgTestPrjOne, true, ssSize("5Gi"))
	if _, err := pool.Exec(ctx, `
		INSERT INTO session_storage_lease (user_id, project_id, session_id, namespace, pod, expires_at)
		VALUES ($1,$2,$3,'ss-del-ns','ss-del-pod', now() + interval '5 minutes')`,
		pgTestUserAlice, pgTestPrjOne, "ses-crash-del"); err != nil {
		t.Fatalf("insert crash-window lease row: %v", err)
	}

	if err := svc.DeleteAgentSession(ctx, pgTestUserAlice, pgTestPrjOne, "ses-crash-del"); err != nil {
		t.Fatalf("DeleteAgentSession with lease-only coordinates: %v", err)
	}
	stops := rec.stopCalls()
	found := false
	for _, s := range stops {
		if s[0] == "ss-del-ns" && s[1] == "ss-del-pod" {
			found = true
		}
	}
	if !found {
		t.Errorf("runner StopSession calls = %v, want the lease coordinates (ss-del-ns/ss-del-pod)", stops)
	}
	var rowCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM agent_session WHERE id=$1`, "ses-crash-del").Scan(&rowCount); err != nil {
		t.Fatalf("check session row deletion: %v", err)
	}
	if rowCount != 0 {
		t.Error("session row still present after DeleteAgentSession, want deleted")
	}
	if leases := ssLeaseRows(t, pool, pgTestUserAlice, pgTestPrjOne); len(leases) != 0 {
		t.Errorf("lease rows after delete = %d, want 0", len(leases))
	}
}

// ---------- admin settings gating: disabled / admin range / no shrink ----------

// TestPersistentStartRefusedWhenPersistenceDisabled pins the admin gate
// (plan §1): while persistence is disabled, EVERY start with
// persistent_storage=true is a 409/domain conflict BEFORE the runner — for a
// new PVC and for a reattach of a retained claim — with no pod, no PVC
// read/write and no leaked pair lease. A missing instance_setting row is the
// initial enabled=false state; the explicit disabled row
// {enabled:false,min_storage_size:null,max_storage_size:null} is the stored
// shape after a deactivation.
func TestPersistentStartRefusedWhenPersistenceDisabled(t *testing.T) {
	svc, pool := ssService(t)
	ssSeedDefaultProvider(t, svc)
	rec := ssWire(t, svc)
	ctx := context.Background()

	t.Run("new persistent start with no settings row (initial disabled state)", func(t *testing.T) {
		ssSeedSession(t, pool, "ses-dis-new", pgTestUserAlice, pgTestPrjOne, true, ssSize("5Gi"))
		before := rec.startCount()
		_, err := svc.StartAgentSession(ctx, pgTestUserAlice, pgTestPrjOne, "ses-dis-new")
		pgRequireErrKind(t, err, org.ErrConflict, "persistent start (new PVC) with persistence disabled")
		if n := rec.startCount() - before; n != 0 {
			t.Errorf("session runner received %d StartSession call(s) while persistence is disabled, want 0 — the refusal must happen before the runner and before any PVC access", n)
		}
		if got := ssStatus(t, pool, "ses-dis-new"); got == models.SessionRunning {
			t.Errorf("refused session status = %q, want not-running (no pod may exist)", got)
		}
		if leases := ssLeaseRows(t, pool, pgTestUserAlice, pgTestPrjOne); len(leases) != 0 {
			t.Errorf("lease rows after a refused start = %d, want 0 — a refused start must not hold the pair's mutex: %+v", len(leases), leases)
		}
	})

	t.Run("reattach of a retained claim with an explicit disabled row", func(t *testing.T) {
		ssDisablePersistence(t, pool)
		// A session that previously ran persistently and stopped: the row
		// records the retained claim's size — a reattach of it is refused too.
		ssSeedStoppedPersistentSession(t, pool, "ses-dis-reattach", pgTestUserAlice, pgTestPrjTwo, "5Gi")
		before := rec.startCount()
		_, err := svc.StartAgentSession(ctx, pgTestUserAlice, pgTestPrjTwo, "ses-dis-reattach")
		pgRequireErrKind(t, err, org.ErrConflict, "persistent reattach with persistence disabled")
		if n := rec.startCount() - before; n != 0 {
			t.Errorf("session runner received %d StartSession call(s) for a disabled reattach, want 0 — the refusal happens before any PVC read/write and before any pod", n)
		}
		if got := ssStatus(t, pool, "ses-dis-reattach"); got == models.SessionRunning {
			t.Errorf("refused reattach status = %q, want not-running", got)
		}
		if leases := ssLeaseRows(t, pool, pgTestUserAlice, pgTestPrjTwo); len(leases) != 0 {
			t.Errorf("lease rows after a refused reattach = %d, want 0: %+v", len(leases), leases)
		}
	})
}

// TestPersistentStartOmittedSizeUsesAdminMinimum pins the new-PVC default
// (plan §1): "Pour un nouveau PVC, storage_size omis utilise
// min_storage_size de l'admin" — the domain resolves the omitted size to the
// admin minimum (NOT the legacy 10Gi runner default) and records the
// effective size on the session row.
func TestPersistentStartOmittedSizeUsesAdminMinimum(t *testing.T) {
	svc, pool := ssService(t)
	ssSeedDefaultProvider(t, svc)
	rec := ssWire(t, svc)
	ctx := context.Background()

	ssEnablePersistence(t, pool, "2Gi", "50Gi")
	// A persistent session whose creation omitted storage_size (NULL).
	ssSeedSession(t, pool, "ses-min-default", pgTestUserAlice, pgTestPrjOne, true, nil)

	if _, err := svc.StartAgentSession(ctx, pgTestUserAlice, pgTestPrjOne, "ses-min-default"); err != nil {
		t.Fatalf("StartAgentSession(persistent, omitted storage_size) with min=2Gi max=50Gi: %v", err)
	}
	req := rec.lastRequest(t)
	if got := ssRequireStringField(t, req, "StorageSize"); got != "2Gi" {
		t.Errorf("SessionRequest.StorageSize = %q, want %q — an omitted size on a NEW PVC uses the admin min_storage_size, not the legacy 10Gi default", got, "2Gi")
	}
	if size := ssStorageSizeAtRest(t, pool, "ses-min-default"); size == nil || *size != "2Gi" {
		t.Errorf("agent_session.storage_size = %v, want %q (the effective PVC size recorded after the start)", size, "2Gi")
	}
	if got := ssStatus(t, pool, "ses-min-default"); got != models.SessionRunning {
		t.Errorf("session status = %q, want %q", got, models.SessionRunning)
	}
}

// TestPersistentStartEnforcesAdminSizeRange pins the explicit-size gate
// (plan §1): an explicit storage_size must lie inside
// [min_storage_size,max_storage_size] — the bounds are inclusive, and an
// out-of-range size is a 409 carrying the admin bounds BEFORE the runner,
// with no pod and no leaked lease. There is no fixed global threshold: the
// admin interval is the only limit.
func TestPersistentStartEnforcesAdminSizeRange(t *testing.T) {
	svc, pool := ssService(t)
	ssSeedDefaultProvider(t, svc)
	rec := ssWire(t, svc)
	ctx := context.Background()

	ssEnablePersistence(t, pool, "2Gi", "50Gi")

	t.Run("explicit size below the admin minimum is refused", func(t *testing.T) {
		ssSeedSession(t, pool, "ses-range-low", pgTestUserAlice, pgTestPrjOne, true, ssSize("1Gi"))
		before := rec.startCount()
		_, err := svc.StartAgentSession(ctx, pgTestUserAlice, pgTestPrjOne, "ses-range-low")
		pgRequireErrKind(t, err, org.ErrConflict, "persistent start below min_storage_size")
		if n := rec.startCount() - before; n != 0 {
			t.Errorf("session runner received %d StartSession call(s) for an out-of-range size, want 0 — the range check runs before the runner", n)
		}
		if err != nil && !strings.Contains(err.Error(), "2Gi") {
			t.Errorf("refusal %q does not carry the admin bounds (plan §1: the 409 message carries the bounds)", err)
		}
		if got := ssStatus(t, pool, "ses-range-low"); got == models.SessionRunning {
			t.Errorf("refused session status = %q, want not-running", got)
		}
		if leases := ssLeaseRows(t, pool, pgTestUserAlice, pgTestPrjOne); len(leases) != 0 {
			t.Errorf("lease rows after a refused out-of-range start = %d, want 0: %+v", len(leases), leases)
		}
	})

	t.Run("explicit size above the admin maximum is refused", func(t *testing.T) {
		ssSeedSession(t, pool, "ses-range-high", pgTestUserAlice, pgTestPrjOne, true, ssSize("100Gi"))
		before := rec.startCount()
		_, err := svc.StartAgentSession(ctx, pgTestUserAlice, pgTestPrjOne, "ses-range-high")
		pgRequireErrKind(t, err, org.ErrConflict, "persistent start above max_storage_size")
		if n := rec.startCount() - before; n != 0 {
			t.Errorf("session runner received %d StartSession call(s) for an out-of-range size, want 0 — the range check runs before the runner", n)
		}
		if err != nil && !strings.Contains(err.Error(), "50Gi") {
			t.Errorf("refusal %q does not carry the admin bounds (plan §1: the 409 message carries the bounds)", err)
		}
		if got := ssStatus(t, pool, "ses-range-high"); got == models.SessionRunning {
			t.Errorf("refused session status = %q, want not-running", got)
		}
		if leases := ssLeaseRows(t, pool, pgTestUserAlice, pgTestPrjOne); len(leases) != 0 {
			t.Errorf("lease rows after a refused out-of-range start = %d, want 0: %+v", len(leases), leases)
		}
	})

	t.Run("the admin bounds are inclusive", func(t *testing.T) {
		// Lower edge: exactly min_storage_size starts.
		ssSeedSession(t, pool, "ses-range-min-edge", pgTestUserAlice, pgTestPrjOne, true, ssSize("2Gi"))
		if _, err := svc.StartAgentSession(ctx, pgTestUserAlice, pgTestPrjOne, "ses-range-min-edge"); err != nil {
			t.Fatalf("StartAgentSession at exactly min_storage_size (2Gi): %v", err)
		}
		if _, err := svc.StopAgentSession(ctx, pgTestUserAlice, pgTestPrjOne, "ses-range-min-edge"); err != nil {
			t.Fatalf("StopAgentSession(min-edge) to free the pair: %v", err)
		}
		// Upper edge: a growth to exactly max_storage_size starts (bounded by
		// the admin maximum — "une augmentation explicite reste bornée par le
		// maximum admin").
		ssSeedSession(t, pool, "ses-range-max-edge", pgTestUserAlice, pgTestPrjOne, true, ssSize("50Gi"))
		if _, err := svc.StartAgentSession(ctx, pgTestUserAlice, pgTestPrjOne, "ses-range-max-edge"); err != nil {
			t.Fatalf("StartAgentSession at exactly max_storage_size (50Gi, growth within the admin bound): %v", err)
		}
		if got := ssRequireStringField(t, rec.lastRequest(t), "StorageSize"); got != "50Gi" {
			t.Errorf("SessionRequest.StorageSize = %q, want %q (explicit size passed through verbatim)", got, "50Gi")
		}
	})
}

// TestPersistentReattachNeverShrinks pins the shrink rule (plan §1): a
// reattach requesting LESS than the retained claim's size is a 409 carrying
// the retained size, never a shrink — the retained size record is never
// modified and no pod runs. An EQUAL size is reuse (success), not shrink.
//
// The retained claim is staged two ways at once so the test holds whatever
// side owns the comparison: the session record (a stopped persistent session
// whose row keeps the effective 10Gi) for a domain-side pre-check, and the
// fake runner's typed ErrSessionStorageShrink rejection (what the real k8s
// runner returns when spec.resources.requests.storage is larger) for a
// domain that delegates the comparison to the runner. Both must surface as
// a 409 domain conflict.
func TestPersistentReattachNeverShrinks(t *testing.T) {
	svc, pool := ssService(t)
	ssSeedDefaultProvider(t, svc)
	rec := ssWire(t, svc)
	ctx := context.Background()

	ssEnablePersistence(t, pool, "1Gi", "50Gi")

	// The pair's retained claim: a persistent session that ran at 10Gi and
	// stopped — its row records the retained size.
	ssSeedStoppedPersistentSession(t, pool, "ses-shrink-kept", pgTestUserAlice, pgTestPrjOne, "10Gi")
	// The reattach attempt requesting 5Gi — below the retained 10Gi.
	ssSeedSession(t, pool, "ses-shrink-attempt", pgTestUserAlice, pgTestPrjOne, true, ssSize("5Gi"))

	// Cluster-side simulation: the retained claim's
	// spec.resources.requests.storage is 10Gi, so the runner rejects the 5Gi
	// request with the typed shrink error, carrying the retained size.
	rec.mu.Lock()
	rec.startErr = fmt.Errorf("k8s session runner: requested storage size 5Gi is smaller than the retained PVC request 10Gi — shrinking is never performed: %w", runner.ErrSessionStorageShrink)
	rec.mu.Unlock()

	_, err := svc.StartAgentSession(ctx, pgTestUserAlice, pgTestPrjOne, "ses-shrink-attempt")
	pgRequireErrKind(t, err, org.ErrConflict, "persistent reattach shrinking the retained claim (5Gi below 10Gi)")
	if err != nil && !strings.Contains(err.Error(), "10Gi") {
		t.Errorf("shrink refusal %q does not carry the retained size (plan §1: the 409 carries the existing size)", err)
	}
	if got := ssStatus(t, pool, "ses-shrink-attempt"); got == models.SessionRunning {
		t.Errorf("shrink attempt status = %q, want not-running (the refusal precedes any pod)", got)
	}
	if size := ssStorageSizeAtRest(t, pool, "ses-shrink-kept"); size == nil || *size != "10Gi" {
		t.Errorf("retained session storage_size = %v, want %q — a refused shrink never modifies the retained size record", size, "10Gi")
	}
	if leases := ssLeaseRows(t, pool, pgTestUserAlice, pgTestPrjOne); len(leases) != 0 {
		t.Errorf("lease rows after the refused shrink start = %d, want 0 (start failure releases once the pod is confirmed absent): %+v", len(leases), leases)
	}

	// Equal size is reuse, not shrink: the same retained 10Gi answers a 10Gi
	// request with a successful start (no Update, no refusal).
	rec.mu.Lock()
	rec.startErr = nil
	rec.mu.Unlock()
	ssSeedSession(t, pool, "ses-shrink-equal", pgTestUserAlice, pgTestPrjOne, true, ssSize("10Gi"))
	if _, err := svc.StartAgentSession(ctx, pgTestUserAlice, pgTestPrjOne, "ses-shrink-equal"); err != nil {
		t.Fatalf("StartAgentSession at the retained size (10Gi — equal is reuse, not shrink): %v", err)
	}
	if got := ssStatus(t, pool, "ses-shrink-equal"); got != models.SessionRunning {
		t.Errorf("equal-size reattach status = %q, want %q", got, models.SessionRunning)
	}
	if size := ssStorageSizeAtRest(t, pool, "ses-shrink-equal"); size == nil || *size != "10Gi" {
		t.Errorf("equal-size reattach storage_size = %v, want %q (the retained size is reused)", size, "10Gi")
	}
}

// ---------- repo links: fail-closed allowlist, no credential fallback ----------

// TestStartWithRepoLinksFailsClosedWithoutAllowlist pins the security
// decision: a project WITH repo links must fail before the pod while the
// admin allowlist is empty (fail-closed) — even with a personal PAT stored.
// The workspace/project repo credentials must never substitute for the
// personal PAT.
func TestStartWithRepoLinksFailsClosedWithoutAllowlist(t *testing.T) {
	svc, pool := ssService(t)
	ssSeedDefaultProvider(t, svc)
	rec := ssWire(t, svc)
	ctx := context.Background()

	if _, err := svc.CreateUserSecret(ctx, pgTestUserAlice, models.SecretKindGit, "ss-personal-git-sentinel"); err != nil {
		t.Fatalf("CreateUserSecret(personal git): %v", err)
	}
	repo := raCreateRepo(t, svc, pgTestWsAlpha, "acme", "api", "ss-workspace-repo-token", "read")
	raLink(t, svc, pgTestPrjOne, repo.ID)
	raSetOverride(t, svc, pgTestPrjOne, repo.ID, "ss-project-override-token", "read")

	// An ephemeral session (no new columns needed) in the linked project.
	ssSeedSession(t, pool, "ses-ephemeral-linked", pgTestUserAlice, pgTestPrjOne, false, nil)

	_, err := svc.StartAgentSession(ctx, pgTestUserAlice, pgTestPrjOne, "ses-ephemeral-linked")
	if err == nil {
		t.Fatal("StartAgentSession with repo links succeeded with an EMPTY host allowlist, want fail-closed refusal")
	}
	if n := rec.startCount(); n != 0 {
		t.Errorf("session runner received %d StartSession calls without an allowlist, want 0", n)
	}
	if got := ssStatus(t, pool, "ses-ephemeral-linked"); got != models.SessionError {
		t.Errorf("fail-closed session status = %q, want %q", got, models.SessionError)
	}
}

// TestGitLabRepoProviderAcceptedByDomain pins the GitLab vocabulary at the
// domain layer (lockstep with the DB constraint pinned in the migrate
// suite): provider "gitlab" is accepted, links to it are listed with their
// metadata, and GitLab subgroup owners (group/subgroup) survive the round
// trip for normalized clone paths downstream.
func TestGitLabRepoProviderAcceptedByDomain(t *testing.T) {
	svc, _ := ssService(t)
	ctx := context.Background()

	repo, err := svc.CreateRepoWithAccess(ctx, pgTestWsAlpha, "gitlab", "https://gitlab.example.com",
		"group/subgroup", "sub-api", "ss-gitlab-repo-token", "read", pgTestUserAlice)
	if err != nil {
		t.Fatalf("CreateRepoWithAccess(provider=gitlab): %v — the GitLab vocabulary must be accepted in lockstep with the DB constraint", err)
	}
	if repo.Provider != "gitlab" {
		t.Errorf("repo provider = %q, want gitlab", repo.Provider)
	}
	if err := svc.LinkProjectRepo(ctx, pgTestPrjOne, repo.ID); err != nil {
		t.Fatalf("LinkProjectRepo: %v", err)
	}
	links, err := svc.ListProjectRepoLinks(ctx, pgTestPrjOne)
	if err != nil {
		t.Fatalf("ListProjectRepoLinks: %v", err)
	}
	var found *models.ProjectRepoLink
	for i := range links {
		if links[i].RepoID == repo.ID {
			found = &links[i]
		}
	}
	if found == nil {
		t.Fatalf("gitlab repo link not listed; links = %+v", links)
	}
	if found.Provider != "gitlab" || found.Owner != "group/subgroup" || found.Name != "sub-api" ||
		found.BaseURL != "https://gitlab.example.com" {
		t.Errorf("listed gitlab link = %+v, want provider/owner/name/base_url of the created repo", *found)
	}
}

// ---------- preservation: provider model catalog ----------

// TestProviderModelCatalogWritePathPreserved is a non-regression baseline:
// the plan keeps PUT /model-providers/{id}/models (domain
// SetModelProviderModels) as the UNIQUE write path of the model catalog —
// the session-storage slice must not touch it. This test is GREEN today and
// must stay green.
func TestProviderModelCatalogWritePathPreserved(t *testing.T) {
	svc, _ := ssService(t)
	ctx := context.Background()

	p := pgCreateProvider(t, svc, pgTestUserAlice,
		models.ProviderScope{WorkspaceID: providerScopeString(pgTestWsAlpha)},
		CreateModelProviderInput{Name: "catalog-preserve", Slug: "catalog-preserve", BaseURL: "https://catalog.example.com/v1"})

	updated, err := svc.SetModelProviderModels(ctx, p.ID, []models.ProviderModel{
		{ID: "model-a", Enabled: true},
		{ID: "model-b", Enabled: false},
	})
	if err != nil {
		t.Fatalf("SetModelProviderModels: %v", err)
	}
	if len(updated.Models) != 2 {
		t.Fatalf("catalog = %+v, want 2 entries", updated.Models)
	}
	if !updated.Models[0].IsDefault || updated.Models[1].Enabled {
		t.Errorf("catalog normalization changed: %+v (want model-a enabled+default, model-b disabled)", updated.Models)
	}
	// The catalog still rejects duplicates (validation intact).
	if _, err := svc.SetModelProviderModels(ctx, p.ID, []models.ProviderModel{
		{ID: "dup", Enabled: true}, {ID: "dup", Enabled: true},
	}); err == nil {
		t.Error("SetModelProviderModels accepted duplicate model IDs, want rejection")
	}
}
