package migrate

// Focused PostgreSQL regression coverage for the M3-0 multi-replica migration
// advisory lock.
//
// What is pinned here:
//
//   - two distinct pgxpool.Pool instances racing Run on one disposable schema
//     must each see every migration applied exactly once and both must succeed,
//     repeated over several fresh schemas;
//   - a second Run that cannot get the lock must return a bounded, distinctive
//     error instead of blocking forever, and the caller's context must always
//     interrupt it;
//   - the lock is the fixed two-integer key (1346454359, 1), never the audit's
//     single-bigint form and never a session-lease hashtext pair;
//   - the lock is held for the whole Run, not merely at the first migration;
//   - killing the lock holder must make Run fail closed (no silent retry on
//     another pooled connection) and must release the lock;
//   - after a successful or a failed Run no advisory lock may remain and no
//     connection may be handed back to the pool while still locked.
//
// How the holder is staged deterministically
//
// newMigrationBarrier pins a dedicated session that holds a SHARE ROW EXCLUSIVE
// table lock on schema_migrations. Run therefore blocks inside a pending
// migration while — per the M3-0 contract — still holding the session advisory
// lock. The tests observe that lock through pg_locks rather than sleeping, so
// "Run holds the migration lock" is database state and not a timing assumption.
// This mirrors the barrier pattern already used by
// internal/domain/session_project_teardown_race_pg_test.go.
//
// Lock-wait budget injection
//
// The budget is injected through PACWAI_MIGRATION_LOCK_TIMEOUT (the M3-0
// configuration knob), not through a new exported per-call API. Parsing of the
// unset, empty, padded, malformed, zero, and negative cases is covered directly
// by migration_lock_timeout_test.go; the integration tests below inject short
// values so the bounded-wait behavior can be exercised without waiting 240s.
//
// Deliberately NOT covered (accepted risk, not inducible through public behaviour)
//
// "pg_advisory_unlock returns false" and "pg_try_advisory_lock is cancelled
// with an indeterminate server-side outcome" cannot be provoked from outside:
// a live session that holds the lock always unlocks successfully, and a session
// whose backend was killed can never be Released into the pool in the first
// place. TestRunFailsClosedAndReleasesLockWhenHolderIsKilledMidRun below
// covers the only reachable variant — the lock connection dies mid-run, which
// forces the unlock path to fail — and asserts its observables. The remaining
// two stay untested by design; per the M3-0 spec this risk is accepted rather
// than papered over with a production failure-injection seam.
//
// OPT-IN: skips unless PACWAI_TEST_DB_URL names the disposable database, e.g.
//
//	PACWAI_TEST_DB_URL='postgres://pacwai:pacwai@127.0.0.1:55432/pacwai_m3_test?sslmode=disable' \
//	    go test ./internal/migrate/ -run 'TestRunAppliesEachMigrationOnceWhenTwoReplicaPoolsRace|TestRunSecondCallerWaitsForMigrationLockAndIsInterruptedByContext|TestRunSecondCallerTimesOutWaitingForMigrationLock|TestRunRejectsMalformedMigrationLockTimeout|TestRunHoldsMigrationLockForTheWholeRun|TestRunReleasesMigrationLockWhenHolderIsKilledWhileSecondCallerWaits|TestRunFailsClosedAndReleasesLockWhenHolderIsKilledMidRun|TestRunLeavesNoResidualLockOrContaminatedConnectionInPool' -p=1 -v

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// migrationLockTestBudget bounds every database interaction in this file so
	// that a stuck Run fails the test instead of hanging the package.
	migrationLockTestBudget = 90 * time.Second

	// migrationLockEnvVar is the M3-0 configuration knob for the lock-wait
	// budget. Tests inject a short value through it instead of adding an
	// exported per-call API.
	migrationLockEnvVar = "PACWAI_MIGRATION_LOCK_TIMEOUT"

	// migrationLockShortWait is the injected lock-wait budget used where a test
	// must not sit on the 240s production default.
	migrationLockShortWait = 500 * time.Millisecond

	// migrationLockRaceBudget bounds the whole concurrent Run pair so a Run that
	// ignores its context fails the test instead of hanging the package.
	migrationLockRaceBudget = 60 * time.Second

	// migrationLockKey1 and migrationLockKey2 pin the implementation contract:
	// the migration lock is the fixed two-integer session advisory lock
	// pg_try_advisory_lock(1346454359, 1). 1346454359 is 0x50414357, the ASCII
	// bytes "PACW". These are test-side expectations of the contract, not a
	// production constant defined here.
	migrationLockKey1 int64 = 1346454359
	migrationLockKey2 int64 = 1
)

// requireMigrationLockTestDatabase reuses the disposable-database guard from
// git_credentials_pg_test.go: PACWAI_TEST_DB_URL must name pacwai_m3_test on a
// loopback host, otherwise these tests skip. The live pacwai database is never
// touched.
func requireMigrationLockTestDatabase(t *testing.T) {
	t.Helper()
	requireGitCredentialsTestDatabase(t)
}

// newMigrationLockSchema creates a fresh disposable schema and registers its
// teardown. Every pool and barrier in a test shares this one schema.
func newMigrationLockSchema(t *testing.T) string {
	t.Helper()
	requireMigrationLockTestDatabase(t)

	ctx, cancel := context.WithTimeout(context.Background(), migrationLockTestBudget)
	defer cancel()
	admin, err := pgx.Connect(ctx, os.Getenv("PACWAI_TEST_DB_URL"))
	if err != nil {
		t.Fatalf("connect to PACWAI_TEST_DB_URL: %v", err)
	}
	schema := fmt.Sprintf("pacwai_m3_lock_%d", time.Now().UnixNano())
	quoted := pgx.Identifier{schema}.Sanitize()
	if _, err := admin.Exec(ctx, `CREATE SCHEMA `+quoted); err != nil {
		_ = admin.Close(context.Background())
		t.Fatalf("create temporary schema: %v", err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), `DROP SCHEMA IF EXISTS `+quoted+` CASCADE`)
		_ = admin.Close(context.Background())
	})
	return schema
}

