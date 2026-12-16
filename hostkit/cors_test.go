package hostkit_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/open-rails/helpers/hostkit"
)

func TestCORSOriginValidator(t *testing.T) {
	t.Parallel()

	// Empty + production rejects everything.
	denyAll := hostkit.CORSOriginValidator(nil, false)
	if denyAll("https://example.com") || denyAll("http://localhost:3000") {
		t.Fatal("empty prod validator must deny all origins")
	}

	// Configured prod origins (lowercased + trailing slash stripped).
	prod := hostkit.CORSOriginValidator([]string{"https://Example.com/", "https://app.example.com"}, false)
	if !prod("https://example.com") || !prod("https://EXAMPLE.com") || !prod("https://app.example.com") {
		t.Error("expected configured origins to be allowed")
	}
	if prod("http://localhost:3000") || prod("https://evil.com") || prod("") {
		t.Error("expected non-configured and loopback origins to be rejected in prod")
	}

	// Dev mode allows loopback origins safely.
	dev := hostkit.CORSOriginValidator([]string{"https://staging.example.com"}, true)
	for _, allowed := range []string{
		"http://localhost",
		"http://localhost:3000",
		"https://localhost:8443",
		"http://127.0.0.1:5173",
		"https://127.0.0.1",
		"http://[::1]:3000",
		"https://staging.example.com",
	} {
		if !dev(allowed) {
			t.Errorf("expected %q to be allowed in dev", allowed)
		}
	}
	for _, rejected := range []string{
		"http://localhost.evil.com",
		"http://localhost:80@evil.com",
		"http://127.0.0.1.evil.com",
		"http://localhost:abc",
		"ftp://localhost:3000",
		"https://evil.com",
	} {
		if dev(rejected) {
			t.Errorf("expected %q to be rejected in dev", rejected)
		}
	}
}

func TestMirrorHostRedirect(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	// Empty / invalid inputs return nil, and nil receiver is a safe no-op.
	if m := hostkit.NewMirrorHostRedirect(nil, "https://example.com"); m != nil {
		t.Fatal("expected nil when hosts is empty")
	}
	if m := hostkit.NewMirrorHostRedirect([]string{"www.example.com"}, ""); m != nil {
		t.Fatal("expected nil when canonicalBase is empty")
	}
	if m := hostkit.NewMirrorHostRedirect([]string{"example.com"}, "https://example.com"); m != nil {
		t.Fatal("expected nil when only mirror host equals canonical host (loop prevention)")
	}

	var nilMirror *hostkit.MirrorHostRedirect
	if nilMirror.Active() || nilMirror.Matches("www.example.com") {
		t.Fatal("nil MirrorHostRedirect should be inactive")
	}
	baseHandler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	})
	rec := httptest.NewRecorder()
	nilMirror.Middleware()(baseHandler).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "https://www.example.com/", nil))
	if rec.Code != http.StatusTeapot {
		t.Fatalf("nil middleware should pass through, got %d", rec.Code)
	}

	// Active redirector.
	m := hostkit.NewMirrorHostRedirect([]string{"WWW.Example.com", "old.example.net:443", "example.com"}, "https://example.com/")
	if m == nil || !m.Active() {
		t.Fatal("expected active MirrorHostRedirect")
	}
	if m.CanonicalBase() != "https://example.com" {
		t.Fatalf("CanonicalBase = %q", m.CanonicalBase())
	}
	if !m.Matches("www.example.com:8080") || !m.Matches("OLD.EXAMPLE.NET") {
		t.Error("expected mirror hosts to match")
	}
	if m.Matches("example.com") || m.Matches("other.example.com") {
		t.Error("canonical and unrelated hosts must not match")
	}

	h := m.Middleware()(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	// GET redirects 301 preserving path + query.
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "https://www.example.com/en/videos?sort=new", nil)
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusMovedPermanently || rec.Header().Get("Location") != "https://example.com/en/videos?sort=new" {
		t.Fatalf("GET redirect: code=%d loc=%q", rec.Code, rec.Header().Get("Location"))
	}

	// POST redirects 308 preserving method.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "https://old.example.net/api/v1/items", nil)
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusPermanentRedirect || rec.Header().Get("Location") != "https://example.com/api/v1/items" {
		t.Fatalf("POST redirect: code=%d loc=%q", rec.Code, rec.Header().Get("Location"))
	}

	// Gin middleware redirects and aborts.
	r := gin.New()
	r.Use(m.GinMiddleware())
	r.GET("/page", func(c *gin.Context) { c.String(http.StatusOK, "ok") })

	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "https://www.example.com/page", nil))
	if rec.Code != http.StatusMovedPermanently || rec.Header().Get("Location") != "https://example.com/page" {
		t.Fatalf("Gin redirect: code=%d loc=%q", rec.Code, rec.Header().Get("Location"))
	}
}

func BenchmarkCORSOriginValidator(b *testing.B) {
	validate := hostkit.CORSOriginValidator([]string{
		"https://example.com",
		"https://www.example.com",
		"https://app.example.com",
		"https://checkout.example.com",
	}, false)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if !validate("https://app.example.com") {
			b.Fatal("expected allowed")
		}
	}
}

func BenchmarkMirrorHostMatches(b *testing.B) {
	m := hostkit.NewMirrorHostRedirect([]string{
		"www.example.com",
		"m.example.com",
		"old.example.net",
		"es.example.com",
	}, "https://example.com")

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if m.Matches("example.com:443") {
			b.Fatal("unexpected match")
		}
	}
}
