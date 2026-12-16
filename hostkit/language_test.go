package hostkit_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/open-rails/helpers/hostkit"
)

func TestLanguageResolverPriorityAndParsing(t *testing.T) {
	t.Parallel()

	lr := hostkit.NewLanguageResolver(hostkit.LanguageConfig{
		Supported: []string{"en", "ja", "ko", "es", "zh-tw"},
		Default:   "en",
	})

	if lr.Default() != "en" {
		t.Fatalf("Default() = %q, want en", lr.Default())
	}
	if !lr.IsSupported("JA") || !lr.IsSupported("zh_TW") || !lr.IsSupported("en-US") || lr.IsSupported("fr") {
		t.Fatal("unexpected IsSupported results")
	}

	tests := []struct {
		name           string
		target         string
		cookie         string
		acceptLanguage string
		want           string
	}{
		{
			name:           "query param wins over path, cookie, header",
			target:         "/es/videos?foo=1&lang=ja&bar=2",
			cookie:         "lang=ko",
			acceptLanguage: "en-US,en;q=0.9",
			want:           "ja",
		},
		{
			name:           "path prefix wins over cookie and header",
			target:         "/es/videos",
			cookie:         "lang=ko",
			acceptLanguage: "ja;q=0.9",
			want:           "es",
		},
		{
			name:   "bare language root matches",
			target: "/es",
			want:   "es",
		},
		{
			name:   "uppercase path prefix matches",
			target: "/JA/popular",
			want:   "ja",
		},
		{
			name:           "unsupported query falls back to path",
			target:         "/ko/popular?lang=de",
			acceptLanguage: "ja",
			want:           "ko",
		},
		{
			name:           "cookie wins over Accept-Language",
			target:         "/videos",
			cookie:         "session=abc; lang=zh_TW; theme=dark",
			acceptLanguage: "ja;q=1.0",
			want:           "zh-tw",
		},
		{
			name:           "Accept-Language respects q-values",
			target:         "/videos",
			acceptLanguage: "fr-FR,fr;q=0.9, en-US;q=0.7, ja-JP;q=0.8",
			want:           "ja",
		},
		{
			name:           "Accept-Language excludes q=0",
			target:         "/videos",
			acceptLanguage: "ja;q=0, ko;q=0.5",
			want:           "ko",
		},
		{
			name:           "falls back to default when nothing matches",
			target:         "/videos",
			cookie:         "lang=de",
			acceptLanguage: "fr,de;q=0.9",
			want:           "en",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "https://example.com"+tc.target, nil)
			if tc.cookie != "" {
				req.Header.Set("Cookie", tc.cookie)
			}
			if tc.acceptLanguage != "" {
				req.Header.Set("Accept-Language", tc.acceptLanguage)
			}
			if got := lr.Resolve(req); got != tc.want {
				t.Errorf("Resolve() = %q, want %q", got, tc.want)
			}
		})
	}

	// ResolvePreferred ignores query and path.
	req := httptest.NewRequest(http.MethodGet, "https://example.com/es/videos?lang=ja", nil)
	req.Header.Set("Cookie", "lang=ko")
	if got := lr.ResolvePreferred(req); got != "ko" {
		t.Errorf("ResolvePreferred() = %q, want ko", got)
	}
}

func TestLanguageResolverMiddlewareAndGin(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	lr := hostkit.NewLanguageResolver(hostkit.LanguageConfig{
		Supported: []string{"en", "ja"},
		Default:   "en",
	})

	// net/http middleware
	h := lr.Middleware()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lang, ok := hostkit.Language(r.Context())
		if !ok || lang != "ja" {
			t.Errorf("Language(ctx) = (%q, %v), want (ja, true)", lang, ok)
		}
		w.WriteHeader(http.StatusOK)
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/ja/items", nil))
	if rec.Header().Get("Content-Language") != "ja" {
		t.Errorf("Content-Language = %q, want ja", rec.Header().Get("Content-Language"))
	}

	// Gin middleware
	r := gin.New()
	r.Use(lr.GinMiddleware())
	r.GET("/items", func(c *gin.Context) {
		if v, _ := c.Get("language"); v != "ja" {
			t.Errorf("gin key language = %v, want ja", v)
		}
		if hostkit.LanguageOrDefault(c.Request.Context(), "en") != "ja" {
			t.Errorf("ctx language = %q, want ja", hostkit.LanguageOrDefault(c.Request.Context(), "en"))
		}
		c.Status(http.StatusOK)
	})
	rec2 := httptest.NewRecorder()
	r.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/items?lang=ja", nil))
	if rec2.Header().Get("Content-Language") != "ja" {
		t.Errorf("Content-Language = %q, want ja", rec2.Header().Get("Content-Language"))
	}
}

func BenchmarkLanguageResolveAcceptLanguage(b *testing.B) {
	lr := hostkit.NewLanguageResolver(hostkit.LanguageConfig{
		Supported: []string{"en", "ja", "ko", "es", "zh"},
		Default:   "en",
	})
	req := httptest.NewRequest(http.MethodGet, "/api/v1/galleries", nil)
	req.Header.Set("Accept-Language", "fr-FR,fr;q=0.9,en-US;q=0.7,ja-JP;q=0.8")

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if lr.Resolve(req) != "ja" {
			b.Fatal("unexpected language")
		}
	}
}

func BenchmarkLanguageResolveQuery(b *testing.B) {
	lr := hostkit.NewLanguageResolver(hostkit.LanguageConfig{
		Supported: []string{"en", "ja", "ko", "es"},
		Default:   "en",
	})
	req := httptest.NewRequest(http.MethodGet, "/api/v1/galleries?page=2&lang=ja&limit=20", nil)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if lr.Resolve(req) != "ja" {
			b.Fatal("unexpected language")
		}
	}
}

func BenchmarkLanguageResolveCookie(b *testing.B) {
	lr := hostkit.NewLanguageResolver(hostkit.LanguageConfig{
		Supported: []string{"en", "ja", "ko", "es"},
		Default:   "en",
	})
	req := httptest.NewRequest(http.MethodGet, "/api/v1/galleries", nil)
	req.Header.Set("Cookie", "sid=12345; lang=ko; theme=dark")

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if lr.Resolve(req) != "ko" {
			b.Fatal("unexpected language")
		}
	}
}