// newMigrationLockPool returns a pool bound to schema. Unlike
// newProviderMigrationTestSchemaBase — MaxConns=1 with a connection-local
// search_path — every connection this pool opens, including the dedicated
// connection Run acquires for the migration lock, sees the same search_path.
func newMigrationLockPool(t *testing.T, schema string, maxConns int32) *pgxpool.Pool {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(os.Getenv("PACWAI_TEST_DB_URL"))
	if err != nil {
		t.Fatalf("parse PACWAI_TEST_DB_URL: %v", err)
	}
	cfg.MaxConns = maxConns
	quoted := pgx.Identifier{schema}.Sanitize()
	cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, `SET search_path TO `+quoted+`, public`)
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), migrationLockTestBudget)
	defer cancel()
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("open migration-lock test pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// newMigrationLockObserver returns a dedicated connection used only to read
// pg_locks / pg_stat_activity and to terminate backends. A dedicated session
// keeps pg_backend_pid() stable across calls.
func newMigrationLockObserver(t *testing.T) *migrationLockObserver {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), migrationLockTestBudget)
	defer cancel()
	conn, err := pgx.Connect(ctx, os.Getenv("PACWAI_TEST_DB_URL"))
	if err != nil {
		t.Fatalf("connect migration-lock observer: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	return &migrationLockObserver{conn: conn}
}

type migrationLockObserver struct {
	conn *pgx.Conn
}

// migrationAdvisoryLock is one granted advisory lock observed in pg_locks.
// PostgreSQL reports the two-integer form pg_advisory_lock(k1, k2) as
// classid=k1, objid=k2, objsubid=2, and the single-bigint form as
// classid=(k>>32), objid=(k&0xFFFFFFFF), objsubid=1.
type migrationAdvisoryLock struct {
	Pid      int64
	ClassID  int64
	ObjID    int64
	ObjSubID int64
}

const (
	migrationLocksQuery = `
		SELECT pid::bigint, classid::bigint, objid::bigint, objsubid::bigint
		FROM pg_locks
		WHERE locktype = 'advisory'
		  AND granted
		  AND pid::bigint IN (SELECT pid::bigint FROM pg_stat_activity WHERE datname = current_database())
		ORDER BY pid`
)

// heldAdvisoryLocks lists every advisory lock currently granted to a backend of
// the test database. The observer, the barrier and the schema admin never take
// one, so each row belongs to a Run under test.
func (o *migrationLockObserver) heldAdvisoryLocks(ctx context.Context) ([]migrationAdvisoryLock, error) {
	return o.heldAdvisoryLocksExcept(ctx)
}

// heldAdvisoryLocksExcept is heldAdvisoryLocks with backends excluded, for
// assertions that must ignore the lock the staged holder is still entitled to.
// Query, Scan and rows.Err errors are returned to the caller: a failed lock
// observation must never be mistaken for "no lock held".
func (o *migrationLockObserver) heldAdvisoryLocksExcept(ctx context.Context, exclude ...int64) ([]migrationAdvisoryLock, error) {
	ctx, cancel := context.WithTimeout(ctx, migrationLockTestBudget)
	defer cancel()
	rows, err := o.conn.Query(ctx, migrationLocksQuery)
	if err != nil {
		return nil, fmt.Errorf("query granted advisory locks: %w", err)
	}
	defer rows.Close()
	var out []migrationAdvisoryLock
	for rows.Next() {
		var lock migrationAdvisoryLock
		if err := rows.Scan(&lock.Pid, &lock.ClassID, &lock.ObjID, &lock.ObjSubID); err != nil {
			return nil, fmt.Errorf("scan granted advisory lock: %w", err)
		}
		out = append(out, lock)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read granted advisory locks: %w", err)
	}
	for _, pid := range exclude {
		filtered := out[:0:0]
		for _, lock := range out {
			if lock.Pid != pid {
				filtered = append(filtered, lock)
			}
		}
		out = filtered
	}
	return out, nil
}

// requireHeldAdvisoryLocks is heldAdvisoryLocksExcept with t.Fatalf on error.
func (o *migrationLockObserver) requireHeldAdvisoryLocks(t *testing.T, ctx context.Context, exclude ...int64) []migrationAdvisoryLock {
	t.Helper()
	locks, err := o.heldAdvisoryLocksExcept(ctx, exclude...)
	if err != nil {
		t.Fatalf("observe granted advisory locks: %v", err)
	}
	return locks
}

// isMigrationLockKey reports whether the lock is the contract's fixed
// two-integer migration key, as opposed to any other advisory lock.
func (l migrationAdvisoryLock) isMigrationLockKey() bool {
	return l.ClassID == migrationLockKey1 && l.ObjID == migrationLockKey2 && l.ObjSubID == 2
}

// waitForMigrationLock polls until the fixed migration key is observably held.
func (o *migrationLockObserver) waitForMigrationLock(ctx context.Context, timeout time.Duration) (migrationAdvisoryLock, bool, error) {
	deadline := time.Now().Add(timeout)
	for {
		locks, err := o.heldAdvisoryLocks(ctx)
		if err != nil {
			return migrationAdvisoryLock{}, false, err
		}
		for _, lock := range locks {
			if lock.isMigrationLockKey() {
				return lock, true, nil
			}
		}
		if !time.Now().Before(deadline) {
			return migrationAdvisoryLock{}, false, nil
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// waitForBarrierWaiter polls until a backend is observably blocked on the
// barrier's ledger relation, which identifies the Run under test. Anything other
// than "no row yet" is a hard error: a broken observation must not be reported
// as "the barrier was never reached".
func (o *migrationLockObserver) waitForBarrierWaiter(ctx context.Context, relation string, timeout time.Duration) (int64, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	deadline := time.Now().Add(timeout)
	for {
		var pid int64
		err := o.conn.QueryRow(ctx, `
			SELECT pid::bigint
			FROM pg_locks
			WHERE locktype = 'relation'
			  AND relation = to_regclass($1)
			  AND NOT granted
			ORDER BY pid
			LIMIT 1`, relation).Scan(&pid)
		switch {
		case err == nil:
			return pid, true, nil
		case errors.Is(err, pgx.ErrNoRows):
			// Not blocked yet; keep polling.
		case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
			return 0, false, err
		default:
			return 0, false, fmt.Errorf("query barrier waiter: %w", err)
		}
		if !time.Now().Before(deadline) {
			return 0, false, nil
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// requireBarrierWaiterPID is waitForBarrierWaiter with t.Fatalf on error.
func (o *migrationLockObserver) requireBarrierWaiterPID(t *testing.T, ctx context.Context, relation string, timeout time.Duration) int64 {
	t.Helper()
	pid, ok, err := o.waitForBarrierWaiter(ctx, relation, timeout)
	if err != nil {
		t.Fatalf("observe barrier waiter: %v", err)
	}
	if !ok {
		t.Fatal("Run never reached the schema_migrations barrier; cannot stage a held migration lock")
	}
	return pid
}

// advisoryLockCountFor counts advisory locks granted to one backend.
func (o *migrationLockObserver) advisoryLockCountFor(ctx context.Context, pid int64) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var count int
	if err := o.conn.QueryRow(ctx, `
		SELECT count(*)
		FROM pg_locks
		WHERE locktype = 'advisory'
		  AND granted
		  AND pid::bigint = $1`, pid).Scan(&count); err != nil {
		return 0, fmt.Errorf("count advisory locks for pid %d: %w", pid, err)
	}
	return count, nil
}

// terminate kills a backend and reports whether PostgreSQL acknowledged it.
func (o *migrationLockObserver) terminate(ctx context.Context, pid int64) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var ok bool
	if err := o.conn.QueryRow(ctx, `SELECT pg_terminate_backend($1::integer)`, pid).Scan(&ok); err != nil {
		return false, fmt.Errorf("pg_terminate_backend(%d): %w", pid, err)
	}
	return ok, nil
}

// requireTerminate kills a backend and t.Fatalf's unless PostgreSQL acknowledged it.
func (o *migrationLockObserver) requireTerminate(t *testing.T, ctx context.Context, pid int64) {
	t.Helper()
	ok, err := o.terminate(ctx, pid)
	if err != nil {
		t.Fatalf("terminate lock holder %d: %v", pid, err)
	}
	if !ok {
		t.Fatalf("pg_terminate_backend(%d) was not acknowledged; cannot stage a killed lock holder", pid)
	}
}

// migrationBarrier pins a dedicated session holding a table lock on
// schema_migrations so Run blocks inside its first pending migration while
// still holding the migration advisory lock.
type migrationBarrier struct {
	t    *testing.T
	conn *pgx.Conn
	tx   pgx.Tx
	rel  string
}

func newMigrationBarrier(t *testing.T, schema string) *migrationBarrier {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), migrationLockTestBudget)
	defer cancel()
	conn, err := pgx.Connect(ctx, os.Getenv("PACWAI_TEST_DB_URL"))
	if err != nil {
		t.Fatalf("connect migration barrier session: %v", err)
	}
	rel := pgx.Identifier{schema, "schema_migrations"}.Sanitize()
	if _, err := conn.Exec(ctx, `CREATE TABLE IF NOT EXISTS `+rel+` (
		version int PRIMARY KEY,
		name text NOT NULL,
		applied_at timestamptz NOT NULL DEFAULT now()
	)`); err != nil {
		_ = conn.Close(context.Background())
		t.Fatalf("create barrier schema_migrations: %v", err)
	}
	barrier := &migrationBarrier{t: t, conn: conn, rel: rel}
	t.Cleanup(barrier.close)
	return barrier
}

// block takes the barrier lock. It is idempotent and released by close.
func (b *migrationBarrier) block() {
	b.t.Helper()
	if b.tx != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), migrationLockTestBudget)
	defer cancel()
	tx, err := b.conn.Begin(ctx)
	if err != nil {
		b.t.Fatalf("begin migration barrier: %v", err)
	}
	if _, err := tx.Exec(ctx, `LOCK TABLE `+b.rel+` IN SHARE ROW EXCLUSIVE MODE`); err != nil {
		_ = tx.Rollback(context.Background())
		b.t.Fatalf("hold migration barrier on schema_migrations: %v", err)
	}
	b.tx = tx
}

// release drops the barrier lock without ending the barrier session.
func (b *migrationBarrier) release() {
	if b.tx == nil {
		return
	}
	tx := b.tx
	b.tx = nil
	_ = tx.Rollback(context.Background())
}

func (b *migrationBarrier) close() {
	b.release()
	_ = b.conn.Close(context.Background())
}

// relName is the schema-qualified ledger relation the barrier locks.
func (b *migrationBarrier) relName() string { return b.rel }

// heldMigrationLock is a Run that observably holds the migration lock.
type heldMigrationLock struct {
	// pid is the backend holding the migration advisory lock.
	pid int64
	// lock is the observed pg_locks row for the migration key.
	lock migrationAdvisoryLock
	// done receives Run's result.
	done <-chan error
}

// stageHeldMigrationLock starts Run on pool and blocks it inside its first
// pending migration, then waits until the fixed migration advisory key is
// observably held. It fails the test if Run never reaches the barrier, never
// takes a session advisory lock, or takes one under a different key — the latter
// two are M3-0 behaviours that are still missing.
func stageHeldMigrationLock(t *testing.T, pool *pgxpool.Pool, barrier *migrationBarrier, observer *migrationLockObserver) heldMigrationLock {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), migrationLockTestBudget)
	t.Cleanup(cancel)

	done := make(chan error, 1)
	go func() { done <- Run(ctx, pool) }()

	pid := observer.requireBarrierWaiterPID(t, ctx, barrier.relName(), 20*time.Second)
	lock, ok, err := observer.waitForMigrationLock(ctx, 10*time.Second)
	if err != nil {
		t.Fatalf("observe the migration advisory lock: %v", err)
	}
	if !ok {
		t.Fatalf("Run holds no session advisory lock under key (%d, %d) while migrating (barrier waiter pid=%d): the M3-0 migration lock is missing",
			migrationLockKey1, migrationLockKey2, pid)
	}
	requireMigrationLockIdentity(t, ctx, observer, lock)
	return heldMigrationLock{pid: lock.Pid, lock: lock, done: done}
}

