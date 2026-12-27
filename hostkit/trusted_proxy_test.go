package hostkit_test

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/open-rails/helpers/hostkit"
)

func TestParseTrustedProxies(t *testing.T) {
	t.Parallel()

	tp, err := hostkit.ParseTrustedProxies(
		[]string{
			" 127.0.0.1 ",
			"10.0.0.0/8",
			"::1",
			"2001:db8::1/32",
			"::ffff:192.0.2.1",
			"127.0.0.1/32", // duplicate of bare 127.0.0.1
			"",
		},
		hostkit.WithCloudflareProxies([]string{"173.245.48.0/20", "173.245.48.0/20"}),
	)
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
		"173.245.48.0/20",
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
	if tp.IsCloudflare(netip.MustParseAddr("10.244.1.5")) {
		t.Error("expected 10.244.1.5 NOT to be Cloudflare")
	}
	if !tp.IsTrusted(netip.MustParseAddr("173.245.48.10")) || !tp.IsCloudflare(netip.MustParseAddr("173.245.48.10")) {
		t.Error("expected 173.245.48.10 to be trusted and Cloudflare")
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
	if _, err := hostkit.ParseTrustedProxies([]string{"fe80::1%eth0"}); err == nil {
		t.Fatal("expected error for zoned bare IPv6")
	}
	if _, err := hostkit.ParseTrustedProxies(nil, hostkit.WithCloudflareProxies([]string{"not-a-cidr"})); err == nil {
		t.Fatal("expected error for invalid Cloudflare proxy entry")
	}
	if _, err := hostkit.ParseTrustedProxies(nil, hostkit.WithCloudflareProxies(hostkit.CloudflareRanges)); err != nil {
		t.Fatalf("ParseTrustedProxies(CloudflareRanges): %v", err)
	}
}

func TestTrustedProxyResolve(t *testing.T) {
	t.Parallel()

	tp, err := hostkit.ParseTrustedProxies(
		[]string{"10.0.0.0/8", "::1"},
		hostkit.WithCloudflareProxies([]string{"173.245.48.0/20"}),
	)
	if err != nil {
		t.Fatalf("ParseTrustedProxies: %v", err)
	}

	tests := []struct {
		name           string
		remoteAddr     string
		xff            []string
		cfIP           []string
		wantIP         string
		wantTrusted    bool
		wantCloudflare bool
	}{
		{
			name:        "untrusted peer spoofing XFF and CF-Connecting-IP",
			remoteAddr:  "203.0.113.42:54321",
			xff:         []string{"1.2.3.4, 5.6.7.8"},
			cfIP:        []string{"9.9.9.9"},
			wantIP:      "203.0.113.42",
			wantTrusted: false,
		},
		{
			name:        "generic trusted proxy with single client in XFF",
			remoteAddr:  "10.0.0.5:443",
			xff:         []string{"198.51.100.7"},
			cfIP:        []string{"9.9.9.9"}, // ignored without Cloudflare hop
			wantIP:      "198.51.100.7",
			wantTrusted: true,
		},
		{
			name:        "generic trusted proxy without XFF ignores spoofed CF-Connecting-IP",
			remoteAddr:  "10.0.0.5:443",
			cfIP:        []string{"198.51.100.99"},
			wantIP:      "10.0.0.5",
			wantTrusted: true,
		},
		{
			name:        "generic trusted proxy with only generic hops ignores spoofed CF-Connecting-IP",
			remoteAddr:  "10.0.0.5:443",
			xff:         []string{"10.0.0.1, 10.0.0.2"},
			cfIP:        []string{"198.51.100.99"},
			wantIP:      "10.0.0.1",
			wantTrusted: true,
		},
		{
			name:           "direct Cloudflare peer prefers CF-Connecting-IP over forged XFF",
			remoteAddr:     "173.245.48.10:443",
			xff:            []string{"8.8.8.8, 173.245.48.99"},
			cfIP:           []string{"198.51.100.99"},
			wantIP:         "198.51.100.99",
			wantTrusted:    true,
			wantCloudflare: true,
		},
		{
			name:           "direct Cloudflare peer without CF-Connecting-IP keeps Cloudflare peer IP instead of walking XFF",
			remoteAddr:     "173.245.48.10:443",
			xff:            []string{"8.8.8.8"},
			wantIP:         "173.245.48.10",
			wantTrusted:    true,
			wantCloudflare: true,
		},
		{
			name:           "direct Cloudflare peer rejects non-public CF-Connecting-IP",
			remoteAddr:     "173.245.48.10:443",
			cfIP:           []string{"10.0.0.99"},
			wantIP:         "173.245.48.10",
			wantTrusted:    true,
			wantCloudflare: true,
		},
		{
			name:           "direct Cloudflare peer rejects multiple conflicting CF-Connecting-IP lines",
			remoteAddr:     "173.245.48.10:443",
			cfIP:           []string{"198.51.100.1", "198.51.100.2"},
			wantIP:         "173.245.48.10",
			wantTrusted:    true,
			wantCloudflare: true,
		},
		{
			name:           "generic trusted proxy behind Cloudflare honors CF-Connecting-IP over XFF",
			remoteAddr:     "10.0.0.5:443",
			xff:            []string{"8.8.8.8, 198.51.100.7, 173.245.48.10"},
			cfIP:           []string{"2001:db8:abcd::1"},
			wantIP:         "2001:db8:abcd::1",
			wantTrusted:    true,
			wantCloudflare: true,
		},
		{
			name:           "multiple XFF lines reaching Cloudflare hop behind generic proxies",
			remoteAddr:     "10.0.0.5:443",
			xff:            []string{"8.8.8.8, 198.51.100.7", "173.245.48.10, 10.0.0.2"},
			cfIP:           []string{"198.51.100.44"},
			wantIP:         "198.51.100.44",
			wantTrusted:    true,
			wantCloudflare: true,
		},
		{
			name:        "multiple XFF lines stopping at client hop ahead of Cloudflare IP",
			remoteAddr:  "10.0.0.5:443",
			xff:         []string{"173.245.48.10, 198.51.100.7", "10.0.0.2"},
			cfIP:        []string{"1.1.1.1"}, // attacker forged 173.245.48.10 to the left of real client IP
			wantIP:      "198.51.100.7",
			wantTrusted: true,
		},
		{
			name:        "malformed XFF token stops walking left",
			remoteAddr:  "10.0.0.5:443",
			xff:         []string{"173.245.48.10, garbage-token, 10.0.0.2"},
			cfIP:        []string{"198.51.100.7"},
			wantIP:      "10.0.0.2",
			wantTrusted: true,
		},
		{
			name:        "empty XFF slot fails closed instead of walking left",
			remoteAddr:  "10.0.0.5:443",
			xff:         []string{"173.245.48.10, , 10.0.0.2"},
			cfIP:        []string{"198.51.100.7"},
			wantIP:      "10.0.0.2",
			wantTrusted: true,
		},
		{
			name:        "empty trailing XFF header line fails closed",
			remoteAddr:  "10.0.0.5:443",
			xff:         []string{"173.245.48.10", ""},
			cfIP:        []string{"198.51.100.7"},
			wantIP:      "10.0.0.5",
			wantTrusted: true,
		},
		{
			name:        "zoned IPv6 hop in XFF is rejected fail-closed",
			remoteAddr:  "10.0.0.5:443",
			xff:         []string{"2001:db8::1%spoof, 10.0.0.2"},
			wantIP:      "10.0.0.2",
			wantTrusted: true,
		},
		{
			name:           "direct Cloudflare peer rejects zoned CF-Connecting-IP",
			remoteAddr:     "173.245.48.10:443",
			cfIP:           []string{"2001:db8::1%spoof"},
			wantIP:         "173.245.48.10",
			wantTrusted:    true,
			wantCloudflare: true,
		},
		{
			name:           "direct Cloudflare peer rejects CF-Connecting-IP with port",
			remoteAddr:     "173.245.48.10:443",
			cfIP:           []string{"198.51.100.99:443"},
			wantIP:         "173.245.48.10",
			wantTrusted:    true,
			wantCloudflare: true,
		},
		{
			name:           "direct Cloudflare peer rejects CGNAT and IPv4-mapped private CF-Connecting-IP",
			remoteAddr:     "173.245.48.10:443",
			cfIP:           []string{"::ffff:127.0.0.1"},
			wantIP:         "173.245.48.10",
			wantTrusted:    true,
			wantCloudflare: true,
		},
		{
			name:        "bracketed IPv6 without port in XFF",
			remoteAddr:  "10.0.0.5:443",
			xff:         []string{"[2001:db8::42]"},
			wantIP:      "2001:db8::42",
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
			for _, v := range tc.cfIP {
				req.Header.Add("CF-Connecting-IP", v)
			}

			ip, trusted := tp.Resolve(req)
			if trusted != tc.wantTrusted {
				t.Errorf("peerTrusted = %v, want %v", trusted, tc.wantTrusted)
			}
			if ip.String() != tc.wantIP {
				t.Errorf("ip = %q, want %q", ip.String(), tc.wantIP)
			}

			var ctxCF bool
			h := tp.Middleware()(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				ctxCF = hostkit.CloudflareTrusted(r.Context())
				if r.RemoteAddr != tc.remoteAddr {
					t.Errorf("RemoteAddr mutated to %q, want preserved %q", r.RemoteAddr, tc.remoteAddr)
				}
			}))
			h.ServeHTTP(httptest.NewRecorder(), req)
			if ctxCF != tc.wantCloudflare {
				t.Errorf("CloudflareTrusted = %v, want %v", ctxCF, tc.wantCloudflare)
			}
		})
	}
}

