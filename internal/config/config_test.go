package config

import (
	"net/netip"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var requiredArgs = []string{
	"-d", "postgres://localhost/db",
	"-s3-endpoint", "localhost:9000",
	"-s3-access-key", "key",
	"-s3-secret-key", "secret",
	"-amqp", "amqp://localhost",
}

func TestMain(m *testing.M) {
	for _, bs := range [][]binding{commonBindings, serverBindings, workerBindings, migrateBindings} {
		for _, b := range bs {
			_ = os.Unsetenv(b.env)
		}
	}
	os.Exit(m.Run())
}

func TestLoadServerDefaults(t *testing.T) {
	cfg, err := LoadServer(requiredArgs)
	require.NoError(t, err)
	assert.Equal(t, ":8080", cfg.Address)
	assert.Equal(t, int64(10<<20), cfg.MaxUploadSize)
	assert.Equal(t, "./web", cfg.WebDir)
	assert.Equal(t, "avatars", cfg.S3.Bucket)
	assert.False(t, cfg.S3.UseSSL)
	assert.Equal(t, "info", cfg.LogLevel)
	assert.Equal(t, "postgres://localhost/db", cfg.DatabaseDSN)
	assert.Equal(t, "amqp://localhost", cfg.AMQPURL)
	assert.Empty(t, cfg.CORSAllowedOrigins)
	assert.Equal(t, 100, cfg.RateLimitRPS)
	assert.Equal(t, 10, cfg.UploadRateLimit)
	assert.InDelta(t, 1.0, cfg.TraceSampleRatio, 0)
	assert.Equal(t, 5*time.Second, cfg.ShutdownDelay)
	assert.Equal(t, 125*time.Second, cfg.ShutdownTimeout)
	assert.True(t, cfg.MigrateOnStart)
	assert.Empty(t, cfg.TrustedProxies)
}

func TestLoadMigrateOnStart(t *testing.T) {
	t.Setenv("MIGRATE_ON_START", "false")
	srv, err := LoadServer(requiredArgs)
	require.NoError(t, err)
	assert.False(t, srv.MigrateOnStart)

	w, err := LoadWorker(append([]string{"-migrate-on-start=true"}, requiredArgs...))
	require.NoError(t, err)
	assert.True(t, w.MigrateOnStart)
}

func TestWorkerPrefetchFitsAMQPQoS(t *testing.T) {
	t.Setenv("WORKER_PREFETCH", "65536")
	_, err := LoadWorker(requiredArgs)
	require.ErrorContains(t, err, "prefetch")

	cfg, err := LoadWorker(append([]string{"-prefetch", "65535"}, requiredArgs...))
	require.NoError(t, err)
	require.Equal(t, 65535, cfg.Prefetch)
}

func TestLoadMigrate(t *testing.T) {
	cfg, err := LoadMigrate([]string{"-d", "postgres://flag/db"})
	require.NoError(t, err)
	assert.Equal(t, Migrate{DatabaseDSN: "postgres://flag/db", LogLevel: "info", Wait: time.Minute, Force: -1}, cfg)

	t.Setenv("DATABASE_DSN", "postgres://env/db")
	t.Setenv("MIGRATE_WAIT", "90s")
	t.Setenv("LOG_LEVEL", "debug")
	cfg, err = LoadMigrate([]string{"-wait", "5s"})
	require.NoError(t, err)
	assert.Equal(t, Migrate{DatabaseDSN: "postgres://env/db", LogLevel: "debug", Wait: 5 * time.Second, Force: -1}, cfg)
}

func TestLoadMigrateForce(t *testing.T) {
	cfg, err := LoadMigrate([]string{"-d", "dsn", "-force", "3"})
	require.NoError(t, err)
	assert.Equal(t, 3, cfg.Force)

	t.Setenv("MIGRATE_FORCE", "3")
	cfg, err = LoadMigrate([]string{"-d", "dsn"})
	require.NoError(t, err)
	assert.Equal(t, -1, cfg.Force, "force is a one-off action and must not come from the environment")
}

func TestLoadMigrateErrors(t *testing.T) {
	for name, args := range map[string][]string{
		"missing dsn":    nil,
		"zero wait":      {"-d", "dsn", "-wait", "0s"},
		"negative force": {"-d", "dsn", "-force", "-2"},
		"unknown flag":   {"-d", "dsn", "-amqp", "u"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := LoadMigrate(args)
			assert.Error(t, err)
		})
	}
}

