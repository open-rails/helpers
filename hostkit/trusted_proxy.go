package hostkit

import (
	"context"
	"fmt"
	"net/http"
	"net/netip"
	"strings"

	"github.com/gin-gonic/gin"
)

// CloudflareRanges are Cloudflare's published egress ranges
// (https://www.cloudflare.com/ips/, IPv4 and IPv6). Hosts fronted by Cloudflare
// can pass WithCloudflareProxies(CloudflareRanges) to ParseTrustedProxies so
// CF-Connecting-IP and CF-IPCountry are honored strictly on verified Cloudflare
// hops and never from generic reverse proxies.
var CloudflareRanges = []string{
	"173.245.48.0/20",
	"103.21.244.0/22",
	"103.22.200.0/22",
	"103.31.4.0/22",
	"141.101.64.0/18",
	"108.162.192.0/18",
	"190.93.240.0/20",
	"188.114.96.0/20",
	"197.234.240.0/22",
	"198.41.128.0/17",
	"162.158.0.0/15",
	"104.16.0.0/13",
	"104.24.0.0/14",
	"172.64.0.0/13",
	"131.0.72.0/22",
	"2400:cb00::/32",
	"2606:4700::/32",
	"2803:f800::/32",
	"2405:b500::/32",
	"2405:8100::/32",
	"2a06:98c0::/29",
	"2c0f:f248::/32",
}

// TrustedProxy defines the trusted reverse-proxy boundary for a host.
//
// Construct it once at startup with ParseTrustedProxies and install its
// Middleware or GinMiddleware as an outer HTTP middleware so handlers see one
// canonical client IP, PeerTrusted, and CloudflareTrusted signal on the request
// context while preserving the original socket peer in r.RemoteAddr for
// downstream net/http engines (AuthKit, OpenRails, User Intelligence).
type TrustedProxy struct {
	prefixes    []netip.Prefix
	cloudflare  []netip.Prefix
	cidrStrings []string
}

type trustedProxyOptions struct {
	cloudflare []string
}

// TrustedProxyOption configures optional trust boundaries on TrustedProxy.
type TrustedProxyOption func(*trustedProxyOptions)

// WithCloudflareProxies declares Cloudflare edge IP/CIDR ranges whose
// CF-Connecting-IP and CF-IPCountry headers are authoritative. Only hosts
// fronted by Cloudflare (with origin ingress locked to Cloudflare or via
// declared reverse proxies) should set this option.
func WithCloudflareProxies(entries []string) TrustedProxyOption {
	return func(o *trustedProxyOptions) {
		o.cloudflare = append(o.cloudflare, entries...)
	}
}

type clientInfo struct {
	ip                netip.Addr
	peerTrusted       bool
	cloudflareTrusted bool
}

type clientInfoKey struct{}

// ParseTrustedProxies parses bare IPs (IPv4 or IPv6) and CIDR ranges into an
// immutable TrustedProxy boundary. Empty/whitespace-only entries are ignored;
// any invalid entry returns an error.
//
// Generic reverse proxies passed in entries are trusted only for right-to-left
// X-Forwarded-For walking. To honor Cloudflare's CF-Connecting-IP and
// CF-IPCountry headers, pass WithCloudflareProxies explicitly.
func ParseTrustedProxies(entries []string, opts ...TrustedProxyOption) (*TrustedProxy, error) {
	var cfg trustedProxyOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if len(entries) == 0 && len(cfg.cloudflare) == 0 {
		return &TrustedProxy{}, nil
	}

	cidrs := make([]string, 0, len(entries)+len(cfg.cloudflare))
	seenCIDRs := make(map[netip.Prefix]struct{}, len(entries)+len(cfg.cloudflare))

	parseList := func(kind string, rawList []string) ([]netip.Prefix, error) {
		if len(rawList) == 0 {
			return nil, nil
		}
		out := make([]netip.Prefix, 0, len(rawList))
		seen := make(map[netip.Prefix]struct{}, len(rawList))
		for _, raw := range rawList {
			entry := strings.TrimSpace(raw)
			if entry == "" {
				continue
			}
			prefix, err := parseTrustedEntry(entry)
			if err != nil {
				return nil, fmt.Errorf("hostkit: invalid %s %q: %w", kind, raw, err)
			}
			if _, dup := seen[prefix]; !dup {
				seen[prefix] = struct{}{}
				out = append(out, prefix)
			}
			if _, dup := seenCIDRs[prefix]; !dup {
				seenCIDRs[prefix] = struct{}{}
				cidrs = append(cidrs, prefix.String())
			}
		}
		return out, nil
	}

	prefixes, err := parseList("trusted proxy", entries)
	if err != nil {
		return nil, err
	}
	cloudflare, err := parseList("cloudflare proxy", cfg.cloudflare)
	if err != nil {
		return nil, err
	}

	return &TrustedProxy{
		prefixes:    prefixes,
		cloudflare:  cloudflare,
		cidrStrings: cidrs,
	}, nil
}

