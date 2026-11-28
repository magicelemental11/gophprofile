// Command server runs the GophProfile HTTP API and web interface.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/magicelemental11/gophprofile/internal/breaker"
	"github.com/magicelemental11/gophprofile/internal/broker/rabbitmq"
	"github.com/magicelemental11/gophprofile/internal/config"
	"github.com/magicelemental11/gophprofile/internal/handlers"
	"github.com/magicelemental11/gophprofile/internal/health"
	"github.com/magicelemental11/gophprofile/internal/logger"
	"github.com/magicelemental11/gophprofile/internal/metrics"
	"github.com/magicelemental11/gophprofile/internal/repository/postgres"
	"github.com/magicelemental11/gophprofile/internal/service"
	"github.com/magicelemental11/gophprofile/internal/storage/s3"
	"github.com/magicelemental11/gophprofile/internal/telemetry"
)

const (
	serviceName     = "gophprofile-server"
	flushTimeout    = 5 * time.Second
	ioTimeout       = 2 * time.Minute
	idleTimeout     = 2 * time.Minute
	statsTimeout    = 2 * time.Second
	storageTopUsers = 10
	relayInterval   = time.Second
)

var version = "dev"

func main() {
	cfg, err := config.LoadServer(os.Args[1:])
	if err != nil {
		log.Fatal(err)
	}
	lg, err := logger.New(os.Stdout, cfg.LogLevel, serviceName, cfg.PodName)
	if err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	err = run(ctx, cfg, lg)
	stop()
	if err != nil {
		lg.Error("server stopped", slog.Any("error", err))
		os.Exit(1)
	}
}

func run(ctx context.Context, cfg config.Server, lg *slog.Logger) error {
	flushTraces, err := telemetry.Setup(ctx, telemetry.Config{ServiceName: serviceName, Version: version, Endpoint: cfg.OTLPEndpoint, SampleRatio: cfg.TraceSampleRatio})
	if err != nil {
		return err
	}
	defer func() {
		flushCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), flushTimeout)
		defer cancel()
		if err := flushTraces(flushCtx); err != nil {
			lg.WarnContext(flushCtx, "flush traces", slog.Any("error", err))
		}
	}()

	web, err := handlers.NewWeb(os.DirFS(cfg.WebDir))
	if err != nil {
		return err
	}
	repo, err := postgres.New(ctx, cfg.DatabaseDSN)
	if err != nil {
		return fmt.Errorf("database: %w", err)
	}
	defer repo.Close()
	if cfg.MigrateOnStart {
		err = repo.Migrate()
	} else {
		err = repo.CheckSchema(ctx)
	}
	if err != nil {
		return err
	}
	storageBreaker := breaker.New("s3", breaker.Settings{Logger: lg})
	brokerBreaker := breaker.New("broker", breaker.Settings{Logger: lg})
	store, err := s3.New(ctx, cfg.S3, storageBreaker)
	if err != nil {
		return fmt.Errorf("storage: %w", err)
	}
	broker, err := rabbitmq.Dial(cfg.AMQPURL)
	if err != nil {
		return fmt.Errorf("broker: %w", err)
	}
	defer func() { _ = broker.Close() }()

	m := metrics.New()
	err = m.Register(
		metrics.NewPoolCollector(func() metrics.PoolStat { return repo.PoolStat() }),
		metrics.NewStatsCollector(repo, storageTopUsers, statsTimeout),
		breaker.NewCollector(storageBreaker, brokerBreaker),
	)
	if err != nil {
		return err
	}
	metricsCtx, stopMetrics := context.WithCancel(context.WithoutCancel(ctx))
	defer stopMetrics()
	metricsErr := make(chan error, 1)
	go func() { metricsErr <- metrics.Serve(metricsCtx, cfg.MetricsAddress, m.Handler(), nil) }()

	relayCtx, stopRelay := context.WithCancel(context.WithoutCancel(ctx))
	relayDone := make(chan struct{})
	go func() {
		service.NewRelay(repo, broker, brokerBreaker, lg, relayInterval).Run(relayCtx)
		close(relayDone)
	}()
	defer func() {
		stopRelay()
		<-relayDone
	}()

	var stopping atomic.Bool
	router := handlers.NewRouter(handlers.Deps{
		Logger:   lg,
		Metrics:  m,
		Uploads:  m,
		Health:   map[string]health.Pinger{"database": repo, "storage": store, "broker": broker},
		Stopping: &stopping,
		Avatars:  service.NewAvatarService(repo, store, m, lg, cfg.MaxUploadSize),
		Web:      web,
		Security: handlers.Security{
			CORSAllowedOrigins: cfg.CORSAllowedOrigins,
			RateLimitRPS:       cfg.RateLimitRPS,
			UploadRateLimit:    cfg.UploadRateLimit,
			TrustedProxies:     cfg.TrustedProxies,
		},
	})
	srv := &http.Server{
		Addr:              cfg.Address,
		Handler:           router,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       ioTimeout,
		WriteTimeout:      ioTimeout,
		IdleTimeout:       idleTimeout,
	}
	closed := broker.NotifyClose()
	errCh := make(chan error, 1)
	go func() { errCh <- srv.ListenAndServe() }()
	lg.InfoContext(ctx, "server started", slog.String("address", cfg.Address), slog.String("metrics_address", cfg.MetricsAddress))

	var runErr error
	select {
	case err := <-errCh:
		return err
	case err := <-metricsErr:
		runErr = err
	case amqpErr, ok := <-closed:
		runErr = errors.New("broker connection closed")
		if ok {
			runErr = fmt.Errorf("broker connection lost: %w", amqpErr)
		}
	case <-ctx.Done():
	}
	stopping.Store(true)
	if runErr == nil {
		lg.InfoContext(ctx, "shutting down", slog.Duration("delay", cfg.ShutdownDelay))
		time.Sleep(cfg.ShutdownDelay)
	} else {
		lg.InfoContext(ctx, "shutting down")
	}
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cfg.ShutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	if err := <-errCh; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return runErr
}
