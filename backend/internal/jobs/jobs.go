package jobs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/Ashomondi/ikonex-academy/backend/internal/billing"
	"github.com/Ashomondi/ikonex-academy/backend/internal/internalapi/contracts"
	"github.com/Ashomondi/ikonex-academy/backend/internal/notifications"
	"github.com/hibiken/asynq"
	"github.com/jackc/pgx/v5"
)

const (
	TypeTransactionalSMS = "sms:transactional"
	TypeSTKPoll          = "mpesa:stk_poll"
	TypeSTKRecovery      = "mpesa:stk_recovery"
	TypePurgeUnverified  = "onboarding:purge_unverified"

	QueueCritical = "critical"
	QueueDefault  = "default"
	QueueLow      = "low"

	DefaultSTKPollDelay         = 45 * time.Second
	DefaultSTKPollRetryInterval = 30 * time.Second
	DefaultSTKPollMaxAttempts   = 6
	DefaultSTKPollMaxLifetime   = 15 * time.Minute
	DefaultSTKRecoveryCron      = "*/2 * * * *" // Every 2 minutes (UTC)
	DefaultOTPTTL               = 5 * time.Minute
	DefaultSMSUniqueTTL         = 10 * time.Minute
	DefaultPurgeRetentionDays   = 7
	DefaultPurgeCronExpression  = "0 2 * * *" // Daily at 02:00 UTC
)

var (
	// ErrMissingDependency indicates a misconfigured worker missing a required
	// handler dependency. It is intentionally NOT wrapped with asynq.SkipRetry or
	// asynq.RevokeTask so configuration failures surface operationally rather than
	// being silently dropped.
	ErrMissingDependency = errors.New("jobs: required worker dependency is not configured")
)

// DefaultQueuePriorities sets relative weights for worker queue processing.
func DefaultQueuePriorities() map[string]int {
	return map[string]int{
		QueueCritical: 6,
		QueueDefault:  3,
		QueueLow:      1,
	}
}

// SMSPayload carries transactional SMS details. Never log Body or full To.
type SMSPayload struct {
	To             string                   `json:"to"`
	Body           string                   `json:"body"`
	Purpose        notifications.SMSPurpose `json:"purpose"`
	IdempotencyKey string                   `json:"idempotency_key,omitempty"`
	CreatedAt      time.Time                `json:"created_at,omitempty"`
	ExpiresAt      *time.Time               `json:"expires_at,omitempty"`
}

// SMSTaskOptions configures optional expiry and deduplication for SMS tasks.
type SMSTaskOptions struct {
	IdempotencyKey string
	IdempotencyTTL time.Duration
	ExpiresAt      *time.Time
	Now            func() time.Time
}

// STKPollPayload carries correlation and rescheduling state for Daraja STK polling.
type STKPollPayload struct {
	SchoolID          string    `json:"school_id"`
	STKRequestID      string    `json:"stk_request_id"`
	CheckoutRequestID string    `json:"checkout_request_id,omitempty"`
	Attempt           int       `json:"attempt,omitempty"`
	MaxAttempts       int       `json:"max_attempts,omitempty"`
	EnqueuedAt        time.Time `json:"enqueued_at"`
}

// PurgeUnverifiedPayload carries configuration for purging unverified onboarding submissions.
type PurgeUnverifiedPayload struct {
	RetentionDays int `json:"retention_days"`
}

func isOTPPurpose(purpose notifications.SMSPurpose) bool {
	switch purpose {
	case notifications.AppLoginOTP, notifications.WhatsAppSessionOTP, notifications.PhoneChangeOTP:
		return true
	default:
		return false
	}
}

// filterCallerSMSOptions strips security-critical Asynq options from caller-supplied
// slices so callers cannot weaken retention, deadlines, task IDs, queue routing,
// or uniqueness guarantees on transactional SMS tasks.
func filterCallerSMSOptions(opts []asynq.Option, isOTP bool) []asynq.Option {
	filtered := make([]asynq.Option, 0, len(opts))
	for _, opt := range opts {
		if opt == nil {
			continue
		}
		switch opt.Type() {
		case asynq.RetentionOpt, asynq.DeadlineOpt, asynq.TaskIDOpt, asynq.UniqueOpt, asynq.QueueOpt:
			continue
		case asynq.ProcessAtOpt, asynq.ProcessInOpt:
			if isOTP {
				continue
			}
		}
		filtered = append(filtered, opt)
	}
	return filtered
}

func smsTaskIDForKey(normalizedKey string) string {
	sum := sha256.Sum256([]byte(normalizedKey))
	return "sms:" + hex.EncodeToString(sum[:16])
}

