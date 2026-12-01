package jobs_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Ashomondi/ikonex-academy/backend/internal/billing"
	"github.com/Ashomondi/ikonex-academy/backend/internal/internalapi/contracts"
	"github.com/Ashomondi/ikonex-academy/backend/internal/jobs"
	"github.com/Ashomondi/ikonex-academy/backend/internal/notifications"
	"github.com/hibiken/asynq"
	"github.com/redis/go-redis/v9"
)

type mockSMSDispatcher struct {
	mu         sync.Mutex
	dispatched []notifications.SMSMessage
	err        error
	onDispatch func(ctx context.Context, msg notifications.SMSMessage) error
}

func (m *mockSMSDispatcher) DispatchSMS(ctx context.Context, msg notifications.SMSMessage) error {
	if m.onDispatch != nil {
		return m.onDispatch(ctx, msg)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return m.err
	}
	m.dispatched = append(m.dispatched, msg)
	return nil
}

type mockSTKPoller struct {
	mu    sync.Mutex
	polls []struct{ schoolID, reqID string }
	err   error
}

func (m *mockSTKPoller) PollSTKRequest(_ context.Context, schoolID, stkRequestID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return m.err
	}
	m.polls = append(m.polls, struct{ schoolID, reqID string }{schoolID, stkRequestID})
	return nil
}

type mockSTKRescheduler struct {
	mu        sync.Mutex
	scheduled []struct {
		schoolID, reqID, checkoutID string
		attempt, maxAttempts        int
		delay                       time.Duration
	}
	err error
}

func (m *mockSTKRescheduler) EnqueueSTKPollAttempt(_ context.Context, schoolID, stkRequestID, checkoutRequestID string, attempt, maxAttempts int, delay time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return m.err
	}
	m.scheduled = append(m.scheduled, struct {
		schoolID, reqID, checkoutID string
		attempt, maxAttempts        int
		delay                       time.Duration
	}{schoolID, stkRequestID, checkoutRequestID, attempt, maxAttempts, delay})
	return nil
}

type mockSTKRecovery struct {
	mu        sync.Mutex
	calls     []string
	recovered map[string]int
	errs      map[string]error
}

func (m *mockSTKRecovery) RetryUnscheduledSTKPolls(_ context.Context, schoolID string) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, schoolID)
	return m.recovered[schoolID], m.errs[schoolID]
}

type mockPurger struct {
	mu           sync.Mutex
	calledDays   []int
	purgedResult int64
	err          error
}

func (m *mockPurger) PurgeExpiredUnverifiedSubmissions(_ context.Context, retentionDays int) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return 0, m.err
	}
	m.calledDays = append(m.calledDays, retentionDays)
	return m.purgedResult, nil
}

type memoryIdempotencyStore struct {
	mu       sync.Mutex
	claimed  map[string]string
	claimErr error
	released []string
}

func newMemoryIdempotencyStore() *memoryIdempotencyStore {
	return &memoryIdempotencyStore{claimed: make(map[string]string)}
}

func (s *memoryIdempotencyStore) Claim(_ context.Context, key string, _ time.Duration) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.claimErr != nil {
		return "", false, s.claimErr
	}
	if _, exists := s.claimed[key]; exists {
		return "", false, nil
	}
	tok := fmt.Sprintf("tok-%d", len(s.claimed)+1)
	s.claimed[key] = tok
	return tok, true, nil
}

func (s *memoryIdempotencyStore) Release(_ context.Context, key, token string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cur, ok := s.claimed[key]; ok && cur == token {
		delete(s.claimed, key)
		s.released = append(s.released, key)
	}
	return nil
}

func requireTestRedis(t *testing.T) string {
	t.Helper()
	addr := strings.TrimSpace(os.Getenv("DEV05_TEST_REDIS_ADDR"))
	if addr == "" {
		addr = "127.0.0.1:6379"
	}
	conn, err := net.DialTimeout("tcp", addr, 500*time.Millisecond)
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatalf("Redis is required in CI at %s: %v", addr, err)
		}
		t.Skipf("skipping Redis integration test; Redis unavailable at %s", addr)
	}
	_ = conn.Close()
	return addr
}

func flushTestRedisDB(t *testing.T, addr string, db int) *redis.Client {
	t.Helper()
	rdb := redis.NewClient(&redis.Options{Addr: addr, DB: db})
	t.Cleanup(func() { _ = rdb.Close() })
	if err := rdb.FlushDB(context.Background()).Err(); err != nil {
		t.Fatalf("flush test redis db %d: %v", db, err)
	}
	return rdb
}

func TestInterfaceSatisfaction(t *testing.T) {
	var _ billing.STKPollQueue = (*jobs.Client)(nil)
	var _ jobs.STKPollRescheduler = (*jobs.Client)(nil)
	var _ jobs.STKRecoveryRunner = (*billing.Service)(nil)
	var _ jobs.SchoolLister = (*jobs.TenantDBAdapter)(nil)
	var _ jobs.UnverifiedSubmissionPurger = jobs.UnverifiedPurgerFunc(nil)
	var _ jobs.SMSIdempotencyStore = (*jobs.RedisSMSIdempotencyStore)(nil)
}

