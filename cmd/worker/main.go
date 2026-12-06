// Command worker processes avatar events from RabbitMQ.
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
	"runtime/debug"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/magicelemental11/gophprofile/internal/breaker"
	"github.com/magicelemental11/gophprofile/internal/broker/rabbitmq"
	"github.com/magicelemental11/gophprofile/internal/config"
	"github.com/magicelemental11/gophprofile/internal/health"
	"github.com/magicelemental11/gophprofile/internal/logger"
	"github.com/magicelemental11/gophprofile/internal/metrics"
	"github.com/magicelemental11/gophprofile/internal/repository/postgres"
	"github.com/magicelemental11/gophprofile/internal/service"
	"github.com/magicelemental11/gophprofile/internal/storage/s3"
	"github.com/magicelemental11/gophprofile/internal/telemetry"
	"github.com/magicelemental11/gophprofile/internal/worker"
)

var version = "dev"

const (
	serviceName     = "gophprofile-worker"
	flushTimeout    = 5 * time.Second
	shutdownTimeout = 25 * time.Second
)

func main() {
	if os.Getenv("GOMEMLIMIT") == "" {
		debug.SetMemoryLimit(700 << 20)
	}
	cfg, err := config.LoadWorker(os.Args[1:])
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
		lg.Error("worker stopped", slog.Any("error", err))
		os.Exit(1)
	}
	lg.Info("worker stopped")
}

func run(ctx context.Context, cfg config.Worker, lg *slog.Logger) error {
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
		breaker.NewCollector(storageBreaker),
	)
	if err != nil {
		return err
	}
	var stopping atomic.Bool
	checks := map[string]health.Pinger{"database": repo, "storage": store, "broker": broker}
	queues := []string{rabbitmq.QueueProcessing, rabbitmq.QueueDeletion}
	consumers := make([]*rabbitmq.Consumer, 0, len(queues))
	for _, queue := range queues {
		consumer := broker.Consumer(queue)
		consumers = append(consumers, consumer)
		checks[queue] = consumer
	}
	probes := map[string]http.Handler{
		"GET /livez":  health.Live(),
		"GET /readyz": health.Ready(lg, checks, health.Timeout, &stopping),
	}
	metricsCtx, stopMetrics := context.WithCancel(context.WithoutCancel(ctx))
	defer stopMetrics()
	metricsErr := make(chan error, 1)
	go func() { metricsErr <- metrics.Serve(metricsCtx, cfg.MetricsAddress, m.Handler(), probes) }()

	w := worker.New(service.NewProcessor(repo, store, lg), m, lg, cfg.MaxRetries)
	handle := func(ctx context.Context, m rabbitmq.Message) error {
		return w.Handle(ctx, worker.Message{ID: m.ID, RoutingKey: m.RoutingKey, Body: m.Body})
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	closed := broker.NotifyClose()
	errCh := make(chan error, len(consumers))
	for _, consumer := range consumers {
		go func() { errCh <- consumer.Run(ctx, cfg.Prefetch, handle) }()
	}
	lg.InfoContext(ctx, "worker started", slog.Any("queues", queues))

	pendingConsumerResults := len(consumers)
	var runErr error
	select {
	case <-ctx.Done():
	case amqpErr, ok := <-closed:
		runErr = errors.New("broker connection closed")
		if ok {
			runErr = fmt.Errorf("broker connection lost: %w", amqpErr)
		}
	case runErr = <-errCh:
		pendingConsumerResults--
	case runErr = <-metricsErr:
	}
	stopping.Store(true)
	lg.InfoContext(ctx, "stopping consumers")
	cancel()
	timer := time.NewTimer(shutdownTimeout)
	defer timer.Stop()
	for range pendingConsumerResults {
		select {
		case err := <-errCh:
			if err != nil && runErr == nil {
				runErr = err
			}
		case <-timer.C:
			return errors.Join(runErr, fmt.Errorf("consumer shutdown exceeded %s", shutdownTimeout))
		}
	}
	if runErr != nil && !errors.Is(runErr, context.Canceled) {
		return runErr
	}
	return nil
}
