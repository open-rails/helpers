package hostkit

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
)

const (
	// DefaultLanguage is the fallback language when none is configured.
	DefaultLanguage = "en"
	// DefaultLanguageQueryParam is the default query parameter name for language overrides.
	DefaultLanguageQueryParam = "lang"
	// DefaultLanguageCookieName is the default cookie name for saved language preferences.
	DefaultLanguageCookieName = "lang"
	// DefaultLanguageGinKey is the default Gin context key set by GinMiddleware.
	DefaultLanguageGinKey = "language"
)

// LanguageConfig configures a startup-compiled LanguageResolver.
type LanguageConfig struct {
	// Supported lists supported language codes (e.g. []string{"en", "ja", "ko", "zh"}).
	// Normalized to lowercase with '_' converted to '-' at construction.
	Supported []string
	// Default is the fallback language (defaults to "en" or the first supported language).
	Default string
	// QueryParam names the query parameter checked first (defaults to "lang"; "-" disables).
	QueryParam string
	// CookieName names the preference cookie checked after path prefix (defaults to "lang"; "-" disables).
	CookieName string
	// DisableContentLanguage suppresses writing the Content-Language response header.
	DisableContentLanguage bool
	// GinContextKey is the key written via c.Set in GinMiddleware (defaults to "language"; "-" disables).
	GinContextKey string
}

// LanguageResolver resolves request language using startup-precomputed lookup
// tables with zero per-request map allocations.
type LanguageResolver struct {
	supported              map[string]string
	headerValues           map[string][]string
	defaultLang            string
	queryParam             string
	cookieName             string
	disableContentLanguage bool
	ginKey                 string
}

type languageContextKey struct{}

// NewLanguageResolver precomputes the normalized supported-language set and
// default language once at startup.
func NewLanguageResolver(cfg LanguageConfig) *LanguageResolver {
	supported := make(map[string]string, max(len(cfg.Supported), 1))
	firstSupported := ""
	for _, raw := range cfg.Supported {
		code := normalizeLangTag(raw)
		if code == "" {
			continue
		}
		if firstSupported == "" {
			firstSupported = code
		}
		supported[code] = code
	}
	if len(supported) == 0 {
		supported[DefaultLanguage] = DefaultLanguage
		firstSupported = DefaultLanguage
	}

	def := normalizeLangTag(cfg.Default)
	if def == "" {
		if _, ok := supported[DefaultLanguage]; ok {
			def = DefaultLanguage
		} else {
			def = firstSupported
		}
	} else if _, ok := supported[def]; !ok {
		if base := primaryLangSubtag(def); base != "" {
			if _, ok := supported[base]; ok {
				def = base
			}
		}
		if _, ok := supported[def]; !ok {
			if _, ok := supported[DefaultLanguage]; ok {
				def = DefaultLanguage
			} else {
				def = firstSupported
			}
		}
	}

	queryParam := cfg.QueryParam
	switch queryParam {
	case "-":
		queryParam = ""
	case "":
		queryParam = DefaultLanguageQueryParam
	}

	cookieName := cfg.CookieName
	switch cookieName {
	case "-":
		cookieName = ""
	case "":
		cookieName = DefaultLanguageCookieName
	}

	ginKey := cfg.GinContextKey
	switch ginKey {
	case "-":
		ginKey = ""
	case "":
		ginKey = DefaultLanguageGinKey
	}

	headerValues := make(map[string][]string, len(supported))
	for code := range supported {
		headerValues[code] = cap1(code)
	}

	return &LanguageResolver{
		supported:              supported,
		headerValues:           headerValues,
		defaultLang:            def,
		queryParam:             queryParam,
		cookieName:             cookieName,
		disableContentLanguage: cfg.DisableContentLanguage,
		ginKey:                 ginKey,
	}
}

// Default returns the normalized default language.
func (lr *LanguageResolver) Default() string {
	if lr == nil {
		return DefaultLanguage
	}
	return lr.defaultLang
}