func TestNewTransactionalSMSTaskValidationAndOTPExpiry(t *testing.T) {
	fixedNow := time.Date(2026, 11, 24, 9, 0, 0, 0, time.UTC)
	task, err := jobs.NewTransactionalSMSTaskWithOptions(notifications.SMSMessage{
		To:      "0712345678",
		Body:    "Your OTP is 654321",
		Purpose: notifications.WhatsAppSessionOTP,
	}, jobs.SMSTaskOptions{
		IdempotencyKey: "  otp-challenge-1  ",
		Now:            func() time.Time { return fixedNow },
	})
	if err != nil {
		t.Fatalf("unexpected error creating sms task: %v", err)
	}
	if task.Type() != jobs.TypeTransactionalSMS {
		t.Fatalf("task type mismatch: got %s, want %s", task.Type(), jobs.TypeTransactionalSMS)
	}
	var payload jobs.SMSPayload
	if err := json.Unmarshal(task.Payload(), &payload); err != nil {
		t.Fatalf("failed to unmarshal payload: %v", err)
	}
	if payload.To != "+254712345678" {
		t.Fatalf("expected normalized phone +254712345678, got %q", payload.To)
	}
	if payload.ExpiresAt == nil || !payload.ExpiresAt.Equal(fixedNow.Add(jobs.DefaultOTPTTL)) {
		t.Fatalf("expected OTP expiry %v, got %v", fixedNow.Add(jobs.DefaultOTPTTL), payload.ExpiresAt)
	}
	if payload.IdempotencyKey != "otp-challenge-1" {
		t.Fatalf("expected normalized idempotency key otp-challenge-1, got %q", payload.IdempotencyKey)
	}

	// Excessively long OTP expiry is capped to DefaultOTPTTL.
	farFuture := fixedNow.Add(24 * time.Hour)
	cappedTask, err := jobs.NewTransactionalSMSTaskWithOptions(notifications.SMSMessage{
		To:      "+254712345678",
		Body:    "Your OTP is 111222",
		Purpose: notifications.AppLoginOTP,
	}, jobs.SMSTaskOptions{
		ExpiresAt: &farFuture,
		Now:       func() time.Time { return fixedNow },
	})
	if err != nil {
		t.Fatalf("unexpected error creating capped otp task: %v", err)
	}
	var cappedPayload jobs.SMSPayload
	if err := json.Unmarshal(cappedTask.Payload(), &cappedPayload); err != nil {
		t.Fatal(err)
	}
	if cappedPayload.ExpiresAt == nil || !cappedPayload.ExpiresAt.Equal(fixedNow.Add(jobs.DefaultOTPTTL)) {
		t.Fatalf("expected OTP expiry capped at %v, got %v", fixedNow.Add(jobs.DefaultOTPTTL), cappedPayload.ExpiresAt)
	}

	// Zero expiry timestamp is rejected.
	zeroTime := time.Time{}
	if _, err := jobs.NewTransactionalSMSTaskWithOptions(notifications.SMSMessage{
		To:      "+254712345678",
		Body:    "OTP",
		Purpose: notifications.AppLoginOTP,
	}, jobs.SMSTaskOptions{ExpiresAt: &zeroTime}); err == nil {
		t.Fatal("expected error for zero expiry timestamp")
	}

	// Control characters in idempotency key are rejected.
	if _, err := jobs.NewTransactionalSMSTaskWithOptions(notifications.SMSMessage{
		To:      "+254712345678",
		Body:    "OTP",
		Purpose: notifications.AppLoginOTP,
	}, jobs.SMSTaskOptions{IdempotencyKey: "bad\nkey"}); !errors.Is(err, jobs.ErrInvalidIdempotencyKey) {
		t.Fatalf("expected ErrInvalidIdempotencyKey, got %v", err)
	}

	// Non-OTP transactional notice has no forced OTP expiry unless explicitly set.
	noticeTask, err := jobs.NewTransactionalSMSTask(notifications.SMSMessage{
		To:      "+254712345678",
		Body:    "Your phone number was changed.",
		Purpose: notifications.PhoneChangeNotice,
	})
	if err != nil {
		t.Fatalf("unexpected error creating notice task: %v", err)
	}
	var noticePayload jobs.SMSPayload
	if err := json.Unmarshal(noticeTask.Payload(), &noticePayload); err != nil {
		t.Fatal(err)
	}
	if noticePayload.ExpiresAt != nil {
		t.Fatalf("expected nil ExpiresAt for phone_change_notice, got %v", noticePayload.ExpiresAt)
	}

	if _, err := jobs.NewTransactionalSMSTask(notifications.SMSMessage{
		To: "not-a-number", Body: "OTP", Purpose: notifications.AppLoginOTP,
	}); err == nil {
		t.Fatal("expected error on invalid phone number")
	}
	if _, err := jobs.NewTransactionalSMSTask(notifications.SMSMessage{
		To: "0712345678", Body: "   ", Purpose: notifications.AppLoginOTP,
	}); err == nil {
		t.Fatal("expected error on empty body")
	}
	if _, err := jobs.NewTransactionalSMSTask(notifications.SMSMessage{
		To: "0712345678", Body: "Marketing", Purpose: "promotional_broadcast",
	}); err == nil {
		t.Fatal("expected error on non-transactional purpose")
	}
}

