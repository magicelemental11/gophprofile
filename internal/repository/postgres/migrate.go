package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"time"

	"github.com/golang-migrate/migrate/v4"
	pgmigrate "github.com/golang-migrate/migrate/v4/database/postgres"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgconn/ctxwatch"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/magicelemental11/gophprofile/migrations"
)

// MigrationTimeout bounds schema changes independently of the connection retry budget.
const MigrationTimeout = 3 * time.Minute

// Migrate applies the embedded migrations on a dedicated PostgreSQL session.
func (r *Repository) Migrate(ctx context.Context) error {
	return r.withMigrator(ctx, func(m *migrate.Migrate) error {
		if err := m.Up(); err != nil && !errors.Is(err, migrate.ErrNoChange) {
			return fmt.Errorf("apply migrations: %w", err)
		}
		return nil
	})
}

// ErrUnknownVersion means the version is not one of the embedded migrations.
var ErrUnknownVersion = errors.New("unknown schema version")

// Force records the repaired schema version without applying migration SQL.
func (r *Repository) Force(ctx context.Context, version int) error {
	latest, err := migrations.Latest()
	if err != nil {
		return err
	}
	if version < 0 || version > int(latest) {
		return fmt.Errorf("%w: %d, embedded migrations go up to %d", ErrUnknownVersion, version, latest)
	}
	return r.withMigrator(ctx, func(m *migrate.Migrate) error {
		if err := m.Force(version); err != nil {
			return fmt.Errorf("force schema version: %w", err)
		}
		return nil
	})
}

func (r *Repository) withMigrator(ctx context.Context, fn func(*migrate.Migrate) error) error {
	ctx, cancel := context.WithTimeout(ctx, MigrationTimeout)
	defer cancel()
	src, err := iofs.New(migrations.FS, ".")
	if err != nil {
		return fmt.Errorf("open migrations: %w", err)
	}
	defer src.Close()
	cfg := r.pool.Config().ConnConfig
	cfg.RuntimeParams["lock_timeout"] = "5s"
	cfg.RuntimeParams["statement_timeout"] = "20s"
	cfg.BuildContextWatcherHandler = func(c *pgconn.PgConn) ctxwatch.Handler {
		return &pgconn.CancelRequestContextWatcherHandler{Conn: c, DeadlineDelay: 3 * time.Second}
	}
	db := sql.OpenDB(migrationConnector{Connector: stdlib.GetConnector(*cfg), ctx: ctx})
	db.SetMaxIdleConns(0)
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("connect migration session: %w", err)
	}
	defer conn.Close()
	driver, err := pgmigrate.WithConnection(ctx, conn, &pgmigrate.Config{})
	if err != nil {
		return fmt.Errorf("create migration driver: %w", err)
	}
	m, err := migrate.NewWithInstance("iofs", src, "postgres", driver)
	if err != nil {
		return fmt.Errorf("create migrator: %w", err)
	}
	m.LockTimeout = MigrationTimeout + 5*time.Second
	return fn(m)
}

type migrationConnector struct {
	driver.Connector
	ctx context.Context
}

func (c migrationConnector) Connect(_ context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(c.ctx)
	if err != nil {
		return nil, err
	}
	return migrationConn{Conn: conn.(*stdlib.Conn), ctx: c.ctx}, nil
}

type migrationConn struct {
	*stdlib.Conn
	ctx context.Context
}

func (c migrationConn) ExecContext(_ context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	return c.Conn.ExecContext(c.ctx, q, args)
}

func (c migrationConn) QueryContext(_ context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	return c.Conn.QueryContext(c.ctx, q, args)
}

func (c migrationConn) BeginTx(_ context.Context, opts driver.TxOptions) (driver.Tx, error) {
	return c.Conn.BeginTx(c.ctx, opts)
}
