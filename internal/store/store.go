// Package store is the PostgreSQL adapter.
package store

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/thiagoCardoso13/shortlink/internal/link"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

// Store persists links.
type Store struct {
	pool *pgxpool.Pool
}

// Open connects and applies pending migrations.
func Open(ctx context.Context, dsn string, maxConns int32) (*Store, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("parse database url: %w", err)
	}
	if maxConns > 0 {
		cfg.MaxConns = maxConns
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping: %w", err)
	}
	s := &Store{pool: pool}
	if err := s.migrate(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() { s.pool.Close() }

func (s *Store) Ping(ctx context.Context) error { return s.pool.Ping(ctx) }

// migrate applies embedded SQL files in name order, once each. An advisory lock makes two instances starting at
// the same time safe.
func (s *Store) migrate(ctx context.Context) error {
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock(727274)`); err != nil {
		return fmt.Errorf("migrate lock: %w", err)
	}
	defer conn.Exec(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock(727274)`) //nolint:errcheck
	if _, err := conn.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (name text PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	entries, err := fs.ReadDir(migrationFiles, "migrations")
	if err != nil {
		return err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	for _, name := range names {
		var done bool
		if err := conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE name = $1)`, name).Scan(&done); err != nil {
			return fmt.Errorf("migrate %s: %w", name, err)
		}
		if done {
			continue
		}
		sqlText, err := migrationFiles.ReadFile("migrations/" + name)
		if err != nil {
			return err
		}
		tx, err := conn.Begin(ctx)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, string(sqlText)); err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("migrate %s: %w", name, err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO schema_migrations (name) VALUES ($1)`, name); err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("migrate %s: %w", name, err)
		}
		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("migrate %s: %w", name, err)
		}
	}
	return nil
}

// Create inserts a link. It returns link.ErrCodeTaken when the code exists, even if that link has expired and not
// been purged yet: a code is never reassigned behind a user's back.
func (s *Store) Create(ctx context.Context, l link.Link, tokenHash []byte) error {
	_, err := s.pool.Exec(ctx,
		`INSERT INTO links (code, url, token_hash, created_at, expires_at) VALUES ($1, $2, $3, $4, $5)`,
		l.Code, l.URL, tokenHash, l.CreatedAt, l.ExpiresAt)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return link.ErrCodeTaken
	}
	return err
}

// Resolve is the redirect-path lookup: only the columns the redirect needs.
func (s *Store) Resolve(ctx context.Context, code string) (link.Target, error) {
	var t link.Target
	err := s.pool.QueryRow(ctx, `SELECT url, expires_at FROM links WHERE code = $1`, code).Scan(&t.URL, &t.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return link.Target{}, link.ErrNotFound
	}
	return t, err
}

// Get returns the full link including its click count.
func (s *Store) Get(ctx context.Context, code string) (link.Link, error) {
	l := link.Link{Code: code}
	err := s.pool.QueryRow(ctx, `SELECT url, created_at, expires_at, clicks FROM links WHERE code = $1`, code).
		Scan(&l.URL, &l.CreatedAt, &l.ExpiresAt, &l.Clicks)
	if errors.Is(err, pgx.ErrNoRows) {
		return link.Link{}, link.ErrNotFound
	}
	return l, err
}

// Delete removes a link when the token matches. The comparison happens in SQL on the hash, so the token is never
// compared in application memory.
func (s *Store) Delete(ctx context.Context, code string, tokenHash []byte) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM links WHERE code = $1 AND token_hash = $2`, code, tokenHash)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 1 {
		return nil
	}
	var exists bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM links WHERE code = $1)`, code).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return link.ErrForbidden
	}
	return link.ErrNotFound
}

// AddClicks applies a batch of click counts in one statement.
func (s *Store) AddClicks(ctx context.Context, counts map[string]int64) error {
	if len(counts) == 0 {
		return nil
	}
	codes := make([]string, 0, len(counts))
	ns := make([]int64, 0, len(counts))
	for c, n := range counts {
		codes = append(codes, c)
		ns = append(ns, n)
	}
	_, err := s.pool.Exec(ctx,
		`UPDATE links SET clicks = clicks + v.n FROM unnest($1::text[], $2::bigint[]) AS v(code, n) WHERE links.code = v.code`,
		codes, ns)
	return err
}

// PurgeExpired deletes links that expired before the cutoff and returns how many.
func (s *Store) PurgeExpired(ctx context.Context, before time.Time) (int64, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM links WHERE expires_at IS NOT NULL AND expires_at < $1`, before)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// IsUniqueViolation is exported for tests that want to assert on raw errors.
func IsUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}
