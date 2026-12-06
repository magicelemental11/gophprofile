// Command server runs the GophProfile HTTP API and web interface.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"os"
	"os/signal"
	"sync"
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
	baseCtx := context.WithoutCancel(ctx)
	var shutdownDeadline time.Time
	defer func() {
		deadline := time.Now().Add(flushTimeout)
		if !shutdownDeadline.IsZero() && shutdownDeadline.Before(deadline) {
			deadline = shutdownDeadline
		}
		flushCtx, cancel := context.WithDeadline(baseCtx, deadline)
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
	closeRepoOnReturn := true
	defer func() {
		if closeRepoOnReturn {
			repo.Close()
		}
	}()
	if cfg.MigrateOnStart {
		err = repo.Migrate(ctx)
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
	broker := &rabbitmq.Publisher{}

	m := metrics.New()
	err = m.Register(
		metrics.NewPoolCollector(func() metrics.PoolStat { return repo.PoolStat() }),
		metrics.NewStatsCollector(repo, storageTopUsers, statsTimeout),
		breaker.NewCollector(storageBreaker, brokerBreaker),
	)
	if err != nil {
		return err
	}
	backgroundCtx, stopBackground := context.WithCancel(baseCtx)
	defer stopBackground()
	var background sync.WaitGroup
	metricsErr := make(chan error, 1)
	background.Go(func() { metricsErr <- metrics.Serve(backgroundCtx, cfg.MetricsAddress, m.Handler(), nil) })
	background.Go(func() { broker.Maintain(backgroundCtx, cfg.AMQPURL, lg) })
	background.Go(func() { service.NewRelay(repo, broker, brokerBreaker, lg, relayInterval).Run(backgroundCtx) })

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
	httpCtx, stopHTTP := context.WithCancel(baseCtx)
	defer stopHTTP()
	requests := &activeRequests{handler: router}
	srv := newHTTPServer(httpCtx, cfg, requests)
	errCh := make(chan error, 1)
	go func() { errCh <- srv.ListenAndServe() }()
	lg.InfoContext(ctx, "server started", slog.String("address", cfg.Address), slog.String("metrics_address", cfg.MetricsAddress))

	var runErr error
	var delay time.Duration
	select {
	case runErr = <-errCh:
	case runErr = <-metricsErr:
	case <-ctx.Done():
		delay = cfg.ShutdownDelay
	}
	shutdownDeadline = time.Now().Add(delay).Add(cfg.ShutdownTimeout).Add(backgroundTimeout).Add(flushTimeout)
	shutdownCtx, cancelShutdown := context.WithDeadline(baseCtx, shutdownDeadline)
	defer cancelShutdown()
	stopping.Store(true)
	lg.InfoContext(shutdownCtx, "shutting down", slog.Duration("delay", delay))
	time.Sleep(delay)

	httpErr := drainHTTP(shutdownCtx, srv, cfg.ShutdownTimeout)
	stopHTTP()
	stopBackground()
	closeRepoOnReturn = false
	background.Go(func() {
		requests.wait()
		repo.Close()
	})
	stopErr := waitForBackground(shutdownCtx, &background)
	return errors.Join(runErr, httpErr, stopErr)
}