// IsSupported reports whether lang (exact tag or primary subtag) is supported.
func (lr *LanguageResolver) IsSupported(lang string) bool {
	_, ok := lr.matchTag(lang)
	return ok
}

// Resolve determines the request's language in strict priority order:
//  1. Query parameter (e.g. ?lang=ja)
//  2. URL path prefix (e.g. /ja/galleries or /ja)
//  3. Language cookie (e.g. lang=ja)
//  4. Accept-Language header (q-value ordered)
//  5. Default language
func (lr *LanguageResolver) Resolve(r *http.Request) string {
	if lr == nil {
		return DefaultLanguage
	}
	if r == nil {
		return lr.defaultLang
	}

	// 1. Query parameter (zero-alloc scan on RawQuery).
	if lr.queryParam != "" && r.URL != nil && r.URL.RawQuery != "" {
		if val, ok := findQueryParam(r.URL.RawQuery, lr.queryParam); ok {
			if lang, matched := lr.matchTag(val); matched {
				return lang
			}
		}
	}

	// 2. URL path prefix.
	if r.URL != nil && r.URL.Path != "" {
		if lang, matched := lr.ExtractPathPrefix(r.URL.Path); matched {
			return lang
		}
	}

	// 3. Cookie.
	if lr.cookieName != "" {
		if val, ok := findCookieValue(r.Header, lr.cookieName); ok {
			if lang, matched := lr.matchTag(val); matched {
				return lang
			}
		}
	}

	// 4. Accept-Language header.
	if vals := r.Header["Accept-Language"]; len(vals) > 0 && vals[0] != "" {
		if lang := lr.ParseAcceptLanguage(vals[0]); lang != "" {
			return lang
		}
	}

	return lr.defaultLang
}

// ResolvePreferred determines the visitor's preferred language from cookie,
// Accept-Language header, and default (ignoring query/path). Useful for root
// redirect handlers.
func (lr *LanguageResolver) ResolvePreferred(r *http.Request) string {
	if lr == nil {
		return DefaultLanguage
	}
	if r == nil {
		return lr.defaultLang
	}
	if lr.cookieName != "" {
		if val, ok := findCookieValue(r.Header, lr.cookieName); ok {
			if lang, matched := lr.matchTag(val); matched {
				return lang
			}
		}
	}
	if vals := r.Header["Accept-Language"]; len(vals) > 0 && vals[0] != "" {
		if lang := lr.ParseAcceptLanguage(vals[0]); lang != "" {
			return lang
		}
	}
	return lr.defaultLang
}

// ExtractPathPrefix extracts a supported language code from the first path
// segment (e.g. "/ja/galleries" -> "ja", true; "/es" -> "es", true).
func (lr *LanguageResolver) ExtractPathPrefix(path string) (string, bool) {
	if lr == nil || path == "" {
		return "", false
	}
	i := 0
	for i < len(path) && path[i] == '/' {
		i++
	}
	if i >= len(path) {
		return "", false
	}
	rest := path[i:]
	seg := rest
	if slash := strings.IndexByte(rest, '/'); slash >= 0 {
		seg = rest[:slash]
	}
	if len(seg) < 2 || len(seg) > 8 {
		return "", false
	}
	return lr.matchExactOrCaseFold(seg)
}

// ParseAcceptLanguage parses an RFC 9110 Accept-Language header in a single
// pass with zero allocations and returns the highest-q supported language.
// Languages with q=0 are excluded; ties preserve left-to-right order.
func (lr *LanguageResolver) ParseAcceptLanguage(header string) string {
	if lr == nil || header == "" {
		return ""
	}
	bestLang := ""
	bestQ := 0.0

	rest := header
	for len(rest) > 0 {
		var part string
		if comma := strings.IndexByte(rest, ','); comma >= 0 {
			part = rest[:comma]
			rest = rest[comma+1:]
		} else {
			part = rest
			rest = ""
		}

		part = trimASCII(part)
		if part == "" {
			continue
		}

		tag := part
		q := 1.0
		if semi := strings.IndexByte(part, ';'); semi >= 0 {
			tag = trimASCII(part[:semi])
			q = parseQParam(part[semi+1:])
		}
		if q <= 0 || q <= bestQ {
			continue
		}
		if lang, ok := lr.matchTag(tag); ok {
			bestLang = lang
			bestQ = q
		}
	}

	return bestLang
}

