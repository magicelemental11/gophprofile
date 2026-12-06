// Package config loads server and worker settings from flags and environment variables.
package config

import (
	"errors"
	"flag"
	"fmt"
	"math"
	"net/netip"
	"os"
	"strings"
	"time"
)

// S3 holds the object storage settings.
type S3 struct {
	Endpoint  string
	AccessKey string
	SecretKey string
	Bucket    string
	UseSSL    bool
}

// Common holds the settings shared by the server and the worker.
type Common struct {
	DatabaseDSN string
	AMQPURL     string
	LogLevel    string
	S3          S3
	// OTLPEndpoint is the OTLP/gRPC URL traces are exported to; empty disables tracing.
	OTLPEndpoint string
	// TraceSampleRatio is the share of new traces that are recorded, from 0 to 1.
	TraceSampleRatio float64
	// MetricsAddress is where Prometheus metrics are served at /metrics.
	MetricsAddress string
	// MigrateOnStart applies migrations at startup; otherwise the schema version is only checked.
	MigrateOnStart bool
	// PodName is added to every log record to tell replicas apart.
	PodName string
}

// Server holds the HTTP server settings.
type Server struct {
	Common
	Address       string
	MaxUploadSize int64
	WebDir        string
	// CORSAllowedOrigins may call every endpoint from a browser; images are open to any origin.
	CORSAllowedOrigins []string
	// RateLimitRPS limits API requests per second from one IP; zero disables the limit.
	RateLimitRPS int
	// UploadRateLimit limits uploads per minute from one IP; zero disables the limit.
	UploadRateLimit int
	// TrustedProxies are the networks whose X-Forwarded-For is believed; empty trusts no one.
	TrustedProxies []netip.Prefix
	// ShutdownDelay is how long the server keeps serving after a stop signal while readiness fails.
	ShutdownDelay time.Duration
	// ShutdownTimeout bounds draining and caps HTTP I/O timeouts.
	ShutdownTimeout time.Duration
}

// Migrate holds the settings of the migration command.
type Migrate struct {
	DatabaseDSN string
	LogLevel    string
	// Wait is how long to keep retrying while the database is not reachable yet.
	Wait time.Duration
	// Force sets the schema version and clears the dirty flag instead of migrating; -1 disables it.
	Force int
}

// Worker holds the background worker settings.
type Worker struct {
	Common
	Prefetch   int
	MaxRetries int
}

type binding struct{ flag, env string }

var commonBindings = []binding{
	{"d", "DATABASE_DSN"},
	{"amqp", "AMQP_URL"},
	{"log-level", "LOG_LEVEL"},
	{"otlp-endpoint", "OTEL_EXPORTER_OTLP_ENDPOINT"},
	{"trace-sample-ratio", "TRACE_SAMPLE_RATIO"},
	{"metrics-address", "METRICS_ADDRESS"},
	{"migrate-on-start", "MIGRATE_ON_START"},
	{"s3-endpoint", "S3_ENDPOINT"},
	{"s3-access-key", "S3_ACCESS_KEY"},
	{"s3-secret-key", "S3_SECRET_KEY"},
	{"s3-bucket", "S3_BUCKET"},
	{"s3-use-ssl", "S3_USE_SSL"},
	{"pod-name", "POD_NAME"},
}

var serverBindings = []binding{
	{"a", "ADDRESS"},
	{"max-upload-size", "MAX_UPLOAD_SIZE"},
	{"web-dir", "WEB_DIR"},
	{"cors-allowed-origins", "CORS_ALLOWED_ORIGINS"},
	{"rate-limit-rps", "RATE_LIMIT_RPS"},
	{"upload-rate-limit", "UPLOAD_RATE_LIMIT"},
	{"trusted-proxies", "TRUSTED_PROXIES"},
	{"shutdown-delay", "SHUTDOWN_DELAY"},
	{"shutdown-timeout", "SHUTDOWN_TIMEOUT"},
}

var workerBindings = []binding{
	{"prefetch", "WORKER_PREFETCH"},
	{"max-retries", "WORKER_MAX_RETRIES"},
}

var migrateBindings = []binding{
	{"d", "DATABASE_DSN"},
	{"log-level", "LOG_LEVEL"},
	{"wait", "MIGRATE_WAIT"},
}

