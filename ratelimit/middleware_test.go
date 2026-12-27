package ratelimit

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/open-rails/helpers/hostkit"
)

func init() {
	gin.SetMode(gin.TestMode)
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestIdentityResolverKeyExtraction(t *testing.T) {
	resolver := NewIdentityResolver(func(c *gin.Context) (string, bool) {
		uid := c.GetHeader("X-Test-User")
		return uid, uid != ""
	})

	// Anonymous request.
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	req := httptest.NewRequest(http.MethodGet, "/search", nil)
	req.RemoteAddr = "203.0.113.7:54321"
	c.Request = req

	if got := resolver.ClientIP(c); got != "203.0.113.7" {
		t.Fatalf("ClientIP = %q, want 203.0.113.7", got)
	}
	if _, ok := resolver.UserID(c); ok {
		t.Fatalf("UserID(anon) = true, want false")
	}
	if got := resolver.IPKey(c, "search"); got != "search:ip:203.0.113.7" {
		t.Fatalf("IPKey = %q", got)
	}
	if got := resolver.UserKey(c, "search"); got != "" {
		t.Fatalf("UserKey(anon) = %q, want empty", got)
	}
	if got := resolver.CompositeKey(c, "search"); got != "search:ip:203.0.113.7" {
		t.Fatalf("CompositeKey(anon) = %q", got)
	}
	if got := IPKeyFunc("search")(c); got != "search:ip:203.0.113.7" {
		t.Fatalf("IPKeyFunc = %q", got)
	}

	// Authenticated request (with whitespace trimmed).
	req.Header.Set("X-Test-User", "  user-42  ")
	if got, ok := resolver.UserID(c); !ok || got != "user-42" {
		t.Fatalf("UserID(auth) = (%q, %v), want (user-42, true)", got, ok)
	}
	if got := resolver.UserKey(c, "write"); got != "write:user:user-42" {
		t.Fatalf("UserKey(auth) = %q", got)
	}
	if got := resolver.CompositeKey(c, "write"); got != "write:user:user-42" {
		t.Fatalf("CompositeKey(auth) = %q", got)
	}

	// KeyFunc for strategies.
	for _, tc := range []struct {
		strategy IdentityStrategy
		want     string
		wantOK   bool
	}{
		{IdentityIP, "b:ip:203.0.113.7", true},
		{IdentityUser, "b:user:user-42", true},
		{IdentityComposite, "b:user:user-42", true},
		{IdentityStrategy("bogus"), "", false},
	} {
		fn, ok := resolver.KeyFunc("b", tc.strategy)
		if ok != tc.wantOK {
			t.Fatalf("KeyFunc(%q) ok = %v, want %v", tc.strategy, ok, tc.wantOK)
		}
		if ok && fn(c) != tc.want {
			t.Fatalf("KeyFunc(%q)(c) = %q, want %q", tc.strategy, fn(c), tc.want)
		}
	}

	// Nil safety.
	var nilResolver *IdentityResolver
	if _, ok := nilResolver.UserID(c); ok {
		t.Fatalf("nilResolver.UserID = true, want false")
	}
	if _, ok := nilResolver.KeyFunc("b", IdentityIP); ok {
		t.Fatalf("nilResolver.KeyFunc = true, want false")
	}
	if got := resolver.IPKey(nil, "b"); got != "" {
		t.Fatalf("IPKey(nil) = %q, want empty", got)
	}
}

func TestIdentityResolverPrefersHostkitClientIPWithoutMutatingRemoteAddr(t *testing.T) {
	tp, err := hostkit.ParseTrustedProxies(
		[]string{"10.0.0.0/8"},
		hostkit.WithCloudflareProxies([]string{"173.245.48.0/20"}),
	)
	if err != nil {
		t.Fatalf("ParseTrustedProxies: %v", err)
	}

	resolver := NewIdentityResolver(nil)
	r := gin.New()
	if err := r.SetTrustedProxies([]string{}); err != nil {
		t.Fatalf("SetTrustedProxies: %v", err)
	}
	r.Use(tp.GinMiddleware())

	var gotResolverIP, gotKeyFunc, gotRemoteAddr string
	r.GET("/probe", func(c *gin.Context) {
		gotResolverIP = resolver.ClientIP(c)
		gotKeyFunc = IPKeyFunc("probe")(c)
		gotRemoteAddr = c.Request.RemoteAddr
		c.Status(http.StatusOK)
	})

	req := httptest.NewRequest(http.MethodGet, "/probe", nil)
	req.RemoteAddr = "10.0.0.5:443"
	req.Header.Set("X-Forwarded-For", "8.8.8.8, 173.245.48.10")
	req.Header.Set("CF-Connecting-IP", "198.51.100.77")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	if gotResolverIP != "198.51.100.77" {
		t.Fatalf("resolver.ClientIP = %q, want 198.51.100.77", gotResolverIP)
	}
	if gotKeyFunc != "probe:ip:198.51.100.77" {
		t.Fatalf("IPKeyFunc = %q, want probe:ip:198.51.100.77", gotKeyFunc)
	}
	if gotRemoteAddr != "10.0.0.5:443" {
		t.Fatalf("RemoteAddr = %q, want preserved socket peer 10.0.0.5:443", gotRemoteAddr)
	}
}

func TestMiddlewareEnforcesLimitsAndSetsHeaders(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	limiter, err := NewLimiter(
		NewMemoryStore(),
		[]Policy{
			{Name: DefaultPolicyName, Limit: 100, Window: time.Minute, FailMode: FailOpen},
			{Name: "contact", Limit: 2, Window: 30 * time.Second, FailMode: FailClosed},
		},
		WithClock(func() time.Time { return now }),
	)
	if err != nil {
		t.Fatalf("NewLimiter: %v", err)
	}

	resolver := NewIdentityResolver(nil)
	r := gin.New()
	r.POST("/contact",
		MiddlewareWithResolver(limiter, "contact", resolver, IdentityIP, WithLogger(discardLogger())),
		func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"ok": true}) },
	)

	// 1st and 2nd requests succeed with decrementing remaining headers.
	for i := range 2 {
		req := httptest.NewRequest(http.MethodPost, "/contact", nil)
		req.RemoteAddr = "198.51.100.9:1234"
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("req %d status = %d, want 200", i+1, w.Code)
		}
		if got := w.Header().Get("X-RateLimit-Limit"); got != "2" {
			t.Fatalf("req %d X-RateLimit-Limit = %q, want 2", i+1, got)
		}
		wantRem := "1"
		if i == 1 {
			wantRem = "0"
		}
		if got := w.Header().Get("X-RateLimit-Remaining"); got != wantRem {
			t.Fatalf("req %d X-RateLimit-Remaining = %q, want %s", i+1, got, wantRem)
		}
		if got := w.Header().Get("X-RateLimit-Reset"); got == "" {
			t.Fatalf("req %d missing X-RateLimit-Reset header", i+1)
		}
		if got := w.Header().Get("Retry-After"); got != "" {
			t.Fatalf("req %d unexpected Retry-After = %q", i+1, got)
		}
	}

	// 3rd request is denied with 429, Retry-After, and default LimitedResponse body.
	req := httptest.NewRequest(http.MethodPost, "/contact", nil)
	req.RemoteAddr = "198.51.100.9:1234"
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("3rd req status = %d, want 429", w.Code)
	}
	if got := w.Header().Get("X-RateLimit-Limit"); got != "2" {
		t.Fatalf("3rd req X-RateLimit-Limit = %q, want 2", got)
	}
	if got := w.Header().Get("X-RateLimit-Remaining"); got != "0" {
		t.Fatalf("3rd req X-RateLimit-Remaining = %q, want 0", got)
	}
	if got := w.Header().Get("Retry-After"); got != "30" {
		t.Fatalf("3rd req Retry-After = %q, want 30", got)
	}
	var body LimitedResponse
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode 429 body: %v", err)
	}
	if body.Error != "rate_limit_exceeded" || body.Message == "" {
		t.Fatalf("unexpected 429 body: %+v", body)
	}
}

