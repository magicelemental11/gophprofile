//go:build integration

package postgres

import (
	"context"
	"log"
	"log/slog"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/magicelemental11/gophprofile/migrations"
)

var testDSN string

func TestMain(m *testing.M) {
	ctx := context.Background()
	c, err := tcpostgres.Run(ctx, "postgres:17-alpine",
		tcpostgres.WithDatabase("gophprofile"),
		tcpostgres.WithUsername("gopher"),
		tcpostgres.WithPassword("gopher"),
		tcpostgres.BasicWaitStrategies(),
	)
	if err != nil {
		log.Fatalf("start postgres: %v", err)
	}
	testDSN, err = c.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		log.Fatalf("dsn: %v", err)
	}
	code := m.Run()
	_ = c.Terminate(ctx)
	os.Exit(code)
}

func newTestRepo(t *testing.T) *Repository {
	t.Helper()
	ctx := context.Background()
	r, err := New(ctx, testDSN)
	require.NoError(t, err)
	t.Cleanup(r.Close)
	require.NoError(t, r.Migrate())
	_, err = r.pool.Exec(ctx, `TRUNCATE avatars, processed_messages, outbox`)
	require.NoError(t, err)
	return r
}

func TestMigrateIdempotent(t *testing.T) {
	r := newTestRepo(t)
	require.NoError(t, r.Migrate())
	require.NoError(t, r.Ping(context.Background()))

	var n int
	err := r.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.tables WHERE table_name IN ('avatars', 'processed_messages', 'outbox')`).Scan(&n)
	require.NoError(t, err)
	require.Equal(t, 3, n)
}

func TestMigrateFreshDatabase(t *testing.T) {
	ctx := context.Background()
	admin := newTestRepo(t)
	_, err := admin.pool.Exec(ctx, `CREATE DATABASE fresh`)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = admin.pool.Exec(ctx, `DROP DATABASE fresh WITH (FORCE)`) })

	dsn, err := url.Parse(testDSN)
	require.NoError(t, err)
	dsn.Path = "/fresh"
	r, err := Open(ctx, dsn.String(), 10*time.Second, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	t.Cleanup(r.Close)

	v, dirty, err := r.SchemaVersion(ctx)
	require.NoError(t, err)
	require.Zero(t, v)
	require.False(t, dirty)
	require.ErrorIs(t, r.CheckSchema(ctx), ErrSchemaNotReady)

	latest, err := migrations.Latest()
	require.NoError(t, err)
	for range 2 {
		require.NoError(t, r.Migrate())
		v, dirty, err = r.SchemaVersion(ctx)
		require.NoError(t, err)
		require.Equal(t, latest, v)
		require.False(t, dirty)
	}
	require.NoError(t, r.CheckSchema(ctx))
}