// NewTransactionalSMSTask creates an Asynq task for delivering transactional SMS.
// OTP purposes automatically receive a 5-minute expiry deadline so stale login
// codes are never dispatched after retries.
func NewTransactionalSMSTask(msg notifications.SMSMessage, opts ...asynq.Option) (*asynq.Task, error) {
	return NewTransactionalSMSTaskWithOptions(msg, SMSTaskOptions{}, opts...)
}

// NewTransactionalSMSTaskWithOptions creates a transactional SMS task with
// explicit idempotency key and expiry controls. Security-critical options
// (Queue, Retention(0), OTP Deadline, TaskID) are applied last and cannot be
// overridden by caller-supplied asynq.Options.
func NewTransactionalSMSTaskWithOptions(msg notifications.SMSMessage, cfg SMSTaskOptions, opts ...asynq.Option) (*asynq.Task, error) {
	norm, err := notifications.NormalizePhone(msg.To)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", notifications.ErrInvalidPhone, err)
	}
	if strings.TrimSpace(msg.Body) == "" {
		return nil, fmt.Errorf("%w: sms body is required", notifications.ErrInvalidSMS)
	}
	switch msg.Purpose {
	case notifications.AppLoginOTP, notifications.WhatsAppSessionOTP, notifications.PhoneChangeOTP, notifications.PhoneChangeNotice:
	default:
		return nil, fmt.Errorf("%w: unrecognized purpose %q", notifications.ErrInvalidSMS, msg.Purpose)
	}

	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC()
	otpTask := isOTPPurpose(msg.Purpose)

	var expiresAt *time.Time
	if cfg.ExpiresAt != nil {
		if cfg.ExpiresAt.IsZero() {
			return nil, fmt.Errorf("%w: invalid zero expiry timestamp", notifications.ErrInvalidSMS)
		}
		exp := cfg.ExpiresAt.UTC()
		if otpTask && exp.After(now.Add(DefaultOTPTTL)) {
			capped := now.Add(DefaultOTPTTL)
			exp = capped
		}
		expiresAt = &exp
	} else if otpTask {
		exp := now.Add(DefaultOTPTTL)
		expiresAt = &exp
	}

	var idempotencyKey string
	if strings.TrimSpace(cfg.IdempotencyKey) != "" {
		normalized, err := NormalizeIdempotencyKey(cfg.IdempotencyKey)
		if err != nil {
			return nil, err
		}
		idempotencyKey = normalized
	}

	payload, err := json.Marshal(SMSPayload{
		To:             norm,
		Body:           msg.Body,
		Purpose:        msg.Purpose,
		IdempotencyKey: idempotencyKey,
		CreatedAt:      now,
		ExpiresAt:      expiresAt,
	})
	if err != nil {
		return nil, fmt.Errorf("marshal sms payload: %w", err)
	}

	// Build options in strict precedence order:
	// 1. Safe defaults that callers may tune (MaxRetry, Timeout).
	// 2. Filtered caller options (security-critical types stripped).
	// 3. Non-overridable security options applied LAST.
	allOpts := []asynq.Option{
		asynq.MaxRetry(3),
		asynq.Timeout(20 * time.Second),
	}
	allOpts = append(allOpts, filterCallerSMSOptions(opts, otpTask)...)
	allOpts = append(allOpts,
		asynq.Queue(QueueCritical),
		// Never retain completed sensitive SMS payloads in Redis.
		asynq.Retention(0),
	)
	if expiresAt != nil {
		allOpts = append(allOpts, asynq.Deadline(*expiresAt))
	}
	if idempotencyKey != "" {
		allOpts = append(allOpts, asynq.TaskID(smsTaskIDForKey(idempotencyKey)))
	}
	return asynq.NewTask(TypeTransactionalSMS, payload, allOpts...), nil
}

// NewSTKPollTask creates an Asynq task to poll Daraja for a pending STK push request.
func NewSTKPollTask(schoolID, stkRequestID, checkoutRequestID string, opts ...asynq.Option) (*asynq.Task, error) {
	return newSTKPollTaskAttempt(schoolID, stkRequestID, checkoutRequestID, 1, DefaultSTKPollMaxAttempts, time.Now().UTC(), opts...)
}

