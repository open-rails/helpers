package ratelimit

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestMemoryStoreSlidingWindow(t *testing.T) {
	store := NewMemoryStore()
	policy := Policy{Name: "api", Limit: 3, Window: 10 * time.Second, FailMode: FailClosed}
	t0 := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

	for i := range 3 {
		dec, err := store.Allow(context.Background(), Check{
			Policy: policy,
			Key:    "user:1",
			At:     t0.Add(time.Duration(i) * time.Second),
		})
		if err != nil {
			t.Fatalf("Allow(%d) error = %v", i, err)
		}
		if !dec.Allowed {
			t.Fatalf("Allow(%d) denied, want allowed", i)
		}
		wantRem := 2 - i
		if dec.Remaining != wantRem {
			t.Fatalf("Allow(%d) remaining = %d, want %d", i, dec.Remaining, wantRem)
		}
		if dec.Limit != 3 || dec.Bucket != "api" || dec.Key != "user:1" {
			t.Fatalf("unexpected decision metadata: %+v", dec)
		}
		if !dec.ResetAt.Equal(t0.Add(10 * time.Second)) {
			t.Fatalf("ResetAt = %v, want %v", dec.ResetAt, t0.Add(10*time.Second))
		}
	}

	// 4th attempt within window is denied.
	dec, err := store.Allow(context.Background(), Check{
		Policy: policy,
		Key:    "user:1",
		At:     t0.Add(4 * time.Second),
	})
	if err != nil {
		t.Fatalf("Allow(4th) error = %v", err)
	}
	if dec.Allowed {
		t.Fatalf("Allow(4th) allowed, want denied")
	}
	if dec.Remaining != 0 {
		t.Fatalf("Allow(4th) remaining = %d, want 0", dec.Remaining)
	}
	if dec.RetryAfter != 6*time.Second {
		t.Fatalf("Allow(4th) RetryAfter = %v, want 6s", dec.RetryAfter)
	}

	// Same key in a different bucket is tracked independently.
	otherDec, err := store.Allow(context.Background(), Check{
		Policy: Policy{Name: "other", Limit: 1, Window: 10 * time.Second, FailMode: FailClosed},
		Key:    "user:1",
		At:     t0.Add(4 * time.Second),
	})
	if err != nil || !otherDec.Allowed {
		t.Fatalf("other bucket Allow = (%+v, %v), want allowed", otherDec, err)
	}

	// Once the oldest event (at t0) ages out at t0+10s, one slot opens.
	dec, err = store.Allow(context.Background(), Check{
		Policy: policy,
		Key:    "user:1",
		At:     t0.Add(10 * time.Second),
	})
	if err != nil {
		t.Fatalf("Allow(after expiry) error = %v", err)
	}
	if !dec.Allowed {
		t.Fatalf("Allow(after expiry) denied, want allowed")
	}
	if dec.Remaining != 0 {
		t.Fatalf("Allow(after expiry) remaining = %d, want 0", dec.Remaining)
	}
}

func TestMemoryStoreBoundsCardinalityAndSweepsExpired(t *testing.T) {
	store := NewMemoryStore(
		WithMemoryMaxEntries(10),
		WithMemorySweepInterval(time.Minute),
	)

	policy := Policy{Name: "default", Limit: 5, Window: 30 * time.Second, FailMode: FailOpen}
	t0 := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

	for i := range 25 {
		_, err := store.Allow(context.Background(), Check{
			Policy: policy,
			Key:    fmt.Sprintf("ip:%d", i),
			At:     t0.Add(time.Duration(i) * time.Millisecond),
		})
		if err != nil {
			t.Fatalf("Allow(%d): %v", i, err)
		}
		if store.Len() > 10 {
			t.Fatalf("store.Len() = %d exceeded maxEntries 10", store.Len())
		}
	}

	// The oldest keys (0..14) must have been evicted deterministically, leaving 15..24.
	if store.Len() != 10 {
		t.Fatalf("store.Len() = %d, want 10", store.Len())
	}
	for i := 15; i < 25; i++ {
		dec, err := store.Allow(context.Background(), Check{
			Policy: policy,
			Key:    fmt.Sprintf("ip:%d", i),
			At:     t0.Add(100 * time.Millisecond),
		})
		if err != nil {
			t.Fatalf("Allow(surviving %d): %v", i, err)
		}
		if dec.Remaining != 3 {
			t.Fatalf("surviving key ip:%d remaining = %d, want 3 (should have kept 1 prior event)", i, dec.Remaining)
		}
	}

	// Advancing past sweepInterval and Window must clear all stale keys.
	_, err := store.Allow(context.Background(), Check{
		Policy: policy,
		Key:    "fresh",
		At:     t0.Add(2 * time.Minute),
	})
	if err != nil {
		t.Fatalf("Allow(fresh): %v", err)
	}
	if store.Len() != 1 {
		t.Fatalf("store.Len() after sweep = %d, want 1", store.Len())
	}
}

func TestMemoryStoreFloodSheddingBoundsCardinality(t *testing.T) {
	const maxCap = 5000
	store := NewMemoryStore(
		WithMemoryMaxEntries(maxCap),
		WithMemorySweepInterval(time.Hour),
	)
	policy := Policy{Name: "default", Limit: 10, Window: time.Minute, FailMode: FailOpen}
	t0 := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

	for i := range maxCap + 200 {
		_, err := store.Allow(context.Background(), Check{
			Policy: policy,
			Key:    fmt.Sprintf("flood:%d", i),
			At:     t0.Add(time.Duration(i) * time.Microsecond),
		})
		if err != nil {
			t.Fatalf("Allow(%d): %v", i, err)
		}
		if store.Len() > maxCap {
			t.Fatalf("store.Len() = %d exceeded maxEntries %d at iteration %d", store.Len(), maxCap, i)
		}
	}
	// After hitting 5000 and shedding 10% (500), 200 more keys leaves 4700.
	if got := store.Len(); got != maxCap-maxCap/10+200 {
		t.Fatalf("store.Len() after flood shed = %d, want %d", got, maxCap-maxCap/10+200)
	}
}

