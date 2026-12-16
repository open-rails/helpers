package hostkit_test

import (
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/open-rails/helpers/hostkit"
)

func TestParseTrustedProxies(t *testing.T) {
	t.Parallel()

	tp, err := hostkit.ParseTrustedProxies([]string{
		" 127.0.0.1 ",
		"10.0.0.0/8",
		"::1",
		"2001:db8::1/32",
		"::ffff:192.0.2.1",
		"127.0.0.1/32", // duplicate of bare 127.0.0.1
		"",
	})
	if err != nil {
		t.Fatalf("ParseTrustedProxies: %v", err)
	}
	if tp.Empty() {
		t.Fatal("expected non-empty TrustedProxy")
	}

	got := tp.CIDRStrings()
	want := []string{
		"127.0.0.1/32",
		"10.0.0.0/8",
		"::1/128",
		"2001:db8::/32",
		"192.0.2.1/32",
	}
	if len(got) != len(want) {
		t.Fatalf("CIDRStrings len = %d, want %d (%v)", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("CIDRStrings[%d] = %q, want %q", i, got[i], want[i])
		}
	}

	// Mutating returned slice must not affect TrustedProxy.
	got[0] = "0.0.0.0/0"
	if tp.CIDRStrings()[0] != "127.0.0.1/32" {
		t.Fatal("CIDRStrings did not return a defensive copy")
	}

	if !tp.IsTrusted(netip.MustParseAddr("10.244.1.5")) {
		t.Error("expected 10.244.1.5 to be trusted")
	}
	if !tp.IsTrusted(netip.MustParseAddr("::ffff:10.244.1.5")) {
		t.Error("expected IPv4-mapped IPv6 ::ffff:10.244.1.5 to be trusted")
	}
	if tp.IsTrusted(netip.MustParseAddr("203.0.113.5")) {
		t.Error("expected 203.0.113.5 to be untrusted")
	}

	if _, err := hostkit.ParseTrustedProxies([]string{"not-an-ip"}); err == nil {
		t.Fatal("expected error for invalid entry")
	}
	if _, err := hostkit.ParseTrustedProxies([]string{"10.0.0.0/99"}); err == nil {
		t.Fatal("expected error for invalid CIDR")
	}
}

func TestTrustedProxyResolve(t *testing.T) {
	t.Parallel()

	tp, err := hostkit.ParseTrustedProxies([]string{
		"10.0.0.0/8",
		"173.245.48.0/20", // Cloudflare range example
		"::1",
	})
	if err != nil {
		t.Fatalf("ParseTrustedProxies: %v", err)
	}

	tests := []struct {
		name        string
		remoteAddr  string
		xff         []string
		cfIP        string
		wantIP      string
		wantTrusted bool
	}{
		{
			name:        "untrusted peer spoofing XFF and CF-Connecting-IP",
			remoteAddr:  "203.0.113.42:54321",
			xff:         []string{"1.2.3.4, 5.6.7.8"},
			cfIP:        "9.9.9.9",
			wantIP:      "203.0.113.42",
			wantTrusted: false,
		},
		{
			name:        "trusted proxy with single client in XFF",
			remoteAddr:  "10.0.0.5:443",
			xff:         []string{"198.51.100.7"},
			wantIP:      "198.51.100.7",
			wantTrusted: true,
		},
		{
			name:        "right-to-left stops at first untrusted hop defeating spoofed prefix",
			remoteAddr:  "10.0.0.5:443",
			xff:         []string{"8.8.8.8, 198.51.100.7, 173.245.48.10"},
			cfIP:        "1.1.1.1",
			wantIP:      "198.51.100.7",
			wantTrusted: true,
		},
		{
			name:        "multiple XFF header lines scanned right-to-left",
			remoteAddr:  "10.0.0.5:443",
			xff:         []string{"8.8.8.8, 198.51.100.7", "173.245.48.10, 10.0.0.2"},
			wantIP:      "198.51.100.7",
			wantTrusted: true,
		},
		{
			name:        "trusted proxy without XFF uses CF-Connecting-IP",
			remoteAddr:  "173.245.48.10:443",
			cfIP:        "198.51.100.99",
			wantIP:      "198.51.100.99",
			wantTrusted: true,
		},
		{
			name:        "trusted proxy with only trusted hops falls back to CF-Connecting-IP",
			remoteAddr:  "10.0.0.5:443",
			xff:         []string{"173.245.48.10"},
			cfIP:        "2001:db8:abcd::1",
			wantIP:      "2001:db8:abcd::1",
			wantTrusted: true,
		},
		{
			name:        "all trusted hops without CF-Connecting-IP returns leftmost trusted hop",
			remoteAddr:  "10.0.0.5:443",
			xff:         []string{"10.0.0.1, 10.0.0.2"},
			wantIP:      "10.0.0.1",
			wantTrusted: true,
		},
		{
			name:        "malformed XFF token stops walking left",
			remoteAddr:  "10.0.0.5:443",
			xff:         []string{"198.51.100.7, garbage-token, 10.0.0.2"},
			wantIP:      "10.0.0.2",
			wantTrusted: true,
		},
		{
			name:        "IPv4-mapped IPv6 peer matches IPv4 CIDR",
			remoteAddr:  "[::ffff:10.1.2.3]:12345",
			xff:         []string{"203.0.113.10"},
			wantIP:      "203.0.113.10",
			wantTrusted: true,
		},
		{
			name:        "trusted IPv6 loopback",
			remoteAddr:  "[::1]:8080",
			xff:         []string{"2001:db8::42"},
			wantIP:      "2001:db8::42",
			wantTrusted: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "https://example.com/", nil)
			req.RemoteAddr = tc.remoteAddr
			for _, v := range tc.xff {
				req.Header.Add("X-Forwarded-For", v)
			}
			if tc.cfIP != "" {
				req.Header.Set("CF-Connecting-IP", tc.cfIP)
			}
			ip, trusted := tp.Resolve(req)
			if trusted != tc.wantTrusted {
				t.Errorf("peerTrusted = %v, want %v", trusted, tc.wantTrusted)
			}
			if ip.String() != tc.wantIP {
				t.Errorf("ip = %q, want %q", ip.String(), tc.wantIP)
			}
		})
	}
}

