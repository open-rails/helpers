package ratelimit

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
)

// DefaultBackendTimeout bounds each store lookup performed by Middleware or
// CheckInHandler so a stalled backend cannot block request handling.
const DefaultBackendTimeout = 500 * time.Millisecond

// LimitedResponse is the default HTTP 429 JSON response body.
type LimitedResponse struct {
	Error   string `json:"error"`
	Message string `json:"message"`
}

type middlewareConfig struct {
	logger    *slog.Logger
	timeout   time.Duration
	onLimited func(*gin.Context, Decision)
}

// MiddlewareOption configures Middleware, MiddlewareWithResolver, and CheckInHandler.
type MiddlewareOption func(*middlewareConfig)

// WithLogger sets the structured logger used for rate-limit warnings and
// backend errors. When nil or omitted, slog.Default() is used.
func WithLogger(logger *slog.Logger) MiddlewareOption {
	return func(cfg *middlewareConfig) {
		if logger != nil {
			cfg.logger = logger
		}
	}
}

// WithBackendTimeout sets the per-check context timeout for store lookups.
// Passing a non-positive duration disables the per-check timeout and uses the
// request context directly.
func WithBackendTimeout(timeout time.Duration) MiddlewareOption {
	return func(cfg *middlewareConfig) {
		if timeout <= 0 {
			cfg.timeout = 0
			return
		}
		cfg.timeout = timeout
	}
}

// WithOnLimited customizes how a rate-limited request is aborted.
// Retry-After and X-RateLimit-* headers are already written before fn is called.
func WithOnLimited(fn func(*gin.Context, Decision)) MiddlewareOption {
	return func(cfg *middlewareConfig) {
		if fn != nil {
			cfg.onLimited = fn
		}
	}
}

