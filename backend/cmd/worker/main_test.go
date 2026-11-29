package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"log/slog"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Ashomondi/ikonex-academy/backend/internal/notifications"
)

func mapEnv(values map[string]string) func(string) string {
	return func(k string) string { return values[k] }
}

func validTestPasskeyKey() string {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	return base64.StdEncoding.EncodeToString(key)
}

func baseValidEnv() map[string]string {
	return map[string]string{
		"ENVIRONMENT":                   "development",
		"DATABASE_URL":                  "postgres://user:pass@localhost:5432/ikonex?sslmode=disable",
		"REDIS_URL":                     "redis://localhost:6379/0",
		"AFRICASTALKING_USERNAME":       "sandbox",
		"DARAJA_ENVIRONMENT":            "sandbox",
		"DARAJA_CONSUMER_KEY":           "test-consumer-key",
		"DARAJA_CONSUMER_SECRET":        "test-consumer-secret",
		"DARAJA_PASSKEY_ENCRYPTION_KEY": validTestPasskeyKey(),
	}
}

func TestLoadWorkerConfigValidation(t *testing.T) {
	base := baseValidEnv()

	cfg, err := LoadWorkerConfig(mapEnv(base))
	if err != nil {
		t.Fatalf("expected valid config, got %v", err)
	}
	if cfg.Concurrency != 10 || cfg.ShutdownTimeout != 15*time.Second || cfg.PurgeRetentionDays != 7 || cfg.EnablePurgeScheduler || cfg.STKRecoveryCron != "*/2 * * * *" {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}

	// Verify DB_* and REDIS_* component assembly works without DATABASE_URL / REDIS_URL.
	assembledEnv := map[string]string{
		"ENVIRONMENT":                   "development",
		"DB_HOST":                       "postgres",
		"DB_PORT":                       "5432",
		"DB_USER":                       "ikonex_admin",
		"DB_PASSWORD":                   "secret",
		"DB_NAME":                       "ikonex_academy",
		"REDIS_HOST":                    "redis",
		"REDIS_PORT":                    "6379",
		"AFRICASTALKING_USERNAME":       "sandbox",
		"DARAJA_CONSUMER_KEY":           "ck",
		"DARAJA_CONSUMER_SECRET":        "cs",
		"DARAJA_PASSKEY_ENCRYPTION_KEY": validTestPasskeyKey(),
	}
	assembledCfg, err := LoadWorkerConfig(mapEnv(assembledEnv))
	if err != nil {
		t.Fatalf("expected DB_*/REDIS_* assembly to succeed, got %v", err)
	}
	if assembledCfg.RedisAddr != "redis:6379" || !strings.Contains(assembledCfg.DatabaseURL, "postgres:5432/ikonex_academy") {
		t.Fatalf("unexpected assembled config: %+v", assembledCfg)
	}

	cases := []struct {
		name    string
		mutate  func(map[string]string)
		wantErr string
	}{
		{
			name:    "invalid environment",
			mutate:  func(m map[string]string) { m["ENVIRONMENT"] = "qa" },
			wantErr: "ENVIRONMENT",
		},
		{
			name:    "missing database",
			mutate:  func(m map[string]string) { delete(m, "DATABASE_URL") },
			wantErr: "DATABASE_URL",
		},
		{
			name:    "invalid database url",
			mutate:  func(m map[string]string) { m["DATABASE_URL"] = "http://localhost:5432/ikonex" },
			wantErr: "invalid DATABASE_URL",
		},
		{
			name: "production requires tls database sslmode",
			mutate: func(m map[string]string) {
				m["ENVIRONMENT"] = "production"
				m["AFRICASTALKING_USERNAME"] = "ikonex-prod"
				m["AFRICASTALKING_API_KEY"] = "live-key"
				m["DARAJA_ENVIRONMENT"] = "production"
			},
			wantErr: "TLS sslmode",
		},
		{
			name:    "missing redis",
			mutate:  func(m map[string]string) { delete(m, "REDIS_URL") },
			wantErr: "REDIS_URL",
		},
		{
			name:    "malformed redis url",
			mutate:  func(m map[string]string) { m["REDIS_URL"] = "://not-a-valid-uri" },
			wantErr: "invalid REDIS_URL",
		},
		{
			name:    "missing sms username",
			mutate:  func(m map[string]string) { delete(m, "AFRICASTALKING_USERNAME") },
			wantErr: "AFRICASTALKING_USERNAME",
		},
		{
			name:    "missing sms api key for non-sandbox",
			mutate:  func(m map[string]string) { m["AFRICASTALKING_USERNAME"] = "ikonex-live" },
			wantErr: "AFRICASTALKING_API_KEY",
		},
		{
			name: "sandbox sms rejected in production",
			mutate: func(m map[string]string) {
				m["ENVIRONMENT"] = "production"
				m["DATABASE_URL"] = "postgres://user:pass@localhost:5432/ikonex?sslmode=require"
				m["DARAJA_ENVIRONMENT"] = "production"
			},
			wantErr: "cannot be 'sandbox' in production",
		},
		{
			name:    "invalid daraja environment",
			mutate:  func(m map[string]string) { m["DARAJA_ENVIRONMENT"] = "staging" },
			wantErr: "DARAJA_ENVIRONMENT",
		},
		{
			name: "sandbox daraja rejected in production",
			mutate: func(m map[string]string) {
				m["ENVIRONMENT"] = "production"
				m["DATABASE_URL"] = "postgres://user:pass@localhost:5432/ikonex?sslmode=require"
				m["AFRICASTALKING_USERNAME"] = "ikonex-live"
				m["AFRICASTALKING_API_KEY"] = "live-key"
				m["DARAJA_ENVIRONMENT"] = "sandbox"
			},
			wantErr: "DARAJA_ENVIRONMENT must be 'production'",
		},
		{
			name:    "missing daraja consumer key",
			mutate:  func(m map[string]string) { delete(m, "DARAJA_CONSUMER_KEY") },
			wantErr: "DARAJA_CONSUMER_KEY",
		},
		{
			name:    "missing daraja consumer secret",
			mutate:  func(m map[string]string) { delete(m, "DARAJA_CONSUMER_SECRET") },
			wantErr: "DARAJA_CONSUMER_SECRET",
		},
		{
			name:    "missing daraja passkey encryption key",
			mutate:  func(m map[string]string) { delete(m, "DARAJA_PASSKEY_ENCRYPTION_KEY") },
			wantErr: "DARAJA_PASSKEY_ENCRYPTION_KEY",
		},
		{
			name: "short daraja passkey encryption key",
			mutate: func(m map[string]string) {
				m["DARAJA_PASSKEY_ENCRYPTION_KEY"] = base64.StdEncoding.EncodeToString([]byte("too-short"))
			},
			wantErr: "DARAJA_PASSKEY_ENCRYPTION_KEY",
		},
		{
			name:    "invalid daraja base url",
			mutate:  func(m map[string]string) { m["DARAJA_BASE_URL"] = "ftp://invalid.example" },
			wantErr: "DARAJA_BASE_URL",
		},
		{
			name:    "invalid daraja callback url",
			mutate:  func(m map[string]string) { m["DARAJA_CALLBACK_URL"] = "not-a-url" },
			wantErr: "DARAJA_CALLBACK_URL",
		},
		{
			name:    "invalid concurrency",
			mutate:  func(m map[string]string) { m["WORKER_CONCURRENCY"] = "0" },
			wantErr: "WORKER_CONCURRENCY",
		},
		{
			name:    "invalid shutdown timeout",
			mutate:  func(m map[string]string) { m["WORKER_SHUTDOWN_TIMEOUT"] = "not-a-duration" },
			wantErr: "WORKER_SHUTDOWN_TIMEOUT",
		},
		{
			name:    "invalid retention days",
			mutate:  func(m map[string]string) { m["PURGE_RETENTION_DAYS"] = "-3" },
			wantErr: "PURGE_RETENTION_DAYS",
		},
		{
			name:    "invalid enable purge bool",
			mutate:  func(m map[string]string) { m["ENABLE_PURGE_SCHEDULER"] = "maybe" },
			wantErr: "ENABLE_PURGE_SCHEDULER",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := make(map[string]string, len(base))
			for k, v := range base {
				env[k] = v
			}
			tc.mutate(env)
			_, err := LoadWorkerConfig(mapEnv(env))
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestRunMainReturnsNonZeroExitCodeOnFatalErrors(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))

	// 1. Invalid configuration returns exit code 1.
	if code := runMain(context.Background(), mapEnv(map[string]string{}), logger); code != 1 {
		t.Fatalf("expected exit code 1 on invalid config, got %d", code)
	}

	// 2. Unreachable Redis returns exit code 1 without leaking secrets in logs.
	env := baseValidEnv()
	env["REDIS_URL"] = "redis://:supersecretredis@127.0.0.1:1/0"
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if code := runMain(ctx, mapEnv(env), logger); code != 1 {
		t.Fatalf("expected exit code 1 on unreachable redis, got %d", code)
	}
	if strings.Contains(logBuf.String(), env["DARAJA_PASSKEY_ENCRYPTION_KEY"]) || strings.Contains(logBuf.String(), env["DARAJA_CONSUMER_SECRET"]) {
		t.Fatalf("sensitive Daraja credentials leaked into worker startup logs: %s", logBuf.String())
	}
}

func TestRunWorkerFailsFastOnMissingDecryptorOrUnreachableRedis(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	// Missing passkey decryptor key fails before touching Redis/Postgres.
	err := RunWorker(ctx, WorkerConfig{
		Environment:          "development",
		DatabaseURL:          "postgres://user:pass@127.0.0.1:1/ikonex?sslmode=disable",
		RedisAddr:            "127.0.0.1:1",
		SMSConfig:            notifications.SMSConfig{Username: "sandbox"},
		DarajaEnvironment:    "sandbox",
		DarajaConsumerKey:    "ck",
		DarajaConsumerSecret: "cs",
		Concurrency:          2,
		ShutdownTimeout:      2 * time.Second,
		PurgeRetentionDays:   7,
	}, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "DARAJA_PASSKEY_ENCRYPTION_KEY") {
		t.Fatalf("expected missing passkey key error, got %v", err)
	}

	// Valid config with unreachable Redis fails fast at ping.
	err = RunWorker(ctx, WorkerConfig{
		Environment:                "development",
		DatabaseURL:                "postgres://user:pass@127.0.0.1:1/ikonex?sslmode=disable",
		RedisAddr:                  "127.0.0.1:1",
		SMSConfig:                  notifications.SMSConfig{Username: "sandbox"},
		DarajaEnvironment:          "sandbox",
		DarajaConsumerKey:          "ck",
		DarajaConsumerSecret:       "cs",
		DarajaPasskeyEncryptionKey: validTestPasskeyKey(),
		Concurrency:                2,
		ShutdownTimeout:            2 * time.Second,
		PurgeRetentionDays:         7,
	}, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "redis ping failed") {
		t.Fatalf("expected fast redis ping failure, got %v", err)
	}
}

func requireTestRedisAndDB(t *testing.T) (string, string) {
	t.Helper()
	redisAddr := strings.TrimSpace(os.Getenv("DEV05_TEST_REDIS_ADDR"))
	if redisAddr == "" {
		redisAddr = "127.0.0.1:6379"
	}
	conn, err := net.DialTimeout("tcp", redisAddr, 500*time.Millisecond)
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatalf("Redis is required in CI at %s: %v", redisAddr, err)
		}
		t.Skipf("skipping live worker lifecycle test; Redis unavailable at %s", redisAddr)
	}
	_ = conn.Close()

	dbURL := strings.TrimSpace(os.Getenv("DEV05_TEST_DATABASE_URL"))
	if dbURL == "" {
		if os.Getenv("CI") != "" {
			t.Fatal("DEV05_TEST_DATABASE_URL is required in CI")
		}
		t.Skip("skipping live worker lifecycle test; DEV05_TEST_DATABASE_URL not set")
	}
	return redisAddr, dbURL
}

