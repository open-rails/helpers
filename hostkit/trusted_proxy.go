package hostkit

import (
	"context"
	"fmt"
	"net/http"
	"net/netip"
	"strings"

	"github.com/gin-gonic/gin"
)

// TrustedProxy defines the trusted reverse-proxy boundary for a host.
//
// Construct it once at startup with ParseTrustedProxies and install its
// Middleware or GinMiddleware as the outermost HTTP middleware so every
// downstream handler and embedded net/http engine sees one canonical client IP,
// normalized RemoteAddr, and verified PeerTrusted signal.
type TrustedProxy struct {
	prefixes    []netip.Prefix
	cidrStrings []string
}

type clientInfo struct {
	ip          netip.Addr
	peerTrusted bool
}

type clientInfoKey struct{}

// ParseTrustedProxies parses bare IPs (IPv4 or IPv6) and CIDR ranges into an
// immutable TrustedProxy boundary. Empty/whitespace-only entries are ignored;
// any invalid entry returns an error.
func ParseTrustedProxies(entries []string) (*TrustedProxy, error) {
	if len(entries) == 0 {
		return &TrustedProxy{}, nil
	}

	prefixes := make([]netip.Prefix, 0, len(entries))
	cidrs := make([]string, 0, len(entries))
	seen := make(map[netip.Prefix]struct{}, len(entries))

	for _, raw := range entries {
		entry := strings.TrimSpace(raw)
		if entry == "" {
			continue
		}

		prefix, err := parseTrustedEntry(entry)
		if err != nil {
			return nil, fmt.Errorf("hostkit: invalid trusted proxy %q: %w", raw, err)
		}
		if _, dup := seen[prefix]; dup {
			continue
		}
		seen[prefix] = struct{}{}
		prefixes = append(prefixes, prefix)
		cidrs = append(cidrs, prefix.String())
	}

	return &TrustedProxy{
		prefixes:    prefixes,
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
	if err != nil {
		return netip.Prefix{}, err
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

// Empty reports whether no trusted proxy ranges are configured.
func (tp *TrustedProxy) Empty() bool {
	return tp == nil || len(tp.prefixes) == 0
}

// CIDRStrings returns a copy of the normalized CIDR strings for downstream
// components whose configuration still accepts CIDR strings.
func (tp *TrustedProxy) CIDRStrings() []string {
	if tp == nil || len(tp.cidrStrings) == 0 {
		return nil
	}
	out := make([]string, len(tp.cidrStrings))
	copy(out, tp.cidrStrings)
	return out
}

// IsTrusted reports whether addr belongs to one of the configured trusted
// proxy IPs or CIDRs. IPv4-mapped IPv6 addresses are normalized before matching.
func (tp *TrustedProxy) IsTrusted(addr netip.Addr) bool {
	if tp == nil || len(tp.prefixes) == 0 || !addr.IsValid() {
		return false
	}
	addr = addr.Unmap()
	for _, p := range tp.prefixes {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

// Resolve determines the canonical client IP and whether the immediate network
// peer (r.RemoteAddr) is a trusted proxy.
//
// Forwarded headers (X-Forwarded-For, CF-Connecting-IP) are consulted ONLY when
// peerTrusted is true. X-Forwarded-For is scanned right-to-left across all
// header values, stopping at the first untrusted hop. If X-Forwarded-For is
// absent or contains only trusted proxies, CF-Connecting-IP is consulted before
// falling back to the leftmost trusted hop or immediate peer.
func (tp *TrustedProxy) Resolve(r *http.Request) (ip netip.Addr, peerTrusted bool) {
	if r == nil {
		return netip.Addr{}, false
	}
	peerIP, _ := parseRemoteAddr(r.RemoteAddr)
	if !peerIP.IsValid() {
		return netip.Addr{}, false
	}
	if !tp.IsTrusted(peerIP) {
		return peerIP, false
	}

	// Peer is trusted: scan X-Forwarded-For right-to-left with zero allocations.
	xffValues := r.Header["X-Forwarded-For"]
	var lastTrusted netip.Addr
	sawInvalid := false
	for i := len(xffValues) - 1; i >= 0 && !sawInvalid; i-- {
		v := xffValues[i]
		for len(v) > 0 {
			var token string
			if idx := strings.LastIndexByte(v, ','); idx >= 0 {
				token = v[idx+1:]
				v = v[:idx]
			} else {
				token = v
				v = ""
			}
			token = trimASCII(token)
			if token == "" {
				continue
			}
			hopIP, ok := parseIPToken(token)
			if !ok {
				// Malformed hop encountered while walking right-to-left: stop
				// walking so an attacker cannot inject garbage to skip hops.
				sawInvalid = true
				break
			}
			if !tp.IsTrusted(hopIP) {
				return hopIP, true
			}
			lastTrusted = hopIP
		}
	}

	if sawInvalid {
		if lastTrusted.IsValid() {
			return lastTrusted, true
		}
		return peerIP, true
	}

	// XFF was absent or contained only trusted proxies: consult CF-Connecting-IP.
	if cfVals := r.Header["Cf-Connecting-Ip"]; len(cfVals) > 0 {
		if cfIP, ok := parseIPToken(trimASCII(cfVals[0])); ok {
			return cfIP, true
		}
	}

	if lastTrusted.IsValid() {
		return lastTrusted, true
	}
	return peerIP, true
}

// Middleware returns standard net/http middleware that resolves (clientIP,
// peerTrusted) once per request, attaches both to the request context, and
// normalizes r.RemoteAddr to the resolved client IP so downstream net/http
// engines (ContentKit, AuthKit, OpenRails) observe the canonical client address.
func (tp *TrustedProxy) Middleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, tp.applyRequest(r))
		})
	}
}