func TestTrustedProxyMiddlewarePreservesRemoteAddrAndScopesCountryCode(t *testing.T) {
	t.Parallel()

	tp, err := hostkit.ParseTrustedProxies(
		[]string{"10.0.0.0/8"},
		hostkit.WithCloudflareProxies([]string{"173.245.48.0/20"}),
	)
	if err != nil {
		t.Fatalf("ParseTrustedProxies: %v", err)
	}

	var gotIP string
	var gotTrusted bool
	var gotCF bool
	var gotRemoteAddr string
	var gotCountry string

	h := tp.Middleware()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotIP = hostkit.ClientIPString(r.Context())
		gotTrusted = hostkit.PeerTrusted(r.Context())
		gotCF = hostkit.CloudflareTrusted(r.Context())
		gotRemoteAddr = r.RemoteAddr
		gotCountry = hostkit.VisitorCountryCode(r)
		w.WriteHeader(http.StatusOK)
	}))

	// 1. Generic trusted proxy (non-Cloudflare) preserves RemoteAddr and drops spoofed CF/Vercel country headers.
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "10.0.0.5:1234"
	req.Header.Set("X-Forwarded-For", "198.51.100.88")
	req.Header.Set("CF-IPCountry", "jp")
	req.Header.Set("X-Vercel-IP-Country", "us")
	h.ServeHTTP(httptest.NewRecorder(), req)

	if gotIP != "198.51.100.88" || !gotTrusted || gotCF || gotCountry != "" {
		t.Fatalf("generic proxy req: ip=%q trusted=%v cf=%v country=%q", gotIP, gotTrusted, gotCF, gotCountry)
	}
	if gotRemoteAddr != "10.0.0.5:1234" {
		t.Fatalf("RemoteAddr = %q, want original socket peer 10.0.0.5:1234", gotRemoteAddr)
	}
	if direct := tp.VisitorCountryCode(req); direct != "" {
		t.Fatalf("tp.VisitorCountryCode(generic proxy) = %q, want empty", direct)
	}

	// 2. Cloudflare hop behind generic proxy honors CF-IPCountry and preserves RemoteAddr.
	reqCF := httptest.NewRequest(http.MethodGet, "/", nil)
	reqCF.RemoteAddr = "10.0.0.5:1234"
	reqCF.Header.Set("X-Forwarded-For", "198.51.100.88, 173.245.48.10")
	reqCF.Header.Set("CF-Connecting-IP", "198.51.100.88")
	reqCF.Header.Set("CF-IPCountry", "jp")
	h.ServeHTTP(httptest.NewRecorder(), reqCF)

	if gotIP != "198.51.100.88" || !gotTrusted || !gotCF || gotCountry != "JP" {
		t.Fatalf("cloudflare req: ip=%q trusted=%v cf=%v country=%q", gotIP, gotTrusted, gotCF, gotCountry)
	}
	if gotRemoteAddr != "10.0.0.5:1234" {
		t.Fatalf("RemoteAddr = %q, want original socket peer 10.0.0.5:1234", gotRemoteAddr)
	}
	if direct := tp.VisitorCountryCode(reqCF); direct != "JP" {
		t.Fatalf("tp.VisitorCountryCode(cloudflare) = %q, want JP", direct)
	}

	// 3. Untrusted peer spoofing CF-IPCountry and X-Vercel-IP-Country.
	req2 := httptest.NewRequest(http.MethodGet, "/", nil)
	req2.RemoteAddr = "203.0.113.55:9999"
	req2.Header.Set("X-Forwarded-For", "1.2.3.4")
	req2.Header.Set("CF-IPCountry", "US")
	req2.Header.Set("X-Vercel-IP-Country", "US")
	h.ServeHTTP(httptest.NewRecorder(), req2)

	if gotIP != "203.0.113.55" || gotTrusted || gotCF || gotCountry != "" {
		t.Fatalf("untrusted req: ip=%q trusted=%v cf=%v country=%q", gotIP, gotTrusted, gotCF, gotCountry)
	}

	// 4. Cloudflare sentinel XX/T1 does NOT fall through to client-supplied X-Vercel-IP-Country.
	for _, sentinel := range []string{"XX", "T1"} {
		req3 := httptest.NewRequest(http.MethodGet, "/", nil)
		req3.RemoteAddr = "173.245.48.10:443"
		req3.Header.Set("CF-Connecting-IP", "198.51.100.99")
		req3.Header.Set("CF-IPCountry", sentinel)
		req3.Header.Set("X-Vercel-IP-Country", "de")
		h.ServeHTTP(httptest.NewRecorder(), req3)
		if gotCountry != "" {
			t.Fatalf("sentinel %s country = %q, want empty", sentinel, gotCountry)
		}
	}

	// 5. Multiple conflicting CF-IPCountry headers are rejected.
	req4 := httptest.NewRequest(http.MethodGet, "/", nil)
	req4.RemoteAddr = "173.245.48.10:443"
	req4.Header.Add("CF-IPCountry", "JP")
	req4.Header.Add("CF-IPCountry", "US")
	h.ServeHTTP(httptest.NewRecorder(), req4)
	if gotCountry != "" {
		t.Fatalf("multi CF-IPCountry = %q, want empty", gotCountry)
	}
}