func TestLoadServerShutdown(t *testing.T) {
	t.Setenv("SHUTDOWN_DELAY", "0s")
	t.Setenv("SHUTDOWN_TIMEOUT", "1m")
	cfg, err := LoadServer(append([]string{"-shutdown-timeout", "20s"}, requiredArgs...))
	require.NoError(t, err)
	assert.Zero(t, cfg.ShutdownDelay)
	assert.Equal(t, 20*time.Second, cfg.ShutdownTimeout)
}

func TestLoadServerSecurity(t *testing.T) {
	t.Setenv("CORS_ALLOWED_ORIGINS", "https://a.example, https://b.example,")
	t.Setenv("RATE_LIMIT_RPS", "50")
	cfg, err := LoadServer(append([]string{"-upload-rate-limit", "0"}, requiredArgs...))
	require.NoError(t, err)
	assert.Equal(t, []string{"https://a.example", "https://b.example"}, cfg.CORSAllowedOrigins)
	assert.Equal(t, 50, cfg.RateLimitRPS)
	assert.Equal(t, 0, cfg.UploadRateLimit)
}

func TestLoadServerTrustedProxies(t *testing.T) {
	t.Setenv("TRUSTED_PROXIES", "10.0.0.0/8")
	cfg, err := LoadServer(requiredArgs)
	require.NoError(t, err)
	assert.Equal(t, []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}, cfg.TrustedProxies)

	cfg, err = LoadServer(append([]string{"-trusted-proxies", "10.42.0.0/16, fd00::/8,"}, requiredArgs...))
	require.NoError(t, err)
	assert.Equal(t, []netip.Prefix{netip.MustParsePrefix("10.42.0.0/16"), netip.MustParsePrefix("fd00::/8")}, cfg.TrustedProxies)
}

func TestLoadServerEnv(t *testing.T) {
	t.Setenv("ADDRESS", ":9999")
	t.Setenv("DATABASE_DSN", "postgres://env/db")
	t.Setenv("S3_ENDPOINT", "minio:9000")
	t.Setenv("S3_ACCESS_KEY", "ak")
	t.Setenv("S3_SECRET_KEY", "sk")
	t.Setenv("S3_USE_SSL", "true")
	t.Setenv("AMQP_URL", "amqp://env")
	t.Setenv("MAX_UPLOAD_SIZE", "1024")

	cfg, err := LoadServer(nil)
	require.NoError(t, err)
	assert.Equal(t, ":9999", cfg.Address)
	assert.Equal(t, "postgres://env/db", cfg.DatabaseDSN)
	assert.Equal(t, S3{Endpoint: "minio:9000", AccessKey: "ak", SecretKey: "sk", Bucket: "avatars", UseSSL: true}, cfg.S3)
	assert.Equal(t, int64(1024), cfg.MaxUploadSize)
}

func TestLoadServerFlagBeatsEnv(t *testing.T) {
	t.Setenv("ADDRESS", ":9999")
	cfg, err := LoadServer(append([]string{"-a", ":7000"}, requiredArgs...))
	require.NoError(t, err)
	assert.Equal(t, ":7000", cfg.Address)
}

