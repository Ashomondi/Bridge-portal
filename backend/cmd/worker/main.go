package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Ashomondi/ikonex-academy/backend/internal/billing"
	"github.com/Ashomondi/ikonex-academy/backend/internal/jobs"
	"github.com/Ashomondi/ikonex-academy/backend/internal/notifications"
	"github.com/hibiken/asynq"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

var allowedWorkerEnvs = map[string]bool{
	"development": true,
	"test":        true,
	"staging":     true,
	"production":  true,
}

var allowedDarajaEnvs = map[string]bool{
	"sandbox":    true,
	"production": true,
}

var allowedDBSSLModes = map[string]bool{
	"disable":     true,
	"allow":       true,
	"prefer":      true,
	"require":     true,
	"verify-ca":   true,
	"verify-full": true,
}

// WorkerConfig holds validated runtime settings for the background worker process.
type WorkerConfig struct {
	Environment                string
	DatabaseURL                string
	RedisURL                   string
	RedisAddr                  string
	RedisPassword              string
	SMSConfig                  notifications.SMSConfig
	DarajaEnvironment          string
	DarajaBaseURL              string
	DarajaConsumerKey          string
	DarajaConsumerSecret       string
	DarajaCallbackURL          string
	DarajaPasskeyEncryptionKey string
	Concurrency                int
	ShutdownTimeout            time.Duration
	STKRecoveryCron            string
	PurgeRetentionDays         int
	PurgeCron                  string
	EnablePurgeScheduler       bool
}

func validateHTTPURL(envName, raw string, requireHTTPS bool) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return fmt.Errorf("worker config: %s must be a valid http(s) URL", envName)
	}
	if requireHTTPS && u.Scheme != "https" {
		return fmt.Errorf("worker config: %s must use https in production/staging", envName)
	}
	return nil
}

func validateDatabaseURL(raw, environment string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") || u.Host == "" || strings.Trim(u.Path, "/") == "" {
		return errors.New("worker config: invalid DATABASE_URL")
	}
	requireTLS := environment == "production" || environment == "staging"
	if requireTLS {
		sslMode := strings.ToLower(strings.TrimSpace(u.Query().Get("sslmode")))
		if sslMode != "require" && sslMode != "verify-ca" && sslMode != "verify-full" {
			return fmt.Errorf("worker config: DATABASE_URL must require TLS sslmode in %s", environment)
		}
	}
	return nil
}