func TestHandleTransactionalSMSPolicyExpiryAndRevocation(t *testing.T) {
	ctx := context.Background()
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))

	fixedNow := time.Date(2026, 11, 24, 9, 0, 0, 0, time.UTC)
	validTask, err := jobs.NewTransactionalSMSTaskWithOptions(notifications.SMSMessage{
		To:      "+254712345678",
		Body:    "Your login code is 987654",
		Purpose: notifications.AppLoginOTP,
	}, jobs.SMSTaskOptions{Now: func() time.Time { return fixedNow }})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Nil dispatcher must fail operationally (NOT SkipRetry / RevokeTask).
	nilHandler := jobs.HandleTransactionalSMS(jobs.WorkerDeps{SMSDispatcher: nil, Logger: logger})
	err = nilHandler(ctx, validTask)
	if !errors.Is(err, jobs.ErrMissingDependency) || errors.Is(err, asynq.SkipRetry) || errors.Is(err, asynq.RevokeTask) {
		t.Fatalf("expected retryable ErrMissingDependency for nil dispatcher, got %v", err)
	}

	// 2. Success before expiry.
	dispatcher := &mockSMSDispatcher{}
	handler := jobs.HandleTransactionalSMS(jobs.WorkerDeps{
		SMSDispatcher: dispatcher,
		Logger:        logger,
		Now:           func() time.Time { return fixedNow.Add(2 * time.Minute) },
	})
	if err := handler(ctx, validTask); err != nil {
		t.Fatalf("handler failed on valid unexpired task: %v", err)
	}
	if len(dispatcher.dispatched) != 1 {
		t.Fatalf("expected 1 dispatched sms, got %d", len(dispatcher.dispatched))
	}

	// 3. Exact boundary (now == expiresAt) and past expiry revoke task without calling provider or archiving.
	for _, offset := range []time.Duration{jobs.DefaultOTPTTL, jobs.DefaultOTPTTL + time.Minute} {
		dispatcher.dispatched = nil
		expiredHandler := jobs.HandleTransactionalSMS(jobs.WorkerDeps{
			SMSDispatcher: dispatcher,
			Logger:        logger,
			Now:           func() time.Time { return fixedNow.Add(offset) },
		})
		err = expiredHandler(ctx, validTask)
		if !errors.Is(err, asynq.RevokeTask) || errors.Is(err, asynq.SkipRetry) {
			t.Fatalf("offset %v: expected asynq.RevokeTask (never archived) for expired OTP, got %v", offset, err)
		}
		if len(dispatcher.dispatched) != 0 {
			t.Fatalf("offset %v: expected expired OTP not to call provider, got %d calls", offset, len(dispatcher.dispatched))
		}
	}

	// 4. OTP payload missing ExpiresAt is revoked safely without dispatching.
	noExpiryRaw, _ := json.Marshal(jobs.SMSPayload{
		To:      "+254712345678",
		Body:    "Your login code is 987654",
		Purpose: notifications.AppLoginOTP,
	})
	dispatcher.dispatched = nil
	err = handler(ctx, asynq.NewTask(jobs.TypeTransactionalSMS, noExpiryRaw))
	if !errors.Is(err, asynq.RevokeTask) {
		t.Fatalf("expected asynq.RevokeTask for OTP missing expiry, got %v", err)
	}
	if len(dispatcher.dispatched) != 0 {
		t.Fatal("OTP missing expiry must never be dispatched")
	}

	// 5. Non-retryable SMSDeliveryError (auth/4xx/provider rejection) -> RevokeTask (never archived).
	dispatcher.err = &notifications.SMSDeliveryError{Code: "PROVIDER_REJECTED", Retryable: false}
	err = handler(ctx, validTask)
	if !errors.Is(err, asynq.RevokeTask) {
		t.Fatalf("expected asynq.RevokeTask on non-retryable SMSDeliveryError, got %v", err)
	}

	// 6. Permanent validation errors (ErrInvalidPhone / ErrInvalidSMS) -> RevokeTask.
	for _, permErr := range []error{notifications.ErrInvalidPhone, notifications.ErrInvalidSMS} {
		dispatcher.err = permErr
		err = handler(ctx, validTask)
		if !errors.Is(err, asynq.RevokeTask) {
			t.Fatalf("expected asynq.RevokeTask for %v, got %v", permErr, err)
		}
	}

	// 7. Retryable SMSDeliveryError (5xx / 429 / transport) -> retryable (not RevokeTask / SkipRetry).
	dispatcher.err = &notifications.SMSDeliveryError{Code: "HTTP_ERROR", Retryable: true}
	err = handler(ctx, validTask)
	if err == nil || errors.Is(err, asynq.SkipRetry) || errors.Is(err, asynq.RevokeTask) {
		t.Fatalf("expected retryable error on retryable SMSDeliveryError, got %v", err)
	}

	// 8. Malformed payload -> RevokeTask (never archived, never leaks raw payload in logs).
	err = handler(ctx, asynq.NewTask(jobs.TypeTransactionalSMS, []byte(`{"body":"987654","to":"+254712345678"`)))
	if !errors.Is(err, asynq.RevokeTask) {
		t.Fatalf("expected asynq.RevokeTask on malformed payload, got %v", err)
	}

	// Verify zero sensitive data leaked into logs across all scenarios.
	if strings.Contains(logBuf.String(), "987654") || strings.Contains(logBuf.String(), "+254712345678") {
		t.Fatalf("OTP or full phone number leaked into logs: %s", logBuf.String())
	}
}