func TestTrustedProxyGinMiddlewarePreservesRemoteAddr(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	tp, err := hostkit.ParseTrustedProxies([]string{"10.0.0.0/8"})
	if err != nil {
		t.Fatalf("ParseTrustedProxies: %v", err)
	}

	r := gin.New()
	if err := r.SetTrustedProxies(tp.CIDRStrings()); err != nil {
		t.Fatalf("SetTrustedProxies: %v", err)
	}
	r.Use(tp.GinMiddleware())
	r.GET("/ip", func(c *gin.Context) {
		ip, ok := hostkit.ClientIP(c.Request.Context())
		if !ok {
			t.Error("expected ClientIP on context")
		}
		if !hostkit.PeerTrusted(c.Request.Context()) {
			t.Error("expected PeerTrusted true")
		}
		if hostkit.CloudflareTrusted(c.Request.Context()) {
			t.Error("expected CloudflareTrusted false for generic proxy")
		}
		if c.Request.RemoteAddr != "10.1.1.1:5000" {
			t.Errorf("RemoteAddr = %q, want preserved socket peer 10.1.1.1:5000", c.Request.RemoteAddr)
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
	tp, _ := hostkit.ParseTrustedProxies(
		[]string{"10.0.0.0/8"},
		hostkit.WithCloudflareProxies([]string{"173.245.48.0/20"}),
	)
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
	tp, _ := hostkit.ParseTrustedProxies(
		[]string{"10.0.0.0/8"},
		hostkit.WithCloudflareProxies([]string{"173.245.48.0/20"}),
	)
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "10.0.0.5:443"
	req.Header.Set("X-Forwarded-For", "8.8.8.8, 198.51.100.7, 10.0.0.2")

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = tp.Resolve(req)
	}
}

func BenchmarkTrustedProxyResolveCloudflare(b *testing.B) {
	tp, _ := hostkit.ParseTrustedProxies(
		[]string{"10.0.0.0/8"},
		hostkit.WithCloudflareProxies([]string{"173.245.48.0/20"}),
	)
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "10.0.0.5:443"
	req.Header.Set("X-Forwarded-For", "8.8.8.8, 173.245.48.10")
	req.Header.Set("CF-Connecting-IP", "198.51.100.99")

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = tp.Resolve(req)
	}
}
