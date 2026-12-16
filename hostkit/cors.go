package hostkit

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/gin-gonic/gin"
)

// CORSOriginValidator compiles an O(1) lowercase origin lookup set once at
// startup and returns an origin validator callback compatible with CORS
// middlewares (e.g. gin-contrib/cors AllowOriginFunc).
//
// When allowDevLocalhost is true, loopback origins (http/https localhost,
// 127.0.0.1, [::1], with or without an explicit numeric port) are allowed in
// addition to the configured origins. When origins is empty and
// allowDevLocalhost is false, the returned validator rejects all origins with
// zero work.
func CORSOriginValidator(origins []string, allowDevLocalhost bool) func(origin string) bool {
	allowed := make(map[string]struct{}, len(origins))
	for _, raw := range origins {
		norm := normalizeCORSOrigin(raw)
		if norm != "" {
			allowed[norm] = struct{}{}
		}
	}

	if len(allowed) == 0 && !allowDevLocalhost {
		return func(string) bool { return false }
	}

	return func(origin string) bool {
		if origin == "" {
			return false
		}
		if allowDevLocalhost && isLoopbackOrigin(origin) {
			return true
		}
		if len(allowed) == 0 {
			return false
		}
		if isLowerASCII(origin) {
			_, ok := allowed[origin]
			return ok
		}
		_, ok := allowed[strings.ToLower(origin)]
		return ok
	}
}

func normalizeCORSOrigin(raw string) string {
	s := strings.TrimRight(strings.TrimSpace(raw), "/")
	if s == "" {
		return ""
	}
	return strings.ToLower(s)
}

func isLoopbackOrigin(origin string) bool {
	rest := ""
	switch {
	case hasASCIIPrefixFold(origin, "http://"):
		rest = origin[len("http://"):]
	case hasASCIIPrefixFold(origin, "https://"):
		rest = origin[len("https://"):]
	default:
		return false
	}

	switch {
	case hasASCIIPrefixFold(rest, "localhost"):
		tail := rest[len("localhost"):]
		return tail == "" || isValidPortSuffix(tail)
	case strings.HasPrefix(rest, "127.0.0.1"):
		tail := rest[len("127.0.0.1"):]
		return tail == "" || isValidPortSuffix(tail)
	case strings.HasPrefix(rest, "[::1]"):
		tail := rest[len("[::1]"):]
		return tail == "" || isValidPortSuffix(tail)
	default:
		return false
	}
}

func isValidPortSuffix(tail string) bool {
	if len(tail) < 2 || tail[0] != ':' || len(tail) > 6 {
		return false
	}
	for i := 1; i < len(tail); i++ {
		if tail[i] < '0' || tail[i] > '9' {
			return false
		}
	}
	return true
}

func hasASCIIPrefixFold(s, lowerPrefix string) bool {
	if len(s) < len(lowerPrefix) {
		return false
	}
	for i := 0; i < len(lowerPrefix); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != lowerPrefix[i] {
			return false
		}
	}
	return true
}

func isLowerASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 'A' && s[i] <= 'Z' {
			return false
		}
	}
	return true
}

// MirrorHostRedirect redirects requests arriving on mirror or retired hostnames
// to a canonical base URL using an O(1) startup-compiled lowercase host set.
//
// A nil *MirrorHostRedirect is safe to use: Active returns false, Matches
// returns false, Middleware returns an identity pass-through, and GinMiddleware
// returns a no-op handler.
type MirrorHostRedirect struct {
	hosts         map[string]struct{}
	canonicalBase string
}

