package jobs

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/hibiken/asynq"
	"github.com/redis/go-redis/v9"
)

const (
	// DefaultSMSIdempotencyTTL retains the non-sensitive Redis idempotency marker
	// well beyond Asynq task completion (Retention(0)) so re-enqueues after
	// delivery or permanent failure do not send duplicate SMS messages.
	DefaultSMSIdempotencyTTL = 24 * time.Hour

	smsIdempotencyKeyPrefix = "ikonex:jobs:sms:idemp:"
	maxIdempotencyKeyLen    = 256
)

var (
	// ErrDuplicateSMS is returned when an SMS enqueue uses an IdempotencyKey
	// that has already been claimed within its TTL window. It wraps
	// asynq.ErrDuplicateTask for compatibility with callers checking Asynq errors.
	ErrDuplicateSMS = fmt.Errorf("jobs: duplicate transactional sms idempotency key: %w", asynq.ErrDuplicateTask)

	// ErrIdempotencyStoreRequired is returned when a caller sets IdempotencyKey
	// on an enqueue without a configured SMSIdempotencyStore.
	ErrIdempotencyStoreRequired = errors.New("jobs: sms idempotency store is required when IdempotencyKey is set")

	// ErrInvalidIdempotencyKey indicates an empty, overly long, or malformed idempotency key.
	ErrInvalidIdempotencyKey = errors.New("jobs: invalid sms idempotency key")
)

var releaseIdempotencyMarkerScript = redis.NewScript(`
if redis.call("GET", KEYS[1]) == ARGV[1] then
	return redis.call("DEL", KEYS[1])
end
return 0
`)

// SMSIdempotencyStore provides atomic deduplication markers independent of
// Asynq task retention, timestamps, or payload hashes.
type SMSIdempotencyStore interface {
	// Claim atomically reserves normalizedKey for ttl (SET key value NX EX ttl).
	// Returns (claimToken, true, nil) on first claim, ("", false, nil) if already
	// claimed, or ("", false, err) on backend error.
	Claim(ctx context.Context, normalizedKey string, ttl time.Duration) (token string, acquired bool, err error)

	// Release atomically deletes the marker only if its current value still
	// matches token. Used strictly when enqueueing into Asynq fails before the
	// queue accepts the task.
	Release(ctx context.Context, normalizedKey, token string) error
}

// NormalizeIdempotencyKey trims and validates a caller-supplied SMS idempotency key.
func NormalizeIdempotencyKey(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > maxIdempotencyKeyLen {
		return "", ErrInvalidIdempotencyKey
	}
	for _, r := range trimmed {
		if unicode.IsControl(r) {
			return "", ErrInvalidIdempotencyKey
		}
	}
	return trimmed, nil
}

// SMSIdempotencyRedisKey maps a normalized idempotency key into a dedicated,
// fixed-length Redis key namespace without storing any PII in the key name.
func SMSIdempotencyRedisKey(normalizedKey string) string {
	sum := sha256.Sum256([]byte(normalizedKey))
	return smsIdempotencyKeyPrefix + hex.EncodeToString(sum[:])
}

func newIdempotencyClaimToken() (string, error) {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("jobs: generate idempotency claim token: %w", err)
	}
	return "claimed:" + hex.EncodeToString(buf[:]), nil
}

// RedisSMSIdempotencyStore persists non-sensitive SMS deduplication markers in
// Redis using atomic SET NX EX commands.
type RedisSMSIdempotencyStore struct {
	client     redis.UniversalClient
	ownsClient bool
}

// NewRedisSMSIdempotencyStore wraps an existing Redis client for SMS idempotency markers.
func NewRedisSMSIdempotencyStore(client redis.UniversalClient) (*RedisSMSIdempotencyStore, error) {
	if client == nil {
		return nil, errors.New("jobs: redis client is required for sms idempotency store")
	}
	return &RedisSMSIdempotencyStore{client: client}, nil
}

// NewRedisSMSIdempotencyStoreFromOpt builds an owned Redis client from an
// asynq.RedisConnOpt so producers share the exact same Redis configuration.
func NewRedisSMSIdempotencyStoreFromOpt(opt asynq.RedisConnOpt) (*RedisSMSIdempotencyStore, error) {
	if opt == nil {
		return nil, errors.New("jobs: redis connection option is required")
	}
	raw := opt.MakeRedisClient()
	client, ok := raw.(redis.UniversalClient)
	if !ok || client == nil {
		return nil, errors.New("jobs: unexpected redis client type for sms idempotency store")
	}
	return &RedisSMSIdempotencyStore{client: client, ownsClient: true}, nil
}

// Claim atomically sets the marker with SET key value NX EX ttl.
// Stored values contain only a random opaque claim token (never OTPs, phones, or message bodies).
func (s *RedisSMSIdempotencyStore) Claim(ctx context.Context, normalizedKey string, ttl time.Duration) (string, bool, error) {
	if s == nil || s.client == nil {
		return "", false, errors.New("jobs: sms idempotency redis client is nil")
	}
	norm, err := NormalizeIdempotencyKey(normalizedKey)
	if err != nil {
		return "", false, err
	}
	if ttl <= 0 {
		ttl = DefaultSMSIdempotencyTTL
	}
	token, err := newIdempotencyClaimToken()
	if err != nil {
		return "", false, err
	}
	redisKey := SMSIdempotencyRedisKey(norm)
	acquired, err := s.client.SetNX(ctx, redisKey, token, ttl).Result()
	if err != nil {
		return "", false, fmt.Errorf("jobs: redis setnx idempotency marker: %w", err)
	}
	if !acquired {
		return "", false, nil
	}
	return token, true, nil
}

// Release atomically removes the marker only if its stored value equals token.
func (s *RedisSMSIdempotencyStore) Release(ctx context.Context, normalizedKey, token string) error {
	if s == nil || s.client == nil || strings.TrimSpace(token) == "" {
		return nil
	}
	norm, err := NormalizeIdempotencyKey(normalizedKey)
	if err != nil {
		return err
	}
	redisKey := SMSIdempotencyRedisKey(norm)
	if err := releaseIdempotencyMarkerScript.Run(ctx, s.client, []string{redisKey}, token).Err(); err != nil && !errors.Is(err, redis.Nil) {
		return fmt.Errorf("jobs: release sms idempotency marker: %w", err)
	}
	return nil
}

// Close closes the underlying Redis client if owned by this store.
func (s *RedisSMSIdempotencyStore) Close() error {
	if s == nil || !s.ownsClient || s.client == nil {
		return nil
	}
	return s.client.Close()
}