func TestEnqueueTransactionalSMSIdempotencyFailuresAndRelease(t *testing.T) {
	ctx := context.Background()
	msg := notifications.SMSMessage{
		To:      "+254712345678",
		Body:    "Your login code is 123456",
		Purpose: notifications.AppLoginOTP,
	}

	// 1. Missing idempotency store when IdempotencyKey is set must fail explicitly.
	unwiredClient := jobs.NewClient(asynq.NewClient(asynq.RedisClientOpt{Addr: "127.0.0.1:1"}))
	defer unwiredClient.Close()
	if _, err := unwiredClient.EnqueueTransactionalSMSWithOptions(ctx, msg, jobs.SMSTaskOptions{
		IdempotencyKey: "key-1",
	}); !errors.Is(err, jobs.ErrIdempotencyStoreRequired) {
		t.Fatalf("expected ErrIdempotencyStoreRequired, got %v", err)
	}

	// 2. Redis unavailable on idempotency store surfaces explicit error.
	failingStore := newMemoryIdempotencyStore()
	failingStore.claimErr = errors.New("redis connection refused")
	clientFailingStore := jobs.NewClientWithIdempotency(asynq.NewClient(asynq.RedisClientOpt{Addr: "127.0.0.1:1"}), failingStore)
	defer clientFailingStore.Close()
	if _, err := clientFailingStore.EnqueueTransactionalSMSWithOptions(ctx, msg, jobs.SMSTaskOptions{
		IdempotencyKey: "key-2",
	}); err == nil || !strings.Contains(err.Error(), "redis connection refused") {
		t.Fatalf("expected explicit redis claim error, got %v", err)
	}

	// 3. Temporary Asynq enqueue failure atomically releases the claimed marker so caller can retry.
	memStore := newMemoryIdempotencyStore()
	unreachableAsynq := asynq.NewClient(asynq.RedisClientOpt{Addr: "127.0.0.1:1"})
	clientUnreachable := jobs.NewClientWithIdempotency(unreachableAsynq, memStore)
	defer clientUnreachable.Close()
	if _, err := clientUnreachable.EnqueueTransactionalSMSWithOptions(ctx, msg, jobs.SMSTaskOptions{
		IdempotencyKey: "key-temp-fail",
	}); err == nil {
		t.Fatal("expected error when Asynq Redis is unreachable")
	}
	if len(memStore.released) != 1 || memStore.released[0] != "key-temp-fail" {
		t.Fatalf("expected failed enqueue to release idempotency marker, released=%v", memStore.released)
	}
	if len(memStore.claimed) != 0 {
		t.Fatalf("expected marker map to be empty after release, got %v", memStore.claimed)
	}
}

func TestHandleSTKPollReschedulingLifetimeAndErrors(t *testing.T) {
	ctx := context.Background()
	schoolID := "11111111-1111-4111-8111-111111111111"
	reqID := "22222222-2222-4222-8222-222222222222"

	task, err := jobs.NewSTKPollTask(schoolID, reqID, "chk_123")
	if err != nil {
		t.Fatal(err)
	}

	// 1. Nil poller returns ErrMissingDependency (not SkipRetry).
	nilHandler := jobs.HandleSTKPoll(jobs.WorkerDeps{STKPoller: nil})
	if err := nilHandler(ctx, task); !errors.Is(err, jobs.ErrMissingDependency) || errors.Is(err, asynq.SkipRetry) {
		t.Fatalf("expected non-SkipRetry ErrMissingDependency for nil poller, got %v", err)
	}

	// 2. Pending transaction after poll -> schedules attempt 2.
	poller := &mockSTKPoller{}
	rescheduler := &mockSTKRescheduler{}
	pendingHandler := jobs.HandleSTKPoll(jobs.WorkerDeps{
		STKPoller:       poller,
		STKStatusLookup: jobs.STKStatusLookupFunc(func(context.Context, string, string) (string, error) { return "pending", nil }),
		STKRescheduler:  rescheduler,
	})
	if err := pendingHandler(ctx, task); err != nil {
		t.Fatalf("unexpected error on pending poll: %v", err)
	}
	if len(rescheduler.scheduled) != 1 || rescheduler.scheduled[0].attempt != 2 {
		t.Fatalf("expected rescheduled attempt 2, got %+v", rescheduler.scheduled)
	}

	// 3. Terminal statuses (succeeded, failed, timeout) -> do NOT reschedule.
	for _, terminal := range []string{"succeeded", "failed", "timeout"} {
		rescheduler.scheduled = nil
		terminalHandler := jobs.HandleSTKPoll(jobs.WorkerDeps{
			STKPoller:       poller,
			STKStatusLookup: jobs.STKStatusLookupFunc(func(context.Context, string, string) (string, error) { return terminal, nil }),
			STKRescheduler:  rescheduler,
		})
		if err := terminalHandler(ctx, task); err != nil {
			t.Fatalf("unexpected error on %s poll: %v", terminal, err)
		}
		if len(rescheduler.scheduled) != 0 {
			t.Fatalf("expected no reschedule for terminal status %s, got %+v", terminal, rescheduler.scheduled)
		}
	}

	// 4. Max attempts reached while still pending -> stops polling cleanly.
	rescheduler.scheduled = nil
	maxPayload, _ := json.Marshal(jobs.STKPollPayload{
		SchoolID:          schoolID,
		STKRequestID:      reqID,
		CheckoutRequestID: "chk_123",
		Attempt:           jobs.DefaultSTKPollMaxAttempts,
		MaxAttempts:       jobs.DefaultSTKPollMaxAttempts,
		EnqueuedAt:        time.Now().UTC(),
	})
	if err := pendingHandler(ctx, asynq.NewTask(jobs.TypeSTKPoll, maxPayload)); err != nil {
		t.Fatalf("unexpected error at max attempts: %v", err)
	}
	if len(rescheduler.scheduled) != 0 {
		t.Fatalf("expected polling to stop at max attempts, got %+v", rescheduler.scheduled)
	}

	// 5. Max lifetime exceeded -> stops polling cleanly.
	oldOrigin := time.Now().UTC().Add(-(jobs.DefaultSTKPollMaxLifetime + time.Minute))
	expiredLifetimePayload, _ := json.Marshal(jobs.STKPollPayload{
		SchoolID:          schoolID,
		STKRequestID:      reqID,
		CheckoutRequestID: "chk_123",
		Attempt:           1,
		MaxAttempts:       jobs.DefaultSTKPollMaxAttempts,
		EnqueuedAt:        oldOrigin,
	})
	if err := pendingHandler(ctx, asynq.NewTask(jobs.TypeSTKPoll, expiredLifetimePayload)); err != nil {
		t.Fatalf("unexpected error past max lifetime: %v", err)
	}
	if len(rescheduler.scheduled) != 0 {
		t.Fatalf("expected polling to stop after max lifetime, got %+v", rescheduler.scheduled)
	}

	// 6. 4xx and MPESA_NOT_CONFIGURED (missing/invalid passkey) -> SkipRetry; 5xx -> retryable.
	succeededHandler := jobs.HandleSTKPoll(jobs.WorkerDeps{
		STKPoller:       poller,
		STKStatusLookup: jobs.STKStatusLookupFunc(func(context.Context, string, string) (string, error) { return "succeeded", nil }),
		STKRescheduler:  rescheduler,
	})
	poller.err = contracts.Fail(http.StatusNotFound, "NOT_FOUND", "not found")
	if err := succeededHandler(ctx, task); !errors.Is(err, asynq.SkipRetry) {
		t.Fatalf("expected SkipRetry on 404, got %v", err)
	}
	poller.err = contracts.Fail(http.StatusServiceUnavailable, "MPESA_NOT_CONFIGURED", "passkey decrypt failed")
	if err := succeededHandler(ctx, task); !errors.Is(err, asynq.SkipRetry) {
		t.Fatalf("expected SkipRetry on MPESA_NOT_CONFIGURED, got %v", err)
	}
	poller.err = contracts.Fail(http.StatusBadGateway, "UPSTREAM_DOWN", "upstream down")
	if err := succeededHandler(ctx, task); err == nil || errors.Is(err, asynq.SkipRetry) {
		t.Fatalf("expected retryable error on 502, got %v", err)
	}
}