// Validate checks all required runtime dependencies and configuration invariants
// before the worker connects to external services or starts processing tasks.
func (cfg WorkerConfig) Validate() error {
	env := strings.ToLower(strings.TrimSpace(cfg.Environment))
	if env == "" {
		env = "development"
	}
	if !allowedWorkerEnvs[env] {
		return fmt.Errorf("worker config: ENVIRONMENT must be one of development, test, staging or production, got %q", cfg.Environment)
	}

	if strings.TrimSpace(cfg.DatabaseURL) == "" {
		return errors.New("worker config: DATABASE_URL (or DB_HOST/DB_USER/DB_NAME) is required")
	}
	if err := validateDatabaseURL(cfg.DatabaseURL, env); err != nil {
		return err
	}

	if strings.TrimSpace(cfg.RedisURL) == "" && strings.TrimSpace(cfg.RedisAddr) == "" {
		return errors.New("worker config: REDIS_URL (or REDIS_ADDR / REDIS_HOST) is required")
	}
	if _, err := parseRedisConnOpt(cfg.RedisURL, cfg.RedisAddr, cfg.RedisPassword); err != nil {
		return err
	}

	smsUser := strings.TrimSpace(cfg.SMSConfig.Username)
	if smsUser == "" {
		return errors.New("worker config: AFRICASTALKING_USERNAME is required (set to 'sandbox' for local development)")
	}
	if smsUser == "sandbox" && env == "production" {
		return errors.New("worker config: AFRICASTALKING_USERNAME cannot be 'sandbox' in production")
	}
	if smsUser != "sandbox" && strings.TrimSpace(cfg.SMSConfig.APIKey) == "" {
		return errors.New("worker config: AFRICASTALKING_API_KEY is required when AFRICASTALKING_USERNAME is not 'sandbox'")
	}

	darajaEnv := strings.ToLower(strings.TrimSpace(cfg.DarajaEnvironment))
	if darajaEnv == "" {
		darajaEnv = "sandbox"
	}
	if !allowedDarajaEnvs[darajaEnv] {
		return fmt.Errorf("worker config: DARAJA_ENVIRONMENT must be 'sandbox' or 'production', got %q", cfg.DarajaEnvironment)
	}
	if env == "production" && darajaEnv != "production" {
		return errors.New("worker config: DARAJA_ENVIRONMENT must be 'production' when ENVIRONMENT=production")
	}
	if strings.TrimSpace(cfg.DarajaConsumerKey) == "" {
		return errors.New("worker config: DARAJA_CONSUMER_KEY is required")
	}
	if strings.TrimSpace(cfg.DarajaConsumerSecret) == "" {
		return errors.New("worker config: DARAJA_CONSUMER_SECRET is required")
	}
	if _, err := billing.NewPasskeyCipher(cfg.DarajaPasskeyEncryptionKey); err != nil {
		return errors.New("worker config: DARAJA_PASSKEY_ENCRYPTION_KEY must be a valid base64-encoded 32-byte AES-256-GCM key")
	}

	requireHTTPS := env == "production" || env == "staging"
	if strings.TrimSpace(cfg.DarajaBaseURL) != "" {
		if err := validateHTTPURL("DARAJA_BASE_URL", cfg.DarajaBaseURL, requireHTTPS); err != nil {
			return err
		}
	}
	if strings.TrimSpace(cfg.DarajaCallbackURL) != "" {
		if err := validateHTTPURL("DARAJA_CALLBACK_URL", cfg.DarajaCallbackURL, requireHTTPS); err != nil {
			return err
		}
	}

	if cfg.Concurrency <= 0 {
		return errors.New("worker config: WORKER_CONCURRENCY must be a positive integer")
	}
	if cfg.ShutdownTimeout <= 0 {
		return errors.New("worker config: WORKER_SHUTDOWN_TIMEOUT must be a positive duration")
	}
	if cfg.PurgeRetentionDays <= 0 {
		return errors.New("worker config: PURGE_RETENTION_DAYS must be a positive integer")
	}
	return nil
}