func TestMiddlewareCustomOnLimitedAndBackendFailure(t *testing.T) {
	backendErr := errors.New("store unreachable")
	failing := &stubStore{
		handler: func(context.Context, Check) (Decision, error) {
			return Decision{}, backendErr
		},
	}
	limiter, err := NewLimiter(failing, []Policy{
		{Name: DefaultPolicyName, Limit: 10, Window: time.Minute, FailMode: FailOpen},
		{Name: "closed", Limit: 5, Window: 15 * time.Second, FailMode: FailClosed},
	})
	if err != nil {
		t.Fatalf("NewLimiter: %v", err)
	}

	r := gin.New()
	r.GET("/open",
		Middleware(limiter, DefaultPolicyName, IPKeyFunc("open"), WithLogger(discardLogger())),
		func(c *gin.Context) { c.Status(http.StatusOK) },
	)
	r.GET("/closed",
		Middleware(limiter, "closed", IPKeyFunc("closed"),
			WithLogger(discardLogger()),
			WithOnLimited(func(c *gin.Context, _ Decision) {
				c.AbortWithStatusJSON(http.StatusTooManyRequests, gin.H{"code": "custom_limited"})
			}),
		),
		func(c *gin.Context) { c.Status(http.StatusOK) },
	)

	// FailOpen lets the request through on backend error.
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/open", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("/open status = %d, want 200", w.Code)
	}

	// FailClosed aborts via custom OnLimited and still sets Retry-After.
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/closed", nil))
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("/closed status = %d, want 429", w.Code)
	}
	if got := w.Header().Get("Retry-After"); got != "15" {
		t.Fatalf("/closed Retry-After = %q, want 15", got)
	}
	var body map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode custom 429 body: %v", err)
	}
	if body["code"] != "custom_limited" {
		t.Fatalf("custom body = %+v, want code=custom_limited", body)
	}
}