func TestHandleSTKRecoveryDependenciesAndPartialFailure(t *testing.T) {
	ctx := context.Background()
	schoolA := "11111111-1111-4111-8111-111111111111"
	schoolB := "22222222-2222-4222-8222-222222222222"

	task, err := jobs.NewSTKRecoveryTask()
	if err != nil {
		t.Fatal(err)
	}

	// 1. Missing dependencies fail explicitly (not SkipRetry).
	if err := jobs.HandleSTKRecovery(jobs.WorkerDeps{})(ctx, task); !errors.Is(err, jobs.ErrMissingDependency) {
		t.Fatalf("expected ErrMissingDependency when STKRecovery is nil, got %v", err)
	}
	if err := jobs.HandleSTKRecovery(jobs.WorkerDeps{STKRecovery: &mockSTKRecovery{}})(ctx, task); !errors.Is(err, jobs.ErrMissingDependency) {
		t.Fatalf("expected ErrMissingDependency when SchoolLister is nil, got %v", err)
	}

	// 2. Partial school failure still recovers other schools and returns aggregated error.
	rec := &mockSTKRecovery{
		recovered: map[string]int{schoolA: 0, schoolB: 3},
		errs:      map[string]error{schoolA: errors.New("redis timeout")},
	}
	handler := jobs.HandleSTKRecovery(jobs.WorkerDeps{
		STKRecovery:  rec,
		SchoolLister: jobs.SchoolListerFunc(func(context.Context) ([]string, error) { return []string{schoolA, schoolB}, nil }),
	})
	err = handler(ctx, task)
	if err == nil || !strings.Contains(err.Error(), "redis timeout") {
		t.Fatalf("expected partial failure error to be surfaced, got %v", err)
	}
	if len(rec.calls) != 2 || rec.calls[0] != schoolA || rec.calls[1] != schoolB {
		t.Fatalf("expected both schools to be processed, got %v", rec.calls)
	}

	// 3. Clean recovery returns nil.
	rec.errs = nil
	if err := handler(ctx, task); err != nil {
		t.Fatalf("expected clean recovery, got %v", err)
	}
}

func TestHandlePurgeUnverifiedFailsOnNilPurger(t *testing.T) {
	ctx := context.Background()
	task, err := jobs.NewPurgeUnverifiedTask(7)
	if err != nil {
		t.Fatal(err)
	}

	purger := &mockPurger{purgedResult: 5}
	handler := jobs.HandlePurgeUnverified(jobs.WorkerDeps{Purger: purger})
	if err := handler(ctx, task); err != nil {
		t.Fatalf("purge handler failed: %v", err)
	}
	if len(purger.calledDays) != 1 || purger.calledDays[0] != 7 {
		t.Fatalf("unexpected calledDays: %+v", purger.calledDays)
	}

	nilHandler := jobs.HandlePurgeUnverified(jobs.WorkerDeps{Purger: nil})
	if err := nilHandler(ctx, task); !errors.Is(err, jobs.ErrMissingDependency) {
		t.Fatalf("expected ErrMissingDependency when purger is nil, got %v", err)
	}

	purger.err = errors.New("db unavailable")
	if err := handler(ctx, task); err == nil {
		t.Fatal("expected error when purger returns error")
	}
}

