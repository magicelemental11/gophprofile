// Command migrate applies the database migrations embedded in the binary.
package main

import (
	"context"
	"log"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/magicelemental11/gophprofile/internal/config"
	"github.com/magicelemental11/gophprofile/internal/logger"
	"github.com/magicelemental11/gophprofile/internal/repository/postgres"
)

const serviceName = "gophprofile-migrate"

var version = "dev"

func main() {
	cfg, err := config.LoadMigrate(os.Args[1:])
	if err != nil {
		log.Fatal(err)
	}
	lg, err := logger.New(os.Stdout, cfg.LogLevel, serviceName, "")
	if err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	err = run(ctx, cfg, lg)
	stop()
	if err != nil {
		lg.Error("migration failed", slog.Any("error", err))
		os.Exit(1)
	}
}

func run(ctx context.Context, cfg config.Migrate, lg *slog.Logger) error {
	repo, err := postgres.Open(ctx, cfg.DatabaseDSN, cfg.Wait, lg)
	if err != nil {
		return err
	}
	defer repo.Close()
	ctx, cancel := context.WithTimeout(ctx, postgres.MigrationTimeout)
	defer cancel()
	from, dirty, err := readSchemaVersion(ctx, repo)
	if err != nil {
		return err
	}
	if cfg.Force >= 0 {
		lg.WarnContext(ctx, "forcing schema version", slog.Uint64("from", uint64(from)), slog.Bool("dirty", dirty), slog.Int("to", cfg.Force))
		return repo.Force(ctx, cfg.Force)
	}
	lg.InfoContext(ctx, "migrating", slog.String("app_version", version), slog.Uint64("schema_version", uint64(from)), slog.Bool("dirty", dirty))
	if err := repo.Migrate(ctx); err != nil {
		return err
	}
	to, _, err := readSchemaVersion(ctx, repo)
	if err != nil {
		return err
	}
	if to == from {
		lg.InfoContext(ctx, "no change", slog.Uint64("schema_version", uint64(to)))
		return nil
	}
	lg.InfoContext(ctx, "migrations applied", slog.Uint64("from", uint64(from)), slog.Uint64("to", uint64(to)))
	return nil
}

func readSchemaVersion(ctx context.Context, repo *postgres.Repository) (uint, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return repo.SchemaVersion(ctx)
}