func TestMiddlewareBackendTimeout(t *testing.T) {
	slow := &stubStore{
		handler: func(ctx context.Context, _ Check) (Decision, error) {
			<-ctx.Done()
			return Decision{}, ctx.Err()
		},
	}
	limiter, err := NewLimiter(slow, []Policy{
		{Name: DefaultPolicyName, Limit: 5, Window: time.Minute, FailMode: FailClosed},
	})
	if err != nil {
		t.Fatalf("NewLimiter: %v", err)
	}

	r := gin.New()
	r.GET("/slow",
		Middleware(limiter, DefaultPolicyName, IPKeyFunc("slow"),
			WithLogger(discardLogger()),
			WithBackendTimeout(20*time.Millisecond),
		),
		func(c *gin.Context) { c.Status(http.StatusOK) },
	)

	start := time.Now()
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/slow", nil))
	elapsed := time.Since(start)

	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("/slow status = %d, want 429 on timeout (FailClosed)", w.Code)
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("/slow took %v, expected prompt timeout near 20ms", elapsed)
	}
}

func TestCheckInHandlerAndPassthroughGuards(t *testing.T) {
	limiter, err := NewLimiter(NewMemoryStore(), []Policy{
		{Name: DefaultPolicyName, Limit: 1, Window: time.Minute, FailMode: FailClosed},
	})
	if err != nil {
		t.Fatalf("NewLimiter: %v", err)
	}

	r := gin.New()
	r.POST("/action", func(c *gin.Context) {
		if !CheckInHandler(c, limiter, DefaultPolicyName, "action:1", WithLogger(discardLogger())) {
			return
		}
		c.Status(http.StatusNoContent)
	})
	r.GET("/nil-limiter", Middleware(nil, DefaultPolicyName, IPKeyFunc("x")), func(c *gin.Context) {
		c.Status(http.StatusOK)
	})
	r.GET("/nil-keyfn", Middleware(limiter, DefaultPolicyName, nil, WithLogger(discardLogger())), func(c *gin.Context) {
		c.Status(http.StatusOK)
	})
	r.GET("/empty-key", Middleware(limiter, DefaultPolicyName, func(*gin.Context) string { return "" }), func(c *gin.Context) {
		c.Status(http.StatusOK)
	})
	r.GET("/bad-strategy", MiddlewareWithResolver(limiter, DefaultPolicyName, NewIdentityResolver(nil), IdentityStrategy("nope"), WithLogger(discardLogger())), func(c *gin.Context) {
		c.Status(http.StatusOK)
	})

	// 1st CheckInHandler succeeds, 2nd aborts with 429.
	w1 := httptest.NewRecorder()
	r.ServeHTTP(w1, httptest.NewRequest(http.MethodPost, "/action", nil))
	if w1.Code != http.StatusNoContent {
		t.Fatalf("1st /action status = %d, want 204", w1.Code)
	}
	w2 := httptest.NewRecorder()
	r.ServeHTTP(w2, httptest.NewRequest(http.MethodPost, "/action", nil))
	if w2.Code != http.StatusTooManyRequests {
		t.Fatalf("2nd /action status = %d, want 429", w2.Code)
	}

	// Passthrough guards never block.
	for _, path := range []string{"/nil-limiter", "/nil-keyfn", "/empty-key", "/bad-strategy"} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("%s status = %d, want 200", path, w.Code)
		}
	}
}

func TestFormatRetryAfterAndWriteHeaders(t *testing.T) {
	cases := []struct {
		d    time.Duration
		want string
	}{
		{-time.Second, "0"},
		{0, "0"},
		{time.Nanosecond, "1"},
		{time.Second, "1"},
		{1500 * time.Millisecond, "2"},
		{60 * time.Second, "60"},
	}
	for _, tc := range cases {
		if got := FormatRetryAfter(Decision{RetryAfter: tc.d}); got != tc.want {
			t.Fatalf("FormatRetryAfter(%v) = %q, want %q", tc.d, got, tc.want)
		}
	}

	h := make(http.Header)
	WriteHeaders(h, Decision{Limit: 0})
	if len(h) != 0 {
		t.Fatalf("WriteHeaders(limit=0) wrote headers: %v", h)
	}

	reset := time.Unix(1765195200, 0).UTC()
	WriteHeaders(h, Decision{Limit: 10, Remaining: 7, ResetAt: reset})
	if h.Get("X-RateLimit-Limit") != "10" || h.Get("X-RateLimit-Remaining") != "7" || h.Get("X-RateLimit-Reset") != "1765195200" {
		t.Fatalf("WriteHeaders unexpected headers: %v", h)
	}
}
