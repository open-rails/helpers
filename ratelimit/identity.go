package ratelimit

import (
	"fmt"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/open-rails/helpers/hostkit"
)

// KeyFunc extracts a rate-limit key from a Gin request context.
// Returning an empty string tells the middleware to allow the request without
// charging a bucket.
type KeyFunc func(*gin.Context) string

// IdentityFunc is an alias for KeyFunc.
type IdentityFunc = KeyFunc

// UserIDExtractor extracts an authenticated user ID from a Gin request context.
// It returns ("", false) when the request is not authenticated.
type UserIDExtractor func(*gin.Context) (string, bool)

// IdentityStrategy defines how IdentityResolver derives a rate-limit key.
type IdentityStrategy string

const (
	// IdentityIP keys requests by client IP address.
	IdentityIP IdentityStrategy = "ip"
	// IdentityUser keys requests by authenticated user ID (skips unauthenticated requests).
	IdentityUser IdentityStrategy = "user"
	// IdentityComposite keys authenticated requests by user ID and anonymous requests by client IP.
	IdentityComposite IdentityStrategy = "composite"
)

// IdentityResolver extracts rate-limit keys from Gin requests.
type IdentityResolver struct {
	extractUserID UserIDExtractor
}

// NewIdentityResolver creates an IdentityResolver. Gin applies the engine's
// trusted proxy configuration when ClientIP is called. Pass an optional
// UserIDExtractor to identify authenticated users; a nil extractor treats all
// requests as anonymous.
func NewIdentityResolver(extractUserID UserIDExtractor) *IdentityResolver {
	return &IdentityResolver{extractUserID: extractUserID}
}

// ClientIP returns the canonical client IP from hostkit.TrustedProxy when
// attached to the request context, falling back to Gin's trusted-proxy-aware
// ClientIP.
func (r *IdentityResolver) ClientIP(c *gin.Context) string {
	return clientIPFromContext(c)
}

func clientIPFromContext(c *gin.Context) string {
	if c == nil || c.Request == nil {
		return ""
	}
	if ip, ok := hostkit.ClientIP(c.Request.Context()); ok {
		return ip.String()
	}
	return strings.TrimSpace(c.ClientIP())
}

// UserID extracts the authenticated user ID using the configured UserIDExtractor.
func (r *IdentityResolver) UserID(c *gin.Context) (string, bool) {
	if r == nil || r.extractUserID == nil || c == nil || c.Request == nil {
		return "", false
	}
	userID, ok := r.extractUserID(c)
	if !ok {
		return "", false
	}
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return "", false
	}
	return userID, true
}

// CompositeKey keys authenticated callers by user ID and anonymous callers by
// client IP. Client-controlled anonymous cookies are never used.
func (r *IdentityResolver) CompositeKey(c *gin.Context, prefix string) string {
	if userID, ok := r.UserID(c); ok {
		return fmt.Sprintf("%s:user:%s", strings.TrimSpace(prefix), userID)
	}
	return r.IPKey(c, prefix)
}

// UserKey returns a user-based key, or empty string if not authenticated.
func (r *IdentityResolver) UserKey(c *gin.Context, prefix string) string {
	if userID, ok := r.UserID(c); ok {
		return fmt.Sprintf("%s:user:%s", strings.TrimSpace(prefix), userID)
	}
	return ""
}

// IPKey returns an IP-based key, or empty string if c is nil.
func (r *IdentityResolver) IPKey(c *gin.Context, prefix string) string {
	if c == nil {
		return ""
	}
	return fmt.Sprintf("%s:ip:%s", strings.TrimSpace(prefix), r.ClientIP(c))
}

// KeyFunc builds a KeyFunc for bucket using strategy. It returns (nil, false)
// if r is nil or strategy is unrecognized.
func (r *IdentityResolver) KeyFunc(bucket string, strategy IdentityStrategy) (KeyFunc, bool) {
	if r == nil {
		return nil, false
	}
	switch strategy {
	case IdentityIP:
		return func(c *gin.Context) string { return r.IPKey(c, bucket) }, true
	case IdentityUser:
		return func(c *gin.Context) string { return r.UserKey(c, bucket) }, true
	case IdentityComposite:
		return func(c *gin.Context) string { return r.CompositeKey(c, bucket) }, true
	default:
		return nil, false
	}
}

// IPKeyFunc returns a KeyFunc that keys requests by prefix and client IP
// (preferring hostkit.ClientIP on context, else Gin's ClientIP).
func IPKeyFunc(prefix string) KeyFunc {
	cleanPrefix := strings.TrimSpace(prefix)
	return func(c *gin.Context) string {
		if c == nil {
			return ""
		}
		return fmt.Sprintf("%s:ip:%s", cleanPrefix, clientIPFromContext(c))
	}
}
