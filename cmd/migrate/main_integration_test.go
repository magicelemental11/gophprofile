//go:build integration

package main

import (
	"bytes"
	"context"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4/database"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
)

func TestMigrateCommand(t *testing.T) {
	ctx := t.Context()
	binary := filepath.Join(t.TempDir(), "migrate")
	build, err := exec.CommandContext(ctx, "go", "build", "-o", binary, ".").CombinedOutput()
	require.NoError(t, err, "%s", build)
	pg, err := tcpostgres.Run(ctx, "postgres:17-alpine", tcpostgres.BasicWaitStrategies())
	testcontainers.CleanupContainer(t, pg)
	require.NoError(t, err)
	dsn, err := pg.ConnectionString(ctx, "sslmode=disable", "application_name=migrate-command-test")
	require.NoError(t, err)
	admin, err := pgx.Connect(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close(context.Background()) })

	run := func(t *testing.T, budget time.Duration, args ...string) (string, error) {
		t.Helper()
		ctx, cancel := context.WithTimeout(ctx, budget)
		defer cancel()
		start := time.Now()
		cmd := exec.CommandContext(ctx, binary, args...)
		cmd.Env = []string{"DATABASE_DSN=" + dsn}
		out, err := cmd.CombinedOutput()
		t.Logf("migrate %v exited in %s (status %v): %s", args, time.Since(start), err, out)
		require.NoError(t, ctx.Err(), "migrator did not terminate on its own")
		return string(out), err
	}
	assertVersion := func(t *testing.T, version int, dirty bool) {
		t.Helper()
		var got int
		var isDirty bool
		require.NoError(t, admin.QueryRow(t.Context(), `SELECT version, dirty FROM schema_migrations`).Scan(&got, &isDirty))
		require.Equal(t, version, got)
		require.Equal(t, dirty, isDirty)
	}
	prepareLongMigration := func(t *testing.T) {
		t.Helper()
		_, err := admin.Exec(t.Context(), `ALTER TABLE outbox DROP COLUMN trace_context;
			UPDATE schema_migrations SET version=2;
			CREATE FUNCTION slow_ddl() RETURNS event_trigger LANGUAGE plpgsql AS $$ BEGIN PERFORM pg_sleep(120); END; $$;
			CREATE EVENT TRIGGER migration_delay ON ddl_command_start WHEN TAG IN ('ALTER TABLE') EXECUTE FUNCTION slow_ddl()`)
		require.NoError(t, err)
		t.Cleanup(func() {
			_, err := admin.Exec(context.Background(), `DROP EVENT TRIGGER migration_delay; DROP FUNCTION slow_ddl()`)
			require.NoError(t, err)
			out, err := run(t, 8*time.Second, "-force", "2")
			require.NoError(t, err, "%s", out)
			out, err = run(t, 8*time.Second)
			require.NoError(t, err, "%s", out)
		})
	}
	migrationSleeping := func(ctx context.Context) (bool, error) {
		var sleeping bool
		err := admin.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE application_name='migrate-command-test' AND wait_event='PgSleep')`).Scan(&sleeping)
		return sleeping, err
	}
	assertNoRunningDDL := func(t *testing.T) {
		t.Helper()
		sleeping, err := migrationSleeping(t.Context())
		require.NoError(t, err)
		require.False(t, sleeping)
	}
	out, err := run(t, 8*time.Second)
	require.NoError(t, err, "%s", out)
	require.Contains(t, out, "migrations applied")
	assertVersion(t, 3, false)
	out, err = run(t, 8*time.Second)
	require.NoError(t, err, "%s", out)
	require.Contains(t, out, "no change")

	t.Run("force waits only a bounded time for the migration advisory lock", func(t *testing.T) {
		var db string
		require.NoError(t, admin.QueryRow(t.Context(), `SELECT current_database()`).Scan(&db))
		key, err := database.GenerateAdvisoryLockId(db, "public", "schema_migrations")
		require.NoError(t, err)
		_, err = admin.Exec(t.Context(), `SELECT pg_advisory_lock($1)`, key)
		require.NoError(t, err)
		defer func() { _, _ = admin.Exec(context.Background(), `SELECT pg_advisory_unlock($1)`, key) }()
		out, err := run(t, 9*time.Second, "-force", "2")
		require.Error(t, err)
		require.Contains(t, out, "lock timeout")
		assertVersion(t, 3, false)
	})
	t.Run("force bounds the preliminary schema version read", func(t *testing.T) {
		tx, err := admin.Begin(t.Context())
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(context.Background()) }()
		_, err = tx.Exec(t.Context(), `LOCK TABLE schema_migrations IN ACCESS EXCLUSIVE MODE`)
		require.NoError(t, err)
		out, err := run(t, 9*time.Second, "-force", "2")
		require.Error(t, err)
		require.Contains(t, out, "read schema version")
		require.NoError(t, tx.Rollback(t.Context()))
		assertVersion(t, 3, false)
	})
	t.Run("long DDL reaches PostgreSQL statement timeout and leaves a dirty version", func(t *testing.T) {
		prepareLongMigration(t)
		out, err := run(t, 30*time.Second)
		require.Error(t, err)
		require.Contains(t, out, "statement timeout")
		assertNoRunningDDL(t)
		assertVersion(t, 3, true)
	})
	t.Run("SIGTERM cancels SQL without waiting for the statement timeout", func(t *testing.T) {
		prepareLongMigration(t)
		ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, binary)
		var logs bytes.Buffer
		cmd.Stdout, cmd.Stderr = &logs, &logs
		cmd.Env = []string{"DATABASE_DSN=" + dsn}
		require.NoError(t, cmd.Start())
		defer func() {
			if cmd.ProcessState == nil {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
			}
		}()
		require.Eventually(t, func() bool {
			sleeping, err := migrationSleeping(ctx)
			return err == nil && sleeping
		}, 5*time.Second, 25*time.Millisecond)
		start := time.Now()
		require.NoError(t, cmd.Process.Signal(syscall.SIGTERM))
		err := cmd.Wait()
		t.Logf("migrate PID %d exited after SIGTERM in %s: %v\n%s", cmd.Process.Pid, time.Since(start), err, logs.String())
		var exit *exec.ExitError
		require.ErrorAs(t, err, &exit)
		require.Equal(t, 1, exit.ExitCode())
		require.Less(t, time.Since(start), 5*time.Second)
		assertNoRunningDDL(t)
		assertVersion(t, 3, true)
	})
}