// requireMigrationLockIdentity pins the lock identity required by the M3-0
// contract: the fixed two-integer key, never the audit's single-bigint form, and
// never a session-lease hashtext pair.
func requireMigrationLockIdentity(t *testing.T, ctx context.Context, observer *migrationLockObserver, lock migrationAdvisoryLock) {
	t.Helper()
	if !lock.isMigrationLockKey() {
		t.Errorf("migration lock observed as classid=%d objid=%d objsubid=%d, want the fixed two-integer key (%d, %d) reported as objsubid=2",
			lock.ClassID, lock.ObjID, lock.ObjSubID, migrationLockKey1, migrationLockKey2)
	}

	// The audit serialises with the single-bigint form
	// pg_advisory_xact_lock(hashtext('pacwai-audit')), which pg_locks always
	// reports with objsubid=1.
	var auditKey int64
	if err := observer.conn.QueryRow(ctx, `SELECT hashtext('pacwai-audit')::bigint`).Scan(&auditKey); err != nil {
		t.Fatalf("read the audit advisory-lock key: %v", err)
	}
	auditClassID := int64(uint32(uint64(auditKey) >> 32))
	auditObjID := int64(uint32(uint64(auditKey)))
	if lock.ClassID == auditClassID && lock.ObjID == auditObjID && lock.ObjSubID == 1 {
		t.Errorf("migration lock collides with the audit single-bigint key hashtext('pacwai-audit')=%d", auditKey)
	}

	// Session leases serialise with pg_advisory_xact_lock(hashtext(user_id),
	// hashtext(project_id)), also objsubid=2. The migration key must differ from
	// representative pairs so a collision can only serialise, never confuse.
	for _, pair := range [][2]string{{"u1", "p1"}, {"alice", "project-one"}, {"admin", "ws-1"}} {
		var classID, objID int64
		if err := observer.conn.QueryRow(ctx,
			`SELECT hashtext($1)::bigint, hashtext($2)::bigint`, pair[0], pair[1]).Scan(&classID, &objID); err != nil {
			t.Fatalf("read session-lease hashtext pair %v: %v", pair, err)
		}
		if lock.ClassID == classID && lock.ObjID == objID && lock.ObjSubID == 2 {
			t.Errorf("migration lock collides with the session-lease pair (%s, %s) = (%d, %d)", pair[0], pair[1], classID, objID)
		}
	}
}

