package hostkit

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/gin-gonic/gin"
)

// CSPConfig builds a Content-Security-Policy header once at startup.
// When Raw is non-empty, it is used verbatim and directive slices are ignored.
type CSPConfig struct {
	Raw string

	DefaultSrc     []string
	ScriptSrc      []string
	StyleSrc       []string
	StyleSrcElem   []string
	FontSrc        []string
	ImgSrc         []string
	ConnectSrc     []string
	MediaSrc       []string
	WorkerSrc      []string
	ObjectSrc      []string
	FrameAncestors []string
	FrameSrc       []string

	ExtraDirectives []string
}

// SecurityHeadersConfig configures baseline response-hardening headers compiled
// once at startup by NewSecurityHeaders.
type SecurityHeadersConfig struct {
	// CSP defines the Content-Security-Policy header unless DisableCSP is true.
	CSP        CSPConfig
	DisableCSP bool

	// OverwriteExistingCSP forces writing Content-Security-Policy and
	// X-Frame-Options even if an upstream middleware already set a CSP header.
	// By default (false), an existing CSP header is preserved.
	OverwriteExistingCSP bool

	// XFrameOptions defaults to "DENY". Set to "-" to omit.
	XFrameOptions string
	// ReferrerPolicy defaults to "strict-origin-when-cross-origin". Set to "-" to omit.
	ReferrerPolicy string

	// PermissionsPolicy overrides the computed Permissions-Policy when non-empty.
	// Set to "-" to omit. When empty, defaults to disabling camera, microphone,
	// geolocation, and payment (allowing CheckoutOrigin when configured).
	PermissionsPolicy string
	// CheckoutOrigin is an optional HTTP(S) origin allowed in Permissions-Policy's
	// payment=(...) directive when PermissionsPolicy is empty. Invalid values fail closed.
	CheckoutOrigin string

	// EnableHSTS emits Strict-Transport-Security (typically enabled in production).
	EnableHSTS bool
	// HSTSValue defaults to "max-age=63072000; includeSubDomains" when EnableHSTS is true.
	HSTSValue string

	// SensitivePrefixes are URL path prefixes that receive no-store Cache-Control,
	// Pragma, and Expires headers. Each prefix matches on segment boundaries:
	// "/auth" matches "/auth" and "/auth/login" but not "/author".
	SensitivePrefixes []string
}

// SecurityHeaders applies startup-precomputed security headers and sensitive
// endpoint cache controls with zero per-request URL parsing or string building.
type SecurityHeaders struct {
	csp                  string
	permissionsPolicy    string
	xFrameOptions        string
	referrerPolicy       string
	hsts                 string
	overwriteExistingCSP bool
	sensitivePrefixes    []string

	// Pre-sliced cap-1 header values so writing to an http.Header incurs zero
	// slice allocations while remaining safe against Header.Add (cap == len == 1).
	cspVal               []string
	permissionsPolicyVal []string
	xFrameOptionsVal     []string
	referrerPolicyVal    []string
	hstsVal              []string
}

var (
	hdrNosniff      = cap1("nosniff")
	hdrNoStoreCache = cap1("no-cache, no-store, must-revalidate, private")
	hdrNoCache      = cap1("no-cache")
	hdrExpiresZero  = cap1("0")
)

func cap1(s string) []string {
	v := []string{s}
	return v[:1:1]
}

