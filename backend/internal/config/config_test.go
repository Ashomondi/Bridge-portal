package config

import (
	"strings"
	"testing"
)

func setValidEnvironment(t *testing.T) {
	t.Helper()
	t.Setenv("ENVIRONMENT", "development")
	t.Setenv("DB_NAME", "ikonex_academy")
	t.Setenv("JWT_SECRET", strings.Repeat("j", 32))
	t.Setenv("OTP_HMAC_SECRET", strings.Repeat("o", 32))
	t.Setenv("INTERNAL_SERVICE_TOKEN", strings.Repeat("i", 32))
	t.Setenv("AI_SERVICE_TOKEN", strings.Repeat("a", 32))
	t.Setenv("CONTEXT_SIGNING_KEY", strings.Repeat("c", 32))
	t.Setenv("AI_SERVICE_BASE_URL", "https://ai.ikonex.local/api/v1/ai")
	t.Setenv("PORTAL_BASE_URL", "https://portal.ikonex.ac.ke")
	t.Setenv("AI_SERVICE_ALLOW_INSECURE_HTTP", "")
}

func TestLoadRequiresEnvironment(t *testing.T) {
	setValidEnvironment(t)
	t.Setenv("ENVIRONMENT", "")

	if _, err := Load(); err == nil {
		t.Fatal("expected an error when ENVIRONMENT is missing")
	}
}

func TestLoadRejectsUnknownEnvironment(t *testing.T) {
	setValidEnvironment(t)
	t.Setenv("ENVIRONMENT", "prod-ish")

	if _, err := Load(); err == nil {
		t.Fatal("expected an error for an unknown environment")
	}
}

func TestLoadRequiresLongJWTSecret(t *testing.T) {
	setValidEnvironment(t)
	t.Setenv("JWT_SECRET", "too-short")

	if _, err := Load(); err == nil {
		t.Fatal("expected an error for a short JWT secret")
	}
}

func TestLoadDefaultsAndLists(t *testing.T) {
	setValidEnvironment(t)
	t.Setenv("CORS_ALLOWED_ORIGINS", "http://localhost:3000, https://app.ikonex.test")
	t.Setenv("TRUST_PROXY_HEADERS", "true")
	t.Setenv("TRUSTED_PROXY_CIDRS", "192.0.2.0/24")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Environment != "development" {
		t.Fatalf("Environment = %q, want development", cfg.Environment)
	}
	if len(cfg.CORS.AllowedOrigins) != 2 || cfg.CORS.AllowedOrigins[1] != "https://app.ikonex.test" {
		t.Fatalf("unexpected CORS origins: %#v", cfg.CORS.AllowedOrigins)
	}
	if !cfg.TrustProxyHeaders {
		t.Fatal("TrustProxyHeaders = false, want true")
	}
}

func TestLoadDefaultsCORSOrigins(t *testing.T) {
	setValidEnvironment(t)
	t.Setenv("CORS_ALLOWED_ORIGINS", "")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.CORS.AllowedOrigins) != 1 || cfg.CORS.AllowedOrigins[0] != "http://localhost:3000" {
		t.Fatalf("unexpected default CORS origins: %#v", cfg.CORS.AllowedOrigins)
	}
}