func TestRedisSMSIdempotencyAfterCompletionConcurrencyExpiryAndNoPII(t *testing.T) {
	addr := requireTestRedis(t)
	rdb := flushTestRedisDB(t, addr, 15)

	redisOpt := asynq.RedisClientOpt{Addr: addr, DB: 15}
	inspector := asynq.NewInspector(redisOpt)
	defer inspector.Close()

	producer, err := jobs.NewClientWithRedis(redisOpt)
	if err != nil {
		t.Fatalf("NewClientWithRedis: %v", err)
	}
	defer producer.Close()

	dispatcher := &mockSMSDispatcher{}
	mux := asynq.NewServeMux()
	jobs.RegisterHandlers(mux, jobs.WorkerDeps{SMSDispatcher: dispatcher})

	server := jobs.NewServer(redisOpt, jobs.ServerConfigWithOptions(nil, 4, 5*time.Second))
	if err := server.Start(mux); err != nil {
		t.Fatalf("start asynq server: %v", err)
	}
	defer server.Shutdown()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	idempKey := "sms-regression-after-success-1"
	msg := notifications.SMSMessage{
		To:      "+254712345678",
		Body:    "Your login code is 112233",
		Purpose: notifications.AppLoginOTP,
	}

	t1 := time.Now().UTC()
	info, err := producer.EnqueueTransactionalSMSWithOptions(ctx, msg, jobs.SMSTaskOptions{
		IdempotencyKey: idempKey,
		IdempotencyTTL: 30 * time.Second,
		Now:            func() time.Time { return t1 },
	})
	if err != nil {
		t.Fatalf("first enqueue failed: %v", err)
	}
	if info.Queue != jobs.QueueCritical {
		t.Fatalf("expected queue %s, got %s", jobs.QueueCritical, info.Queue)
	}

	// Duplicate while pending (even with different CreatedAt/ExpiresAt timestamps) is rejected.
	t2 := t1.Add(3 * time.Second)
	if _, err := producer.EnqueueTransactionalSMSWithOptions(ctx, msg, jobs.SMSTaskOptions{
		IdempotencyKey: idempKey,
		Now:            func() time.Time { return t2 },
	}); !errors.Is(err, jobs.ErrDuplicateSMS) || !errors.Is(err, asynq.ErrDuplicateTask) {
		t.Fatalf("expected ErrDuplicateSMS while pending, got %v", err)
	}

	// Wait for first SMS to complete delivery.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		dispatcher.mu.Lock()
		n := len(dispatcher.dispatched)
		dispatcher.mu.Unlock()
		if n == 1 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	dispatcher.mu.Lock()
	if len(dispatcher.dispatched) != 1 {
		dispatcher.mu.Unlock()
		t.Fatalf("timed out waiting for initial SMS dispatch; got %d", len(dispatcher.dispatched))
	}
	dispatcher.mu.Unlock()

	// Verify completed SMS payload was NOT retained in Redis (Retention(0)).
	completed, err := inspector.ListCompletedTasks(jobs.QueueCritical)
	if err != nil {
		t.Fatalf("list completed tasks: %v", err)
	}
	if len(completed) != 0 {
		t.Fatalf("expected 0 completed SMS tasks retained in Redis, got %d", len(completed))
	}

	// CRITICAL REGRESSION CHECK: Second enqueue AFTER successful completion with
	// different timestamps MUST still be rejected by the Redis idempotency marker!
	t3 := t1.Add(10 * time.Second)
	if _, err := producer.EnqueueTransactionalSMSWithOptions(ctx, msg, jobs.SMSTaskOptions{
		IdempotencyKey: idempKey,
		Now:            func() time.Time { return t3 },
	}); !errors.Is(err, jobs.ErrDuplicateSMS) {
		t.Fatalf("expected duplicate rejection AFTER successful completion, got %v", err)
	}

	// Verify Redis marker contains NO OTP, phone number, or SMS body.
	markerKey := jobs.SMSIdempotencyRedisKey(idempKey)
	markerVal, err := rdb.Get(ctx, markerKey).Result()
	if err != nil {
		t.Fatalf("expected idempotency marker to persist in Redis: %v", err)
	}
	for _, sensitive := range []string{"112233", "254712345678", "login code", idempKey} {
		if strings.Contains(markerKey, sensitive) || strings.Contains(markerVal, sensitive) {
			t.Fatalf("idempotency marker leaked sensitive data %q (key=%q val=%q)", sensitive, markerKey, markerVal)
		}
	}

	// Concurrent enqueue race: only 1 of 10 concurrent callers with the same key succeeds.
	var accepted int32
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := producer.EnqueueTransactionalSMSWithOptions(ctx, msg, jobs.SMSTaskOptions{
				IdempotencyKey: "concurrent-race-key",
				IdempotencyTTL: 30 * time.Second,
			})
			if err == nil {
				atomic.AddInt32(&accepted, 1)
			}
		}()
	}
	wg.Wait()
	if accepted != 1 {
		t.Fatalf("expected exactly 1 accepted concurrent enqueue, got %d", accepted)
	}

	// Independent idempotency keys succeed independently.
	if _, err := producer.EnqueueTransactionalSMSWithOptions(ctx, msg, jobs.SMSTaskOptions{
		IdempotencyKey: "independent-key-A",
		IdempotencyTTL: 30 * time.Second,
	}); err != nil {
		t.Fatalf("independent key A failed: %v", err)
	}
	if _, err := producer.EnqueueTransactionalSMSWithOptions(ctx, msg, jobs.SMSTaskOptions{
		IdempotencyKey: "independent-key-B",
		IdempotencyTTL: 30 * time.Second,
	}); err != nil {
		t.Fatalf("independent key B failed: %v", err)
	}

	// Marker expiry allows reuse after task completes and TTL elapses.
	shortKey := "short-ttl-key"
	if _, err := producer.EnqueueTransactionalSMSWithOptions(ctx, msg, jobs.SMSTaskOptions{
		IdempotencyKey: shortKey,
		IdempotencyTTL: 1 * time.Second,
	}); err != nil {
		t.Fatalf("short ttl enqueue #1 failed: %v", err)
	}
	// Wait for the queue to process the first task (deterministic under load) and for the 1s marker TTL to expire.
	drainDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(drainDeadline) {
		qinfo, qerr := inspector.GetQueueInfo(jobs.QueueCritical)
		exists, rerr := rdb.Exists(ctx, jobs.SMSIdempotencyRedisKey(shortKey)).Result()
		if qerr == nil && qinfo.Pending == 0 && qinfo.Active == 0 && rerr == nil && exists == 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if _, err := producer.EnqueueTransactionalSMSWithOptions(ctx, msg, jobs.SMSTaskOptions{
		IdempotencyKey: shortKey,
		IdempotencyTTL: 1 * time.Second,
	}); err != nil {
		t.Fatalf("expected enqueue after marker TTL expiry to succeed, got %v", err)
	}
}