func newSTKPollTaskAttempt(schoolID, stkRequestID, checkoutRequestID string, attempt, maxAttempts int, enqueuedAt time.Time, opts ...asynq.Option) (*asynq.Task, error) {
	if !contracts.ValidID(schoolID) || !contracts.ValidID(stkRequestID) {
		return nil, contracts.Fail(http.StatusBadRequest, "INVALID_STK_TASK", "Valid school_id and stk_request_id are required.")
	}
	if attempt <= 0 {
		attempt = 1
	}
	if maxAttempts <= 0 {
		maxAttempts = DefaultSTKPollMaxAttempts
	}
	if enqueuedAt.IsZero() {
		enqueuedAt = time.Now().UTC()
	}

	payload, err := json.Marshal(STKPollPayload{
		SchoolID:          schoolID,
		STKRequestID:      stkRequestID,
		CheckoutRequestID: checkoutRequestID,
		Attempt:           attempt,
		MaxAttempts:       maxAttempts,
		EnqueuedAt:        enqueuedAt.UTC(),
	})
	if err != nil {
		return nil, fmt.Errorf("marshal stk poll payload: %w", err)
	}

	defaultOpts := []asynq.Option{
		asynq.Queue(QueueDefault),
		asynq.MaxRetry(5),
		asynq.Timeout(30 * time.Second),
		asynq.TaskID(fmt.Sprintf("stk_poll:%s:%d", stkRequestID, attempt)),
	}
	allOpts := append(defaultOpts, opts...)
	return asynq.NewTask(TypeSTKPoll, payload, allOpts...), nil
}

// NewSTKRecoveryTask creates a periodic task that discovers and re-enqueues
// stranded STK requests with poll_scheduled = FALSE across all schools.
func NewSTKRecoveryTask(opts ...asynq.Option) (*asynq.Task, error) {
	defaultOpts := []asynq.Option{
		asynq.Queue(QueueDefault),
		asynq.MaxRetry(3),
		asynq.Timeout(2 * time.Minute),
		asynq.Unique(1 * time.Minute),
	}
	allOpts := append(defaultOpts, opts...)
	return asynq.NewTask(TypeSTKRecovery, nil, allOpts...), nil
}

// STKPollBackoff returns the delay before scheduling the next STK status poll.
func STKPollBackoff(attempt int) time.Duration {
	if attempt <= 1 {
		return DefaultSTKPollRetryInterval
	}
	delay := DefaultSTKPollRetryInterval * time.Duration(attempt)
	if delay > 2*time.Minute {
		return 2 * time.Minute
	}
	return delay
}

// NewPurgeUnverifiedTask creates an Asynq task for unverified onboarding submission cleanup.
func NewPurgeUnverifiedTask(retentionDays int, opts ...asynq.Option) (*asynq.Task, error) {
	if retentionDays <= 0 {
		retentionDays = DefaultPurgeRetentionDays
	}
	payload, err := json.Marshal(PurgeUnverifiedPayload{
		RetentionDays: retentionDays,
	})
	if err != nil {
		return nil, fmt.Errorf("marshal purge payload: %w", err)
	}

	defaultOpts := []asynq.Option{
		asynq.Queue(QueueLow),
		asynq.MaxRetry(3),
		asynq.Timeout(2 * time.Minute),
	}
	allOpts := append(defaultOpts, opts...)
	return asynq.NewTask(TypePurgeUnverified, payload, allOpts...), nil
}

// STKPollRescheduler schedules follow-up STK polling attempts for non-terminal requests.
type STKPollRescheduler interface {
	EnqueueSTKPollAttempt(ctx context.Context, schoolID, stkRequestID, checkoutRequestID string, attempt, maxAttempts int, delay time.Duration) error
}

// Client wraps an *asynq.Client plus a Redis-backed SMSIdempotencyStore and
// implements billing.STKPollQueue and STKPollRescheduler.
type Client struct {
	client       *asynq.Client
	idempStore   SMSIdempotencyStore
	idempCloser  io.Closer
	idempDefault time.Duration
	ownsClient   bool
}

// NewClient constructs an Asynq queue producer client without a Redis idempotency store.
// Callers that enqueue transactional SMS with IdempotencyKey should prefer
// NewClientWithRedis or NewClientWithIdempotency.
func NewClient(client *asynq.Client) *Client {
	return &Client{client: client, idempDefault: DefaultSMSIdempotencyTTL}
}

// NewClientWithIdempotency constructs a queue producer client with an explicit
// SMSIdempotencyStore for atomic enqueue deduplication.
func NewClientWithIdempotency(client *asynq.Client, store SMSIdempotencyStore) *Client {
	return &Client{
		client:       client,
		idempStore:   store,
		idempDefault: DefaultSMSIdempotencyTTL,
	}
}

// NewClientWithRedis constructs a queue producer client backed by Redis for
// both Asynq task enqueueing and atomic SMS idempotency markers.
func NewClientWithRedis(opt asynq.RedisConnOpt) (*Client, error) {
	store, err := NewRedisSMSIdempotencyStoreFromOpt(opt)
	if err != nil {
		return nil, err
	}
	return &Client{
		client:       asynq.NewClient(opt),
		idempStore:   store,
		idempCloser:  store,
		idempDefault: DefaultSMSIdempotencyTTL,
		ownsClient:   true,
	}, nil
}