func TestLoadGatewayCredentialSeparationAndTransport(t *testing.T) {
	t.Run("missing internal service token", func(t *testing.T) {
		setValidEnvironment(t)
		t.Setenv("INTERNAL_SERVICE_TOKEN", "")
		if _, err := Load(); err == nil {
			t.Fatal("expected error for missing INTERNAL_SERVICE_TOKEN")
		}
	})

	t.Run("missing ai service token", func(t *testing.T) {
		setValidEnvironment(t)
		t.Setenv("AI_SERVICE_TOKEN", "")
		if _, err := Load(); err == nil {
			t.Fatal("expected error for missing AI_SERVICE_TOKEN")
		}
	})

	t.Run("missing context signing key", func(t *testing.T) {
		setValidEnvironment(t)
		t.Setenv("CONTEXT_SIGNING_KEY", "")
		if _, err := Load(); err == nil {
			t.Fatal("expected error for missing CONTEXT_SIGNING_KEY")
		}
	})

	t.Run("internal token cannot equal ai token", func(t *testing.T) {
		setValidEnvironment(t)
		shared := strings.Repeat("x", 32)
		t.Setenv("INTERNAL_SERVICE_TOKEN", shared)
		t.Setenv("AI_SERVICE_TOKEN", shared)
		if _, err := Load(); err == nil {
			t.Fatal("expected error when INTERNAL_SERVICE_TOKEN == AI_SERVICE_TOKEN")
		}
	})

	t.Run("internal token cannot equal context signing key", func(t *testing.T) {
		setValidEnvironment(t)
		shared := strings.Repeat("x", 32)
		t.Setenv("INTERNAL_SERVICE_TOKEN", shared)
		t.Setenv("CONTEXT_SIGNING_KEY", shared)
		if _, err := Load(); err == nil {
			t.Fatal("expected error when INTERNAL_SERVICE_TOKEN == CONTEXT_SIGNING_KEY")
		}
	})

	t.Run("ai token cannot equal context signing key", func(t *testing.T) {
		setValidEnvironment(t)
		shared := strings.Repeat("x", 32)
		t.Setenv("AI_SERVICE_TOKEN", shared)
		t.Setenv("CONTEXT_SIGNING_KEY", shared)
		if _, err := Load(); err == nil {
			t.Fatal("expected error when AI_SERVICE_TOKEN == CONTEXT_SIGNING_KEY")
		}
	})

	t.Run("production rejects http ai url even with insecure flag", func(t *testing.T) {
		setValidEnvironment(t)
		t.Setenv("ENVIRONMENT", "production")
		t.Setenv("DB_SSLMODE", "require")
		t.Setenv("AI_SERVICE_BASE_URL", "http://ai.ikonex.internal/api/v1/ai")
		t.Setenv("AI_SERVICE_ALLOW_INSECURE_HTTP", "true")
		if _, err := Load(); err == nil {
			t.Fatal("expected production http AI_SERVICE_BASE_URL to be rejected")
		}
	})

	t.Run("production accepts https ai url", func(t *testing.T) {
		setValidEnvironment(t)
		t.Setenv("ENVIRONMENT", "production")
		t.Setenv("DB_SSLMODE", "require")
		t.Setenv("AI_SERVICE_BASE_URL", "https://ai.ikonex.ac.ke/api/v1/ai")
		cfg, err := Load()
		if err != nil {
			t.Fatalf("expected production https AI_SERVICE_BASE_URL to pass: %v", err)
		}
		if cfg.AIServiceBaseURL != "https://ai.ikonex.ac.ke/api/v1/ai" {
			t.Fatalf("unexpected AIServiceBaseURL: %q", cfg.AIServiceBaseURL)
		}
	})

	t.Run("development rejects http ai url without explicit opt-in", func(t *testing.T) {
		setValidEnvironment(t)
		t.Setenv("AI_SERVICE_BASE_URL", "http://localhost:8000/api/v1/ai")
		if _, err := Load(); err == nil {
			t.Fatal("expected http AI_SERVICE_BASE_URL to require AI_SERVICE_ALLOW_INSECURE_HTTP=true")
		}
	})

	t.Run("development accepts http ai url with explicit opt-in", func(t *testing.T) {
		setValidEnvironment(t)
		t.Setenv("AI_SERVICE_BASE_URL", "http://localhost:8000/api/v1/ai")
		t.Setenv("AI_SERVICE_ALLOW_INSECURE_HTTP", "true")
		cfg, err := Load()
		if err != nil {
			t.Fatalf("expected explicit non-prod http AI_SERVICE_BASE_URL to pass: %v", err)
		}
		if !cfg.AllowInsecureAITransport {
			t.Fatal("expected AllowInsecureAITransport=true")
		}
	})

	t.Run("invalid ai url with embedded credentials rejected", func(t *testing.T) {
		setValidEnvironment(t)
		t.Setenv("AI_SERVICE_BASE_URL", "https://user:pass@ai.ikonex.ac.ke/api/v1/ai")
		if _, err := Load(); err == nil {
			t.Fatal("expected URL with embedded credentials to be rejected")
		}
	})
}
