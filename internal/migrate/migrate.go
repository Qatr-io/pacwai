// Package migrate applies versioned SQL migrations at startup.
package migrate

import (
	"context"
	"embed"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/*.sql
var fs embed.FS

// Migration is a single versioned up/down pair.
type Migration struct {
	Version int
	Name    string
	UpSQL   string
	DownSQL string
}

// Run applies all pending migrations in order, one transaction each.
func Run(ctx context.Context, pool *pgxpool.Pool) error {
	if _, err := pool.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version int PRIMARY KEY,
		name text NOT NULL,
		applied_at timestamptz NOT NULL DEFAULT now()
	)`); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}
	migs, err := load()
	if err != nil {
		return err
	}
	for _, m := range migs {
		var applied bool
		err := pool.QueryRow(ctx, `SELECT true FROM schema_migrations WHERE version=$1`, m.Version).Scan(&applied)
		if err == nil && applied {
			continue
		}
		if err != pgx.ErrNoRows {
			return fmt.Errorf("check migration %d: %w", m.Version, err)
		}
		tx, err := pool.Begin(ctx)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, m.UpSQL); err != nil {
			tx.Rollback(ctx)
			return fmt.Errorf("apply %04d_%s: %w", m.Version, m.Name, err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO schema_migrations(version,name) VALUES($1,$2)`, m.Version, m.Name); err != nil {
			tx.Rollback(ctx)
			return err
		}
		if err := tx.Commit(ctx); err != nil {
			return err
		}
	}
	return nil
}

// RollbackOne undoes the most recent migration (used by `pacwai migrate down`).
func RollbackOne(ctx context.Context, pool *pgxpool.Pool) error {
	migs, err := load()
	if err != nil {
		return err
	}
	var (
		latest int
		found  bool
	)
	for _, m := range migs {
		var applied bool
		err := pool.QueryRow(ctx, `SELECT true FROM schema_migrations WHERE version=$1`, m.Version).Scan(&applied)
		if err == nil && applied && m.Version > latest {
			latest, found = m.Version, true
		}
	}
	if !found {
		return fmt.Errorf("no applied migrations")
	}
	for i := len(migs) - 1; i >= 0; i-- {
		if migs[i].Version == latest {
			tx, err := pool.Begin(ctx)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, migs[i].DownSQL); err != nil {
				tx.Rollback(ctx)
				return fmt.Errorf("rollback %04d: %w", latest, err)
			}
			if _, err := tx.Exec(ctx, `DELETE FROM schema_migrations WHERE version=$1`, latest); err != nil {
				tx.Rollback(ctx)
				return err
			}
			return tx.Commit(ctx)
		}
	}
	return fmt.Errorf("migration %d not found", latest)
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