func TestMemoryStoreEvictionReclaimsExpiredBeforeLive(t *testing.T) {
	store := NewMemoryStore(
		WithMemoryMaxEntries(3),
		WithMemorySweepInterval(time.Hour),
	)
	shortPolicy := Policy{Name: "short", Limit: 5, Window: 5 * time.Second, FailMode: FailOpen}
	longPolicy := Policy{Name: "long", Limit: 5, Window: time.Minute, FailMode: FailOpen}
	t0 := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

	// Fill cap: 1 short-lived key + 2 long-lived keys.
	for _, tc := range []struct {
		p Policy
		k string
	}{
		{shortPolicy, "ephemeral"},
		{longPolicy, "live-1"},
		{longPolicy, "live-2"},
	} {
		if _, err := store.Allow(context.Background(), Check{Policy: tc.p, Key: tc.k, At: t0}); err != nil {
			t.Fatalf("seed Allow(%s): %v", tc.k, err)
		}
	}

	// After shortPolicy expires (before sweepInterval), inserting a new key
	// triggers evictLocked, which sweeps the expired key without touching live keys.
	if _, err := store.Allow(context.Background(), Check{
		Policy: longPolicy,
		Key:    "live-3",
		At:     t0.Add(10 * time.Second),
	}); err != nil {
		t.Fatalf("Allow(live-3): %v", err)
	}
	if store.Len() != 3 {
		t.Fatalf("store.Len() = %d, want 3", store.Len())
	}

	// Both original live keys must still hold their prior count.
	for _, k := range []string{"live-1", "live-2"} {
		dec, err := store.Allow(context.Background(), Check{
			Policy: longPolicy,
			Key:    k,
			At:     t0.Add(11 * time.Second),
		})
		if err != nil {
			t.Fatalf("Allow(%s): %v", k, err)
		}
		if dec.Remaining != 3 {
			t.Fatalf("live key %s remaining = %d, want 3", k, dec.Remaining)
		}
	}
}

func TestMemoryStoreValidationAndZeroValue(t *testing.T) {
	var zero MemoryStore
	policy := Policy{Name: "default", Limit: 2, Window: time.Second, FailMode: FailClosed}

	dec, err := zero.Allow(context.Background(), Check{Policy: policy, Key: "k1"})
	if err != nil || !dec.Allowed {
		t.Fatalf("zero MemoryStore.Allow = (%+v, %v), want allowed", dec, err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := zero.Allow(ctx, Check{Policy: policy, Key: "k1"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled ctx err = %v, want context.Canceled", err)
	}

	if _, err := zero.Allow(context.Background(), Check{Policy: policy, Key: "   "}); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("empty key err = %v, want ErrInvalidKey", err)
	}

	if _, err := zero.Allow(context.Background(), Check{Policy: Policy{}, Key: "k1"}); !errors.Is(err, ErrInvalidPolicy) {
		t.Fatalf("invalid policy err = %v, want ErrInvalidPolicy", err)
	}

	var nilStore *MemoryStore
	if nilStore.Len() != 0 {
		t.Fatalf("nilStore.Len() = %d, want 0", nilStore.Len())
	}
}

func TestMemoryStoreConcurrentAccess(t *testing.T) {
	store := NewMemoryStore(
		WithMemoryMaxEntries(64),
		WithMemorySweepInterval(10*time.Millisecond),
	)
	sharedPolicy := Policy{Name: "shared", Limit: 50, Window: time.Minute, FailMode: FailClosed}
	hotPolicy := Policy{Name: "hot", Limit: 5, Window: time.Second, FailMode: FailOpen}
	base := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

	var wg sync.WaitGroup
	var allowedShared atomic.Int64

	// 10 goroutines hammering one shared key (100 total attempts, limit 50).
	for g := range 10 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 10 {
				dec, err := store.Allow(context.Background(), Check{
					Policy: sharedPolicy,
					Key:    "contended",
					At:     base.Add(time.Duration(id*10+i) * time.Millisecond),
				})
				if err != nil {
					t.Errorf("shared Allow error: %v", err)
					return
				}
				if dec.Allowed {
					allowedShared.Add(1)
				}
			}
		}(g)
	}

	// 8 goroutines churning distinct keys to exercise concurrent eviction & sweeps.
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 50 {
				_, err := store.Allow(context.Background(), Check{
					Policy: hotPolicy,
					Key:    fmt.Sprintf("g%d:k%d", id, i),
					At:     base.Add(time.Duration(i*5) * time.Millisecond),
				})
				if err != nil {
					t.Errorf("churn Allow error: %v", err)
					return
				}
				if store.Len() > 64 {
					t.Errorf("store.Len() = %d exceeded maxEntries 64", store.Len())
					return
				}
			}
		}(g)
	}

	wg.Wait()

	if got := allowedShared.Load(); got != 50 {
		t.Fatalf("shared key allowed = %d, want 50", got)
	}
	if store.Len() > 64 {
		t.Fatalf("final store.Len() = %d exceeded maxEntries 64", store.Len())
	}
}
