package ratelimit

import (
	"context"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultMemoryMaxEntries caps distinct bucket/key pairs tracked in a
	// MemoryStore so high-cardinality traffic cannot exhaust process memory.
	DefaultMemoryMaxEntries = 100_000
	// DefaultMemorySweepInterval bounds how often expired keys are swept so
	// Allow stays O(1) amortized while reclaiming idle entries.
	DefaultMemorySweepInterval = time.Minute
)

type memoryEntry struct {
	events    []time.Time
	expiresAt time.Time
}

// MemoryStore is a concurrency-safe, bounded-cardinality in-process
// sliding-window store for tests and local fallback.
type MemoryStore struct {
	mu            sync.Mutex
	events        map[string]memoryEntry
	maxEntries    int
	sweepInterval time.Duration
	lastSweep     time.Time
}

// MemoryOption configures a MemoryStore.
type MemoryOption func(*MemoryStore)

// WithMemoryMaxEntries sets the maximum number of distinct bucket/key entries
// retained by the MemoryStore. Non-positive values are ignored.
func WithMemoryMaxEntries(maxEntries int) MemoryOption {
	return func(s *MemoryStore) {
		if maxEntries > 0 {
			s.maxEntries = maxEntries
		}
	}
}

// WithMemorySweepInterval sets how often expired entries are swept on Allow.
// Non-positive values are ignored.
func WithMemorySweepInterval(interval time.Duration) MemoryOption {
	return func(s *MemoryStore) {
		if interval > 0 {
			s.sweepInterval = interval
		}
	}
}

// NewMemoryStore creates an empty in-memory limiter store with bounded cardinality.
func NewMemoryStore(opts ...MemoryOption) *MemoryStore {
	s := &MemoryStore{
		events:        make(map[string]memoryEntry),
		maxEntries:    DefaultMemoryMaxEntries,
		sweepInterval: DefaultMemorySweepInterval,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

// Len returns the number of distinct bucket/key entries currently tracked.
func (s *MemoryStore) Len() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.events)
}

// Allow records and checks one event for a policy/key pair.
func (s *MemoryStore) Allow(ctx context.Context, check Check) (Decision, error) {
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

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.events == nil {
		s.events = make(map[string]memoryEntry)
		if s.maxEntries <= 0 {
			s.maxEntries = DefaultMemoryMaxEntries
		}
		if s.sweepInterval <= 0 {
			s.sweepInterval = DefaultMemorySweepInterval
		}
	}
	if s.lastSweep.IsZero() {
		s.lastSweep = now
	} else if s.sweepInterval > 0 && now.Sub(s.lastSweep) >= s.sweepInterval {
		s.sweepExpiredLocked(now)
	}

	storeKey := storageKey(policy.Name, key)
	cutoff := now.Add(-policy.Window)
	entry, exists := s.events[storeKey]
	valid := entry.events[:0]
	for _, eventAt := range entry.events {
		if eventAt.After(cutoff) {
			valid = append(valid, eventAt)
		}
	}
	if len(valid) == 0 && exists {
		delete(s.events, storeKey)
		exists = false
		if cap(valid) > policy.Limit*4 {
			valid = nil
		}
	}

	if len(valid) >= policy.Limit {
		resetAt := valid[0].Add(policy.Window)
		s.events[storeKey] = memoryEntry{
			events:    valid,
			expiresAt: valid[len(valid)-1].Add(policy.Window),
		}
		return Decision{
			Bucket:     policy.Name,
			Key:        key,
			Allowed:    false,
			Limit:      policy.Limit,
			Remaining:  0,
			RetryAfter: retryAfter(now, resetAt),
			ResetAt:    resetAt,
			CheckedAt:  now,
		}, nil
	}

	if !exists && s.maxEntries > 0 && len(s.events) >= s.maxEntries {
		s.evictLocked(now)
	}

	valid = append(valid, now)
	s.events[storeKey] = memoryEntry{
		events:    valid,
		expiresAt: now.Add(policy.Window),
	}
	resetAt := valid[0].Add(policy.Window)
	remaining := policy.Limit - len(valid)
	if remaining < 0 {
		remaining = 0
	}
	return Decision{
		Bucket:     policy.Name,
		Key:        key,
		Allowed:    true,
		Limit:      policy.Limit,
		Remaining:  remaining,
		RetryAfter: 0,
		ResetAt:    resetAt,
		CheckedAt:  now,
	}, nil
}

func (s *MemoryStore) sweepExpiredLocked(now time.Time) {
	for k, entry := range s.events {
		if !now.Before(entry.expiresAt) || len(entry.events) == 0 {
			delete(s.events, k)
		}
	}
	s.lastSweep = now
}

func (s *MemoryStore) evictLocked(now time.Time) {
	s.sweepExpiredLocked(now)
	if len(s.events) < s.maxEntries {
		return
	}
	// Under small caps (such as tests), evict the earliest-expiring entry deterministically.
	if len(s.events) <= 4096 {
		var oldestKey string
		var oldestExp time.Time
		first := true
		for k, entry := range s.events {
			if first || entry.expiresAt.Before(oldestExp) {
				oldestKey = k
				oldestExp = entry.expiresAt
				first = false
			}
		}
		if !first {
			delete(s.events, oldestKey)
		}
		return
	}
	// Under flood cardinality, shed a batch in O(batch) to bound both memory and CPU.
	toEvict := max(1, s.maxEntries/10)
	for k := range s.events {
		delete(s.events, k)
		toEvict--
		if toEvict == 0 {
			break
		}
	}
}

func storageKey(bucket, key string) string {
	return bucket + "\x00" + key
}
