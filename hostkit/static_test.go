package hostkit_test

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"

	"github.com/gin-gonic/gin"
	"github.com/open-rails/helpers/hostkit"
)

// statCountingFS wraps an fs.FS and counts Stat calls after startup indexing.
type statCountingFS struct {
	base      fs.FS
	statCount atomic.Int64
	openCount atomic.Int64
}

func (f *statCountingFS) Open(name string) (fs.File, error) {
	f.openCount.Add(1)
	return f.base.Open(name)
}

func (f *statCountingFS) Stat(name string) (fs.FileInfo, error) {
	f.statCount.Add(1)
	return fs.Stat(f.base, name)
}

func TestEmbedStaticFSZeroStatAndNegotiation(t *testing.T) {
	t.Parallel()

	raw := fstest.MapFS{
		"index.html":            {Data: []byte("<html>app</html>")},
		"assets/app.js":         {Data: []byte("console.log('plain');")},
		"assets/app.js.br":      {Data: []byte("BROTLI-BYTES")},
		"assets/app.js.gz":      {Data: []byte("GZIP-BYTES")},
		"assets/only-gz.css":    {Data: []byte("body{color:red}")},
		"assets/only-gz.css.gz": {Data: []byte("GZIP-CSS")},
		"favicon.ico":           {Data: []byte("ICON")},
		"downloads/data.tar.gz": {Data: []byte("STANDALONE-GZ")},
	}
	counting := &statCountingFS{base: raw}

	sfs, err := hostkit.EmbedStaticFS(counting, hostkit.StaticFSConfig{
		SkipPrefixes: []string{"/api"},
		CacheControl: func(p string) string {
			if strings.HasPrefix(p, "/assets/") {
				return "public, max-age=31536000, immutable"
			}
			if p == "/favicon.ico" {
				return "public, max-age=604800"
			}
			return ""
		},
	})
	if err != nil {
		t.Fatalf("EmbedStaticFS: %v", err)
	}

	// Reset counters after startup walk; serving must perform ZERO fs.Stat calls.
	counting.statCount.Store(0)
	counting.openCount.Store(0)

	// Siblings (.br/.gz of existing files) must NOT be indexed directly.
	if sfs.Has("/assets/app.js.br") || sfs.Has("/assets/app.js.gz") {
		t.Fatal("precompressed siblings must not be directly servable")
	}
	// Standalone .gz without uncompressed sibling remains servable.
	if !sfs.Has("/downloads/data.tar.gz") {
		t.Fatal("standalone .gz file should remain servable")
	}
	// Default skip paths (/ and /index.html) and skip prefixes (/api) are skipped.
	if sfs.Has("/") || sfs.Has("/index.html") || sfs.Has("/api/v1/test") {
		t.Fatal("skipped paths should not match")
	}

	nextCalled := 0
	h := sfs.Middleware()(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		nextCalled++
		w.WriteHeader(http.StatusNotFound)
	}))

	// 1. Brotli preferred over gzip on equal q.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/assets/app.js", nil)
	req.Header.Set("Accept-Encoding", "gzip, deflate, br")
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != "BROTLI-BYTES" {
		t.Fatalf("br serve: status=%d body=%q", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Content-Encoding") != "br" ||
		rec.Header().Get("Vary") != "Accept-Encoding" ||
		rec.Header().Get("Content-Type") != "text/javascript; charset=utf-8" ||
		rec.Header().Get("Cache-Control") != "public, max-age=31536000, immutable" {
		t.Fatalf("unexpected br headers: %v", rec.Header())
	}

	// 2. Explicit br;q=0 with wildcard * selects gzip.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/assets/app.js", nil)
	req.Header.Set("Accept-Encoding", "br;q=0, *")
	h.ServeHTTP(rec, req)
	if rec.Body.String() != "GZIP-BYTES" || rec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("br;q=0,* serve: enc=%q body=%q", rec.Header().Get("Content-Encoding"), rec.Body.String())
	}

	// 3. Higher q on gzip overrides br preference.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/assets/app.js", nil)
	req.Header.Set("Accept-Encoding", "br;q=0.5, gzip;q=0.9")
	h.ServeHTTP(rec, req)
	if rec.Body.String() != "GZIP-BYTES" || rec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("gzip q>br serve: enc=%q body=%q", rec.Header().Get("Content-Encoding"), rec.Body.String())
	}

	// 4. Identity fallback still emits Vary: Accept-Encoding.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/assets/app.js", nil)
	req.Header.Set("Accept-Encoding", "identity")
	h.ServeHTTP(rec, req)
	if rec.Body.String() != "console.log('plain');" || rec.Header().Get("Content-Encoding") != "" || rec.Header().Get("Vary") != "Accept-Encoding" {
		t.Fatalf("identity serve: enc=%q vary=%q body=%q", rec.Header().Get("Content-Encoding"), rec.Header().Get("Vary"), rec.Body.String())
	}

	// 5. Direct request for .br sibling falls through to next.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/assets/app.js.br", nil))
	if rec.Code != http.StatusNotFound || nextCalled != 1 {
		t.Fatalf("expected .br sibling to fall through, code=%d nextCalled=%d", rec.Code, nextCalled)
	}

	// 6. POST falls through.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/assets/app.js", nil))
	if rec.Code != http.StatusNotFound || nextCalled != 2 {
		t.Fatalf("expected POST to fall through, code=%d nextCalled=%d", rec.Code, nextCalled)
	}

	// 7. HEAD serves headers with zero Open() calls.
	opensBeforeHead := counting.openCount.Load()
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodHead, "/assets/app.js", nil)
	req.Header.Set("Accept-Encoding", "br")
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.Len() != 0 || rec.Header().Get("Content-Length") != "12" {
		t.Fatalf("HEAD: code=%d bodyLen=%d cl=%q", rec.Code, rec.Body.Len(), rec.Header().Get("Content-Length"))
	}
	if counting.openCount.Load() != opensBeforeHead {
		t.Fatalf("HEAD should not call Open(), openCount increased by %d", counting.openCount.Load()-opensBeforeHead)
	}

	// 8. Zero fs.Stat calls across all served requests!
	if n := counting.statCount.Load(); n != 0 {
		t.Fatalf("expected 0 per-request fs.Stat calls, got %d", n)
	}
}