// migrationVersionSet is the set of versions the embedded migrations declare.
func migrationVersionSet(t *testing.T) map[int]bool {
	t.Helper()
	migrations, err := load()
	if err != nil {
		t.Fatalf("load migrations: %v", err)
	}
	out := make(map[int]bool, len(migrations))
	for _, migration := range migrations {
		out[migration.Version] = true
	}
	return out
}

// appliedVersions reads the ledger back.
func appliedVersions(ctx context.Context, pool *pgxpool.Pool) (map[int]bool, error) {
	rows, err := pool.Query(ctx, `SELECT version FROM schema_migrations`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int]bool{}
	for rows.Next() {
		var version int
		if err := rows.Scan(&version); err != nil {
			return nil, err
		}
		out[version] = true
	}
	return out, rows.Err()
}

// TestRunAppliesEachMigrationOnceWhenTwoReplicaPoolsRace is the real concurrency
// test: two distinct pools, several connections each, one shared search_path,
// released at the same instant. Exactly one replica may migrate; the other must
// wait for the lock and then find the ledger complete.
//
// It repeats over several fresh schemas because a single simultaneous start can
// occasionally let one replica finish before the other reaches its first
// statement. Residual probabilistic limitation: with the lock missing, *which*
// replica fails is a race outcome, but the assertion "both must succeed" is not
// — an unserialised pair must produce a duplicate-object error on at least one
// side, and repeating over fresh schemas makes that near-certain. With the
// whole-run lock in place every repetition is deterministic.
func TestRunAppliesEachMigrationOnceWhenTwoReplicaPoolsRace(t *testing.T) {
	const repetitions = 4
	want := migrationVersionSet(t)

	for attempt := 1; attempt <= repetitions; attempt++ {
		t.Run(fmt.Sprintf("schema-%d", attempt), func(t *testing.T) {
			schema := newMigrationLockSchema(t)
			poolA := newMigrationLockPool(t, schema, 4)
			poolB := newMigrationLockPool(t, schema, 4)

			ctx, cancel := context.WithTimeout(context.Background(), migrationLockTestBudget)
			defer cancel()

			// Warm both pools so neither replica spends its head start dialling.
			for i, pool := range []*pgxpool.Pool{poolA, poolB} {
				if err := pool.Ping(ctx); err != nil {
					t.Fatalf("warm replica pool %d: %v", i, err)
				}
			}

			start := make(chan struct{})
			errs := make([]error, 2)
			var wg sync.WaitGroup
			for i, pool := range []*pgxpool.Pool{poolA, poolB} {
				wg.Add(1)
				go func(i int, pool *pgxpool.Pool) {
					defer wg.Done()
					<-start
					errs[i] = Run(ctx, pool)
				}(i, pool)
			}
			close(start)

			// Bound the wait so a Run that ignores its context fails the test
			// instead of hanging the package.
			waited := make(chan struct{})
			go func() { wg.Wait(); close(waited) }()
			select {
			case <-waited:
			case <-time.After(migrationLockRaceBudget):
				cancel()
				t.Fatalf("concurrent Run() calls did not return within %v", migrationLockRaceBudget)
			}

			if errs[0] != nil || errs[1] != nil {
				t.Errorf("two concurrent Run() calls on distinct pools returned [%v, %v], want [nil, nil]; "+
					"one replica must migrate while the other waits for the migration lock", errs[0], errs[1])
			}

			got, err := appliedVersions(ctx, poolA)
			if err != nil {
				t.Fatalf("read migration ledger: %v", err)
			}
			if len(got) != len(want) {
				t.Errorf("ledger holds %d versions, want %d; every migration must be applied exactly once", len(got), len(want))
			}
			for version := range want {
				if !got[version] {
					t.Errorf("migration %04d is missing from the ledger after the racing Run pair", version)
				}
			}

			// The migrated objects must be usable, not merely recorded.
			var usersTable, auditTable bool
			if err := poolA.QueryRow(ctx, `
				SELECT to_regclass('users') IS NOT NULL, to_regclass('audit') IS NOT NULL
			`).Scan(&usersTable, &auditTable); err != nil {
				t.Fatalf("check migrated objects: %v", err)
			}
			if !usersTable || !auditTable {
				t.Errorf("migrated objects users=%t audit=%t, want both present", usersTable, auditTable)
			}
		})
	}
}