// LoadServer parses args into a Server config. Precedence: flag, environment variable, default.
func LoadServer(args []string) (Server, error) {
	var cfg Server
	fs := flag.NewFlagSet("server", flag.ContinueOnError)
	registerCommon(fs, &cfg.Common, ":9091")
	fs.StringVar(&cfg.Address, "a", ":8080", "listen address (env ADDRESS)")
	fs.Int64Var(&cfg.MaxUploadSize, "max-upload-size", 10<<20, "maximum upload size in bytes (env MAX_UPLOAD_SIZE)")
	fs.StringVar(&cfg.WebDir, "web-dir", "./web", "web interface directory (env WEB_DIR)")
	fs.Func("cors-allowed-origins", "comma-separated origins allowed to call the API, * for any (env CORS_ALLOWED_ORIGINS)", func(v string) error {
		cfg.CORSAllowedOrigins = splitList(v)
		return nil
	})
	fs.IntVar(&cfg.RateLimitRPS, "rate-limit-rps", 100, "API requests per second from one IP, 0 disables (env RATE_LIMIT_RPS)")
	fs.IntVar(&cfg.UploadRateLimit, "upload-rate-limit", 10, "uploads per minute from one IP, 0 disables (env UPLOAD_RATE_LIMIT)")
	fs.Func("trusted-proxies", "comma-separated CIDRs of proxies whose X-Forwarded-For is trusted, empty trusts none (env TRUSTED_PROXIES)", func(v string) error {
		prefixes, err := parsePrefixes(splitList(v))
		cfg.TrustedProxies = prefixes
		return err
	})
	fs.DurationVar(&cfg.ShutdownDelay, "shutdown-delay", 5*time.Second, "time to keep serving after a stop signal with readiness failing (env SHUTDOWN_DELAY)")
	fs.DurationVar(&cfg.ShutdownTimeout, "shutdown-timeout", 125*time.Second, "time to drain requests in flight on shutdown (env SHUTDOWN_TIMEOUT)")
	if err := parse(fs, args, append(serverBindings, commonBindings...)); err != nil {
		return Server{}, err
	}
	if err := cfg.validate(); err != nil {
		return Server{}, err
	}
	if cfg.MaxUploadSize <= 0 {
		return Server{}, errors.New("max upload size must be positive")
	}
	if cfg.RateLimitRPS < 0 || cfg.UploadRateLimit < 0 {
		return Server{}, errors.New("rate limits must not be negative")
	}
	if cfg.ShutdownDelay < 0 || cfg.ShutdownTimeout <= 0 {
		return Server{}, errors.New("shutdown delay must not be negative and shutdown timeout must be positive")
	}
	return cfg, nil
}

// LoadWorker parses args into a Worker config. Precedence: flag, environment variable, default.
func LoadWorker(args []string) (Worker, error) {
	var cfg Worker
	fs := flag.NewFlagSet("worker", flag.ContinueOnError)
	registerCommon(fs, &cfg.Common, ":9092")
	fs.IntVar(&cfg.Prefetch, "prefetch", 10, "unacknowledged deliveries allowed per AMQP subscription (env WORKER_PREFETCH)")
	fs.IntVar(&cfg.MaxRetries, "max-retries", 5, "processing attempts per message (env WORKER_MAX_RETRIES)")
	if err := parse(fs, args, append(workerBindings, commonBindings...)); err != nil {
		return Worker{}, err
	}
	if err := cfg.validate(); err != nil {
		return Worker{}, err
	}
	if cfg.Prefetch <= 0 || cfg.Prefetch > math.MaxUint16 {
		return Worker{}, fmt.Errorf("prefetch must be between 1 and %d", math.MaxUint16)
	}
	if cfg.MaxRetries <= 0 {
		return Worker{}, errors.New("max retries must be positive")
	}
	return cfg, nil
}

// LoadMigrate parses args into a Migrate config. Precedence: flag, environment variable, default.
func LoadMigrate(args []string) (Migrate, error) {
	var cfg Migrate
	fs := flag.NewFlagSet("migrate", flag.ContinueOnError)
	fs.StringVar(&cfg.DatabaseDSN, "d", "", "PostgreSQL DSN, required (env DATABASE_DSN)")
	fs.StringVar(&cfg.LogLevel, "log-level", "info", "log level (env LOG_LEVEL)")
	fs.DurationVar(&cfg.Wait, "wait", time.Minute, "how long to wait for the database to accept connections (env MIGRATE_WAIT)")
	fs.IntVar(&cfg.Force, "force", -1, "set the schema version and clear the dirty flag after a failed migration, then exit; flag only")
	if err := parse(fs, args, migrateBindings); err != nil {
		return Migrate{}, err
	}
	if cfg.Force < -1 {
		return Migrate{}, errors.New("force must be a schema version")
	}
	if cfg.DatabaseDSN == "" {
		return Migrate{}, errors.New("database DSN is required (-d or DATABASE_DSN)")
	}
	if cfg.Wait <= 0 {
		return Migrate{}, errors.New("wait must be positive")
	}
	return cfg, nil
}

