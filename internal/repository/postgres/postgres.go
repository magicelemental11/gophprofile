// Package postgres stores avatar metadata and processed message ids in PostgreSQL.
package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/exaring/otelpgx"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
	"go.opentelemetry.io/otel/trace"

	"github.com/magicelemental11/gophprofile/internal/domain"
	"github.com/magicelemental11/gophprofile/internal/telemetry"
)

type db interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Begin(ctx context.Context) (pgx.Tx, error)
}

// Repository is a PostgreSQL-backed store, safe for concurrent use.
type Repository struct {
	pool *pgxpool.Pool
	db   db
}

// New connects to the database at dsn. Queries made within a recorded span get child spans.
func New(ctx context.Context, dsn string) (*Repository, error) {
	cfg, err := parsePoolConfig(dsn)
	if err != nil {
		return nil, err
	}
	return connect(ctx, cfg)
}

func parsePoolConfig(dsn string) (*pgxpool.Config, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, errors.New("parse DSN: invalid PostgreSQL configuration")
	}
	cfg.ConnConfig.Tracer = otelpgx.NewTracer()
	return cfg, nil
}

func connect(ctx context.Context, cfg *pgxpool.Config) (*Repository, error) {
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping: %w", err)
	}
	return &Repository{pool: pool, db: pool}, nil
}

// Close releases all database connections.
func (r *Repository) Close() {
	r.pool.Close()
}

// Ping checks that the database answers.
func (r *Repository) Ping(ctx context.Context) error {
	return r.pool.Ping(ctx)
}

const tracerName = "github.com/magicelemental11/gophprofile/internal/repository/postgres"

func startTx(ctx context.Context, op, avatarID string) (context.Context, trace.Span) {
	return otel.Tracer(tracerName).Start(ctx, "postgres."+op, trace.WithAttributes(
		semconv.DBSystemNamePostgreSQL,
		attribute.String("avatar_id", avatarID),
	))
}

func endTx(span trace.Span, err error) {
	telemetry.End(span, err, func(err error) bool { return errors.Is(err, domain.ErrNotFound) })
}