// TestRunSecondCallerWaitsForMigrationLockAndIsInterruptedByContext pins the
// bounded-wait contract: while another replica holds the lock, the waiting Run
// returns an error when its context ends instead of blocking for the whole
// production budget.
func TestRunSecondCallerWaitsForMigrationLockAndIsInterruptedByContext(t *testing.T) {
	tests := []struct {
		name      string
		deadline  time.Duration // >0: context deadline; 0: explicit cancellation
		grace     time.Duration
		wantCause error
	}{
		{
			name:      "context deadline",
			deadline:  700 * time.Millisecond,
			wantCause: context.DeadlineExceeded,
		},
		{
			name:      "context cancellation",
			grace:     400 * time.Millisecond,
			wantCause: context.Canceled,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			schema := newMigrationLockSchema(t)
			poolA := newMigrationLockPool(t, schema, 2)
			poolB := newMigrationLockPool(t, schema, 2)
			observer := newMigrationLockObserver(t)
			barrier := newMigrationBarrier(t, schema)
			barrier.block()

			holder := stageHeldMigrationLock(t, poolA, barrier, observer)

			var ctx context.Context
			var cancel context.CancelFunc
			if tt.deadline > 0 {
				ctx, cancel = context.WithTimeout(context.Background(), tt.deadline)
			} else {
				ctx, cancel = context.WithTimeout(context.Background(), migrationLockTestBudget)
				go func() {
					select {
					case <-time.After(tt.grace):
						cancel()
					case <-ctx.Done():
					}
				}()
			}
			defer cancel()

			waiterDone := make(chan error, 1)
			go func() { waiterDone <- Run(ctx, poolB) }()

			select {
			case err := <-waiterDone:
				if err == nil {
					t.Fatal("second Run returned nil while another replica held the migration lock; it must not proceed")
				}
				// errors.Is is the strong contract assertion: an unrelated query
				// or pool failure cannot pass merely because it happened to occur
				// after the caller's context ended.
				if !errors.Is(err, tt.wantCause) {
					t.Errorf("waiting Run error %v does not wrap %v", err, tt.wantCause)
				}
				if !strings.Contains(strings.ToLower(err.Error()), "migration lock") {
					t.Errorf("waiting Run error %q does not identify the migration lock", err)
				}
				t.Logf("waiting Run was interrupted as expected: %v", err)
			case <-time.After(15 * time.Second):
				t.Fatal("second Run blocked indefinitely instead of returning a bounded error when its context ended")
			}

			// The interrupted caller never held the lock, so it must have applied
			// nothing and must leave no lock of its own behind. The assertions use
			// a fresh context: the caller's own context has already ended.
			assertCtx, assertCancel := context.WithTimeout(context.Background(), migrationLockTestBudget)
			defer assertCancel()
			applied, err := appliedVersions(assertCtx, poolB)
			if err != nil {
				t.Fatalf("read migration ledger: %v", err)
			}
			if len(applied) != 0 {
				t.Errorf("interrupted waiting Run applied %d migration(s); it never held the lock", len(applied))
			}
			if locks := observer.requireHeldAdvisoryLocks(t, assertCtx, holder.pid); len(locks) != 0 {
				t.Errorf("interrupted waiting Run left %d advisory lock(s) behind: %+v", len(locks), locks)
			}
		})
	}
}

// migrationLockTimeoutErrorHints are case-insensitive substrings that the
// migration-lock wait error must contain, on top of mentioning the lock.
var migrationLockTimeoutErrorHints = []string{"timeout", "timed out", "expired", "deadline"}