// LoadWorkerConfig reads and strictly validates worker configuration from env.
func LoadWorkerConfig(getenv func(string) string) (WorkerConfig, error) {
	if getenv == nil {
		getenv = os.Getenv
	}

	environment := strings.ToLower(strings.TrimSpace(getenv("ENVIRONMENT")))
	if environment == "" {
		environment = "development"
	}
	if !allowedWorkerEnvs[environment] {
		return WorkerConfig{}, fmt.Errorf("worker config: ENVIRONMENT must be one of development, test, staging or production, got %q", environment)
	}

	dbURL := strings.TrimSpace(getenv("DATABASE_URL"))
	if dbURL == "" {
		dbHost := strings.TrimSpace(getenv("DB_HOST"))
		dbName := strings.TrimSpace(getenv("DB_NAME"))
		dbUser := strings.TrimSpace(getenv("DB_USER"))
		dbPass := getenv("DB_PASSWORD")
		dbPort := strings.TrimSpace(getenv("DB_PORT"))
		if dbPort == "" {
			dbPort = "5432"
		}
		sslMode := strings.ToLower(strings.TrimSpace(getenv("DB_SSLMODE")))
		if sslMode == "" {
			if environment == "production" || environment == "staging" {
				sslMode = "require"
			} else {
				sslMode = "disable"
			}
		}
		if !allowedDBSSLModes[sslMode] {
			return WorkerConfig{}, fmt.Errorf("worker config: invalid DB_SSLMODE %q", sslMode)
		}
		if dbHost != "" && dbName != "" && dbUser != "" {
			u := url.URL{
				Scheme:   "postgres",
				User:     url.UserPassword(dbUser, dbPass),
				Host:     net.JoinHostPort(dbHost, dbPort),
				Path:     dbName,
				RawQuery: url.Values{"sslmode": {sslMode}}.Encode(),
			}
			dbURL = u.String()
		}
	}

	redisURL := strings.TrimSpace(getenv("REDIS_URL"))
	redisAddr := strings.TrimSpace(getenv("REDIS_ADDR"))
	redisPassword := getenv("REDIS_PASSWORD")
	if redisURL == "" && redisAddr == "" {
		if host := strings.TrimSpace(getenv("REDIS_HOST")); host != "" {
			port := strings.TrimSpace(getenv("REDIS_PORT"))
			if port == "" {
				port = "6379"
			}
			redisAddr = net.JoinHostPort(host, port)
		}
	}

	concurrency := 10
	if raw := strings.TrimSpace(getenv("WORKER_CONCURRENCY")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			return WorkerConfig{}, fmt.Errorf("worker config: WORKER_CONCURRENCY must be a positive integer, got %q", raw)
		}
		concurrency = n
	}

	shutdownTimeout := 15 * time.Second
	if raw := strings.TrimSpace(getenv("WORKER_SHUTDOWN_TIMEOUT")); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d <= 0 {
			return WorkerConfig{}, fmt.Errorf("worker config: WORKER_SHUTDOWN_TIMEOUT must be a positive duration, got %q", raw)
		}
		shutdownTimeout = d
	}

	stkRecoveryCron := strings.TrimSpace(getenv("STK_RECOVERY_CRON"))
	if stkRecoveryCron == "" {
		stkRecoveryCron = jobs.DefaultSTKRecoveryCron
	}

	retentionDays := jobs.DefaultPurgeRetentionDays
	if raw := strings.TrimSpace(getenv("PURGE_RETENTION_DAYS")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			return WorkerConfig{}, fmt.Errorf("worker config: PURGE_RETENTION_DAYS must be a positive integer, got %q", raw)
		}
		retentionDays = n
	}

	purgeCron := strings.TrimSpace(getenv("PURGE_CRON"))
	if purgeCron == "" {
		purgeCron = jobs.DefaultPurgeCronExpression
	}

	enablePurge := false
	if raw := strings.TrimSpace(getenv("ENABLE_PURGE_SCHEDULER")); raw != "" {
		b, err := strconv.ParseBool(raw)
		if err != nil {
			return WorkerConfig{}, fmt.Errorf("worker config: ENABLE_PURGE_SCHEDULER must be a boolean, got %q", raw)
		}
		enablePurge = b
	}

	darajaEnv := strings.ToLower(strings.TrimSpace(getenv("DARAJA_ENVIRONMENT")))
	if darajaEnv == "" {
		darajaEnv = "sandbox"
	}

	cfg := WorkerConfig{
		Environment:   environment,
		DatabaseURL:   dbURL,
		RedisURL:      redisURL,
		RedisAddr:     redisAddr,
		RedisPassword: redisPassword,
		SMSConfig: notifications.SMSConfig{
			Username: strings.TrimSpace(getenv("AFRICASTALKING_USERNAME")),
			APIKey:   strings.TrimSpace(getenv("AFRICASTALKING_API_KEY")),
			SenderID: strings.TrimSpace(getenv("AFRICASTALKING_SENDER_ID")),
		},
		DarajaEnvironment:          darajaEnv,
		DarajaBaseURL:              strings.TrimSpace(getenv("DARAJA_BASE_URL")),
		DarajaConsumerKey:          strings.TrimSpace(getenv("DARAJA_CONSUMER_KEY")),
		DarajaConsumerSecret:       strings.TrimSpace(getenv("DARAJA_CONSUMER_SECRET")),
		DarajaCallbackURL:          strings.TrimSpace(getenv("DARAJA_CALLBACK_URL")),
		DarajaPasskeyEncryptionKey: strings.TrimSpace(getenv("DARAJA_PASSKEY_ENCRYPTION_KEY")),
		Concurrency:                concurrency,
		ShutdownTimeout:            shutdownTimeout,
		STKRecoveryCron:            stkRecoveryCron,
		PurgeRetentionDays:         retentionDays,
		PurgeCron:                  purgeCron,
		EnablePurgeScheduler:       enablePurge,
	}
	if err := cfg.Validate(); err != nil {
		return WorkerConfig{}, err
	}
	return cfg, nil
}