func parseTrustedEntry(entry string) (netip.Prefix, error) {
	if strings.Contains(entry, "/") {
		p, err := netip.ParsePrefix(entry)
		if err != nil {
			return netip.Prefix{}, err
		}
		return normalizePrefix(p), nil
	}
	addr, err := netip.ParseAddr(entry)
	if err != nil || addr.Zone() != "" {
		return netip.Prefix{}, fmt.Errorf("invalid IP address %q", entry)
	}
	addr = addr.Unmap()
	return netip.PrefixFrom(addr, addr.BitLen()), nil
}

func normalizePrefix(p netip.Prefix) netip.Prefix {
	addr := p.Addr()
	bits := p.Bits()
	if addr.Is4In6() && bits >= 96 {
		addr = addr.Unmap()
		bits -= 96
	}
	return netip.PrefixFrom(addr, bits).Masked()
}

// Empty reports whether no trusted proxy or Cloudflare ranges are configured.
func (tp *TrustedProxy) Empty() bool {
	return tp == nil || (len(tp.prefixes) == 0 && len(tp.cloudflare) == 0)
}

// CIDRStrings returns a copy of the normalized CIDR strings (generic proxies
// and configured Cloudflare ranges) for downstream components whose
// configuration accepts CIDR strings (such as Gin's SetTrustedProxies).
func (tp *TrustedProxy) CIDRStrings() []string {
	if tp == nil || len(tp.cidrStrings) == 0 {
		return nil
	}
	out := make([]string, len(tp.cidrStrings))
	copy(out, tp.cidrStrings)
	return out
}

// IsTrusted reports whether addr belongs to one of the configured trusted
// reverse-proxy or Cloudflare IPs/CIDRs. IPv4-mapped IPv6 addresses are
// normalized before matching.
func (tp *TrustedProxy) IsTrusted(addr netip.Addr) bool {
	return tp.isGenericTrusted(addr) || tp.IsCloudflare(addr)
}