// requireMigrationLockTimeoutError asserts that err is the distinctive
// migration-lock wait error rather than some unrelated failure.
func requireMigrationLockTimeoutError(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("expected a migration-lock wait error, got nil")
	}
	lowered := strings.ToLower(err.Error())
	if !strings.Contains(lowered, "lock") {
		t.Errorf("lock-wait error %q does not mention the migration lock", err)
	}
	for _, hint := range migrationLockTimeoutErrorHints {
		if strings.Contains(lowered, hint) {
			return
		}
	}
	t.Errorf("lock-wait error %q does not look like a wait timeout (want one of %v)", err, migrationLockTimeoutErrorHints)
}

// TestRunSecondCallerTimesOutWaitingForMigrationLock pins the bounded startup
// error for an expired lock wait. The budget is injected through
// PACWAI_MIGRATION_LOCK_TIMEOUT — the M3-0 configuration knob — rather than a
// new exported per-call API.
//
// Assumption for @make: the value is parsed as a Go duration ("500ms"), and an
// expired wait produces an error that mentions the lock and a timeout, not a
// bare context error.
func TestRunSecondCallerTimesOutWaitingForMigrationLock(t *testing.T) {
	t.Setenv(migrationLockEnvVar, migrationLockShortWait.String())

	schema := newMigrationLockSchema(t)
	poolA := newMigrationLockPool(t, schema, 2)
	poolB := newMigrationLockPool(t, schema, 2)
	observer := newMigrationLockObserver(t)
	barrier := newMigrationBarrier(t, schema)
	barrier.block()

	holder := stageHeldMigrationLock(t, poolA, barrier, observer)

	waitCtx, waitCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer waitCancel()

	started := time.Now()
	err := Run(waitCtx, poolB)
	elapsed := time.Since(started)

	requireMigrationLockTimeoutError(t, err)
	// A lower bound separates "waited the budget" from "failed on a bad
	// configuration value", which would return immediately.
	if elapsed < migrationLockShortWait/3 {
		t.Errorf("lock wait returned after %v with an injected budget of %v; it must actually wait the budget, not fail on a configuration error",
			elapsed, migrationLockShortWait)
	}
	if elapsed > 15*time.Second {
		t.Errorf("lock wait took %v with an injected budget of %v; the wait must be bounded by the injected timeout, not by the 240s default",
			elapsed, migrationLockShortWait)
	}

	// The assertions use a fresh context: the waiting Run's context has ended.
	assertCtx, assertCancel := context.WithTimeout(context.Background(), migrationLockTestBudget)
	defer assertCancel()
	applied, err := appliedVersions(assertCtx, poolB)
	if err != nil {
		t.Fatalf("read migration ledger: %v", err)
	}
	if len(applied) != 0 {
		t.Errorf("timed-out Run applied %d migration(s); it never held the lock", len(applied))
	}
	if locks := observer.requireHeldAdvisoryLocks(t, assertCtx, holder.pid); len(locks) != 0 {
		t.Errorf("timed-out Run left %d advisory lock(s) behind: %+v", len(locks), locks)
	}
}

// isMissingRelation reports whether err is Postgres SQLSTATE 42P01, "relation
// ... does not exist". A Run that rejected a malformed lock timeout before
// touching the database never creates the schema_migrations ledger, so this is
// the proof that no migration ran.
func isMissingRelation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "42P01"
}

// TestRunRejectsMalformedMigrationLockTimeout pins that an unusable
// PACWAI_MIGRATION_LOCK_TIMEOUT fails fast instead of silently falling back to
// the 240s default, which would look like a hung startup. Run must reject the
// value before it acquires the migration lock or creates schema_migrations, so
// the absent ledger (SQLSTATE 42P01) is the observable proof that nothing ran.
func TestRunRejectsMalformedMigrationLockTimeout(t *testing.T) {
	t.Setenv(migrationLockEnvVar, "not-a-duration")

	schema := newMigrationLockSchema(t)
	pool := newMigrationLockPool(t, schema, 2)

	ctx, cancel := context.WithTimeout(context.Background(), migrationLockTestBudget)
	defer cancel()

	started := time.Now()
	err := Run(ctx, pool)
	elapsed := time.Since(started)

	if err == nil {
		t.Fatal("Run accepted a malformed PACWAI_MIGRATION_LOCK_TIMEOUT; it must report a configuration error")
	}
	message := strings.ToLower(err.Error())
	if !strings.Contains(message, strings.ToLower(migrationLockEnvVar)) {
		t.Errorf("malformed timeout error %q does not name %s", err, migrationLockEnvVar)
	}
	if !strings.Contains(message, "duration") || !(strings.Contains(message, "invalid") || strings.Contains(message, "parse")) {
		t.Errorf("malformed timeout error %q does not identify a duration parsing problem", err)
	}
	// The environment variable's own name contains TIMEOUT. Remove only that
	// exact name before checking that Run has not instead reported an expired
	// lock-wait budget, which is a different M3-0 error.
	withoutEnvName := strings.ReplaceAll(message, strings.ToLower(migrationLockEnvVar), "")
	var waitTimeout *migrationLockWaitTimeoutError
	if errors.As(err, &waitTimeout) {
		t.Errorf("malformed timeout error is a lock-wait timeout error (%v); it must be a configuration error", waitTimeout)
	}
	for _, claim := range []string{
		"timed out",
		"waiting for the migration lock",
		"wait for the migration lock",
		"lock-wait timeout",
		"lock wait timeout",
	} {
		if strings.Contains(withoutEnvName, claim) {
			t.Errorf("malformed timeout error %q claims a lock-wait timeout (%q); it must be a configuration error", err, claim)
		}
	}
	if elapsed > 10*time.Second {
		t.Errorf("malformed lock timeout took %v to surface; it must fail fast rather than fall back to the 240s default", elapsed)
	}
	applied, err := appliedVersions(ctx, pool)
	if err != nil {
		if isMissingRelation(err) {
			// schema_migrations was never created: Run rejected the malformed
			// timeout before it could touch the database. That is the required
			// behaviour, so there is nothing left to assert.
			return
		}
		t.Fatalf("read migration ledger: %v", err)
	}
	if len(applied) != 0 {
		t.Errorf("malformed lock timeout still applied %d migration(s); it must refuse to start", len(applied))
	}
}