// Middleware returns standard net/http middleware that resolves language once
// per request, stores it on r.Context(), and writes Content-Language unless
// disabled.
func (lr *LanguageResolver) Middleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			lang := lr.Resolve(r)
			if !lr.disableContentLanguage {
				if val, ok := lr.headerValues[lang]; ok {
					w.Header()["Content-Language"] = val
				} else {
					w.Header().Set("Content-Language", lang)
				}
			}
			next.ServeHTTP(w, r.WithContext(WithLanguage(r.Context(), lang)))
		})
	}
}

// GinMiddleware returns Gin middleware that resolves language once per request,
// stores it on both r.Context() and Gin's context key, and writes
// Content-Language unless disabled.
func (lr *LanguageResolver) GinMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		lang := lr.Resolve(c.Request)
		if lr.ginKey != "" {
			c.Set(lr.ginKey, lang)
		}
		if !lr.disableContentLanguage {
			if val, ok := lr.headerValues[lang]; ok {
				c.Writer.Header()["Content-Language"] = val
			} else {
				c.Writer.Header().Set("Content-Language", lang)
			}
		}
		c.Request = c.Request.WithContext(WithLanguage(c.Request.Context(), lang))
		c.Next()
	}
}

// WithLanguage attaches a resolved language code to ctx.
func WithLanguage(ctx context.Context, lang string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, languageContextKey{}, lang)
}

// Language returns the language code stored on ctx by LanguageResolver.
func Language(ctx context.Context) (string, bool) {
	if ctx == nil {
		return "", false
	}
	lang, ok := ctx.Value(languageContextKey{}).(string)
	if !ok || lang == "" {
		return "", false
	}
	return lang, true
}

// LanguageOrDefault returns the language code stored on ctx, or fallback when absent.
func LanguageOrDefault(ctx context.Context, fallback string) string {
	if lang, ok := Language(ctx); ok {
		return lang
	}
	if fallback != "" {
		return fallback
	}
	return DefaultLanguage
}

// matchTag checks full tag first (e.g. "zh-tw"), then primary subtag ("en-US" -> "en"),
// using a stack buffer to avoid heap allocations for normal tags.
func (lr *LanguageResolver) matchTag(raw string) (string, bool) {
	s := trimASCII(raw)
	if s == "" {
		return "", false
	}
	// Fast path: already lowercase ASCII without '_' (most common case).
	if isCleanLowerLang(s) {
		if _, ok := lr.supported[s]; ok {
			return s, true
		}
		if dash := strings.IndexByte(s, '-'); dash > 0 {
			base := s[:dash]
			if _, ok := lr.supported[base]; ok {
				return base, true
			}
		}
		return "", false
	}

	// Normalize into a small stack buffer (avoids heap allocation).
	if len(s) <= 16 {
		var buf [16]byte
		dash := -1
		for i := 0; i < len(s); i++ {
			c := s[i]
			if c == '_' {
				c = '-'
			} else if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			if c == '-' && dash < 0 {
				dash = i
			}
			buf[i] = c
		}
		if canonical, ok := lr.supported[string(buf[:len(s)])]; ok {
			return canonical, true
		}
		if dash > 0 {
			if canonical, ok := lr.supported[string(buf[:dash])]; ok {
				return canonical, true
			}
		}
		return "", false
	}

	norm := normalizeLangTag(s)
	if norm == "" {
		return "", false
	}
	if canonical, ok := lr.supported[norm]; ok {
		return canonical, true
	}
	if base := primaryLangSubtag(norm); base != "" {
		if canonical, ok := lr.supported[base]; ok {
			return canonical, true
		}
	}
	return "", false
}

