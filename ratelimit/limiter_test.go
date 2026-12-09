package ratelimit

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-rails/helpers/deps"
	"github.com/redis/go-redis/v9"
)

func TestPolicyNormalize(t *testing.T) {
	tests := []struct {
		name    string
		in      Policy
		want    Policy
		wantErr error
	}{
		{
			name: "valid trims name and defaults fail mode to closed",
			in:   Policy{Name: "  search  ", Limit: 60, Window: time.Minute},
			want: Policy{Name: "search", Limit: 60, Window: time.Minute, FailMode: FailClosed},
		},
		{
			name: "valid fail open preserved",
			in:   BucketSpec{Name: "read", Limit: 10, Window: time.Millisecond, FailMode: FailOpen},
			want: Policy{Name: "read", Limit: 10, Window: time.Millisecond, FailMode: FailOpen},
		},
		{
			name:    "empty name",
			in:      Policy{Name: "  ", Limit: 10, Window: time.Second},
			wantErr: ErrInvalidPolicy,
		},
		{
			name:    "non-positive limit",
			in:      Policy{Name: "x", Limit: 0, Window: time.Second},
			wantErr: ErrInvalidPolicy,
		},
		{
			name:    "window below 1ms",
			in:      Policy{Name: "x", Limit: 1, Window: 500 * time.Microsecond},
			wantErr: ErrInvalidPolicy,
		},
		{
			name:    "unsupported fail mode",
			in:      Policy{Name: "x", Limit: 1, Window: time.Second, FailMode: FailMode("maybe")},
			wantErr: ErrInvalidPolicy,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.in.Normalize()
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("Normalize() err = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Normalize() unexpected err = %v", err)
			}
			if got != tc.want {
				t.Fatalf("Normalize() = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestCatalogOperations(t *testing.T) {
	base, err := NewCatalog(
		Policy{Name: DefaultPolicyName, Limit: 100, Window: time.Minute, FailMode: FailOpen},
		Policy{Name: "write", Limit: 10, Window: time.Minute, FailMode: FailClosed},
		Policy{Name: "read", Limit: 120, Window: time.Minute, FailMode: FailOpen},
	)
	if err != nil {
		t.Fatalf("NewCatalog: %v", err)
	}
	if base.Len() != 3 {
		t.Fatalf("base.Len() = %d, want 3", base.Len())
	}

	// Policies() returns sorted order.
	list := base.Policies()
	if len(list) != 3 || list[0].Name != "default" || list[1].Name != "read" || list[2].Name != "write" {
		t.Fatalf("Policies() order = %+v, want [default read write]", list)
	}

	// Exact vs fallback lookup.
	if _, ok := base.Exact("unknown"); ok {
		t.Fatalf("Exact(unknown) = true, want false")
	}
	fallback, ok := base.Policy("unknown")
	if !ok || fallback.Name != DefaultPolicyName {
		t.Fatalf("Policy(unknown) = (%+v, %v), want default", fallback, ok)
	}

	// MergeOverrides preserves existing FailMode when empty and defaults new policies to FailClosed.
	merged, err := base.MergeOverrides(map[string]PolicyOverride{
		"read":  {Limit: 240, Window: time.Minute},
		"extra": {Limit: 5, Window: time.Hour},
	})
	if err != nil {
		t.Fatalf("MergeOverrides: %v", err)
	}
	if base.Len() != 3 {
		t.Fatalf("MergeOverrides mutated base catalog: Len = %d", base.Len())
	}
	readPol, ok := merged.Exact("read")
	if !ok || readPol.Limit != 240 || readPol.FailMode != FailOpen {
		t.Fatalf("merged read = (%+v, %v), want limit 240 FailOpen", readPol, ok)
	}
	extraPol, ok := merged.Exact("extra")
	if !ok || extraPol.Limit != 5 || extraPol.FailMode != FailClosed {
		t.Fatalf("merged extra = (%+v, %v), want limit 5 FailClosed", extraPol, ok)
	}

	// Merge replaces policies cleanly.
	merged2, err := merged.Merge(Policy{Name: "write", Limit: 25, Window: time.Minute, FailMode: FailOpen})
	if err != nil {
		t.Fatalf("Merge: %v", err)
	}
	w, _ := merged2.Exact("write")
	if w.Limit != 25 || w.FailMode != FailOpen {
		t.Fatalf("merged2 write = %+v, want limit 25 FailOpen", w)
	}

	// Nil catalog safety.
	var nilCat *Catalog
	if nilCat.Len() != 0 || nilCat.Policies() != nil {
		t.Fatalf("nil catalog Len/Policies unexpected")
	}
	if _, ok := nilCat.Policy("default"); ok {
		t.Fatalf("nil catalog Policy should return false")
	}
}

type stubStore struct {
	mu      sync.Mutex
	checks  []Check
	handler func(context.Context, Check) (Decision, error)
}

func (s *stubStore) Allow(ctx context.Context, check Check) (Decision, error) {
	s.mu.Lock()
	s.checks = append(s.checks, check)
	fn := s.handler
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx, check)
	}
	return Decision{
		Bucket:    check.Policy.Name,
		Key:       check.Key,
		Allowed:   true,
		Limit:     check.Policy.Limit,
		Remaining: check.Policy.Limit - 1,
		ResetAt:   check.At.Add(check.Policy.Window),
		CheckedAt: check.At,
	}, nil
}

func TestLimiterConstructionValidation(t *testing.T) {
	store := NewMemoryStore()
	if _, err := NewLimiter(nil, []Policy{{Name: DefaultPolicyName, Limit: 1, Window: time.Second}}); err == nil {
		t.Fatalf("expected error for nil store")
	}
	if _, err := NewLimiter(store, nil); !errors.Is(err, ErrInvalidPolicy) {
		t.Fatalf("empty policies err = %v, want ErrInvalidPolicy", err)
	}
	if _, err := NewLimiter(store, []Policy{{Name: "other", Limit: 1, Window: time.Second}}); !errors.Is(err, ErrInvalidPolicy) {
		t.Fatalf("missing default policy err = %v, want ErrInvalidPolicy", err)
	}
	if _, err := NewLimiterFromCatalog(store, nil); !errors.Is(err, ErrInvalidPolicy) {
		t.Fatalf("nil catalog err = %v, want ErrInvalidPolicy", err)
	}
}

func TestLimiterAllowFallbackAndFailModes(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	cat, err := NewCatalog(
		Policy{Name: DefaultPolicyName, Limit: 2, Window: 10 * time.Second, FailMode: FailOpen},
		Policy{Name: "strict", Limit: 1, Window: 30 * time.Second, FailMode: FailClosed},
	)
	if err != nil {
		t.Fatalf("NewCatalog: %v", err)
	}

	// Normal MemoryStore progression with custom clock.
	limiter, err := NewLimiterFromCatalog(NewMemoryStore(), cat, WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatalf("NewLimiterFromCatalog: %v", err)
	}

	// Unknown bucket falls back to "default".
	dec, err := limiter.Allow(context.Background(), "unregistered", "ip:1.2.3.4")
	if err != nil || !dec.Allowed || dec.Bucket != DefaultPolicyName || dec.Remaining != 1 {
		t.Fatalf("Allow(unregistered) = (%+v, %v), want allowed under default with remaining 1", dec, err)
	}

	// Empty key returns ErrInvalidKey.
	if _, err := limiter.Allow(context.Background(), "strict", "   "); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("Allow(empty key) err = %v, want ErrInvalidKey", err)
	}

	// Advance clock past window.
	now = now.Add(11 * time.Second)
	dec, err = limiter.Allow(context.Background(), "unregistered", "ip:1.2.3.4")
	if err != nil || !dec.Allowed || dec.Remaining != 1 {
		t.Fatalf("Allow(after window) = (%+v, %v), want fresh window remaining 1", dec, err)
	}

	// Backend failure respects FailOpen vs FailClosed.
	backendErr := errors.New("redis down")
	failing := &stubStore{
		handler: func(context.Context, Check) (Decision, error) {
			return Decision{}, backendErr
		},
	}
	failLimiter, err := NewLimiterFromCatalog(failing, cat, WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatalf("NewLimiterFromCatalog(failing): %v", err)
	}

	openDec, err := failLimiter.Allow(context.Background(), DefaultPolicyName, "k1")
	if !errors.Is(err, backendErr) {
		t.Fatalf("FailOpen err = %v, want backendErr", err)
	}
	if !openDec.Allowed || openDec.Limit != 2 {
		t.Fatalf("FailOpen decision = %+v, want Allowed=true Limit=2", openDec)
	}

	closedDec, err := failLimiter.Allow(context.Background(), "strict", "k1")
	if !errors.Is(err, backendErr) {
		t.Fatalf("FailClosed err = %v, want backendErr", err)
	}
	if closedDec.Allowed || closedDec.RetryAfter != 30*time.Second {
		t.Fatalf("FailClosed decision = %+v, want Allowed=false RetryAfter=30s", closedDec)
	}
}