// EnqueueSTKPoll satisfies billing.STKPollQueue. If delay <= 0, DefaultSTKPollDelay (45s) is used.
func (c *Client) EnqueueSTKPoll(ctx context.Context, task billing.STKPollTask, delay time.Duration) error {
	if delay <= 0 {
		delay = DefaultSTKPollDelay
	}
	enqueuedAt := task.EnqueuedAt
	if enqueuedAt.IsZero() {
		enqueuedAt = time.Now().UTC()
	}
	return c.enqueueSTKPollAttemptWithOrigin(ctx, task.SchoolID, task.STKRequestID, task.CheckoutRequestID, 1, DefaultSTKPollMaxAttempts, enqueuedAt, delay)
}

// EnqueueSTKPollAttempt enqueues a specific STK poll attempt, ignoring duplicate task IDs.
func (c *Client) EnqueueSTKPollAttempt(ctx context.Context, schoolID, stkRequestID, checkoutRequestID string, attempt, maxAttempts int, delay time.Duration) error {
	return c.enqueueSTKPollAttemptWithOrigin(ctx, schoolID, stkRequestID, checkoutRequestID, attempt, maxAttempts, time.Now().UTC(), delay)
}

func (c *Client) enqueueSTKPollAttemptWithOrigin(ctx context.Context, schoolID, stkRequestID, checkoutRequestID string, attempt, maxAttempts int, enqueuedAt time.Time, delay time.Duration) error {
	if c == nil || c.client == nil {
		return errors.New("asynq client is nil")
	}
	if delay <= 0 {
		delay = DefaultSTKPollDelay
	}

	asynqTask, err := newSTKPollTaskAttempt(schoolID, stkRequestID, checkoutRequestID, attempt, maxAttempts, enqueuedAt, asynq.ProcessIn(delay))
	if err != nil {
		return err
	}

	_, err = c.client.EnqueueContext(ctx, asynqTask)
	if errors.Is(err, asynq.ErrDuplicateTask) || errors.Is(err, asynq.ErrTaskIDConflict) {
		return nil
	}
	return err
}

// EnqueueTransactionalSMS enqueues a transactional SMS for background delivery.
func (c *Client) EnqueueTransactionalSMS(ctx context.Context, msg notifications.SMSMessage, opts ...asynq.Option) (*asynq.TaskInfo, error) {
	return c.EnqueueTransactionalSMSWithOptions(ctx, msg, SMSTaskOptions{}, opts...)
}

// EnqueueTransactionalSMSWithOptions enqueues a transactional SMS with explicit
// expiry and Redis-backed atomic idempotency controls.
//
// Lifecycle when IdempotencyKey is set:
//  1. Validate SMS payload and build task (invalid inputs never claim a marker).
//  2. Atomically claim a dedicated Redis marker via SET key token NX EX ttl.
//  3. Enqueue the task into Asynq. If Asynq rejects with a temporary transport
//     error before accepting the task, atomically release the marker (comparing
//     our claim token) so the caller may retry.
//  4. Once Asynq accepts the task, the marker is preserved through completion,
//     permanent provider rejection, and worker crashes until TTL expiry.
//
// Note: This guarantees idempotent enqueue / best-effort duplicate suppression
// within the application's enqueue lifecycle; true external exactly-once SMS
// delivery requires provider-side idempotency.
func (c *Client) EnqueueTransactionalSMSWithOptions(ctx context.Context, msg notifications.SMSMessage, cfg SMSTaskOptions, opts ...asynq.Option) (*asynq.TaskInfo, error) {
	if c == nil || c.client == nil {
		return nil, errors.New("asynq client is nil")
	}
	task, err := NewTransactionalSMSTaskWithOptions(msg, cfg, opts...)
	if err != nil {
		return nil, err
	}

	var claimKey, claimToken string
	if strings.TrimSpace(cfg.IdempotencyKey) != "" {
		if c.idempStore == nil {
			return nil, ErrIdempotencyStoreRequired
		}
		normKey, err := NormalizeIdempotencyKey(cfg.IdempotencyKey)
		if err != nil {
			return nil, err
		}
		ttl := cfg.IdempotencyTTL
		if ttl <= 0 {
			ttl = c.idempDefault
		}
		if ttl <= 0 {
			ttl = DefaultSMSIdempotencyTTL
		}
		token, acquired, err := c.idempStore.Claim(ctx, normKey, ttl)
		if err != nil {
			return nil, fmt.Errorf("claim sms idempotency marker: %w", err)
		}
		if !acquired {
			return nil, ErrDuplicateSMS
		}
		claimKey = normKey
		claimToken = token
	}

	info, err := c.client.EnqueueContext(ctx, task)
	if err != nil {
		if errors.Is(err, asynq.ErrDuplicateTask) || errors.Is(err, asynq.ErrTaskIDConflict) {
			return nil, ErrDuplicateSMS
		}
		if claimKey != "" {
			// Task was never accepted by Asynq; release only our own claim token so
			// a transient enqueue failure can be retried safely.
			_ = c.idempStore.Release(context.Background(), claimKey, claimToken)
		}
		return nil, err
	}
	return info, nil
}