// NewMirrorHostRedirect compiles an O(1) lowercase set of mirror hosts targeting
// canonicalBase. The canonical host itself is automatically excluded to prevent
// redirect loops.
//
// Returns nil when canonicalBase is empty/invalid or no valid mirror hosts
// remain after normalization, allowing callers to skip registering middleware
// entirely or rely on the nil-safe no-op Middleware/GinMiddleware methods.
func NewMirrorHostRedirect(hosts []string, canonicalBase string) *MirrorHostRedirect {
	base := strings.TrimRight(strings.TrimSpace(canonicalBase), "/")
	if base == "" {
		return nil
	}
	u, err := url.Parse(base)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil
	}
	canonicalHost := strings.ToLower(hostWithoutPort(u.Host))

	set := make(map[string]struct{}, len(hosts))
	for _, raw := range hosts {
		h := strings.ToLower(hostWithoutPort(strings.TrimSpace(raw)))
		if h == "" || h == canonicalHost {
			continue
		}
		set[h] = struct{}{}
	}
	if len(set) == 0 {
		return nil
	}
	return &MirrorHostRedirect{
		hosts:         set,
		canonicalBase: base,
	}
}

// MirrorHostRedirectMiddleware returns a net/http middleware that redirects
// requests for hosts to canonicalBase, or returns a zero-overhead identity
// pass-through when unconfigured.
func MirrorHostRedirectMiddleware(hosts []string, canonicalBase string) func(http.Handler) http.Handler {
	return NewMirrorHostRedirect(hosts, canonicalBase).Middleware()
}

// Active reports whether any mirror hosts are configured.
func (m *MirrorHostRedirect) Active() bool {
	return m != nil && len(m.hosts) > 0 && m.canonicalBase != ""
}

// CanonicalBase returns the normalized canonical base URL (without trailing slash).
func (m *MirrorHostRedirect) CanonicalBase() string {
	if m == nil {
		return ""
	}
	return m.canonicalBase
}

// Matches reports whether host (with optional :port) is a configured mirror
// host. Zero allocations on lowercase ASCII hosts.
func (m *MirrorHostRedirect) Matches(host string) bool {
	if !m.Active() || host == "" {
		return false
	}
	h := hostWithoutPort(host)
	if h == "" {
		return false
	}
	if isLowerASCII(h) {
		_, ok := m.hosts[h]
		return ok
	}
	_, ok := m.hosts[strings.ToLower(h)]
	return ok
}

// RedirectStatus returns 301 Moved Permanently for GET/HEAD and 308 Permanent
// Redirect for all other methods (preserving method and body).
func redirectStatusForMethod(method string) int {
	if method == http.MethodGet || method == http.MethodHead {
		return http.StatusMovedPermanently
	}
	return http.StatusPermanentRedirect
}

// Middleware returns standard net/http middleware redirecting matched mirror
// hosts to CanonicalBase + r.URL.RequestURI(). When unconfigured (m == nil),
// returns the identity pass-through func(next) { return next }.
func (m *MirrorHostRedirect) Middleware() func(http.Handler) http.Handler {
	if !m.Active() {
		return func(next http.Handler) http.Handler { return next }
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if m.Matches(r.Host) {
				http.Redirect(w, r, m.canonicalBase+r.URL.RequestURI(), redirectStatusForMethod(r.Method))
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// GinMiddleware returns Gin middleware redirecting matched mirror hosts.
// When unconfigured (m == nil), returns a no-op handler.
func (m *MirrorHostRedirect) GinMiddleware() gin.HandlerFunc {
	if !m.Active() {
		return func(c *gin.Context) { c.Next() }
	}
	return func(c *gin.Context) {
		if m.Matches(c.Request.Host) {
			c.Redirect(redirectStatusForMethod(c.Request.Method), m.canonicalBase+c.Request.URL.RequestURI())
			c.Abort()
			return
		}
		c.Next()
	}
}

// hostWithoutPort extracts the hostname from host[:port] (including bracketed
// IPv6 literals like "[::1]:8080") with zero allocations.
func hostWithoutPort(host string) string {
	if host == "" {
		return ""
	}
	if host[0] == '[' {
		if end := strings.IndexByte(host, ']'); end > 0 {
			return host[1:end]
		}
		return host
	}
	if colon := strings.IndexByte(host, ':'); colon >= 0 {
		// Bare IPv6 without brackets has multiple colons; keep as-is.
		if strings.IndexByte(host[colon+1:], ':') >= 0 {
			return host
		}
		return host[:colon]
	}
	return host
}