func splitList(v string) []string {
	var out []string
	for _, item := range strings.Split(v, ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	return out
}

func parsePrefixes(cidrs []string) ([]netip.Prefix, error) {
	out := make([]netip.Prefix, 0, len(cidrs))
	for _, c := range cidrs {
		p, err := netip.ParsePrefix(c)
		if err != nil {
			return nil, err
		}
		out = append(out, p.Masked())
	}
	return out, nil
}

func registerCommon(fs *flag.FlagSet, c *Common, metricsAddress string) {
	fs.StringVar(&c.DatabaseDSN, "d", "", "PostgreSQL DSN, required (env DATABASE_DSN)")
	fs.StringVar(&c.AMQPURL, "amqp", "", "RabbitMQ URL, required (env AMQP_URL)")
	fs.StringVar(&c.LogLevel, "log-level", "info", "log level (env LOG_LEVEL)")
	fs.StringVar(&c.OTLPEndpoint, "otlp-endpoint", "", "OTLP/gRPC URL for traces, e.g. http://jaeger:4317; empty disables tracing (env OTEL_EXPORTER_OTLP_ENDPOINT)")
	fs.Float64Var(&c.TraceSampleRatio, "trace-sample-ratio", 1, "share of new traces recorded, from 0 to 1 (env TRACE_SAMPLE_RATIO)")
	fs.StringVar(&c.MetricsAddress, "metrics-address", metricsAddress, "listen address of the Prometheus /metrics endpoint (env METRICS_ADDRESS)")
	fs.BoolVar(&c.MigrateOnStart, "migrate-on-start", true, "apply migrations at startup; false only checks the schema version (env MIGRATE_ON_START)")
	fs.StringVar(&c.S3.Endpoint, "s3-endpoint", "", "S3 endpoint host:port, required (env S3_ENDPOINT)")
	fs.StringVar(&c.S3.AccessKey, "s3-access-key", "", "S3 access key, required (env S3_ACCESS_KEY)")
	fs.StringVar(&c.S3.SecretKey, "s3-secret-key", "", "S3 secret key, required (env S3_SECRET_KEY)")
	fs.StringVar(&c.S3.Bucket, "s3-bucket", "avatars", "S3 bucket (env S3_BUCKET)")
	fs.BoolVar(&c.S3.UseSSL, "s3-use-ssl", false, "use HTTPS for S3 (env S3_USE_SSL)")
	fs.StringVar(&c.PodName, "pod-name", "", "pod name added to log records (env POD_NAME)")
}

func parse(fs *flag.FlagSet, args []string, bindings []binding) error {
	if err := fs.Parse(args); err != nil {
		return err
	}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	for _, b := range bindings {
		if set[b.flag] {
			continue
		}
		v, ok := os.LookupEnv(b.env)
		if !ok {
			continue
		}
		if v == "" {
			return fmt.Errorf("%s is set but empty", b.env)
		}
		if err := fs.Set(b.flag, v); err != nil {
			return fmt.Errorf("%s: %w", b.env, err)
		}
	}
	return nil
}

func (c Common) validate() error {
	switch {
	case c.DatabaseDSN == "":
		return errors.New("database DSN is required (-d or DATABASE_DSN)")
	case c.S3.Endpoint == "" || c.S3.AccessKey == "" || c.S3.SecretKey == "":
		return errors.New("S3 endpoint and credentials are required (-s3-endpoint, -s3-access-key, -s3-secret-key)")
	case c.AMQPURL == "":
		return errors.New("RabbitMQ URL is required (-amqp or AMQP_URL)")
	case !(c.TraceSampleRatio >= 0 && c.TraceSampleRatio <= 1):
		return errors.New("trace sample ratio must be between 0 and 1")
	}
	return nil
}