func TestLimiterConcurrentEventIDsUnique(t *testing.T) {
	fixed := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	stub := &stubStore{}
	limiter, err := NewLimiter(
		stub,
		[]Policy{{Name: DefaultPolicyName, Limit: 1000, Window: time.Minute, FailMode: FailOpen}},
		WithClock(func() time.Time { return fixed }),
	)
	if err != nil {
		t.Fatalf("NewLimiter: %v", err)
	}

	const goroutines = 8
	const perG = 25
	var wg sync.WaitGroup
	for range goroutines {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range perG {
				if _, err := limiter.Allow(context.Background(), DefaultPolicyName, "k"); err != nil {
					t.Errorf("Allow: %v", err)
				}
			}
		}()
	}
	wg.Wait()

	seen := make(map[string]struct{}, goroutines*perG)
	for _, ch := range stub.checks {
		if ch.EventID == "" {
			t.Fatalf("empty EventID")
		}
		if _, dup := seen[ch.EventID]; dup {
			t.Fatalf("duplicate EventID: %s", ch.EventID)
		}
		seen[ch.EventID] = struct{}{}
	}
	if len(seen) != goroutines*perG {
		t.Fatalf("unique EventIDs = %d, want %d", len(seen), goroutines*perG)
	}
}

func TestSwitchStoreFallbackAndRecovery(t *testing.T) {
	policy := Policy{Name: DefaultPolicyName, Limit: 2, Window: time.Minute, FailMode: FailClosed}

	// Nil dependency always uses bounded MemoryStore fallback.
	memOnly := NewSwitchStore(nil, nil, WithMemoryMaxEntries(10))
	dec, err := memOnly.Allow(context.Background(), Check{Policy: policy, Key: "k1"})
	if err != nil || !dec.Allowed || dec.Remaining != 1 {
		t.Fatalf("nil-dep switchStore Allow = (%+v, %v), want allowed remaining 1", dec, err)
	}

	// Supervised dependency: switches from primary to memory on unavailable error.
	sup := deps.New(
		deps.WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
		deps.WithTiming(deps.Timing{
			Interval:     10 * time.Millisecond,
			Timeout:      100 * time.Millisecond,
			BackoffBase:  10 * time.Millisecond,
			BackoffMax:   50 * time.Millisecond,
			RecoverAfter: 2,
		}),
	)
	var probeUp atomic.Bool
	probeUp.Store(true)
	errUnavailable := errors.New("connection refused")
	dep := sup.Add("redis", deps.Optional, func(context.Context) error {
		if probeUp.Load() {
			return nil
		}
		return errUnavailable
	}, func(err error) bool {
		return errors.Is(err, errUnavailable)
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	sup.Start(ctx)

	// Wait briefly for initial probe to mark dep up.
	deadline := time.Now().Add(2 * time.Second)
	for !dep.Up() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !dep.Up() {
		t.Fatalf("expected dependency to come up")
	}

	var primaryFail atomic.Bool
	var primaryCalls atomic.Int32
	primary := &stubStore{
		handler: func(ctx context.Context, ch Check) (Decision, error) {
			primaryCalls.Add(1)
			if primaryFail.Load() {
				return Decision{}, errUnavailable
			}
			return Decision{
				Bucket:    ch.Policy.Name,
				Key:       ch.Key,
				Allowed:   true,
				Limit:     ch.Policy.Limit,
				Remaining: 99,
				ResetAt:   ch.At.Add(ch.Policy.Window),
				CheckedAt: ch.At,
			}, nil
		},
	}

	sw := NewSwitchStore(dep, primary)

	// While up, routes to primary.
	dec, err = sw.Allow(context.Background(), Check{Policy: policy, Key: "k1"})
	if err != nil || dec.Remaining != 99 {
		t.Fatalf("primary up Allow = (%+v, %v), want primary remaining 99", dec, err)
	}

	// On unavailability error, reports dep down and retries transparently on fallback.
	probeUp.Store(false)
	primaryFail.Store(true)
	dec, err = sw.Allow(context.Background(), Check{Policy: policy, Key: "k1"})
	if err != nil || !dec.Allowed || dec.Remaining != 1 {
		t.Fatalf("fallback Allow = (%+v, %v), want fallback allowed remaining 1", dec, err)
	}
	if dep.Up() {
		t.Fatalf("expected dep to be marked down after unavailability error")
	}
}

func TestRedisStoreValidationAndHelpers(t *testing.T) {
	store := NewRedisStore(nil, WithRedisPrefix("  app:rl  "), WithRedisMaxTxRetries(4))
	if store.prefix != "app:rl" {
		t.Fatalf("prefix = %q, want %q", store.prefix, "app:rl")
	}
	if store.maxTxRetries != 4 {
		t.Fatalf("maxTxRetries = %d, want 4", store.maxTxRetries)
	}
	if got := store.key("contact", "ip:1.2.3.4"); got != "app:rl:contact:ip:1.2.3.4" {
		t.Fatalf("key() = %q, want %q", got, "app:rl:contact:ip:1.2.3.4")
	}

	policy := Policy{Name: DefaultPolicyName, Limit: 5, Window: time.Minute, FailMode: FailClosed}
	if _, err := store.Allow(context.Background(), Check{Policy: policy, Key: "k"}); err == nil {
		t.Fatalf("expected error for nil redis client")
	}

	now := time.Date(2026, 12, 8, 12, 0, 10, 0, time.UTC)
	if got := redisResetAt(now, time.Minute, nil); !got.Equal(now.Add(time.Minute)) {
		t.Fatalf("redisResetAt(empty) = %v, want %v", got, now.Add(time.Minute))
	}
	oldestAt := now.Add(-15 * time.Second)
	oldest := []redis.Z{{Score: float64(oldestAt.UnixMilli()), Member: "m1"}}
	if got := redisResetAt(now, time.Minute, oldest); !got.Equal(oldestAt.Add(time.Minute)) {
		t.Fatalf("redisResetAt(oldest) = %v, want %v", got, oldestAt.Add(time.Minute))
	}

	denied := redisDecision(policy, "k", now, false, 5, oldestAt.Add(time.Minute))
	if denied.Allowed || denied.Remaining != 0 || denied.RetryAfter != 45*time.Second {
		t.Fatalf("redisDecision(denied) = %+v", denied)
	}
	allowed := redisDecision(policy, "k", now, true, 2, oldestAt.Add(time.Minute))
	if !allowed.Allowed || allowed.Remaining != 3 || allowed.RetryAfter != 0 {
		t.Fatalf("redisDecision(allowed) = %+v", allowed)
	}
}