// EnqueuePurgeUnverified enqueues an unverified submission purge job.
func (c *Client) EnqueuePurgeUnverified(ctx context.Context, retentionDays int, opts ...asynq.Option) (*asynq.TaskInfo, error) {
	if c == nil || c.client == nil {
		return nil, errors.New("asynq client is nil")
	}
	task, err := NewPurgeUnverifiedTask(retentionDays, opts...)
	if err != nil {
		return nil, err
	}
	return c.client.EnqueueContext(ctx, task)
}

// Close closes the underlying Asynq client and any owned Redis idempotency store.
func (c *Client) Close() error {
	if c == nil {
		return nil
	}
	var errs []error
	if c.idempCloser != nil {
		if err := c.idempCloser.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if c.client != nil {
		if err := c.client.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// STKPoller defines the billing service interface required by HandleSTKPoll.
type STKPoller interface {
	PollSTKRequest(ctx context.Context, schoolID, stkRequestID string) error
}

// STKRecoveryRunner defines the billing recovery interface for stranded STK polls.
type STKRecoveryRunner interface {
	RetryUnscheduledSTKPolls(ctx context.Context, schoolID string) (int, error)
}

// SchoolLister enumerates school IDs for scheduled per-school maintenance tasks.
type SchoolLister interface {
	ListSchoolIDs(ctx context.Context) ([]string, error)
}

// SchoolListerFunc adapts a function to SchoolLister.
type SchoolListerFunc func(ctx context.Context) ([]string, error)

func (f SchoolListerFunc) ListSchoolIDs(ctx context.Context) ([]string, error) {
	return f(ctx)
}

// STKStatusLookup inspects the current persisted status of an STK request so the
// worker can decide whether to schedule another poll.
type STKStatusLookup interface {
	LookupSTKStatus(ctx context.Context, schoolID, stkRequestID string) (string, error)
}

// STKStatusLookupFunc adapts a function to STKStatusLookup.
type STKStatusLookupFunc func(ctx context.Context, schoolID, stkRequestID string) (string, error)

func (f STKStatusLookupFunc) LookupSTKStatus(ctx context.Context, schoolID, stkRequestID string) (string, error) {
	return f(ctx, schoolID, stkRequestID)
}

// UnverifiedSubmissionPurger defines the onboarding cleanup interface provided by Evans (@eojuma).
type UnverifiedSubmissionPurger interface {
	PurgeExpiredUnverifiedSubmissions(ctx context.Context, retentionDays int) (int64, error)
}

// UnverifiedPurgerFunc adapts a function to UnverifiedSubmissionPurger.
type UnverifiedPurgerFunc func(ctx context.Context, retentionDays int) (int64, error)

func (f UnverifiedPurgerFunc) PurgeExpiredUnverifiedSubmissions(ctx context.Context, retentionDays int) (int64, error) {
	return f(ctx, retentionDays)
}

// WorkerDeps bundles dependencies for Asynq job execution.
type WorkerDeps struct {
	SMSDispatcher   notifications.SMSDispatcher
	STKPoller       STKPoller
	STKRecovery     STKRecoveryRunner
	SchoolLister    SchoolLister
	STKStatusLookup STKStatusLookup
	STKRescheduler  STKPollRescheduler
	TenantDB        *TenantDBAdapter
	Purger          UnverifiedSubmissionPurger
	Logger          *slog.Logger
	Now             func() time.Time
}

func (d WorkerDeps) logger() *slog.Logger {
	if d.Logger != nil {
		return d.Logger
	}
	return slog.Default()
}

func (d WorkerDeps) now() time.Time {
	if d.Now != nil {
		return d.Now().UTC()
	}
	return time.Now().UTC()
}

func (d WorkerDeps) schoolLister() SchoolLister {
	if d.SchoolLister != nil {
		return d.SchoolLister
	}
	if d.TenantDB != nil {
		return d.TenantDB
	}
	return nil
}

func (d WorkerDeps) lookupSTKStatus(ctx context.Context, schoolID, stkRequestID string) (string, error) {
	if d.STKStatusLookup != nil {
		return d.STKStatusLookup.LookupSTKStatus(ctx, schoolID, stkRequestID)
	}
	if d.TenantDB == nil {
		return "", nil
	}
	var status string
	err := d.TenantDB.WithSchoolTx(ctx, schoolID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT status
			FROM mpesa_stk_requests
			WHERE school_id = $1 AND id = $2`,
			schoolID, stkRequestID,
		).Scan(&status)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return status, err
}

func isFinalRetryAttempt(ctx context.Context) bool {
	retried, okRetried := asynq.GetRetryCount(ctx)
	maxRetry, okMax := asynq.GetMaxRetry(ctx)
	return okRetried && okMax && retried >= maxRetry
}

// HandleTransactionalSMS unmarshals and dispatches an SMS, enforcing OTP expiry,
// classifying permanent vs retryable provider failures, and ensuring sensitive
// SMS/OTP payloads are revoked (purged via Retention(0)) rather than archived in Redis.
func HandleTransactionalSMS(deps WorkerDeps) asynq.HandlerFunc {
	return func(ctx context.Context, t *asynq.Task) error {
		var payload SMSPayload
		if err := json.Unmarshal(t.Payload(), &payload); err != nil {
			// RevokeTask marks the task done without retrying or archiving so
			// potentially sensitive malformed payloads are never kept in Redis.
			deps.logger().WarnContext(ctx, "dropping malformed transactional SMS payload",
				slog.Int("payload_bytes", len(t.Payload())))
			return fmt.Errorf("%w: malformed sms payload", asynq.RevokeTask)
		}
		if deps.SMSDispatcher == nil {
			return fmt.Errorf("%w: sms dispatcher is nil", ErrMissingDependency)
		}
		otpTask := isOTPPurpose(payload.Purpose)
		if otpTask && (payload.ExpiresAt == nil || payload.ExpiresAt.IsZero()) {
			deps.logger().WarnContext(ctx, "dropping OTP SMS task with missing expiry",
				slog.String("purpose", string(payload.Purpose)))
			return fmt.Errorf("%w: otp sms task missing expiry", asynq.RevokeTask)
		}
		if payload.ExpiresAt != nil && !deps.now().Before(*payload.ExpiresAt) {
			deps.logger().WarnContext(ctx, "dropping expired transactional SMS task",
				slog.String("purpose", string(payload.Purpose)))
			return fmt.Errorf("%w: sms task expired before dispatch", asynq.RevokeTask)
		}

		msg := notifications.SMSMessage{
			To:      payload.To,
			Body:    payload.Body,
			Purpose: payload.Purpose,
		}

		if err := deps.SMSDispatcher.DispatchSMS(ctx, msg); err != nil {
			if errors.Is(err, notifications.ErrInvalidPhone) || errors.Is(err, notifications.ErrInvalidSMS) {
				deps.logger().ErrorContext(ctx, "revoking transactional SMS with permanent validation error",
					slog.String("purpose", string(payload.Purpose)))
				return fmt.Errorf("%w: permanent sms validation error", asynq.RevokeTask)
			}
			var deliveryErr *notifications.SMSDeliveryError
			if errors.As(err, &deliveryErr) {
				if !deliveryErr.Retryable {
					deps.logger().ErrorContext(ctx, "revoking transactional SMS after non-retryable provider rejection",
						slog.String("purpose", string(payload.Purpose)),
						slog.String("code", deliveryErr.Code))
					return fmt.Errorf("%w: non-retryable sms delivery error (%s)", asynq.RevokeTask, deliveryErr.Code)
				}
				if otpTask && isFinalRetryAttempt(ctx) {
					deps.logger().ErrorContext(ctx, "revoking OTP SMS after exhausting retries",
						slog.String("purpose", string(payload.Purpose)),
						slog.String("code", deliveryErr.Code))
					return fmt.Errorf("%w: otp sms retries exhausted (%s)", asynq.RevokeTask, deliveryErr.Code)
				}
				return fmt.Errorf("retryable sms delivery error (%s): %w", deliveryErr.Code, err)
			}
			if otpTask && isFinalRetryAttempt(ctx) {
				deps.logger().ErrorContext(ctx, "revoking OTP SMS after exhausting transient retries",
					slog.String("purpose", string(payload.Purpose)))
				return fmt.Errorf("%w: otp sms transient retries exhausted", asynq.RevokeTask)
			}
			return fmt.Errorf("dispatch sms: %w", err)
		}
		return nil
	}
}

// HandleSTKPoll executes a Daraja STK query check and reschedules another poll
// when the transaction remains non-terminal within the configured attempt and
// lifetime budgets.
func HandleSTKPoll(deps WorkerDeps) asynq.HandlerFunc {
	return func(ctx context.Context, t *asynq.Task) error {
		var payload STKPollPayload
		if err := json.Unmarshal(t.Payload(), &payload); err != nil {
			return fmt.Errorf("%w: malformed stk poll payload: %v", asynq.SkipRetry, err)
		}
		if !contracts.ValidID(payload.SchoolID) || !contracts.ValidID(payload.STKRequestID) {
			return fmt.Errorf("%w: invalid school_id or stk_request_id", asynq.SkipRetry)
		}
		if deps.STKPoller == nil {
			return fmt.Errorf("%w: stk poller dependency is nil", ErrMissingDependency)
		}

		if err := deps.STKPoller.PollSTKRequest(ctx, payload.SchoolID, payload.STKRequestID); err != nil {
			var apiErr *contracts.APIError
			if errors.As(err, &apiErr) {
				if (apiErr.Status >= 400 && apiErr.Status < 500) || apiErr.Code == "MPESA_NOT_CONFIGURED" {
					return fmt.Errorf("%w: non-retryable stk poll error (%s): %v", asynq.SkipRetry, apiErr.Code, err)
				}
			}
			return fmt.Errorf("poll stk request: %w", err)
		}

		status, err := deps.lookupSTKStatus(ctx, payload.SchoolID, payload.STKRequestID)
		if err != nil {
			return fmt.Errorf("lookup stk status after poll: %w", err)
		}
		if status != "pending" && status != "uncertain" {
			return nil
		}

		attempt := payload.Attempt
		if attempt <= 0 {
			attempt = 1
		}
		maxAttempts := payload.MaxAttempts
		if maxAttempts <= 0 {
			maxAttempts = DefaultSTKPollMaxAttempts
		}
		if attempt >= maxAttempts {
			deps.logger().WarnContext(ctx, "stk poll reached maximum attempts while still non-terminal",
				slog.String("school_id", payload.SchoolID),
				slog.String("stk_request_id", payload.STKRequestID),
				slog.String("status", status),
				slog.Int("attempts", attempt))
			return nil
		}
		if !payload.EnqueuedAt.IsZero() && deps.now().Sub(payload.EnqueuedAt) >= DefaultSTKPollMaxLifetime {
			deps.logger().WarnContext(ctx, "stk poll reached maximum lifetime while still non-terminal",
				slog.String("school_id", payload.SchoolID),
				slog.String("stk_request_id", payload.STKRequestID),
				slog.String("status", status),
				slog.Int("attempts", attempt))
			return nil
		}
		if deps.STKRescheduler == nil {
			return fmt.Errorf("%w: stk rescheduler is nil while request remains %s", ErrMissingDependency, status)
		}

		nextAttempt := attempt + 1
		delay := STKPollBackoff(attempt)
		if client, ok := deps.STKRescheduler.(*Client); ok {
			origin := payload.EnqueuedAt
			if origin.IsZero() {
				origin = deps.now()
			}
			if err := client.enqueueSTKPollAttemptWithOrigin(
				ctx,
				payload.SchoolID,
				payload.STKRequestID,
				payload.CheckoutRequestID,
				nextAttempt,
				maxAttempts,
				origin,
				delay,
			); err != nil {
				return fmt.Errorf("reschedule stk poll attempt %d: %w", nextAttempt, err)
			}
			return nil
		}
		if err := deps.STKRescheduler.EnqueueSTKPollAttempt(
			ctx,
			payload.SchoolID,
			payload.STKRequestID,
			payload.CheckoutRequestID,
			nextAttempt,
			maxAttempts,
			delay,
		); err != nil {
			return fmt.Errorf("reschedule stk poll attempt %d: %w", nextAttempt, err)
		}
		return nil
	}
}

// HandleSTKRecovery discovers pending STK requests with poll_scheduled = FALSE
// for each school (strictly within per-school RLS transactions via
// RetryUnscheduledSTKPolls) and re-enqueues them. Partial school failures are
// returned so failed recovery runs are never silently discarded.
func HandleSTKRecovery(deps WorkerDeps) asynq.HandlerFunc {
	return func(ctx context.Context, _ *asynq.Task) error {
		if deps.STKRecovery == nil {
			return fmt.Errorf("%w: stk recovery runner dependency is nil", ErrMissingDependency)
		}
		lister := deps.schoolLister()
		if lister == nil {
			return fmt.Errorf("%w: school lister dependency is nil", ErrMissingDependency)
		}

		schoolIDs, err := lister.ListSchoolIDs(ctx)
		if err != nil {
			return fmt.Errorf("list schools for stk recovery: %w", err)
		}

		var totalRecovered int
		var failedSchools int
		var errs []error
		for _, schoolID := range schoolIDs {
			if !contracts.ValidID(schoolID) {
				continue
			}
			n, err := deps.STKRecovery.RetryUnscheduledSTKPolls(ctx, schoolID)
			totalRecovered += n
			if err != nil {
				failedSchools++
				deps.logger().ErrorContext(ctx, "failed to recover unscheduled stk polls for school",
					slog.String("school_id", schoolID),
					slog.String("err", err.Error()))
				errs = append(errs, fmt.Errorf("school %s: %w", schoolID, err))
			}
		}

		deps.logger().InfoContext(ctx, "completed unscheduled stk poll recovery sweep",
			slog.Int("schools_checked", len(schoolIDs)),
			slog.Int("recovered_polls", totalRecovered),
			slog.Int("failed_schools", failedSchools))

		if len(errs) > 0 {
			return errors.Join(errs...)
		}
		return nil
	}
}

// HandlePurgeUnverified invokes onboarding cleanup for expired unverified registration submissions.
// If no purger is wired, it fails explicitly rather than silently reporting success.
func HandlePurgeUnverified(deps WorkerDeps) asynq.HandlerFunc {
	return func(ctx context.Context, t *asynq.Task) error {
		var payload PurgeUnverifiedPayload
		if len(t.Payload()) > 0 {
			if err := json.Unmarshal(t.Payload(), &payload); err != nil {
				return fmt.Errorf("%w: malformed purge payload: %v", asynq.SkipRetry, err)
			}
		}
		if payload.RetentionDays <= 0 {
			payload.RetentionDays = DefaultPurgeRetentionDays
		}

		if deps.Purger == nil {
			return fmt.Errorf("%w: onboarding purger dependency is not configured", ErrMissingDependency)
		}

		purgedCount, err := deps.Purger.PurgeExpiredUnverifiedSubmissions(ctx, payload.RetentionDays)
		if err != nil {
			return fmt.Errorf("purge unverified submissions: %w", err)
		}

		deps.logger().InfoContext(ctx, "purged expired unverified submissions",
			slog.Int("retention_days", payload.RetentionDays),
			slog.Int64("purged_count", purgedCount))
		return nil
	}
}

// RegisterHandlers registers task handlers for all background job types.
func RegisterHandlers(mux *asynq.ServeMux, deps WorkerDeps) {
	mux.HandleFunc(TypeTransactionalSMS, HandleTransactionalSMS(deps))
	mux.HandleFunc(TypeSTKPoll, HandleSTKPoll(deps))
	mux.HandleFunc(TypeSTKRecovery, HandleSTKRecovery(deps))
	mux.HandleFunc(TypePurgeUnverified, HandlePurgeUnverified(deps))
}

// DefaultServerConfig returns a configured asynq.Config with queue priorities,
// safe concurrency, and shutdown grace period.
func DefaultServerConfig(logger *slog.Logger) asynq.Config {
	return ServerConfigWithOptions(logger, 10, 15*time.Second)
}

// ServerConfigWithOptions builds an asynq.Config with explicit concurrency and shutdown timeout.
func ServerConfigWithOptions(logger *slog.Logger, concurrency int, shutdownTimeout time.Duration) asynq.Config {
	if concurrency <= 0 {
		concurrency = 10
	}
	if shutdownTimeout <= 0 {
		shutdownTimeout = 15 * time.Second
	}
	return asynq.Config{
		Concurrency:     concurrency,
		ShutdownTimeout: shutdownTimeout,
		Queues:          DefaultQueuePriorities(),
		StrictPriority:  false,
		ErrorHandler: asynq.ErrorHandlerFunc(func(ctx context.Context, task *asynq.Task, err error) {
			if logger != nil {
				// Never log raw task payloads (SMS bodies/OTPs/phone numbers).
				logger.ErrorContext(ctx, "asynq task failed",
					slog.String("type", task.Type()),
					slog.String("err", err.Error()))
			}
		}),
	}
}

// NewServer creates a new background worker server.
func NewServer(opt asynq.RedisConnOpt, cfg asynq.Config) *asynq.Server {
	return asynq.NewServer(opt, cfg)
}

// NewScheduler creates an Asynq periodic task scheduler pinned to loc (default UTC).
func NewScheduler(opt asynq.RedisConnOpt, loc *time.Location) *asynq.Scheduler {
	if loc == nil {
		loc = time.UTC
	}
	return asynq.NewScheduler(opt, &asynq.SchedulerOpts{Location: loc})
}

// RegisterSTKRecoveryTask registers the recurring stranded-STK recovery job on scheduler.
func RegisterSTKRecoveryTask(scheduler *asynq.Scheduler, cronExpr string) (string, error) {
	if scheduler == nil {
		return "", errors.New("scheduler is nil")
	}
	if strings.TrimSpace(cronExpr) == "" {
		cronExpr = DefaultSTKRecoveryCron
	}
	task, err := NewSTKRecoveryTask()
	if err != nil {
		return "", err
	}
	return scheduler.Register(cronExpr, task)
}

// RegisterSchedulerTasks registers periodic cron jobs (daily purge of unverified submissions).
func RegisterSchedulerTasks(scheduler *asynq.Scheduler, retentionDays int, cronExpr string) (string, error) {
	if scheduler == nil {
		return "", errors.New("scheduler is nil")
	}
	if strings.TrimSpace(cronExpr) == "" {
		cronExpr = DefaultPurgeCronExpression
	}
	task, err := NewPurgeUnverifiedTask(retentionDays)
	if err != nil {
		return "", err
	}
	return scheduler.Register(cronExpr, task)
}
