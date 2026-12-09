package ratelimit

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

const defaultRedisMaxTxRetries = 8

// RedisStore is a Redis/Garnet-compatible sliding-window store backed by
// sorted sets and optimistic WATCH/MULTI/EXEC transactions.
type RedisStore struct {
	client       redis.UniversalClient
	prefix       string
	maxTxRetries int
}

// RedisOption configures a RedisStore.
type RedisOption func(*RedisStore)

// WithRedisPrefix sets the key prefix for limiter data. Blank values are ignored.
func WithRedisPrefix(prefix string) RedisOption {
	return func(s *RedisStore) {
		prefix = strings.TrimSpace(prefix)
		if prefix != "" {
			s.prefix = prefix
		}
	}
}

// WithRedisMaxTxRetries sets the maximum number of WATCH/MULTI/EXEC retries
// on transaction conflicts. Non-positive values are ignored.
func WithRedisMaxTxRetries(retries int) RedisOption {
	return func(s *RedisStore) {
		if retries > 0 {
			s.maxTxRetries = retries
		}
	}
}

// NewRedisStore creates a Redis/Garnet-compatible store from a go-redis client.
func NewRedisStore(client redis.UniversalClient, opts ...RedisOption) *RedisStore {
	s := &RedisStore{
		client:       client,
		prefix:       "ratelimit",
		maxTxRetries: defaultRedisMaxTxRetries,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

// Allow records and checks one event using optimistic WATCH/MULTI/EXEC.
func (s *RedisStore) Allow(ctx context.Context, check Check) (Decision, error) {
	if s == nil || s.client == nil {
		return Decision{}, fmt.Errorf("redis rate limit client is not configured")
	}
	if err := ctx.Err(); err != nil {
		return Decision{}, err
	}
	policy, err := normalizePolicy(check.Policy)
	if err != nil {
		return Decision{}, err
	}
	key := strings.TrimSpace(check.Key)
	if key == "" {
		return Decision{}, ErrInvalidKey
	}
	now := check.At.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	member := strings.TrimSpace(check.EventID)
	if member == "" {
		member = fmt.Sprintf("%d", now.UnixNano())
	}

	redisKey := s.key(policy.Name, key)
	var decision Decision
	for attempt := 0; attempt < s.maxTxRetries; attempt++ {
		err = s.client.Watch(ctx, func(tx *redis.Tx) error {
			var txErr error
			decision, txErr = s.allowWatched(ctx, tx, redisKey, policy, key, now, member)
			return txErr
		}, redisKey)
		switch {
		case err == nil:
			return decision, nil
		case errors.Is(err, redis.TxFailedErr):
			continue
		default:
			return Decision{}, err
		}
	}
	return Decision{}, fmt.Errorf("redis rate limit transaction conflicted after %d retries: %w", s.maxTxRetries, redis.TxFailedErr)
}

func (s *RedisStore) key(bucket, key string) string {
	return s.prefix + ":" + bucket + ":" + key
}

func (s *RedisStore) allowWatched(ctx context.Context, tx *redis.Tx, redisKey string, policy Policy, key string, now time.Time, member string) (Decision, error) {
	windowMS := policy.Window.Milliseconds()
	cutoffMS := now.UnixMilli() - windowMS
	cutoffExclusive := fmt.Sprintf("(%d", cutoffMS)

	count, err := tx.ZCount(ctx, redisKey, cutoffExclusive, "+inf").Result()
	if err != nil {
		return Decision{}, err
	}
	oldest, err := tx.ZRangeByScoreWithScores(ctx, redisKey, &redis.ZRangeBy{
		Min:    cutoffExclusive,
		Max:    "+inf",
		Offset: 0,
		Count:  1,
	}).Result()
	if err != nil {
		return Decision{}, err
	}

	allowed := count < int64(policy.Limit)
	effectiveCount := count
	if allowed {
		effectiveCount++
	}
	resetAt := redisResetAt(now, policy.Window, oldest)
	decision := redisDecision(policy, key, now, allowed, int(effectiveCount), resetAt)

	_, err = tx.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
		pipe.ZRemRangeByScore(ctx, redisKey, "-inf", fmt.Sprintf("%d", cutoffMS))
		if allowed {
			pipe.ZAdd(ctx, redisKey, redis.Z{Score: float64(now.UnixMilli()), Member: member})
		}
		pipe.PExpire(ctx, redisKey, policy.Window+time.Second)
		return nil
	})
	if err != nil {
		return Decision{}, err
	}
	return decision, nil
}

func redisResetAt(now time.Time, window time.Duration, oldest []redis.Z) time.Time {
	if len(oldest) == 0 {
		return now.Add(window).UTC()
	}
	return time.UnixMilli(int64(oldest[0].Score)).Add(window).UTC()
}

func redisDecision(policy Policy, key string, now time.Time, allowed bool, count int, resetAt time.Time) Decision {
	remaining := policy.Limit - count
	if remaining < 0 {
		remaining = 0
	}
	decision := Decision{
		Bucket:    policy.Name,
		Key:       key,
		Allowed:   allowed,
		Limit:     policy.Limit,
		Remaining: remaining,
		ResetAt:   resetAt,
		CheckedAt: now,
	}
	if !allowed {
		decision.RetryAfter = retryAfter(now, resetAt)
	}
	return decision
}
