package main

import (
	"bytes"
	"context"
	"database/sql"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Ashomondi/ikonex-academy/backend/internal/config"
	"github.com/Ashomondi/ikonex-academy/backend/internal/internalapi/contracts"
	"github.com/jackc/pgx/v5"
	_ "github.com/jackc/pgx/v5/stdlib"
)

func validTestConfig() *config.Config {
	return &config.Config{
		Environment: "test",
		JWT: config.JWTConfig{
			Secret: strings.Repeat("j", 32),
			Expiry: time.Hour,
		},
		OTPHMACSecret:            strings.Repeat("o", 32),
		InternalServiceToken:     strings.Repeat("i", 32),
		AIServiceToken:           strings.Repeat("a", 32),
		ContextSigningKey:        strings.Repeat("c", 32),
		AIServiceBaseURL:         "https://ai.ikonex.test/api/v1/ai",
		PortalBaseURL:            "https://portal.ikonex.test",
		AllowInsecureAITransport: false,
	}
}

func noopTenantDB() contracts.TenantDB {
	return contracts.TenantTxFunc(func(context.Context, string, func(pgx.Tx) error) error {
		return nil
	})
}

func TestBuildRouterFailsWhenMandatoryGatewayDependenciesMissing(t *testing.T) {
	sqlDB, err := sql.Open("pgx", "postgres://invalid:invalid@127.0.0.1:1/test?sslmode=disable")
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer sqlDB.Close()
	logger := log.New(io.Discard, "", 0)

	if _, err := buildRouter(nil, sqlDB, noopTenantDB(), logger); err == nil {
		t.Fatal("expected error when config is nil")
	}
	if _, err := buildRouter(validTestConfig(), nil, noopTenantDB(), logger); err == nil {
		t.Fatal("expected error when sqlDB is nil")
	}
	if _, err := buildRouter(validTestConfig(), sqlDB, nil, logger); err == nil {
		t.Fatal("expected error when pgxTenantDB is nil")
	}

	cfgShared := validTestConfig()
	cfgShared.AIServiceToken = cfgShared.InternalServiceToken
	if _, err := buildRouter(cfgShared, sqlDB, noopTenantDB(), logger); err == nil {
		t.Fatal("expected startup failure when AI_SERVICE_TOKEN equals INTERNAL_SERVICE_TOKEN")
	}

	cfgMissingSign := validTestConfig()
	cfgMissingSign.ContextSigningKey = ""
	if _, err := buildRouter(cfgMissingSign, sqlDB, noopTenantDB(), logger); err == nil {
		t.Fatal("expected startup failure when CONTEXT_SIGNING_KEY is missing")
	}

	cfgProdHTTP := validTestConfig()
	cfgProdHTTP.Environment = "production"
	cfgProdHTTP.AIServiceBaseURL = "http://ai.ikonex.internal/api/v1/ai"
	cfgProdHTTP.AllowInsecureAITransport = true
	if _, err := buildRouter(cfgProdHTTP, sqlDB, noopTenantDB(), logger); err == nil {
		t.Fatal("expected startup failure for HTTP AI URL in production")
	}
}

func TestBuildRouterRegistersAllGatewayRoutesWithAuthEnforcement(t *testing.T) {
	sqlDB, err := sql.Open("pgx", "postgres://invalid:invalid@127.0.0.1:1/test?sslmode=disable")
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer sqlDB.Close()

	mux, err := buildRouter(validTestConfig(), sqlDB, noopTenantDB(), log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatalf("buildRouter: %v", err)
	}

	routes := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/api/v1/internal/school-profile", ""},
		{http.MethodGet, "/api/v1/internal/parents/11111111-1111-4111-8111-111111111111/children", ""},
		{http.MethodGet, "/api/v1/internal/students/11111111-1111-4111-8111-111111111111/fee-balance", ""},
		{http.MethodGet, "/api/v1/internal/students/11111111-1111-4111-8111-111111111111/attendance-summary", ""},
		{http.MethodGet, "/api/v1/internal/students/11111111-1111-4111-8111-111111111111/marks-summary", ""},
		{http.MethodPost, "/api/v1/internal/payments/stk-push", `{}`},
		{http.MethodPost, "/api/v1/internal/ai/audit-log", `{}`},
		{http.MethodPost, "/api/v1/chat/message", `{"message":"hi"}`},
	}

	for _, tc := range routes {
		req := httptest.NewRequest(tc.method, tc.path, bytes.NewBufferString(tc.body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		// Every route must be mounted (not 404) and reject unauthenticated callers with 401.
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s without auth: got status %d, want 401 (body=%s)", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}

	// Verify /api/v1/chat/message cannot be authenticated with INTERNAL_SERVICE_TOKEN
	// (public endpoints must never inherit internal-service privileges).
	chatReq := httptest.NewRequest(http.MethodPost, "/api/v1/chat/message", bytes.NewBufferString(`{"message":"hello"}`))
	chatReq.Header.Set("Content-Type", "application/json")
	chatReq.Header.Set("X-Internal-Service-Token", validTestConfig().InternalServiceToken)
	chatRec := httptest.NewRecorder()
	mux.ServeHTTP(chatRec, chatReq)
	if chatRec.Code != http.StatusUnauthorized {
		t.Fatalf("POST /api/v1/chat/message with internal token only: got %d, want 401", chatRec.Code)
	}
}