// NewSecurityHeaders precomputes all header strings and normalized sensitive
// path prefixes once at startup.
func NewSecurityHeaders(cfg SecurityHeadersConfig) *SecurityHeaders {
	s := &SecurityHeaders{
		overwriteExistingCSP: cfg.OverwriteExistingCSP,
	}

	if !cfg.DisableCSP {
		s.csp = buildCSP(cfg.CSP)
		if s.csp != "" {
			s.cspVal = cap1(s.csp)
		}
	}

	switch cfg.XFrameOptions {
	case "-":
	case "":
		s.xFrameOptions = "DENY"
		s.xFrameOptionsVal = cap1(s.xFrameOptions)
	default:
		s.xFrameOptions = cfg.XFrameOptions
		s.xFrameOptionsVal = cap1(s.xFrameOptions)
	}

	switch cfg.ReferrerPolicy {
	case "-":
	case "":
		s.referrerPolicy = "strict-origin-when-cross-origin"
		s.referrerPolicyVal = cap1(s.referrerPolicy)
	default:
		s.referrerPolicy = cfg.ReferrerPolicy
		s.referrerPolicyVal = cap1(s.referrerPolicy)
	}

	switch cfg.PermissionsPolicy {
	case "-":
	case "":
		checkoutOrigin := normalizeHTTPOrigin(cfg.CheckoutOrigin)
		if checkoutOrigin != "" {
			s.permissionsPolicy = `camera=(), microphone=(), geolocation=(), payment=("` + checkoutOrigin + `")`
		} else {
			s.permissionsPolicy = "camera=(), microphone=(), geolocation=(), payment=()"
		}
		s.permissionsPolicyVal = cap1(s.permissionsPolicy)
	default:
		s.permissionsPolicy = cfg.PermissionsPolicy
		s.permissionsPolicyVal = cap1(s.permissionsPolicy)
	}

	if cfg.EnableHSTS {
		s.hsts = strings.TrimSpace(cfg.HSTSValue)
		if s.hsts == "" {
			s.hsts = "max-age=63072000; includeSubDomains"
		}
		s.hstsVal = cap1(s.hsts)
	}

	if len(cfg.SensitivePrefixes) > 0 {
		s.sensitivePrefixes = normalizePathPrefixes(cfg.SensitivePrefixes)
	}

	return s
}

func buildCSP(cfg CSPConfig) string {
	if raw := strings.TrimSpace(cfg.Raw); raw != "" {
		return raw
	}

	defaultSrc := orDefault(cfg.DefaultSrc, []string{"'self'"})
	scriptSrc := orDefault(cfg.ScriptSrc, []string{"'self'"})
	styleSrc := orDefault(cfg.StyleSrc, []string{"'self'", "'unsafe-inline'"})
	fontSrc := orDefault(cfg.FontSrc, []string{"'self'"})
	imgSrc := orDefault(cfg.ImgSrc, []string{"'self'", "data:", "blob:"})
	connectSrc := orDefault(cfg.ConnectSrc, []string{"'self'"})
	mediaSrc := orDefault(cfg.MediaSrc, []string{"'self'", "blob:"})
	workerSrc := orDefault(cfg.WorkerSrc, []string{"'self'", "blob:"})
	objectSrc := orDefault(cfg.ObjectSrc, []string{"'none'"})
	frameAncestors := orDefault(cfg.FrameAncestors, []string{"'none'"})

	var b strings.Builder
	writeDirective := func(name string, vals []string) {
		if len(vals) == 0 {
			return
		}
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(name)
		for _, v := range vals {
			v = strings.TrimSpace(v)
			if v == "" {
				continue
			}
			b.WriteByte(' ')
			b.WriteString(v)
		}
		b.WriteByte(';')
	}

	writeDirective("default-src", defaultSrc)
	writeDirective("script-src", scriptSrc)
	writeDirective("style-src", styleSrc)
	writeDirective("style-src-elem", cfg.StyleSrcElem)
	writeDirective("font-src", fontSrc)
	writeDirective("img-src", imgSrc)
	writeDirective("connect-src", connectSrc)
	writeDirective("media-src", mediaSrc)
	writeDirective("worker-src", workerSrc)
	writeDirective("object-src", objectSrc)
	writeDirective("frame-ancestors", frameAncestors)
	writeDirective("frame-src", cfg.FrameSrc)

	for _, extra := range cfg.ExtraDirectives {
		extra = strings.TrimSpace(extra)
		if extra == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(extra)
		if !strings.HasSuffix(extra, ";") {
			b.WriteByte(';')
		}
	}

	return b.String()
}

func orDefault(vals, fallback []string) []string {
	if len(vals) > 0 {
		return vals
	}
	return fallback
}