// IsCloudflare reports whether addr belongs to one of the explicitly configured
// Cloudflare proxy ranges.
func (tp *TrustedProxy) IsCloudflare(addr netip.Addr) bool {
	if tp == nil || len(tp.cloudflare) == 0 || !addr.IsValid() {
		return false
	}
	addr = addr.Unmap().WithZone("")
	for _, p := range tp.cloudflare {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

func (tp *TrustedProxy) isGenericTrusted(addr netip.Addr) bool {
	if tp == nil || len(tp.prefixes) == 0 || !addr.IsValid() {
		return false
	}
	addr = addr.Unmap().WithZone("")
	for _, p := range tp.prefixes {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

// Resolve determines the canonical client IP and whether the immediate network
// peer (r.RemoteAddr) is a trusted proxy (generic or Cloudflare).
//
// When the immediate peer is a configured Cloudflare edge — or a generic
// trusted proxy whose right-to-left X-Forwarded-For walk reaches a configured
// Cloudflare edge — CF-Connecting-IP (validated as a public IP) takes
// precedence over X-Forwarded-For; without a valid public CF-Connecting-IP, the
// Cloudflare hop address is returned rather than walking untrusted XFF hops.
//
// When no Cloudflare hop is verified, generic trusted proxies walk
// X-Forwarded-For right-to-left across all header lines, stopping at the first
// untrusted hop (or malformed token), and never consult CF-Connecting-IP.
func (tp *TrustedProxy) Resolve(r *http.Request) (ip netip.Addr, peerTrusted bool) {
	info := tp.resolveInfo(r)
	return info.ip, info.peerTrusted
}

func (tp *TrustedProxy) resolveInfo(r *http.Request) clientInfo {
	if r == nil {
		return clientInfo{}
	}
	peerIP, _ := parseRemoteAddr(r.RemoteAddr)
	if !peerIP.IsValid() {
		return clientInfo{}
	}

	if tp.IsCloudflare(peerIP) {
		return clientInfo{
			ip:                cloudflareClientIP(r, peerIP),
			peerTrusted:       true,
			cloudflareTrusted: true,
		}
	}
	if !tp.isGenericTrusted(peerIP) {
		return clientInfo{ip: peerIP}
	}

	// Generic trusted proxy: scan X-Forwarded-For right-to-left with zero allocations.
	xffValues := r.Header["X-Forwarded-For"]
	var lastTrusted netip.Addr
	for i := len(xffValues) - 1; i >= 0; i-- {
		v := xffValues[i]
		if trimASCII(v) == "" {
			if lastTrusted.IsValid() {
				return clientInfo{ip: lastTrusted, peerTrusted: true}
			}
			return clientInfo{ip: peerIP, peerTrusted: true}
		}
		for {
			var token string
			idx := strings.LastIndexByte(v, ',')
			if idx >= 0 {
				token = v[idx+1:]
				v = v[:idx]
			} else {
				token = v
			}
			token = trimASCII(token)
			hopIP, ok := parseIPToken(token)
			if !ok {
				// Empty or malformed hop encountered while walking right-to-left:
				// fail closed so an attacker cannot skip past malformed slots.
				if lastTrusted.IsValid() {
					return clientInfo{ip: lastTrusted, peerTrusted: true}
				}
				return clientInfo{ip: peerIP, peerTrusted: true}
			}
			if tp.IsCloudflare(hopIP) {
				return clientInfo{
					ip:                cloudflareClientIP(r, hopIP),
					peerTrusted:       true,
					cloudflareTrusted: true,
				}
			}
			if !tp.isGenericTrusted(hopIP) {
				return clientInfo{ip: hopIP, peerTrusted: true}
			}
			lastTrusted = hopIP
			if idx < 0 {
				break
			}
		}
	}

	if lastTrusted.IsValid() {
		return clientInfo{ip: lastTrusted, peerTrusted: true}
	}
	return clientInfo{ip: peerIP, peerTrusted: true}
}

func cloudflareClientIP(r *http.Request, fallback netip.Addr) netip.Addr {
	if cfVals := r.Header["Cf-Connecting-Ip"]; len(cfVals) == 1 {
		token := trimASCII(cfVals[0])
		if token != "" && strings.IndexByte(token, '%') < 0 {
			if cfIP, err := netip.ParseAddr(token); err == nil {
				cfIP = cfIP.Unmap()
				if isPublicAddr(cfIP) {
					return cfIP
				}
			}
		}
	}
	return fallback
}

// Middleware returns standard net/http middleware that resolves (ClientIP,
// PeerTrusted, CloudflareTrusted) once per request and attaches them to the
// request context. It preserves r.RemoteAddr unchanged so downstream engines
// (AuthKit, OpenRails, User Intelligence) continue to see the genuine socket
// peer for proxy-trust checks such as X-Forwarded-Proto and edge headers.
func (tp *TrustedProxy) Middleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, tp.applyRequest(r))
		})
	}
}

