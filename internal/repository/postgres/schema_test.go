package postgres

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/magicelemental11/gophprofile/migrations"
)

func TestSchemaVersion(t *testing.T) {
	r, db := newFakeRepo(t)
	db.expect(result{rows: [][]any{{int64(3), true}}})

	v, dirty, err := r.SchemaVersion(context.Background())
	require.NoError(t, err)
	assert.Equal(t, uint(3), v)
	assert.True(t, dirty)
	db.lastSQL(t, `FROM schema_migrations`)
}

func TestSchemaVersionNeverMigrated(t *testing.T) {
	r, db := newFakeRepo(t)
	db.expect(result{err: &pgconn.PgError{Code: undefinedTable}})
	db.expect(result{})

	for range 2 {
		v, dirty, err := r.SchemaVersion(context.Background())
		require.NoError(t, err)
		assert.Zero(t, v)
		assert.False(t, dirty)
	}
}

func TestSchemaVersionError(t *testing.T) {
	r, db := newFakeRepo(t)
	db.expect(result{err: errDB})
	db.expect(result{rows: [][]any{{int64(-1), false}}})

	_, _, err := r.SchemaVersion(context.Background())
	assert.ErrorIs(t, err, errDB)
	_, _, err = r.SchemaVersion(context.Background())
	assert.ErrorContains(t, err, "negative version")
}

func TestCheckSchema(t *testing.T) {
	latest, err := migrations.Latest()
	require.NoError(t, err)

	tests := map[string]struct {
		res  result
		want error
	}{
		"current":  {res: result{rows: [][]any{{int64(latest), false}}}},
		"newer":    {res: result{rows: [][]any{{int64(latest + 1), false}}}},
		"outdated": {res: result{rows: [][]any{{int64(latest - 1), false}}}, want: ErrSchemaNotReady},
		"empty":    {res: result{err: &pgconn.PgError{Code: undefinedTable}}, want: ErrSchemaNotReady},
		"dirty":    {res: result{rows: [][]any{{int64(latest), true}}}, want: ErrSchemaNotReady},
		"db error": {res: result{err: errDB}, want: errDB},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			r, db := newFakeRepo(t)
			db.expect(tt.res)
			err := r.CheckSchema(context.Background())
			if tt.want == nil {
				assert.NoError(t, err)
				return
			}
			assert.ErrorIs(t, err, tt.want)
		})
	}
}

func TestOpenGivesUpAfterWait(t *testing.T) {
	start := time.Now()
	_, err := Open(context.Background(), "postgres://nobody@127.0.0.1:1/none?connect_timeout=1", 700*time.Millisecond, slog.New(slog.DiscardHandler))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "database not ready after 700ms")
	assert.Less(t, time.Since(start), 3*time.Second)
}

func TestOpenBadDSNFailsAtOnce(t *testing.T) {
	start := time.Now()
	const password = "test-password"
	dsn := "host=127.0.0.1 port=x user=app password = " + password
	_, err := Open(context.Background(), dsn, time.Minute, slog.New(slog.DiscardHandler))
	require.ErrorContains(t, err, "parse DSN")
	assert.NotContains(t, err.Error(), password)
	assert.Less(t, time.Since(start), time.Second)
}

func TestForceRejectsUnknownVersion(t *testing.T) {
	latest, err := migrations.Latest()
	require.NoError(t, err)
	r, _ := newFakeRepo(t)

	for _, v := range []int{-1, int(latest) + 1} {
		assert.ErrorIs(t, r.Force(t.Context(), v), ErrUnknownVersion, "version %d", v)
	}
}