func TestRedisGracefulShutdownDrainsInFlightSMSAndSTKPoll(t *testing.T) {
	addr := requireTestRedis(t)
	_ = flushTestRedisDB(t, addr, 13)

	redisOpt := asynq.RedisClientOpt{Addr: addr, DB: 13}
	producer, err := jobs.NewClientWithRedis(redisOpt)
	if err != nil {
		t.Fatalf("NewClientWithRedis: %v", err)
	}
	defer producer.Close()

	smsStarted := make(chan struct{}, 1)
	stkStarted := make(chan struct{}, 1)
	var smsDone, stkDone int32

	dispatcher := &mockSMSDispatcher{
		onDispatch: func(_ context.Context, _ notifications.SMSMessage) error {
			select {
			case smsStarted <- struct{}{}:
			default:
			}
			time.Sleep(250 * time.Millisecond)
			atomic.StoreInt32(&smsDone, 1)
			return nil
		},
	}
	poller := &mockSTKPoller{}
	// Wrap STKPoller via status lookup sleep to simulate an active STK poll during shutdown.
	mux := asynq.NewServeMux()
	jobs.RegisterHandlers(mux, jobs.WorkerDeps{
		SMSDispatcher: dispatcher,
		STKPoller:     poller,
		STKStatusLookup: jobs.STKStatusLookupFunc(func(context.Context, string, string) (string, error) {
			select {
			case stkStarted <- struct{}{}:
			default:
			}
			time.Sleep(250 * time.Millisecond)
			atomic.StoreInt32(&stkDone, 1)
			return "succeeded", nil
		}),
	})

	server := jobs.NewServer(redisOpt, jobs.ServerConfigWithOptions(nil, 4, 5*time.Second))
	if err := server.Start(mux); err != nil {
		t.Fatalf("start server: %v", err)
	}

	ctx := context.Background()
	if _, err := producer.EnqueueTransactionalSMSWithOptions(ctx, notifications.SMSMessage{
		To:      "+254712345678",
		Body:    "Your code is 654321",
		Purpose: notifications.AppLoginOTP,
	}, jobs.SMSTaskOptions{IdempotencyKey: "shutdown-sms-1"}); err != nil {
		t.Fatalf("enqueue sms: %v", err)
	}
	rawClient := asynq.NewClient(redisOpt)
	defer rawClient.Close()
	stkTask, err := jobs.NewSTKPollTask(
		"11111111-1111-4111-8111-111111111111",
		"22222222-2222-4222-8222-222222222222",
		"ws_CO_SHUTDOWN",
	)
	if err != nil {
		t.Fatalf("NewSTKPollTask: %v", err)
	}
	if _, err := rawClient.EnqueueContext(ctx, stkTask); err != nil {
		t.Fatalf("enqueue stk poll: %v", err)
	}

	// Wait until both handlers are actively in-flight, then trigger graceful shutdown.
	timeout := time.After(5 * time.Second)
	for i := 0; i < 2; i++ {
		select {
		case <-smsStarted:
		case <-stkStarted:
		case <-timeout:
			server.Shutdown()
			t.Fatal("timed out waiting for in-flight SMS and STK poll tasks to start")
		}
	}

	server.Shutdown()

	if atomic.LoadInt32(&smsDone) != 1 || atomic.LoadInt32(&stkDone) != 1 {
		t.Fatalf("graceful shutdown did not drain in-flight tasks: smsDone=%d stkDone=%d", atomic.LoadInt32(&smsDone), atomic.LoadInt32(&stkDone))
	}
}