// GinMiddleware returns Gin middleware performing the same single-pass
// resolution and context injection as Middleware without mutating r.RemoteAddr.
func (tp *TrustedProxy) GinMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Request = tp.applyRequest(c.Request)
		c.Next()
	}
}

func (tp *TrustedProxy) applyRequest(r *http.Request) *http.Request {
	if r == nil {
		return nil
	}
	info := tp.resolveInfo(r)
	ctx := context.WithValue(r.Context(), clientInfoKey{}, info)
	return r.WithContext(ctx)
}

// ClientIP returns the canonical client IP stored on ctx by TrustedProxy's
// middleware.
func ClientIP(ctx context.Context) (netip.Addr, bool) {
	if ctx == nil {
		return netip.Addr{}, false
	}
	info, ok := ctx.Value(clientInfoKey{}).(clientInfo)
	if !ok || !info.ip.IsValid() {
		return netip.Addr{}, false
	}
	return info.ip, true
}

// ClientIPString returns the string form of ClientIP(ctx), or "" when absent.
func ClientIPString(ctx context.Context) string {
	ip, ok := ClientIP(ctx)
	if !ok {
		return ""
	}
	return ip.String()
}

// PeerTrusted reports whether the immediate network peer was verified as a
// trusted proxy by TrustedProxy's middleware.
func PeerTrusted(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	info, ok := ctx.Value(clientInfoKey{}).(clientInfo)
	return ok && info.peerTrusted
}

// CloudflareTrusted reports whether TrustedProxy verified that the request
// arrived through a configured Cloudflare proxy hop (directly or immediately
// upstream of trusted reverse proxies).
func CloudflareTrusted(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	info, ok := ctx.Value(clientInfoKey{}).(clientInfo)
	return ok && info.cloudflareTrusted
}

// WithClientInfo stores resolved client IP and generic peer-trust metadata on
// ctx (with CloudflareTrusted false). Useful in unit tests that exercise
// downstream handlers without the middleware.
func WithClientInfo(ctx context.Context, ip netip.Addr, peerTrusted bool) context.Context {
	return WithCloudflareClientInfo(ctx, ip, peerTrusted, false)
}

// WithCloudflareClientInfo stores resolved client IP, peer-trust, and
// Cloudflare-trust metadata on ctx.
func WithCloudflareClientInfo(ctx context.Context, ip netip.Addr, peerTrusted, cloudflareTrusted bool) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if ip.IsValid() {
		ip = ip.Unmap().WithZone("")
	}
	if cloudflareTrusted {
		peerTrusted = true
	}
	return context.WithValue(ctx, clientInfoKey{}, clientInfo{
		ip:                ip,
		peerTrusted:       peerTrusted,
		cloudflareTrusted: cloudflareTrusted,
	})
}

// VisitorCountryCode returns the 2-letter uppercase ISO country code from
// Cloudflare's CF-IPCountry header strictly when CloudflareTrusted(r.Context())
// is true. Generic reverse proxies and untrusted peers always yield "".
// Cloudflare sentinel codes ("XX" unknown, "T1" Tor) are ignored.
func VisitorCountryCode(r *http.Request) string {
	if r == nil || !CloudflareTrusted(r.Context()) {
		return ""
	}
	return cloudflareCountryCode(r)
}

// VisitorCountryCode returns the 2-letter uppercase ISO country code from
// Cloudflare's CF-IPCountry header when r arrived through a verified Cloudflare
// hop in tp. If TrustedProxy's middleware already ran on r, it reuses the
// context metadata without re-resolving.
func (tp *TrustedProxy) VisitorCountryCode(r *http.Request) string {
	if r == nil {
		return ""
	}
	if info, ok := r.Context().Value(clientInfoKey{}).(clientInfo); ok {
		if !info.cloudflareTrusted {
			return ""
		}
		return cloudflareCountryCode(r)
	}
	if tp == nil || len(tp.cloudflare) == 0 {
		return ""
	}
	if !tp.resolveInfo(r).cloudflareTrusted {
		return ""
	}
	return cloudflareCountryCode(r)
}