func TestRunWorkerLifecycleAndValidation(t *testing.T) {
	redisAddr, dbURL := requireTestRedisAndDB(t)
	validKey := validTestPasskeyKey()

	// 1. Reachable Redis + unreachable Postgres fails fast.
	ctxPG, cancelPG := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelPG()
	err := RunWorker(ctxPG, WorkerConfig{
		Environment:                "development",
		DatabaseURL:                "postgres://user:pass@127.0.0.1:1/ikonex?sslmode=disable",
		RedisAddr:                  redisAddr,
		SMSConfig:                  notifications.SMSConfig{Username: "sandbox"},
		DarajaEnvironment:          "sandbox",
		DarajaConsumerKey:          "ck",
		DarajaConsumerSecret:       "cs",
		DarajaPasskeyEncryptionKey: validKey,
		Concurrency:                2,
		ShutdownTimeout:            2 * time.Second,
		PurgeRetentionDays:         7,
	}, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "postgres ping failed") {
		t.Fatalf("expected fast postgres ping failure, got %v", err)
	}

	// 2. ENABLE_PURGE_SCHEDULER=true with nil purger fails fast.
	ctxPurge, cancelPurge := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelPurge()
	err = RunWorker(ctxPurge, WorkerConfig{
		Environment:                "development",
		DatabaseURL:                dbURL,
		RedisAddr:                  redisAddr,
		SMSConfig:                  notifications.SMSConfig{Username: "sandbox"},
		DarajaEnvironment:          "sandbox",
		DarajaConsumerKey:          "ck",
		DarajaConsumerSecret:       "cs",
		DarajaPasskeyEncryptionKey: validKey,
		Concurrency:                2,
		ShutdownTimeout:            2 * time.Second,
		PurgeRetentionDays:         7,
		EnablePurgeScheduler:       true,
	}, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "ENABLE_PURGE_SCHEDULER is true") {
		t.Fatalf("expected purge scheduler guard error, got %v", err)
	}

	// 3. Invalid STK_RECOVERY_CRON fails scheduler registration explicitly.
	ctxBadCron, cancelBadCron := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelBadCron()
	err = RunWorker(ctxBadCron, WorkerConfig{
		Environment:                "development",
		DatabaseURL:                dbURL,
		RedisAddr:                  redisAddr,
		SMSConfig:                  notifications.SMSConfig{Username: "sandbox"},
		DarajaEnvironment:          "sandbox",
		DarajaConsumerKey:          "ck",
		DarajaConsumerSecret:       "cs",
		DarajaPasskeyEncryptionKey: validKey,
		Concurrency:                2,
		ShutdownTimeout:            2 * time.Second,
		STKRecoveryCron:            "not-a-cron",
		PurgeRetentionDays:         7,
	}, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "register stk recovery scheduler") {
		t.Fatalf("expected invalid stk recovery cron error, got %v", err)
	}

	// 4. Valid live startup (registers STK recovery scheduler) and clean graceful shutdown.
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
	ctxRun, cancelRun := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- RunWorker(ctxRun, WorkerConfig{
			Environment:                "development",
			DatabaseURL:                dbURL,
			RedisAddr:                  redisAddr,
			SMSConfig:                  notifications.SMSConfig{Username: "sandbox"},
			DarajaEnvironment:          "sandbox",
			DarajaConsumerKey:          "ck",
			DarajaConsumerSecret:       "cs",
			DarajaPasskeyEncryptionKey: validKey,
			Concurrency:                2,
			ShutdownTimeout:            3 * time.Second,
			STKRecoveryCron:            "*/2 * * * *",
			PurgeRetentionDays:         7,
			EnablePurgeScheduler:       false,
		}, nil, logger)
	}()

	time.Sleep(300 * time.Millisecond)
	cancelRun()

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("expected clean shutdown without error, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for RunWorker graceful shutdown")
	}
	if !strings.Contains(logBuf.String(), "registered stranded stk poll recovery schedule") {
		t.Fatalf("expected STK recovery schedule registration log, got: %s", logBuf.String())
	}
	if strings.Contains(logBuf.String(), validKey) {
		t.Fatalf("passkey encryption key leaked into logs: %s", logBuf.String())
	}
}