// matchExactOrCaseFold matches a path segment against supported codes without
// stripping subtags (so "/en-foo" does not accidentally match "en" unless
// "en-foo" is itself supported).
func (lr *LanguageResolver) matchExactOrCaseFold(seg string) (string, bool) {
	if isCleanLowerLang(seg) {
		if canonical, ok := lr.supported[seg]; ok {
			return canonical, true
		}
		return "", false
	}
	if len(seg) <= 16 {
		var buf [16]byte
		for i := 0; i < len(seg); i++ {
			c := seg[i]
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			buf[i] = c
		}
		if canonical, ok := lr.supported[string(buf[:len(seg)])]; ok {
			return canonical, true
		}
	}
	return "", false
}

func isCleanLowerLang(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-') {
			return false
		}
	}
	return len(s) > 0
}

func normalizeLangTag(s string) string {
	s = strings.TrimSpace(strings.ToLower(s))
	if s == "" {
		return ""
	}
	return strings.ReplaceAll(s, "_", "-")
}

func primaryLangSubtag(s string) string {
	if idx := strings.IndexByte(s, '-'); idx > 0 {
		return s[:idx]
	}
	return ""
}

func findQueryParam(rawQuery, key string) (string, bool) {
	rest := rawQuery
	for len(rest) > 0 {
		var pair string
		if amp := strings.IndexByte(rest, '&'); amp >= 0 {
			pair = rest[:amp]
			rest = rest[amp+1:]
		} else {
			pair = rest
			rest = ""
		}
		if pair == "" {
			continue
		}
		eq := strings.IndexByte(pair, '=')
		if eq < 0 {
			continue
		}
		k := pair[:eq]
		if k != key {
			if strings.IndexAny(k, "%+") < 0 {
				continue
			}
			decoded, err := url.QueryUnescape(k)
			if err != nil || decoded != key {
				continue
			}
		}
		val := pair[eq+1:]
		if strings.IndexAny(val, "%+") >= 0 {
			if decoded, err := url.QueryUnescape(val); err == nil {
				return decoded, true
			}
		}
		return val, true
	}
	return "", false
}

func findCookieValue(h http.Header, name string) (string, bool) {
	for _, line := range h["Cookie"] {
		rest := line
		for len(rest) > 0 {
			var part string
			if semi := strings.IndexByte(rest, ';'); semi >= 0 {
				part = rest[:semi]
				rest = rest[semi+1:]
			} else {
				part = rest
				rest = ""
			}
			part = trimASCII(part)
			eq := strings.IndexByte(part, '=')
			if eq <= 0 {
				continue
			}
			if trimASCII(part[:eq]) == name {
				val := trimASCII(part[eq+1:])
				if len(val) >= 2 && val[0] == '"' && val[len(val)-1] == '"' {
					val = val[1 : len(val)-1]
				}
				return val, true
			}
		}
	}
	return "", false
}

// parseQParam parses "; q=0.8" parameters from an Accept-* entry.
// Returns 1.0 when no q parameter is present, and 0 on invalid q values.
func parseQParam(params string) float64 {
	rest := params
	for len(rest) > 0 {
		var p string
		if semi := strings.IndexByte(rest, ';'); semi >= 0 {
			p = rest[:semi]
			rest = rest[semi+1:]
		} else {
			p = rest
			rest = ""
		}
		p = trimASCII(p)
		if len(p) < 2 {
			continue
		}
		if (p[0] == 'q' || p[0] == 'Q') && p[1] == '=' {
			v, err := strconv.ParseFloat(trimASCII(p[2:]), 64)
			if err != nil || v < 0 || v > 1 {
				return 0
			}
			return v
		}
	}
	return 1.0
}