// TestRunReleasesMigrationLockWhenHolderIsKilledWhileSecondCallerWaits covers
// the holder-dies-while-waiting case: the server releases the session lock with
// the dead backend, so the waiting replica must acquire it and finish.
func TestRunReleasesMigrationLockWhenHolderIsKilledWhileSecondCallerWaits(t *testing.T) {
	schema := newMigrationLockSchema(t)
	poolA := newMigrationLockPool(t, schema, 2)
	poolB := newMigrationLockPool(t, schema, 2)
	observer := newMigrationLockObserver(t)
	barrier := newMigrationBarrier(t, schema)
	barrier.block()

	holder := stageHeldMigrationLock(t, poolA, barrier, observer)

	ctx, cancel := context.WithTimeout(context.Background(), migrationLockTestBudget)
	defer cancel()

	waiterDone := make(chan error, 1)
	go func() { waiterDone <- Run(ctx, poolB) }()

	// The waiter cannot make progress while the holder keeps the lock, so this
	// grace only guarantees it has entered its bounded wait loop. It is not a
	// correctness assumption: if the waiter had not started yet, the assertions
	// below still hold.
	time.Sleep(500 * time.Millisecond)

	observer.requireTerminate(t, ctx, holder.pid)
	barrier.release()

	select {
	case err := <-holder.done:
		if err == nil {
			t.Error("holder Run returned nil after its lock connection was killed; a lock-connection error must abort Run")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("holder Run did not return after its lock connection was killed")
	}

	select {
	case err := <-waiterDone:
		if err != nil {
			t.Fatalf("second Run after the holder was killed: %v", err)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("second Run never acquired the released migration lock")
	}

	want := migrationVersionSet(t)
	got, err := appliedVersions(ctx, poolB)
	if err != nil {
		t.Fatalf("read migration ledger: %v", err)
	}
	if len(got) != len(want) {
		t.Errorf("ledger holds %d versions after the holder was killed, want %d", len(got), len(want))
	}
}

// TestRunFailsClosedAndReleasesLockWhenHolderIsKilledMidRun covers the
// holder-dies-after-committed-migrations case. applyProviderMigrationsUpTo(pool,
// 13) commits every migration up to and including version 0013 — twelve in
// total, because 0005 is absent — so the kill lands after validated migrations
// and no version above 0013 may appear. The barrier is dropped right after the
// kill so that a Run wrongly retrying on another pooled connection cannot stay
// blocked and hide the behaviour under test.
func TestRunFailsClosedAndReleasesLockWhenHolderIsKilledMidRun(t *testing.T) {
	schema := newMigrationLockSchema(t)
	poolA := newMigrationLockPool(t, schema, 2)
	observer := newMigrationLockObserver(t)

	// applyProviderMigrationsUpTo creates the ledger itself, so it must run
	// before newMigrationBarrier.
	applyProviderMigrationsUpTo(t, poolA, 13)

	barrier := newMigrationBarrier(t, schema)
	barrier.block()
	holder := stageHeldMigrationLock(t, poolA, barrier, observer)

	ctx, cancel := context.WithTimeout(context.Background(), migrationLockTestBudget)
	defer cancel()

	observer.requireTerminate(t, ctx, holder.pid)
	barrier.release()

	select {
	case err := <-holder.done:
		if err == nil {
			t.Error("Run returned nil after its lock connection was killed; a lock-connection error must abort Run instead of retrying on the pool")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Run did not return after its lock connection was killed")
	}

	versions, err := appliedVersions(ctx, poolA)
	if err != nil {
		t.Fatalf("read migration ledger: %v", err)
	}
	for version := range versions {
		if version > 13 {
			t.Errorf("migration %04d was applied after the lock holder was killed; Run must not continue on another connection", version)
		}
	}

	// The failed Run must not leave a lock behind, nor a contaminated connection.
	if locks := observer.requireHeldAdvisoryLocks(t, ctx); len(locks) != 0 {
		t.Errorf("failed Run left %d advisory lock(s) behind: %+v", len(locks), locks)
	}
	if n := poolA.Stat().AcquiredConns(); n != 0 {
		t.Errorf("pool still holds %d checked-out connection(s) after the failed Run", n)
	}
	if err := poolA.Ping(ctx); err != nil {
		t.Errorf("pool unusable after the failed Run: %v", err)
	}
	if err := Run(ctx, poolA); err != nil {
		t.Errorf("Run over the same pool after the failed Run: %v", err)
	}
}

// TestRunHoldsMigrationLockForTheWholeRun proves the lock is not merely taken at
// the first migration. The holder is staged at a later pending migration (every
// version <= 15 is already committed, so the barrier blocks 0016 with 0017-0019
// still ahead), and a pg_locks watcher samples continuously: while the ledger is
// still incomplete the fixed migration key must be held at every sample.
//
// Residual probabilistic limitation: the watcher samples every 2ms, so a gap
// shorter than one sample could be missed. The deterministic blocked phase makes
// the common case exact.
func TestRunHoldsMigrationLockForTheWholeRun(t *testing.T) {
	schema := newMigrationLockSchema(t)
	pool := newMigrationLockPool(t, schema, 2)
	observer := newMigrationLockObserver(t)
	// applyProviderMigrationsUpTo creates the ledger itself with a plain
	// CREATE TABLE, so it must run before newMigrationBarrier.
	applyProviderMigrationsUpTo(t, pool, 15)
	barrier := newMigrationBarrier(t, schema)
	barrier.block()

	total := len(migrationVersionSet(t))

	runCtx, runCancel := context.WithTimeout(context.Background(), migrationLockTestBudget)
	defer runCancel()
	runDone := make(chan error, 1)
	returned := make(chan struct{})
	go func() {
		runDone <- Run(runCtx, pool)
		close(returned)
	}()

	pid := observer.requireBarrierWaiterPID(t, runCtx, barrier.relName(), 20*time.Second)
	lock, ok, err := observer.waitForMigrationLock(runCtx, 10*time.Second)
	if err != nil {
		t.Fatalf("observe the migration advisory lock: %v", err)
	}
	if !ok {
		t.Fatalf("Run holds no session advisory lock under key (%d, %d) while migrating (barrier waiter pid=%d): the M3-0 migration lock is missing",
			migrationLockKey1, migrationLockKey2, pid)
	}
	requireMigrationLockIdentity(t, runCtx, observer, lock)

	watchCtx, watchCancel := context.WithTimeout(context.Background(), migrationLockTestBudget)
	defer watchCancel()

	// Phase 1 (deterministic): Run is provably blocked mid-migration, so the
	// lock must be held at every sample for a full second.
	blockedGaps, err := watchMigrationLock(watchCtx, observer, barrier.relName(), total, nil, time.Second)
	if err != nil {
		t.Fatalf("watch the migration lock while Run is blocked: %v", err)
	}
	if len(blockedGaps) != 0 {
		t.Errorf("migration lock was unheld at %d sample(s) while Run was blocked mid-migration: %+v", len(blockedGaps), blockedGaps)
	}

	// Phase 2: release the barrier and keep watching until Run returns.
	barrier.release()
	tailGaps, err := watchMigrationLock(watchCtx, observer, barrier.relName(), total, returned, 30*time.Second)
	if err != nil {
		t.Fatalf("watch the migration lock until Run returns: %v", err)
	}
	if len(tailGaps) != 0 {
		t.Errorf("migration lock was unheld at %d sample(s) while the ledger was still incomplete: %+v", len(tailGaps), tailGaps)
	}

	if err := <-runDone; err != nil {
		t.Errorf("Run over a database at migration 0015: %v", err)
	}
}

// migrationLockGap records one sample where the ledger was still incomplete but
// the fixed migration key was not held.
type migrationLockGap struct {
	at      time.Time
	applied int
}

// watchMigrationLock samples pg_locks and the ledger every 2ms until `until` is
// closed or timeout elapses. It reports samples where the ledger was still
// incomplete while the migration key was unheld. Sampling only starts counting
// gaps once the key has been seen held, so the window before Run acquires it is
// not a false positive.
func watchMigrationLock(ctx context.Context, observer *migrationLockObserver, relation string, total int, until <-chan struct{}, timeout time.Duration) ([]migrationLockGap, error) {
	deadline := time.Now().Add(timeout)
	var gaps []migrationLockGap
	seenHeld := false
	for {
		select {
		case <-until:
			return gaps, nil
		default:
		}

		locks, err := observer.heldAdvisoryLocks(ctx)
		if err != nil {
			return nil, err
		}
		held := false
		for _, lock := range locks {
			if lock.isMigrationLockKey() {
				held = true
				break
			}
		}
		if held {
			seenHeld = true
		}

		var applied int
		if err := observer.conn.QueryRow(ctx, `SELECT count(*) FROM `+relation).Scan(&applied); err != nil {
			return nil, fmt.Errorf("count ledger rows: %w", err)
		}
		if seenHeld && applied < total && !held {
			gaps = append(gaps, migrationLockGap{at: time.Now(), applied: applied})
		}

		if !time.Now().Before(deadline) {
			return gaps, nil
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// TestRunLeavesNoResidualLockOrContaminatedConnectionInPool checks the
// steady-state contract after a successful Run: nothing is checked out, no
// backend of the pool still holds the lock, and a later replica is a no-op.
func TestRunLeavesNoResidualLockOrContaminatedConnectionInPool(t *testing.T) {
	schema := newMigrationLockSchema(t)
	pool := newMigrationLockPool(t, schema, 4)
	observer := newMigrationLockObserver(t)

	ctx, cancel := context.WithTimeout(context.Background(), migrationLockTestBudget)
	defer cancel()

	if err := Run(ctx, pool); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if n := pool.Stat().AcquiredConns(); n != 0 {
		t.Errorf("pool still holds %d checked-out connection(s) after Run returned", n)
	}
	idle := pool.AcquireAllIdle(ctx)
	if len(idle) == 0 {
		t.Fatal("pool exposed no idle connection after a successful Run")
	}
	for _, conn := range idle {
		var pid int64
		if err := conn.QueryRow(ctx, `SELECT pg_backend_pid()::bigint`).Scan(&pid); err != nil {
			t.Fatalf("read pooled backend pid: %v", err)
		}
		n, err := observer.advisoryLockCountFor(ctx, pid)
		if err != nil {
			t.Fatalf("count advisory locks for pooled backend %d: %v", pid, err)
		}
		if n != 0 {
			t.Errorf("pooled backend %d still holds %d advisory lock(s) after Run returned", pid, n)
		}
		conn.Release()
	}
	if locks := observer.requireHeldAdvisoryLocks(t, ctx); len(locks) != 0 {
		t.Errorf("advisory locks still held after a successful Run: %+v", locks)
	}

	// A third replica must find the ledger complete and be a no-op.
	if err := Run(ctx, pool); err != nil {
		t.Errorf("Run over an already-migrated database: %v", err)
	}
}
