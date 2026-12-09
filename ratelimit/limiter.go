package ratelimit

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
	"sync/atomic"
	"time"
)

// Decision is the result of one limiter check.
type Decision struct {
	Bucket     string
	Key        string
	Allowed    bool
	Limit      int
	Remaining  int
	RetryAfter time.Duration
	ResetAt    time.Time
	CheckedAt  time.Time
}

// Check is the storage-layer request for a single rate-limit attempt.
type Check struct {
	Policy  Policy
	Key     string
	At      time.Time
	EventID string
}

// Store records and checks rate-limit events for a backing store.
type Store interface {
	Allow(context.Context, Check) (Decision, error)
}

// Clock returns the time used by limiter checks.
type Clock func() time.Time

// Limiter applies named policies through a backing store.
type Limiter struct {
	store    Store
	policies map[string]Policy
	clock    Clock
	idPrefix string
	counter  atomic.Uint64
}

// Option configures a Limiter.
type Option func(*Limiter)

// WithClock sets the time source used by a Limiter.
func WithClock(clock Clock) Option {
	return func(l *Limiter) {
		if clock != nil {
			l.clock = clock
		}
	}
}

// NewLimiter creates a limiter from a backing store and named policies.
// policies must be non-empty and include a policy named DefaultPolicyName.
func NewLimiter(store Store, policies []Policy, opts ...Option) (*Limiter, error) {
	if store == nil {
		return nil, fmt.Errorf("rate limit store is required")
	}
	normalized := make(map[string]Policy, len(policies))
	for _, p := range policies {
		clean, err := normalizePolicy(p)
		if err != nil {
			return nil, err
		}
		normalized[clean.Name] = clean
	}
	if len(normalized) == 0 {
		return nil, fmt.Errorf("%w: at least one policy is required", ErrInvalidPolicy)
	}
	if _, hasDefault := normalized[DefaultPolicyName]; !hasDefault {
		return nil, fmt.Errorf("%w: %q policy is required as fallback", ErrInvalidPolicy, DefaultPolicyName)
	}

	l := &Limiter{
		store:    store,
		policies: normalized,
		clock:    time.Now,
		idPrefix: newIDPrefix(),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(l)
		}
	}
	return l, nil
}

// NewLimiterFromCatalog creates a limiter from a backing store and Catalog.
func NewLimiterFromCatalog(store Store, catalog *Catalog, opts ...Option) (*Limiter, error) {
	if catalog == nil {
		return NewLimiter(store, nil, opts...)
	}
	return NewLimiter(store, catalog.Policies(), opts...)
}

// Policy returns the exact policy for a bucket, falling back to DefaultPolicyName.
func (l *Limiter) Policy(bucket string) (Policy, bool) {
	if l == nil {
		return Policy{}, false
	}
	bucket = strings.TrimSpace(bucket)
	if p, ok := l.policies[bucket]; ok {
		return p, true
	}
	p, ok := l.policies[DefaultPolicyName]
	return p, ok
}

// Allow checks whether key may consume one event from bucket.
// On a backing-store error, Allow returns both the error and a fallback Decision
// whose Allowed field reflects the policy's FailMode.
func (l *Limiter) Allow(ctx context.Context, bucket, key string) (Decision, error) {
	if l == nil || l.store == nil {
		return Decision{}, fmt.Errorf("rate limiter is not configured")
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return Decision{}, ErrInvalidKey
	}
	policy, ok := l.Policy(bucket)
	if !ok {
		return Decision{}, fmt.Errorf("%w: %s", ErrPolicyNotFound, strings.TrimSpace(bucket))
	}
	now := l.clock().UTC()
	check := Check{
		Policy:  policy,
		Key:     key,
		At:      now,
		EventID: l.nextEventID(now),
	}
	decision, err := l.store.Allow(ctx, check)
	if err == nil {
		return decision, nil
	}
	return backendFailureDecision(policy, key, now), err
}

func backendFailureDecision(policy Policy, key string, now time.Time) Decision {
	allowed := policy.FailMode == FailOpen
	return Decision{
		Bucket:     policy.Name,
		Key:        key,
		Allowed:    allowed,
		Limit:      policy.Limit,
		Remaining:  0,
		RetryAfter: policy.Window,
		ResetAt:    now.Add(policy.Window),
		CheckedAt:  now,
	}
}

func (l *Limiter) nextEventID(now time.Time) string {
	return fmt.Sprintf("%s:%d:%d", l.idPrefix, now.UnixNano(), l.counter.Add(1))
}

func newIDPrefix() string {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err == nil {
		return hex.EncodeToString(buf[:])
	}
	return fmt.Sprintf("fallback:%d", time.Now().UnixNano())
}

func retryAfter(now, resetAt time.Time) time.Duration {
	if resetAt.IsZero() || !resetAt.After(now) {
		return 0
	}
	return resetAt.Sub(now)
}