// NormalizeOrigin parses raw into a canonical lowercase "scheme://host" origin
// for http, https, ws, or wss URLs. Returns "" for invalid or unsupported inputs.
func NormalizeOrigin(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "http", "https", "ws", "wss":
	default:
		return ""
	}
	if u.User != nil {
		return ""
	}
	return scheme + "://" + strings.ToLower(u.Host)
}

// NormalizeOrigins returns deduplicated canonical origins preserving input order.
func NormalizeOrigins(raws ...string) []string {
	if len(raws) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(raws))
	out := make([]string, 0, len(raws))
	for _, raw := range raws {
		origin := NormalizeOrigin(raw)
		if origin == "" {
			continue
		}
		if _, dup := seen[origin]; dup {
			continue
		}
		seen[origin] = struct{}{}
		out = append(out, origin)
	}
	return out
}

func normalizeHTTPOrigin(raw string) string {
	origin := NormalizeOrigin(raw)
	if strings.HasPrefix(origin, "http://") || strings.HasPrefix(origin, "https://") {
		return origin
	}
	return ""
}

func normalizePathPrefixes(prefixes []string) []string {
	out := make([]string, 0, len(prefixes))
	seen := make(map[string]struct{}, len(prefixes))
	for _, raw := range prefixes {
		p := strings.TrimSpace(raw)
		if p == "" {
			continue
		}
		if !strings.HasPrefix(p, "/") {
			p = "/" + p
		}
		if len(p) > 1 {
			p = strings.TrimRight(p, "/")
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	return out
}

func matchSegmentPrefix(path, prefix string) bool {
	if prefix == "/" {
		return strings.HasPrefix(path, "/")
	}
	if len(path) < len(prefix) {
		return false
	}
	if path[:len(prefix)] != prefix {
		return false
	}
	return len(path) == len(prefix) || path[len(prefix)] == '/'
}

// CSP returns the precomputed Content-Security-Policy string.
func (s *SecurityHeaders) CSP() string {
	if s == nil {
		return ""
	}
	return s.csp
}

// PermissionsPolicy returns the precomputed Permissions-Policy string.
func (s *SecurityHeaders) PermissionsPolicy() string {
	if s == nil {
		return ""
	}
	return s.permissionsPolicy
}

// IsSensitive reports whether path matches any configured sensitive prefix on
// a path-segment boundary. Zero allocations.
func (s *SecurityHeaders) IsSensitive(path string) bool {
	if s == nil || len(s.sensitivePrefixes) == 0 {
		return false
	}
	for _, prefix := range s.sensitivePrefixes {
		if matchSegmentPrefix(path, prefix) {
			return true
		}
	}
	return false
}

// Apply writes the precomputed security headers onto h for a request targeting
// path. Zero string allocations per call.
func (s *SecurityHeaders) Apply(h http.Header, path string) {
	if s == nil || h == nil {
		return
	}
	h["X-Content-Type-Options"] = hdrNosniff
	if s.referrerPolicyVal != nil {
		h["Referrer-Policy"] = s.referrerPolicyVal
	}
	if s.permissionsPolicyVal != nil {
		h["Permissions-Policy"] = s.permissionsPolicyVal
	}
	if s.hstsVal != nil {
		h["Strict-Transport-Security"] = s.hstsVal
	}

	if s.overwriteExistingCSP || len(h["Content-Security-Policy"]) == 0 {
		if s.cspVal != nil {
			h["Content-Security-Policy"] = s.cspVal
		}
		if s.xFrameOptionsVal != nil {
			h["X-Frame-Options"] = s.xFrameOptionsVal
		}
	}

	if s.IsSensitive(path) {
		h["Cache-Control"] = hdrNoStoreCache
		h["Pragma"] = hdrNoCache
		h["Expires"] = hdrExpiresZero
	}
}

// Middleware returns standard net/http middleware applying SecurityHeaders.
func (s *SecurityHeaders) Middleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			s.Apply(w.Header(), r.URL.Path)
			next.ServeHTTP(w, r)
		})
	}
}

// GinMiddleware returns Gin middleware applying SecurityHeaders.
func (s *SecurityHeaders) GinMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		s.Apply(c.Writer.Header(), c.Request.URL.Path)
		c.Next()
	}
}