func TestTrustedProxyMiddlewareAndCountryCode(t *testing.T) {
	t.Parallel()

	tp, err := hostkit.ParseTrustedProxies([]string{"10.0.0.0/8"})
	if err != nil {
		t.Fatalf("ParseTrustedProxies: %v", err)
	}

	var gotIP string
	var gotTrusted bool
	var gotRemoteAddr string
	var gotCountry string

	h := tp.Middleware()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotIP = hostkit.ClientIPString(r.Context())
		gotTrusted = hostkit.PeerTrusted(r.Context())
		gotRemoteAddr = r.RemoteAddr
		gotCountry = hostkit.VisitorCountryCode(r)
		w.WriteHeader(http.StatusOK)
	}))

	// 1. Trusted proxy with CF-IPCountry.
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "10.0.0.5:1234"
	req.Header.Set("X-Forwarded-For", "198.51.100.88")
	req.Header.Set("CF-IPCountry", "jp")
	h.ServeHTTP(httptest.NewRecorder(), req)

	if gotIP != "198.51.100.88" || !gotTrusted || gotCountry != "JP" {
		t.Fatalf("trusted req: ip=%q trusted=%v country=%q", gotIP, gotTrusted, gotCountry)
	}
	host, _, err := net.SplitHostPort(gotRemoteAddr)
	if err != nil || host != "198.51.100.88" {
		t.Fatalf("normalized RemoteAddr = %q (err=%v), want host 198.51.100.88", gotRemoteAddr, err)
	}

	// 2. Untrusted peer spoofing CF-IPCountry and X-Vercel-IP-Country.
	req2 := httptest.NewRequest(http.MethodGet, "/", nil)
	req2.RemoteAddr = "203.0.113.55:9999"
	req2.Header.Set("X-Forwarded-For", "1.2.3.4")
	req2.Header.Set("CF-IPCountry", "US")
	req2.Header.Set("X-Vercel-IP-Country", "US")
	h.ServeHTTP(httptest.NewRecorder(), req2)

	if gotIP != "203.0.113.55" || gotTrusted || gotCountry != "" {
		t.Fatalf("untrusted req: ip=%q trusted=%v country=%q", gotIP, gotTrusted, gotCountry)
	}

	// 3. Trusted proxy with Cloudflare sentinel XX falls back to Vercel header.
	req3 := httptest.NewRequest(http.MethodGet, "/", nil)
	req3.RemoteAddr = "10.0.0.5:1234"
	req3.Header.Set("CF-IPCountry", "XX")
	req3.Header.Set("X-Vercel-IP-Country", "de")
	h.ServeHTTP(httptest.NewRecorder(), req3)
	if gotCountry != "DE" {
		t.Fatalf("country = %q, want DE", gotCountry)
	}
}

func TestTrustedProxyGinMiddleware(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	tp, err := hostkit.ParseTrustedProxies([]string{"10.0.0.0/8"})
	if err != nil {
		t.Fatalf("ParseTrustedProxies: %v", err)
	}

	r := gin.New()
	r.Use(tp.GinMiddleware())
	r.GET("/ip", func(c *gin.Context) {
		ip, ok := hostkit.ClientIP(c.Request.Context())
		if !ok {
			t.Error("expected ClientIP on context")
		}
		if !hostkit.PeerTrusted(c.Request.Context()) {
			t.Error("expected PeerTrusted true")
		}
		if c.Request.RemoteAddr != "[2001:db8::9]:0" {
			t.Errorf("RemoteAddr = %q, want [2001:db8::9]:0", c.Request.RemoteAddr)
		}
		c.String(http.StatusOK, ip.String())
	})

	req := httptest.NewRequest(http.MethodGet, "/ip", nil)
	req.RemoteAddr = "10.1.1.1:5000"
	req.Header.Set("X-Forwarded-For", "2001:db8::9")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK || rec.Body.String() != "2001:db8::9" {
		t.Fatalf("status=%d body=%q", rec.Code, rec.Body.String())
	}
}

func BenchmarkTrustedProxyResolveUntrusted(b *testing.B) {
	tp, _ := hostkit.ParseTrustedProxies([]string{"10.0.0.0/8", "173.245.48.0/20"})
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "203.0.113.5:54321"
	req.Header.Set("X-Forwarded-For", "1.2.3.4")

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = tp.Resolve(req)
	}
}

func BenchmarkTrustedProxyResolveTrustedXFF(b *testing.B) {
	tp, _ := hostkit.ParseTrustedProxies([]string{"10.0.0.0/8", "173.245.48.0/20"})
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "10.0.0.5:443"
	req.Header.Set("X-Forwarded-For", "8.8.8.8, 198.51.100.7, 173.245.48.10")

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = tp.Resolve(req)
	}
}
