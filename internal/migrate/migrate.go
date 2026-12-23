// Package migrate applies versioned SQL migrations at startup.
package migrate

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/*.sql
var fs embed.FS

const (
	// migrationAdvisoryKey1 and migrationAdvisoryKey2 are the fixed two-integer
	// session advisory-lock key that serialises migration runs across replicas:
	// 1346454359 is 0x50414357, the ASCII bytes "PACW", and 1 is the lock
	// version. PostgreSQL reports the two-integer form pg_advisory_lock(k1, k2)
	// with objsubid=2, which keeps it distinct from the audit's single-bigint
	// hashtext('pacwai-audit') key (reported with objsubid=1) and from the
	// session-lease (hashtext(user), hashtext(project)) pairs, which share
	// objsubid=2 but not these values: a hashtext collision can only serialise
	// work, never confuse the ledger.
	//
	// They are int32 because PostgreSQL's two-integer advisory-lock family takes
	// (integer, integer); the single-bigint family takes (bigint).
	migrationAdvisoryKey1 int32 = 1346454359
	migrationAdvisoryKey2 int32 = 1

	// migrationLockTimeoutEnv bounds how long a replica waits for the migration
	// lock before giving up. It is read as a Go duration.
	migrationLockTimeoutEnv = "PACWAI_MIGRATION_LOCK_TIMEOUT"

	// migrationLockDefaultTimeout is the wait budget used when the knob is unset.
	migrationLockDefaultTimeout = 240 * time.Second

	// migrationLockMinBackoff and migrationLockMaxBackoff bound the backoff of
	// the pg_try_advisory_lock retry loop.
	migrationLockMinBackoff = 25 * time.Millisecond
	migrationLockMaxBackoff = 250 * time.Millisecond

	// migrationCleanupTimeout bounds the unlock and the rollback of a failed
	// migration, so cleanup still runs after a cancelled run without being able
	// to hang it.
	migrationCleanupTimeout = 10 * time.Second
)

// Migration is a single versioned up/down pair.
type Migration struct {
	Version int
	Name    string
	UpSQL   string
	DownSQL string
}

// Run applies all pending migrations in order, one transaction each.
//
// Runs are serialised across replicas by a session advisory lock held on one
// dedicated connection for the whole run. A replica that cannot take the lock
// waits for the configured budget and then fails with a distinctive timeout
// error; a replica whose lock connection dies aborts instead of silently
// continuing on another pooled connection.
func Run(ctx context.Context, pool *pgxpool.Pool) error {
	// The migration SQL is read before the lock is taken, so nothing touches the
	// database until this replica owns the migration lock.
	migrations, err := load()
	if err != nil {
		return err
	}
	lockTimeout, err := migrationLockWaitBudget()
	if err != nil {
		return err
	}

	session, err := lockMigrations(ctx, pool, lockTimeout)
	if err != nil {
		return err
	}
	return session.finish(applyMigrations(ctx, session.conn, migrations))
}

// migrationLockWaitBudget reads PACWAI_MIGRATION_LOCK_TIMEOUT as a Go duration.
// A malformed or non-positive value is a configuration error: silently falling
// back to the default would turn a typo into a startup that only looks hung.
func migrationLockWaitBudget() (time.Duration, error) {
	raw := strings.TrimSpace(os.Getenv(migrationLockTimeoutEnv))
	if raw == "" {
		return migrationLockDefaultTimeout, nil
	}
	timeout, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("%s=%q is not a valid Go duration (for example %q): %w",
			migrationLockTimeoutEnv, raw, "240s", err)
	}
	if timeout <= 0 {
		return 0, fmt.Errorf("%s=%q must be a positive duration", migrationLockTimeoutEnv, raw)
	}
	return timeout, nil
}

// migrationLockWaitTimeoutError reports that a replica gave up waiting for the
// migration advisory lock. It is deliberately distinctive: an expired startup
// wait must never be mistaken for an ordinary migration failure.
type migrationLockWaitTimeoutError struct {
	timeout time.Duration
}

func (e *migrationLockWaitTimeoutError) Error() string {
	return fmt.Sprintf("timed out after %s waiting for the migration lock (advisory lock %d, %d); another replica is running migrations",
		e.timeout, migrationAdvisoryKey1, migrationAdvisoryKey2)
}

// migrationLockSession owns the dedicated connection Run holds for as long as it
// needs the migration advisory lock. It guarantees the connection is either
// returned to the pool with no advisory lock held or destroyed, and never
// released while it may still be locked.
type migrationLockSession struct {
	conn *pgxpool.Conn
	// locked reports whether pg_try_advisory_lock definitively granted the lock.
	locked bool
	// settled reports whether the connection was already released or destroyed.
	settled bool
}

// lockMigrations takes the dedicated connection and the migration advisory lock
// on it. The connection is retained for the whole run: every ledger read and
// every migration transaction runs on that one session.
func lockMigrations(ctx context.Context, pool *pgxpool.Pool, timeout time.Duration) (*migrationLockSession, error) {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return nil, fmt.Errorf("acquire the migration connection: %w", err)
	}
	session := &migrationLockSession{conn: conn}
	if err := session.lock(ctx, timeout); err != nil {
		return nil, err
	}
	return session, nil
}

// lock takes the session advisory lock on the dedicated connection.
//
// PostgreSQL's blocking pg_advisory_lock cannot be interrupted from the client
// and is not bounded by lock_timeout, so the wait is driven by
// pg_try_advisory_lock plus a backoff, bounded both by the configured budget and
// by the caller's context.
func (s *migrationLockSession) lock(ctx context.Context, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	backoff := migrationLockMinBackoff
	for {
		if err := ctx.Err(); err != nil {
			return s.interrupted(err)
		}

		var granted bool
		err := s.conn.QueryRow(ctx,
			`SELECT pg_try_advisory_lock($1::integer, $2::integer)`,
			migrationAdvisoryKey1, migrationAdvisoryKey2).Scan(&granted)
		if err != nil {
			// The server-side outcome is unknown: the lock may have been granted
			// just before the failure. Fail closed and destroy the session.
			s.destroy()
			return fmt.Errorf("acquire the migration lock (%d, %d): %w",
				migrationAdvisoryKey1, migrationAdvisoryKey2, err)
		}
		if granted {
			s.locked = true
			return nil
		}

		// A definitive false: another replica is migrating. Retry until the
		// budget or the context ends.
		remaining := time.Until(deadline)
		if remaining <= 0 {
			// The server answered false on every attempt and this replica never
			// held the lock, so the connection is safe to hand back.
			s.release()
			return &migrationLockWaitTimeoutError{timeout: timeout}
		}
		wait := backoff
		if wait > remaining {
			wait = remaining
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return s.interrupted(ctx.Err())
		case <-timer.C:
		}
		if backoff < migrationLockMaxBackoff {
			backoff *= 2
		}
	}
}

// interrupted reports that the wait ended because the caller's context ended.
// The server-side outcome is then unknown, so the session is destroyed rather
// than returned to the pool.
func (s *migrationLockSession) interrupted(cause error) error {
	s.destroy()
	return fmt.Errorf("wait for the migration lock (%d, %d) was interrupted: %w",
		migrationAdvisoryKey1, migrationAdvisoryKey2, cause)
}

// unlock releases the session advisory lock on the very connection that took it,
// with a context independent of the run so a cancelled run still cleans up.
func (s *migrationLockSession) unlock() error {
	cleanCtx, cancel := context.WithTimeout(context.Background(), migrationCleanupTimeout)
	defer cancel()

	var released bool
	err := s.conn.QueryRow(cleanCtx,
		`SELECT pg_advisory_unlock($1::integer, $2::integer)`,
		migrationAdvisoryKey1, migrationAdvisoryKey2).Scan(&released)
	if err != nil {
		return fmt.Errorf("release the migration lock (%d, %d): %w",
			migrationAdvisoryKey1, migrationAdvisoryKey2, err)
	}
	if !released {
		return fmt.Errorf("release the migration lock (%d, %d): the server did not hold it",
			migrationAdvisoryKey1, migrationAdvisoryKey2)
	}
	return nil
}

// finish ends the run: it releases the migration lock and hands the dedicated
// connection back to its pool, or destroys the connection when the unlock cannot
// be proven. cause is the error that ended the run, if any, and is preserved.
func (s *migrationLockSession) finish(cause error) error {
	if s.locked {
		if err := s.unlock(); err != nil {
			// The lock may still be held: never hand this session back to the
			// pool, take it out of the pool and close it instead.
			s.destroy()
			if cause != nil {
				return fmt.Errorf("%w; releasing the migration lock: %v", cause, err)
			}
			return err
		}
	}
	s.release()
	return cause
}

// release returns the connection to the pool, at most once.
func (s *migrationLockSession) release() {
	if s.settled {
		return
	}
	s.settled = true
	s.conn.Release()
}

// destroy takes the connection out of the pool and closes it. This is the only
// safe way to discard a session that may still hold the advisory lock: releasing
// it would hand a locked connection to the next replica.
func (s *migrationLockSession) destroy() {
	if s.settled {
		return
	}
	s.settled = true

	closeCtx, cancel := context.WithTimeout(context.Background(), migrationCleanupTimeout)
	defer cancel()
	// The connection is being discarded, so a close failure carries no decision
	// the caller can act on; the error that caused the destroy does.
	_ = s.conn.Hijack().Close(closeCtx)
}

// applyMigrations creates the ledger if needed and applies every pending
// migration on conn, one transaction each. conn must already hold the migration
// advisory lock: every statement here, the ledger insert included, runs on that
// one session so no other replica can interleave with it.
func applyMigrations(ctx context.Context, conn *pgxpool.Conn, migrations []Migration) error {
	if _, err := conn.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version int PRIMARY KEY,
		name text NOT NULL,
		applied_at timestamptz NOT NULL DEFAULT now()
	)`); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}

	for _, m := range migrations {
		var applied bool
		err := conn.QueryRow(ctx, `SELECT true FROM schema_migrations WHERE version=$1`, m.Version).Scan(&applied)
		if err == nil && applied {
			continue
		}
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("check migration %d: %w", m.Version, err)
		}

		tx, err := conn.BeginTx(ctx, pgx.TxOptions{})
		if err != nil {
			return fmt.Errorf("begin %04d_%s: %w", m.Version, m.Name, err)
		}
		if _, err := tx.Exec(ctx, m.UpSQL); err != nil {
			rollbackTx(ctx, tx)
			return fmt.Errorf("apply %04d_%s: %w", m.Version, m.Name, err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO schema_migrations(version,name) VALUES($1,$2)`, m.Version, m.Name); err != nil {
			rollbackTx(ctx, tx)
			return fmt.Errorf("record %04d_%s: %w", m.Version, m.Name, err)
		}
		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("commit %04d_%s: %w", m.Version, m.Name, err)
		}
	}
	return nil
}

// rollbackTx abandons a failed migration transaction. It uses a context that
// outlives the run so a cancelled run still leaves the session clean before the
// session is released or destroyed.
func rollbackTx(ctx context.Context, tx pgx.Tx) {
	cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), migrationCleanupTimeout)
	defer cancel()
	_ = tx.Rollback(cleanCtx)
}

func load() ([]Migration, error) {
	entries, err := fs.ReadDir("migrations")
	if err != nil {
		return nil, err
	}
	byVersion := map[int]*Migration{}
	for _, e := range entries {
		name := e.Name()
		var ext string
		switch {
		case strings.HasSuffix(name, ".up.sql"):
			ext = "up"
		case strings.HasSuffix(name, ".down.sql"):
			ext = "down"
		default:
			continue
		}
		base := strings.TrimSuffix(strings.TrimSuffix(name, ".up.sql"), ".down.sql")
		sep := strings.Index(base, "_")
		if sep < 0 {
			continue
		}
		v, err := strconv.Atoi(base[:sep])
		if err != nil {
			continue
		}
		m := byVersion[v]
		if m == nil {
			m = &Migration{Version: v, Name: base[sep+1:]}
			byVersion[v] = m
		} else if m.Name != base[sep+1:] {
			// Two files claiming the same version would silently drop one
			// of them — fail loudly instead. (Same name = the up/down pair
			// of one migration; distinct files sharing a version always
			// have distinct base names.)
			return nil, fmt.Errorf("duplicate migration version %04d (%s and %s)", v, m.Name, base[sep+1:])
		}
		data, err := fs.ReadFile("migrations/" + name)
		if err != nil {
			return nil, err
		}
		if ext == "up" {
			m.UpSQL = string(data)
		} else {
			m.DownSQL = string(data)
		}
	}
	out := make([]Migration, 0, len(byVersion))
	for _, m := range byVersion {
		if m.UpSQL == "" {
			return nil, fmt.Errorf("migration %d: missing .up.sql", m.Version)
		}
		if m.DownSQL == "" {
			return nil, fmt.Errorf("migration %d: missing .down.sql", m.Version)
		}
		out = append(out, *m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Version < out[j].Version })
	return out, nil
}
