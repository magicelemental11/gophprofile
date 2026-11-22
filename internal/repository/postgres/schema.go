package postgres

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/magicelemental11/gophprofile/migrations"
)

const (
	undefinedTable = "42P01"
	openBaseDelay  = 500 * time.Millisecond
	openMaxDelay   = 5 * time.Second
)

// ErrSchemaNotReady means the database schema is behind the migrations embedded in the binary
// or was left dirty by a failed migration.
var ErrSchemaNotReady = errors.New("database schema is not ready")

// Open is New that keeps retrying until the database answers or wait runs out.
func Open(ctx context.Context, dsn string, wait time.Duration, log *slog.Logger) (*Repository, error) {
	if _, err := pgxpool.ParseConfig(dsn); err != nil {
		return nil, fmt.Errorf("parse DSN: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	delay := openBaseDelay
	for {
		r, err := New(ctx, dsn)
		if err == nil {
			return r, nil
		}
		log.WarnContext(ctx, "database not ready, retrying", slog.Duration("delay", delay), slog.Any("error", err))
		t := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, fmt.Errorf("database not ready after %s: %w", wait, err)
		case <-t.C:
		}
		delay = min(delay*2, openMaxDelay)
	}
}

// SchemaVersion returns the applied migration version and whether the last migration failed
// halfway; a database never migrated has version 0.
func (r *Repository) SchemaVersion(ctx context.Context) (version uint, dirty bool, err error) {
	var v int64
	err = r.db.QueryRow(ctx, `SELECT version, dirty FROM schema_migrations LIMIT 1`).Scan(&v, &dirty)
	var pgErr *pgconn.PgError
	switch {
	case errors.Is(err, pgx.ErrNoRows), errors.As(err, &pgErr) && pgErr.Code == undefinedTable:
		return 0, false, nil
	case err != nil:
		return 0, false, fmt.Errorf("read schema version: %w", err)
	case v < 0:
		return 0, false, fmt.Errorf("read schema version: negative version %d", v)
	}
	return uint(v), dirty, nil
}

// CheckSchema returns ErrSchemaNotReady unless the schema is clean and at least at the newest
// embedded migration. A newer schema is accepted, so old replicas keep working during an upgrade.
func (r *Repository) CheckSchema(ctx context.Context) error {
	want, err := migrations.Latest()
	if err != nil {
		return err
	}
	v, dirty, err := r.SchemaVersion(ctx)
	switch {
	case err != nil:
		return err
	case dirty:
		return fmt.Errorf("%w: version %d is dirty after a failed migration, fix it and run migrate", ErrSchemaNotReady, v)
	case v < want:
		return fmt.Errorf("%w: version %d, need %d, run migrate", ErrSchemaNotReady, v, want)
	}
	return nil
}
