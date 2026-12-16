package hostkit_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/open-rails/helpers/hostkit"
)

func TestSecurityHeadersPrecomputed(t *testing.T) {
	t.Parallel()

	sh := hostkit.NewSecurityHeaders(hostkit.SecurityHeadersConfig{
		CSP: hostkit.CSPConfig{
			ScriptSrc:  []string{"'self'", "https://accounts.google.com"},
			ConnectSrc: append([]string{"'self'"}, hostkit.NormalizeOrigins("https://Media.Example.com/path", "https://media.example.com/")...),
			FrameSrc:   []string{"https://checkout.example.com"},
		},
		CheckoutOrigin:    "https://Checkout.Example.com/pay",
		EnableHSTS:        true,
		SensitivePrefixes: []string{"/auth", "/billing/", "api/v1/me", "/api/v1/admin"},
	})

	if !strings.Contains(sh.CSP(), "connect-src 'self' https://media.example.com;") {
		t.Errorf("unexpected CSP: %s", sh.CSP())
	}
	if want := `camera=(), microphone=(), geolocation=(), payment=("https://checkout.example.com")`; sh.PermissionsPolicy() != want {
		t.Errorf("PermissionsPolicy = %q, want %q", sh.PermissionsPolicy(), want)
	}

	// Verify sensitive prefix segment boundary matching.
	for _, p := range []string{"/auth", "/auth/login", "/billing", "/billing/v1/pay", "/api/v1/me", "/api/v1/me/profile", "/api/v1/admin/users"} {
		if !sh.IsSensitive(p) {
			t.Errorf("expected %q to be sensitive", p)
		}
	}
	for _, p := range []string{"/", "/author", "/billing2", "/api/v1/media", "/api/v1/admin2"} {
		if sh.IsSensitive(p) {
			t.Errorf("expected %q NOT to be sensitive", p)
		}
	}

	// Verify headers on non-sensitive and sensitive requests.
	h := sh.Middleware()(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/galleries", nil))
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Error("missing nosniff")
	}
	if rec.Header().Get("X-Frame-Options") != "DENY" {
		t.Error("missing X-Frame-Options")
	}
	if rec.Header().Get("Strict-Transport-Security") == "" {
		t.Error("missing HSTS")
	}
	if rec.Header().Get("Cache-Control") != "" {
		t.Errorf("unexpected Cache-Control on public path: %q", rec.Header().Get("Cache-Control"))
	}

	recSens := httptest.NewRecorder()
	h.ServeHTTP(recSens, httptest.NewRequest(http.MethodGet, "/auth/login", nil))
	if recSens.Header().Get("Cache-Control") != "no-cache, no-store, must-revalidate, private" {
		t.Errorf("unexpected Cache-Control on sensitive path: %q", recSens.Header().Get("Cache-Control"))
	}
	if recSens.Header().Get("Pragma") != "no-cache" || recSens.Header().Get("Expires") != "0" {
		t.Error("missing Pragma/Expires on sensitive path")
	}
}

func TestSecurityHeadersPreservesExistingCSPAndCap1Safety(t *testing.T) {
	t.Parallel()

	sh := hostkit.NewSecurityHeaders(hostkit.SecurityHeadersConfig{
		CheckoutOrigin: "javascript:alert(1)", // invalid origin must fail closed
	})
	if sh.PermissionsPolicy() != "camera=(), microphone=(), geolocation=(), payment=()" {
		t.Fatalf("invalid checkout origin leaked into Permissions-Policy: %q", sh.PermissionsPolicy())
	}

	// Upstream sets custom CSP; SecurityHeaders preserves it and does not emit X-Frame-Options.
	h := http.Header{}
	h.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors https://parent.example")
	sh.Apply(h, "/checkout")
	if got := h.Get("Content-Security-Policy"); got != "default-src 'none'; frame-ancestors https://parent.example" {
		t.Errorf("upstream CSP overwritten: %q", got)
	}
	if got := h.Get("X-Frame-Options"); got != "" {
		t.Errorf("X-Frame-Options should not be set when upstream CSP exists, got %q", got)
	}

	// Mutating headers with Add must not corrupt precomputed cap-1 slices.
	h2 := http.Header{}
	sh.Apply(h2, "/public")
	h2.Add("X-Content-Type-Options", "extra")
	h3 := http.Header{}
	sh.Apply(h3, "/public")
	if len(h3["X-Content-Type-Options"]) != 1 || h3["X-Content-Type-Options"][0] != "nosniff" {
		t.Fatalf("shared slice mutated: %v", h3["X-Content-Type-Options"])
	}
}

func TestSecurityHeadersGinMiddleware(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	sh := hostkit.NewSecurityHeaders(hostkit.SecurityHeadersConfig{
		SensitivePrefixes: []string{"/api/v1/me"},
	})
	r := gin.New()
	r.Use(sh.GinMiddleware())
	r.GET("/api/v1/me", func(c *gin.Context) { c.Status(http.StatusOK) })

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/me", nil))
	if rec.Header().Get("Content-Security-Policy") == "" || rec.Header().Get("Cache-Control") == "" {
		t.Fatalf("expected CSP and Cache-Control headers, got %v", rec.Header())
	}
}

func TestNormalizeOrigin(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		"https://CDN.Example.com/assets/1.png": "https://cdn.example.com",
		"http://localhost:8080/foo":            "http://localhost:8080",
		"wss://RPC.Solana.com/ws":              "wss://rpc.solana.com",
		"javascript:alert(1)":                  "",
		"https://user:pass@example.com":        "",
		"not a url":                            "",
		"":                                     "",
	}
	for in, want := range cases {
		if got := hostkit.NormalizeOrigin(in); got != want {
			t.Errorf("NormalizeOrigin(%q) = %q, want %q", in, got, want)
		}
	}
}

func BenchmarkSecurityHeadersApply(b *testing.B) {
	sh := hostkit.NewSecurityHeaders(hostkit.SecurityHeadersConfig{
		EnableHSTS:        true,
		CheckoutOrigin:    "https://pay.example.com",
		SensitivePrefixes: []string{"/auth", "/billing", "/api/v1/me", "/api/v1/inbox", "/admin", "/api/v1/admin"},
	})
	h := make(http.Header, 12)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		delete(h, "Content-Security-Policy")
		sh.Apply(h, "/api/v1/galleries")
	}
}

func BenchmarkSecurityHeadersIsSensitive(b *testing.B) {
	sh := hostkit.NewSecurityHeaders(hostkit.SecurityHeadersConfig{
		SensitivePrefixes: []string{"/auth", "/billing", "/api/v1/me", "/api/v1/inbox", "/admin", "/api/v1/admin"},
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = sh.IsSensitive("/api/v1/galleries/12345")
	}
}