func TestRedisExpiredOTPAndMalformedSMSNeverArchivedAndSecurityOptionsNonOverridable(t *testing.T) {
	addr := requireTestRedis(t)
	_ = flushTestRedisDB(t, addr, 14)

	redisOpt := asynq.RedisClientOpt{Addr: addr, DB: 14}
	inspector := asynq.NewInspector(redisOpt)
	defer inspector.Close()

	producer, err := jobs.NewClientWithRedis(redisOpt)
	if err != nil {
		t.Fatalf("NewClientWithRedis: %v", err)
	}
	defer producer.Close()

	ctx := context.Background()

	// 1. Attempt to weaken security defaults with caller-supplied options BEFORE starting worker.
	// Inspect the actual queued task in Redis to prove overrides had zero effect.
	fixedNow := time.Now().UTC()
	msg := notifications.SMSMessage{
		To:      "+254712345678",
		Body:    "Your login code is 445566",
		Purpose: notifications.AppLoginOTP,
	}
	info, err := producer.EnqueueTransactionalSMSWithOptions(
		ctx,
		msg,
		jobs.SMSTaskOptions{
			IdempotencyKey: "override-attempt-1",
			Now:            func() time.Time { return fixedNow },
		},
		asynq.Retention(24*time.Hour),
		asynq.Deadline(fixedNow.Add(48*time.Hour)),
		asynq.TaskID("caller-hijacked-id"),
		asynq.Unique(2*time.Hour),
		asynq.Queue(jobs.QueueLow),
		asynq.ProcessIn(10*time.Minute),
	)
	if err != nil {
		t.Fatalf("enqueue with attempted overrides failed: %v", err)
	}
	if info.Queue != jobs.QueueCritical {
		t.Fatalf("caller overrode queue: got %q, want %q", info.Queue, jobs.QueueCritical)
	}
	if info.Retention != 0 {
		t.Fatalf("caller overrode retention: got %v, want 0", info.Retention)
	}
	if info.ID == "caller-hijacked-id" {
		t.Fatal("caller overrode TaskID")
	}
	if info.Deadline.IsZero() || info.Deadline.After(fixedNow.Add(jobs.DefaultOTPTTL+2*time.Second)) {
		t.Fatalf("caller overrode OTP deadline: got %v, want <= %v", info.Deadline, fixedNow.Add(jobs.DefaultOTPTTL))
	}
	// Clean the inspected pending task so the worker test starts clean.
	_ = inspector.DeleteTask(jobs.QueueCritical, info.ID)

	// 2. Start worker with a clock shifted past OTP expiry and verify expired OTP,
	// malformed SMS, and permanently rejected OTP are NEVER archived in Redis.
	dispatcher := &mockSMSDispatcher{
		err: &notifications.SMSDeliveryError{Code: "PROVIDER_REJECTED", Retryable: false},
	}
	mux := asynq.NewServeMux()
	jobs.RegisterHandlers(mux, jobs.WorkerDeps{
		SMSDispatcher: dispatcher,
		Now:           func() time.Time { return time.Now().UTC().Add(10 * time.Minute) },
	})
	server := jobs.NewServer(redisOpt, jobs.ServerConfigWithOptions(nil, 2, 5*time.Second))
	if err := server.Start(mux); err != nil {
		t.Fatalf("start asynq server: %v", err)
	}
	defer server.Shutdown()

	// Enqueue an OTP that will appear expired to the worker clock.
	if _, err := producer.EnqueueTransactionalSMSWithOptions(ctx, msg, jobs.SMSTaskOptions{
		IdempotencyKey: "expired-otp-archive-check",
	}); err != nil {
		t.Fatalf("enqueue expired otp: %v", err)
	}
	// Enqueue a malformed SMS payload directly on QueueCritical with Retention(0).
	rawClient := asynq.NewClient(redisOpt)
	defer rawClient.Close()
	if _, err := rawClient.EnqueueContext(ctx, asynq.NewTask(jobs.TypeTransactionalSMS, []byte(`{"body":"secret-999999"`), asynq.Queue(jobs.QueueCritical), asynq.Retention(0))); err != nil {
		t.Fatalf("enqueue malformed sms: %v", err)
	}

	// Wait until critical queue is fully drained.
	waitDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(waitDeadline) {
		qinfo, err := inspector.GetQueueInfo(jobs.QueueCritical)
		if err == nil && qinfo.Pending == 0 && qinfo.Active == 0 && qinfo.Retry == 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	archived, err := inspector.ListArchivedTasks(jobs.QueueCritical)
	if err != nil {
		t.Fatalf("list archived tasks: %v", err)
	}
	if len(archived) != 0 {
		t.Fatalf("SECURITY VIOLATION: expected 0 archived SMS/OTP tasks in Redis, got %d", len(archived))
	}
	completed, err := inspector.ListCompletedTasks(jobs.QueueCritical)
	if err != nil {
		t.Fatalf("list completed tasks: %v", err)
	}
	if len(completed) != 0 {
		t.Fatalf("expected 0 completed SMS tasks retained in Redis, got %d", len(completed))
	}

	// 3. Duplicate enqueue after permanent rejection still blocked by idempotency marker.
	permHandler := jobs.NewServer(redisOpt, jobs.ServerConfigWithOptions(nil, 2, 5*time.Second))
	permMux := asynq.NewServeMux()
	jobs.RegisterHandlers(permMux, jobs.WorkerDeps{SMSDispatcher: dispatcher})
	_ = permHandler
	if _, err := producer.EnqueueTransactionalSMSWithOptions(ctx, msg, jobs.SMSTaskOptions{
		IdempotencyKey: "expired-otp-archive-check",
	}); !errors.Is(err, jobs.ErrDuplicateSMS) {
		t.Fatalf("expected duplicate rejection after revoked/failed task, got %v", err)
	}
}
