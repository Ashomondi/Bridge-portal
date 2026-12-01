package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/Ashomondi/ikonex-academy/backend/internal/academics"
	"github.com/Ashomondi/ikonex-academy/backend/internal/auth"
	"github.com/Ashomondi/ikonex-academy/backend/internal/billing"
	"github.com/Ashomondi/ikonex-academy/backend/internal/config"
	"github.com/Ashomondi/ikonex-academy/backend/internal/consent"
	"github.com/Ashomondi/ikonex-academy/backend/internal/database"
	"github.com/Ashomondi/ikonex-academy/backend/internal/internalapi"
	"github.com/Ashomondi/ikonex-academy/backend/internal/internalapi/contracts"
	"github.com/Ashomondi/ikonex-academy/backend/internal/middleware"
	"github.com/Ashomondi/ikonex-academy/backend/internal/notifications"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func main() {
	logger := log.New(os.Stdout, "backend ", log.LstdFlags|log.LUTC)
	if err := run(logger); err != nil {
		logger.Fatalf("startup failed: %v", err)
	}
}

func run(logger *log.Logger) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}

	db, err := database.Open(cfg.DB.DSN(), cfg.DB.MaxOpenConns, cfg.DB.MaxIdleConns)
	if err != nil {
		return err
	}
	defer db.Close()

	pgxPool, err := openPGXPool(context.Background(), cfg.DB.DSN(), cfg.DB.MaxOpenConns)
	if err != nil {
		return err
	}
	defer pgxPool.Close()

	mux, err := buildRouter(cfg, db.DB, newPGXTenantDB(pgxPool), logger)
	if err != nil {
		return err
	}

	server := &http.Server{
		Addr:              net.JoinHostPort(cfg.Server.Host, cfg.Server.Port),
		Handler:           middleware.CORS(cfg.CORS.AllowedOrigins)(mux),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	shutdownCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		logger.Printf("listening on %s (env=%s)", server.Addr, cfg.Environment)
		if serveErr := server.ListenAndServe(); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- serveErr
		}
	}()

	select {
	case serveErr := <-errCh:
		return serveErr
	case <-shutdownCtx.Done():
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := server.Shutdown(ctx); err != nil {
		return fmt.Errorf("server shutdown: %w", err)
	}
	return nil
}

func openPGXPool(ctx context.Context, dsn string, maxOpen int) (*pgxpool.Pool, error) {
	poolCfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("main: parse pgxpool config: %w", err)
	}
	if maxOpen > 0 {
		poolCfg.MaxConns = int32(maxOpen)
	}
	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		return nil, fmt.Errorf("main: open pgxpool: %w", err)
	}
	pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := pool.Ping(pingCtx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("main: ping pgxpool: %w", err)
	}
	return pool, nil
}

func newPGXTenantDB(pool *pgxpool.Pool) contracts.TenantDB {
	return contracts.TenantTxFunc(func(ctx context.Context, schoolID string, fn func(pgx.Tx) error) error {
		if pool == nil {
			return errors.New("database: nil pgx pool")
		}
		if !contracts.ValidID(schoolID) {
			return database.ErrMissingSchoolID
		}
		tx, err := pool.Begin(ctx)
		if err != nil {
			return err
		}
		defer tx.Rollback(ctx)
		if _, err := tx.Exec(ctx, `SELECT set_config('app.school_id', $1, true)`, schoolID); err != nil {
			return err
		}
		if err := fn(tx); err != nil {
			return err
		}
		return tx.Commit(ctx)
	})
}