func parseRedisConnOpt(redisURL, redisAddr, redisPassword string) (asynq.RedisConnOpt, error) {
	if redisURL != "" {
		opt, err := asynq.ParseRedisURI(redisURL)
		if err != nil {
			return nil, fmt.Errorf("worker config: invalid REDIS_URL: %w", err)
		}
		return opt, nil
	}
	if redisAddr == "" {
		return nil, errors.New("worker config: redis address is required")
	}
	return asynq.RedisClientOpt{Addr: redisAddr, Password: redisPassword}, nil
}

func pingRedis(ctx context.Context, opt asynq.RedisConnOpt) error {
	raw := opt.MakeRedisClient()
	client, ok := raw.(redis.UniversalClient)
	if !ok {
		return errors.New("worker: unexpected redis client type")
	}
	defer func() { _ = client.Close() }()
	if err := client.Ping(ctx).Err(); err != nil {
		return fmt.Errorf("worker: redis ping failed: %w", err)
	}
	return nil
}

// RunWorker validates configuration and dependencies, verifies PostgreSQL and
// Redis connectivity, wires Daraja passkey decryption, starts the Asynq worker
// server and scheduler (including recurring stranded-STK recovery), and shuts
// down cleanly on context cancellation. Any startup or runtime error is returned.
func RunWorker(ctx context.Context, cfg WorkerConfig, purger jobs.UnverifiedSubmissionPurger, logger *slog.Logger) error {
	if logger == nil {
		logger = slog.Default()
	}

	if err := cfg.Validate(); err != nil {
		return err
	}

	if cfg.EnablePurgeScheduler && purger == nil {
		return errors.New("worker: ENABLE_PURGE_SCHEDULER is true but no onboarding purger is wired")
	}

	passkeyCipher, err := billing.NewPasskeyCipher(cfg.DarajaPasskeyEncryptionKey)
	if err != nil {
		return fmt.Errorf("worker: init daraja passkey decryptor: %w", err)
	}

	smsClient, err := notifications.NewSMSDispatcher(cfg.SMSConfig, &http.Client{Timeout: 10 * time.Second}, logger)
	if err != nil {
		return fmt.Errorf("worker: init sms dispatcher: %w", err)
	}

	redisOpt, err := parseRedisConnOpt(cfg.RedisURL, cfg.RedisAddr, cfg.RedisPassword)
	if err != nil {
		return err
	}

	pingCtx, cancelPing := context.WithTimeout(ctx, 5*time.Second)
	defer cancelPing()

	if err := pingRedis(pingCtx, redisOpt); err != nil {
		return err
	}

	pool, err := pgxpool.New(pingCtx, cfg.DatabaseURL)
	if err != nil {
		return fmt.Errorf("worker: create postgres pool: %w", err)
	}
	defer pool.Close()

	if err := pool.Ping(pingCtx); err != nil {
		return fmt.Errorf("worker: postgres ping failed: %w", err)
	}

	tenantAdapter, err := jobs.NewTenantDBAdapter(pool)
	if err != nil {
		return err
	}
	tenantDB := tenantAdapter.AsContractsTenantDB()

	queueProducer, err := jobs.NewClientWithRedis(redisOpt)
	if err != nil {
		return fmt.Errorf("worker: init queue producer: %w", err)
	}
	defer func() { _ = queueProducer.Close() }()

	darajaClient := &billing.HTTPDarajaClient{
		BaseURL:        cfg.DarajaBaseURL,
		ConsumerKey:    cfg.DarajaConsumerKey,
		ConsumerSecret: cfg.DarajaConsumerSecret,
		CallbackURL:    cfg.DarajaCallbackURL,
		DecryptPasskey: passkeyCipher.Decrypt,
		HTTPClient:     &http.Client{Timeout: 15 * time.Second},
		Now:            time.Now,
	}

	billingSvc := &billing.Service{
		DB:        tenantDB,
		SystemDB:  tenantAdapter.WithSchoolTx,
		Audit:     billing.NewPostgresAuditLogger(),
		Notifier:  &notifications.Service{DB: tenantDB},
		Daraja:    darajaClient,
		PollQueue: queueProducer,
		Now:       time.Now,
	}

	workerDeps := jobs.WorkerDeps{
		SMSDispatcher:  smsClient,
		STKPoller:      billingSvc,
		STKRecovery:    billingSvc,
		SchoolLister:   tenantAdapter,
		STKRescheduler: queueProducer,
		TenantDB:       tenantAdapter,
		Purger:         purger,
		Logger:         logger,
	}

	mux := asynq.NewServeMux()
	jobs.RegisterHandlers(mux, workerDeps)

	serverCfg := jobs.ServerConfigWithOptions(logger, cfg.Concurrency, cfg.ShutdownTimeout)
	server := jobs.NewServer(redisOpt, serverCfg)

	scheduler := jobs.NewScheduler(redisOpt, time.UTC)
	recoveryEntryID, err := jobs.RegisterSTKRecoveryTask(scheduler, cfg.STKRecoveryCron)
	if err != nil {
		return fmt.Errorf("worker: register stk recovery scheduler: %w", err)
	}
	logger.Info("registered stranded stk poll recovery schedule",
		slog.String("cron", cfg.STKRecoveryCron),
		slog.String("timezone", "UTC"),
		slog.String("entry_id", recoveryEntryID))

	if cfg.EnablePurgeScheduler {
		entryID, err := jobs.RegisterSchedulerTasks(scheduler, cfg.PurgeRetentionDays, cfg.PurgeCron)
		if err != nil {
			return fmt.Errorf("worker: register purge scheduler: %w", err)
		}
		logger.Info("registered unverified submissions purge schedule",
			slog.String("cron", cfg.PurgeCron),
			slog.String("timezone", "UTC"),
			slog.Int("retention_days", cfg.PurgeRetentionDays),
			slog.String("entry_id", entryID))
	} else {
		logger.Warn("unverified submissions purge scheduler disabled (ENABLE_PURGE_SCHEDULER=false or onboarding purger not wired)")
	}

	logger.Info("starting asynq worker server",
		slog.String("environment", cfg.Environment),
		slog.String("daraja_environment", cfg.DarajaEnvironment),
		slog.Int("concurrency", cfg.Concurrency))
	if err := server.Start(mux); err != nil {
		return fmt.Errorf("worker: start asynq server: %w", err)
	}

	logger.Info("starting asynq scheduler")
	if err := scheduler.Start(); err != nil {
		server.Shutdown()
		return fmt.Errorf("worker: start asynq scheduler: %w", err)
	}

	<-ctx.Done()
	logger.Info("shutdown signal received; draining in-flight tasks")

	scheduler.Shutdown()
	server.Shutdown()
	logger.Info("worker stopped cleanly")
	return nil
}

func runMain(ctx context.Context, getenv func(string) string, logger *slog.Logger) int {
	if logger == nil {
		logger = slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
			Level: slog.LevelInfo,
		}))
	}

	cfg, err := LoadWorkerConfig(getenv)
	if err != nil {
		logger.Error("worker configuration error", slog.String("err", err.Error()))
		return 1
	}

	if err := RunWorker(ctx, cfg, nil, logger); err != nil {
		logger.Error("worker exited with error", slog.String("err", err.Error()))
		return 1
	}
	return 0
}

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	if code := runMain(ctx, os.Getenv, nil); code != 0 {
		os.Exit(code)
	}
}