func cloudflareCountryCode(r *http.Request) string {
	vals := r.Header["Cf-Ipcountry"]
	if len(vals) != 1 {
		return ""
	}
	if cc, ok := normalizeCountryCode(vals[0]); ok && cc != "XX" && cc != "T1" {
		return cc
	}
	return ""
}

func normalizeCountryCode(raw string) (string, bool) {
	s := trimASCII(raw)
	if len(s) != 2 {
		return "", false
	}
	a, b := s[0], s[1]
	if !isASCIILetter(a) || !isASCIILetter(b) {
		return "", false
	}
	if a >= 'A' && a <= 'Z' && b >= 'A' && b <= 'Z' {
		return s, true
	}
	var buf [2]byte
	buf[0] = toUpperASCII(a)
	buf[1] = toUpperASCII(b)
	return string(buf[:]), true
}

func isASCIILetter(c byte) bool {
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
}

func toUpperASCII(c byte) byte {
	if c >= 'a' && c <= 'z' {
		return c - ('a' - 'A')
	}
	return c
}

func parseRemoteAddr(remoteAddr string) (addr netip.Addr, hasPort bool) {
	s := trimASCII(remoteAddr)
	if s == "" {
		return netip.Addr{}, false
	}
	if ap, err := netip.ParseAddrPort(s); err == nil {
		return ap.Addr().Unmap().WithZone(""), true
	}
	if ip, err := netip.ParseAddr(s); err == nil {
		return ip.Unmap().WithZone(""), false
	}
	// Strip IPv6 brackets without port, e.g. "[::1]".
	if len(s) >= 2 && s[0] == '[' && s[len(s)-1] == ']' {
		if ip, err := netip.ParseAddr(s[1 : len(s)-1]); err == nil {
			return ip.Unmap().WithZone(""), false
		}
	}
	return netip.Addr{}, false
}

func parseIPToken(token string) (netip.Addr, bool) {
	if token == "" || strings.IndexByte(token, '%') >= 0 {
		return netip.Addr{}, false
	}
	if ip, err := netip.ParseAddr(token); err == nil {
		return ip.Unmap(), true
	}
	if ap, err := netip.ParseAddrPort(token); err == nil {
		return ap.Addr().Unmap(), true
	}
	if len(token) >= 2 && token[0] == '[' && token[len(token)-1] == ']' {
		if ip, err := netip.ParseAddr(token[1 : len(token)-1]); err == nil {
			return ip.Unmap(), true
		}
	}
	return netip.Addr{}, false
}

var (
	thisNetPrefix   = netip.MustParsePrefix("0.0.0.0/8")
	cgnatPrefix     = netip.MustParsePrefix("100.64.0.0/10")
	benchmarkPrefix = netip.MustParsePrefix("198.18.0.0/15")
	reservedPrefix  = netip.MustParsePrefix("240.0.0.0/4")
)

func isPublicAddr(a netip.Addr) bool {
	if !a.IsValid() {
		return false
	}
	a = a.Unmap().WithZone("")
	if !a.IsGlobalUnicast() {
		return false
	}
	if a.IsPrivate() || a.IsLoopback() || a.IsLinkLocalUnicast() || a.IsLinkLocalMulticast() || a.IsMulticast() || a.IsUnspecified() {
		return false
	}
	if a.Is4() && (thisNetPrefix.Contains(a) || cgnatPrefix.Contains(a) || benchmarkPrefix.Contains(a) || reservedPrefix.Contains(a)) {
		return false
	}
	return true
}

func trimASCII(s string) string {
	start := 0
	for start < len(s) && (s[start] == ' ' || s[start] == '\t' || s[start] == '\r' || s[start] == '\n') {
		start++
	}
	end := len(s)
	for end > start && (s[end-1] == ' ' || s[end-1] == '\t' || s[end-1] == '\r' || s[end-1] == '\n') {
		end--
	}
	return s[start:end]
}