// GinMiddleware returns Gin middleware performing the same single-pass
// resolution, context injection, and RemoteAddr normalization as Middleware.
func (tp *TrustedProxy) GinMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Request = tp.applyRequest(c.Request)
		c.Next()
	}
}

func (tp *TrustedProxy) applyRequest(r *http.Request) *http.Request {
	ip, trusted := tp.Resolve(r)
	ctx := context.WithValue(r.Context(), clientInfoKey{}, clientInfo{
		ip:          ip,
		peerTrusted: trusted,
	})
	r2 := r.WithContext(ctx)
	if ip.IsValid() {
		// Preserve the existing RemoteAddr when it is already a canonical
		// host:port for the resolved IP (avoids formatting on direct peers).
		if peerIP, hasPort := parseRemoteAddr(r.RemoteAddr); !hasPort || peerIP != ip || strings.Contains(r.RemoteAddr, "::ffff:") {
			r2.RemoteAddr = netip.AddrPortFrom(ip, 0).String()
		}
	}
	return r2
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
// trusted proxy by TrustedProxy's middleware. Downstream code should gate
// proxy-injected metadata headers (such as CF-IPCountry) on this check.
func PeerTrusted(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	info, ok := ctx.Value(clientInfoKey{}).(clientInfo)
	return ok && info.peerTrusted
}

// WithClientInfo stores resolved client IP and peer-trust metadata on ctx.
// Useful in unit tests that exercise downstream handlers without the middleware.
func WithClientInfo(ctx context.Context, ip netip.Addr, peerTrusted bool) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if ip.IsValid() {
		ip = ip.Unmap()
	}
	return context.WithValue(ctx, clientInfoKey{}, clientInfo{
		ip:          ip,
		peerTrusted: peerTrusted,
	})
}

// VisitorCountryCode returns the 2-letter uppercase ISO country code from
// CDN/edge headers (CF-IPCountry, then X-Vercel-IP-Country) strictly when
// PeerTrusted(r.Context()) is true. Untrusted peers always yield "".
// Cloudflare sentinel codes ("XX" unknown, "T1" Tor) are ignored.
func VisitorCountryCode(r *http.Request) string {
	if r == nil || !PeerTrusted(r.Context()) {
		return ""
	}
	if vals := r.Header["Cf-Ipcountry"]; len(vals) > 0 {
		if cc, ok := normalizeCountryCode(vals[0]); ok && cc != "XX" && cc != "T1" {
			return cc
		}
	}
	if vals := r.Header["X-Vercel-Ip-Country"]; len(vals) > 0 {
		if cc, ok := normalizeCountryCode(vals[0]); ok {
			return cc
		}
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
		return ap.Addr().Unmap(), true
	}
	if ip, err := netip.ParseAddr(s); err == nil {
		return ip.Unmap(), false
	}
	// Strip IPv6 brackets without port, e.g. "[::1]".
	if len(s) >= 2 && s[0] == '[' && s[len(s)-1] == ']' {
		if ip, err := netip.ParseAddr(s[1 : len(s)-1]); err == nil {
			return ip.Unmap(), false
		}
	}
	return netip.Addr{}, false
}

func parseIPToken(token string) (netip.Addr, bool) {
	if token == "" {
		return netip.Addr{}, false
	}
	if ip, err := netip.ParseAddr(token); err == nil {
		return ip.Unmap(), true
	}
	if ap, err := netip.ParseAddrPort(token); err == nil {
		return ap.Addr().Unmap(), true
	}
	return netip.Addr{}, false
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