func resolveMiddlewareConfig(opts []MiddlewareOption) middlewareConfig {
	cfg := middlewareConfig{
		logger:    slog.Default(),
		timeout:   DefaultBackendTimeout,
		onLimited: AbortRateLimited,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if cfg.logger == nil {
		cfg.logger = slog.Default()
	}
	if cfg.onLimited == nil {
		cfg.onLimited = AbortRateLimited
	}
	return cfg
}

// Middleware creates a Gin middleware that enforces rate limits for bucket
// using keyFn, writes X-RateLimit-* headers, and aborts with HTTP 429 on denial.
func Middleware(limiter *Limiter, bucket string, keyFn KeyFunc, opts ...MiddlewareOption) gin.HandlerFunc {
	cfg := resolveMiddlewareConfig(opts)
	if limiter == nil {
		return func(c *gin.Context) { c.Next() }
	}
	if keyFn == nil {
		cfg.logger.Warn("rate limit middleware created without key extractor", "bucket", bucket)
		return func(c *gin.Context) { c.Next() }
	}

	return func(c *gin.Context) {
		key := keyFn(c)
		if key == "" {
			c.Next()
			return
		}
		if !checkRequest(c, limiter, bucket, key, cfg) {
			return
		}
		c.Next()
	}
}

// MiddlewareWithResolver creates a Gin middleware using an IdentityResolver and
// IdentityStrategy.
func MiddlewareWithResolver(limiter *Limiter, bucket string, resolver *IdentityResolver, strategy IdentityStrategy, opts ...MiddlewareOption) gin.HandlerFunc {
	cfg := resolveMiddlewareConfig(opts)
	if limiter == nil || resolver == nil {
		return func(c *gin.Context) { c.Next() }
	}
	keyFn, ok := resolver.KeyFunc(bucket, strategy)
	if !ok {
		cfg.logger.Error("unknown rate limit identity strategy", "bucket", bucket, "strategy", string(strategy))
		return func(c *gin.Context) { c.Next() }
	}
	return Middleware(limiter, bucket, keyFn, opts...)
}

// CheckInHandler performs a rate-limit check inside a Gin handler for
// dynamically constructed keys. It writes X-RateLimit-* headers, aborts with
// HTTP 429 (and returns false) when denied, and returns true when allowed.
func CheckInHandler(c *gin.Context, limiter *Limiter, bucket, key string, opts ...MiddlewareOption) bool {
	if c == nil || limiter == nil || key == "" {
		return true
	}
	return checkRequest(c, limiter, bucket, key, resolveMiddlewareConfig(opts))
}

func checkRequest(c *gin.Context, limiter *Limiter, bucket, key string, cfg middlewareConfig) bool {
	ctx := context.Background()
	path := ""
	method := ""
	if c.Request != nil {
		ctx = c.Request.Context()
		method = c.Request.Method
		if c.Request.URL != nil {
			path = c.Request.URL.Path
		}
	}

	decision, err := allowWithTimeout(ctx, cfg.timeout, limiter, bucket, key)
	SetHeaders(c, decision)

	if err != nil {
		cfg.logger.Warn("rate limit backend error",
			"bucket", bucket,
			"key", key,
			"path", path,
			"method", method,
			"error", err,
		)
		if !decision.Allowed {
			c.Header("Retry-After", FormatRetryAfter(decision))
			cfg.onLimited(c, decision)
			return false
		}
		return true
	}

	if !decision.Allowed {
		cfg.logger.Warn("rate limit exceeded",
			"bucket", bucket,
			"key", key,
			"path", path,
			"method", method,
			"user_agent", c.GetHeader("User-Agent"),
			"limit", decision.Limit,
			"retry_after", decision.RetryAfter.String(),
		)
		c.Header("Retry-After", FormatRetryAfter(decision))
		cfg.onLimited(c, decision)
		return false
	}

	return true
}

func allowWithTimeout(ctx context.Context, timeout time.Duration, limiter *Limiter, bucket, key string) (Decision, error) {
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	return limiter.Allow(ctx, bucket, key)
}

// FormatRetryAfter formats a retry-after duration as whole seconds, rounded up.
func FormatRetryAfter(decision Decision) string {
	if decision.RetryAfter <= 0 {
		return "0"
	}
	seconds := int(decision.RetryAfter.Seconds())
	if decision.RetryAfter.Nanoseconds()%1e9 > 0 {
		seconds++
	}
	return fmt.Sprintf("%d", seconds)
}

// WriteHeaders writes standard X-RateLimit-* headers to an http.Header map
// whenever decision.Limit > 0.
func WriteHeaders(h http.Header, decision Decision) {
	if h == nil || decision.Limit <= 0 {
		return
	}
	h.Set("X-RateLimit-Limit", strconv.Itoa(decision.Limit))
	h.Set("X-RateLimit-Remaining", strconv.Itoa(decision.Remaining))
	h.Set("X-RateLimit-Reset", strconv.FormatInt(decision.ResetAt.Unix(), 10))
}

// SetHeaders writes standard X-RateLimit-* headers on a Gin response context
// whenever decision.Limit > 0.
func SetHeaders(c *gin.Context, decision Decision) {
	if c == nil || decision.Limit <= 0 {
		return
	}
	c.Header("X-RateLimit-Limit", strconv.Itoa(decision.Limit))
	c.Header("X-RateLimit-Remaining", strconv.Itoa(decision.Remaining))
	c.Header("X-RateLimit-Reset", strconv.FormatInt(decision.ResetAt.Unix(), 10))
}

// AbortRateLimited writes the Retry-After header and aborts with HTTP 429 and
// a default LimitedResponse JSON body.
func AbortRateLimited(c *gin.Context, decision Decision) {
	if c == nil {
		return
	}
	c.Header("Retry-After", FormatRetryAfter(decision))
	c.AbortWithStatusJSON(http.StatusTooManyRequests, LimitedResponse{
		Error:   "rate_limit_exceeded",
		Message: "Rate limit exceeded. Please try again later.",
	})
}