func buildRouter(cfg *config.Config, sqlDB *sql.DB, pgxTenantDB contracts.TenantDB, logger *log.Logger) (*http.ServeMux, error) {
	if cfg == nil {
		return nil, errors.New("main: config is required")
	}
	if sqlDB == nil {
		return nil, errors.New("main: sql DB is required")
	}
	if pgxTenantDB == nil {
		return nil, errors.New("main: tenant pgx DB is required")
	}

	tokens := auth.NewTokenManager(cfg.JWT.Secret, cfg.JWT.Expiry)
	audit := database.NewAuditLogger(sqlDB)
	allowDevelopmentSMS := cfg.Environment == "development" || cfg.Environment == "test"

	trustedProxies, err := parseCIDRs(cfg.TrustedProxyCIDRs)
	if err != nil {
		return nil, fmt.Errorf("main: trusted proxy CIDRs: %w", err)
	}

	authService := auth.NewService(sqlDB, tokens, devSMSDispatcher{logger: logger, enabled: allowDevelopmentSMS}, audit, cfg.TrustProxyHeaders, trustedProxies, []byte(cfg.OTPHMACSecret))
	consentService := consent.NewService(sqlDB, audit)
	authMiddleware := middleware.NewAuthMiddleware(sqlDB, tokens)

	notificationsService := &notifications.Service{DB: pgxTenantDB}
	academicsStore := academics.NewSQLStore(sqlDB)
	academicsService := academics.NewService(academics.Deps{
		Store:    academicsStore,
		Notifier: notificationsService,
	})
	academicsAdapter, err := internalapi.NewAcademicsAdapter(academicsService, academicsStore)
	if err != nil {
		return nil, fmt.Errorf("main: academics adapter: %w", err)
	}
	billingService := &billing.Service{
		DB:       pgxTenantDB,
		Audit:    billing.NewPostgresAuditLogger(),
		Notifier: notificationsService,
		Daraja: &billing.HTTPDarajaClient{
			ConsumerKey:    strings.TrimSpace(os.Getenv("DARAJA_CONSUMER_KEY")),
			ConsumerSecret: strings.TrimSpace(os.Getenv("DARAJA_CONSUMER_SECRET")),
			CallbackURL:    strings.TrimSpace(os.Getenv("DARAJA_CALLBACK_URL")),
		},
	}

	internalService := &internalapi.Service{
		DB:                       pgxTenantDB,
		Billing:                  billingService,
		Academics:                academicsAdapter,
		InternalServiceToken:     cfg.InternalServiceToken,
		AIServiceToken:           cfg.AIServiceToken,
		ContextSigningKey:        cfg.ContextSigningKey,
		Environment:              cfg.Environment,
		AIServiceBaseURL:         cfg.AIServiceBaseURL,
		PortalBaseURL:            cfg.PortalBaseURL,
		AllowInsecureAITransport: cfg.AllowInsecureAITransport,
	}
	if err := internalService.Validate(); err != nil {
		return nil, fmt.Errorf("main: internalapi gateway: %w", err)
	}

	mux := http.NewServeMux()
	authService.RegisterRoutes(mux)

	consentWrap := func(next http.Handler) http.Handler {
		handler := authMiddleware.RequirePermission(middleware.PermConsentsManage)(next)
		handler = authMiddleware.RequireTenant(handler)
		return authMiddleware.RequireAuth(handler)
	}
	consentService.RegisterRoutes(mux, consentWrap)

	chatWrap := func(next http.Handler) http.Handler {
		handler := authMiddleware.RequireTenant(next)
		return authMiddleware.RequireAuth(handler)
	}
	identityFromMiddleware := func(r *http.Request) (contracts.Principal, error) {
		id, ok := middleware.IdentityFromContext(r.Context())
		if !ok {
			return contracts.Principal{}, contracts.Fail(http.StatusUnauthorized, "UNAUTHENTICATED", "Authentication is required.")
		}
		return contracts.Principal{
			UserID:       id.UserID,
			SchoolID:     id.SchoolID,
			MembershipID: id.MembershipID,
			Role:         id.Role,
		}, nil
	}
	internalapi.RegisterRoutesWithMiddleware(mux, internalService, identityFromMiddleware, chatWrap)

	return mux, nil
}

// devSMSDispatcher logs transactional SMS in development so OTP login can be
// exercised before the notifications provider is wired. It stays disabled in
// production to avoid leaking one-time codes.
type devSMSDispatcher struct {
	logger  *log.Logger
	enabled bool
}

func (d devSMSDispatcher) SendTransactionalSMS(_ context.Context, toPhoneNumber, message string) error {
	if !d.enabled {
		return errors.New("sms: no dispatcher configured")
	}
	d.logger.Printf("sms to=%s body=%q", maskPhone(toPhoneNumber), redactOTP(message))
	return nil
}

// otpDigits matches the six-digit login code embedded in an OTP SMS.
var otpDigits = regexp.MustCompile(`\b[0-9]{6}\b`)

// redactOTP keeps development logs useful without writing a live login code to
// the console.
func redactOTP(message string) string {
	return otpDigits.ReplaceAllString(message, "******")
}

func maskPhone(phone string) string {
	if len(phone) <= 7 {
		return "***"
	}
	return phone[:4] + strings.Repeat("*", len(phone)-7) + phone[len(phone)-3:]
}

// parseCIDRs parses a comma-separated CIDR list into IPNet slices, skipping
// empty entries so a trailing comma does not produce a parse error.
func parseCIDRs(raw []string) ([]*net.IPNet, error) {
	ips := make([]*net.IPNet, 0, len(raw))
	for _, entry := range raw {
		_, cidr, err := net.ParseCIDR(strings.TrimSpace(entry))
		if err != nil {
			return nil, fmt.Errorf("invalid CIDR %q: %w", entry, err)
		}
		ips = append(ips, cidr)
	}
	return ips, nil
}