func TestLoadServerErrors(t *testing.T) {
	tests := map[string]struct {
		args []string
		env  map[string]string
	}{
		"missing dsn":  {args: []string{"-s3-endpoint", "e", "-s3-access-key", "a", "-s3-secret-key", "s", "-amqp", "u"}},
		"missing s3":   {args: []string{"-d", "dsn", "-amqp", "u"}},
		"missing amqp": {args: []string{"-d", "dsn", "-s3-endpoint", "e", "-s3-access-key", "a", "-s3-secret-key", "s"}},
		"empty env":    {args: requiredArgs, env: map[string]string{"ADDRESS": ""}},
		"bad int env":  {args: requiredArgs, env: map[string]string{"MAX_UPLOAD_SIZE": "big"}},
		"bad size":     {args: append([]string{"-max-upload-size", "0"}, requiredArgs...)},
		"unknown flag": {args: []string{"-nope"}},
		"negative rps": {args: append([]string{"-rate-limit-rps", "-1"}, requiredArgs...)},
		"neg uploads":  {args: append([]string{"-upload-rate-limit", "-1"}, requiredArgs...)},
		"ratio above":  {args: append([]string{"-trace-sample-ratio", "1.5"}, requiredArgs...)},
		"ratio env":    {args: requiredArgs, env: map[string]string{"TRACE_SAMPLE_RATIO": "-0.1"}},
		"ratio nan":    {args: append([]string{"-trace-sample-ratio", "NaN"}, requiredArgs...)},
		"neg delay":    {args: append([]string{"-shutdown-delay", "-1s"}, requiredArgs...)},
		"zero timeout": {args: requiredArgs, env: map[string]string{"SHUTDOWN_TIMEOUT": "0s"}},
		"bad duration": {args: requiredArgs, env: map[string]string{"SHUTDOWN_DELAY": "5"}},
		"bad cidr":     {args: append([]string{"-trusted-proxies", "10.0.0.0/33"}, requiredArgs...)},
		"bare ip":      {args: requiredArgs, env: map[string]string{"TRUSTED_PROXIES": "10.0.0.1"}},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			_, err := LoadServer(tt.args)
			assert.Error(t, err)
		})
	}
}

func TestLoadWorker(t *testing.T) {
	t.Setenv("WORKER_PREFETCH", "3")
	cfg, err := LoadWorker(append([]string{"-max-retries", "7"}, requiredArgs...))
	require.NoError(t, err)
	assert.Equal(t, 3, cfg.Prefetch)
	assert.Equal(t, 7, cfg.MaxRetries)
	assert.Equal(t, "postgres://localhost/db", cfg.DatabaseDSN)
}

func TestLoadWorkerErrors(t *testing.T) {
	_, err := LoadWorker(append([]string{"-prefetch", "0"}, requiredArgs...))
	assert.Error(t, err)
	_, err = LoadWorker(nil)
	assert.Error(t, err)
}

func TestLoadTraceSampleRatio(t *testing.T) {
	t.Setenv("TRACE_SAMPLE_RATIO", "0.1")
	w, err := LoadWorker(requiredArgs)
	require.NoError(t, err)
	assert.InDelta(t, 0.1, w.TraceSampleRatio, 0)
}

func TestLoadOTLPEndpoint(t *testing.T) {
	cfg, err := LoadWorker(requiredArgs)
	require.NoError(t, err)
	assert.Empty(t, cfg.OTLPEndpoint)

	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://jaeger:4317")
	srv, err := LoadServer(requiredArgs)
	require.NoError(t, err)
	assert.Equal(t, "http://jaeger:4317", srv.OTLPEndpoint)

	srv, err = LoadServer(append([]string{"-otlp-endpoint", "http://collector:4317"}, requiredArgs...))
	require.NoError(t, err)
	assert.Equal(t, "http://collector:4317", srv.OTLPEndpoint)
}

func TestLoadMetricsAddress(t *testing.T) {
	srv, err := LoadServer(requiredArgs)
	require.NoError(t, err)
	assert.Equal(t, ":9091", srv.MetricsAddress)
	w, err := LoadWorker(requiredArgs)
	require.NoError(t, err)
	assert.Equal(t, ":9092", w.MetricsAddress, "server and worker run side by side locally")

	t.Setenv("METRICS_ADDRESS", ":9200")
	w, err = LoadWorker(requiredArgs)
	require.NoError(t, err)
	assert.Equal(t, ":9200", w.MetricsAddress)

	w, err = LoadWorker(append([]string{"-metrics-address", ":9300"}, requiredArgs...))
	require.NoError(t, err)
	assert.Equal(t, ":9300", w.MetricsAddress)
}

func TestLoadPodName(t *testing.T) {
	srv, err := LoadServer(requiredArgs)
	require.NoError(t, err)
	assert.Empty(t, srv.PodName)

	t.Setenv("POD_NAME", "gophprofile-worker-5f6d-abcde")
	w, err := LoadWorker(requiredArgs)
	require.NoError(t, err)
	assert.Equal(t, "gophprofile-worker-5f6d-abcde", w.PodName)
}