func TestEmbedStaticFSGinMiddleware(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	sfs, err := hostkit.EmbedStaticFS(fstest.MapFS{
		"favicon.ico": {Data: []byte("ICO")},
	}, hostkit.StaticFSConfig{})
	if err != nil {
		t.Fatalf("EmbedStaticFS: %v", err)
	}

	r := gin.New()
	r.Use(sfs.GinMiddleware())
	r.NoRoute(func(c *gin.Context) { c.String(http.StatusNotFound, "spa") })

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/favicon.ico", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "ICO" {
		t.Fatalf("hit: code=%d body=%q", rec.Code, rec.Body.String())
	}

	rec2 := httptest.NewRecorder()
	r.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/missing.js", nil))
	if rec2.Code != http.StatusNotFound || rec2.Body.String() != "spa" {
		t.Fatalf("miss: code=%d body=%q", rec2.Code, rec2.Body.String())
	}
}

func BenchmarkStaticFSHas(b *testing.B) {
	sfs, err := hostkit.EmbedStaticFS(fstest.MapFS{
		"assets/app.js":    {Data: []byte("plain")},
		"assets/app.js.br": {Data: []byte("br")},
	}, hostkit.StaticFSConfig{
		SkipPrefixes: []string{"/api", "/auth", "/billing"},
	})
	if err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if !sfs.Has("/assets/app.js") {
			b.Fatal("expected hit")
		}
	}
}

func BenchmarkStaticFSHead(b *testing.B) {
	sfs, err := hostkit.EmbedStaticFS(fstest.MapFS{
		"assets/app.js":    {Data: []byte("plain")},
		"assets/app.js.br": {Data: []byte("brotli")},
		"assets/app.js.gz": {Data: []byte("gzipped")},
	}, hostkit.StaticFSConfig{
		CacheControl: func(string) string { return "public, max-age=31536000, immutable" },
	})
	if err != nil {
		b.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodHead, "/assets/app.js", nil)
	req.Header.Set("Accept-Encoding", "gzip, deflate, br, zstd")

	w := &discardResponseWriter{hdr: make(http.Header, 8)}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if !sfs.Serve(w, req) {
			b.Fatal("expected serve")
		}
	}
}

type discardResponseWriter struct {
	hdr    http.Header
	status int
}

func (w *discardResponseWriter) Header() http.Header         { return w.hdr }
func (w *discardResponseWriter) Write(p []byte) (int, error) { return len(p), nil }
func (w *discardResponseWriter) WriteHeader(code int)        { w.status = code }
