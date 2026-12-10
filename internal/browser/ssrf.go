package browser

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

var blockedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),   // Carrier-grade NAT (RFC 6598)
	netip.MustParsePrefix("127.0.0.0/8"),     // Loopback
	netip.MustParsePrefix("169.254.0.0/16"),  // Link-local / Cloud metadata
	netip.MustParsePrefix("172.16.0.0/12"),   // RFC 1918 private
	netip.MustParsePrefix("192.0.0.0/24"),    // IETF protocol assignments
	netip.MustParsePrefix("192.0.2.0/24"),    // TEST-NET-1
	netip.MustParsePrefix("192.168.0.0/16"),  // RFC 1918 private
	netip.MustParsePrefix("198.18.0.0/15"),   // Benchmark
	netip.MustParsePrefix("198.51.100.0/24"), // TEST-NET-2
	netip.MustParsePrefix("203.0.113.0/24"),  // TEST-NET-3
	netip.MustParsePrefix("224.0.0.0/4"),     // Multicast
	netip.MustParsePrefix("240.0.0.0/4"),     // Reserved
	netip.MustParsePrefix("::/128"),          // Unspecified
	netip.MustParsePrefix("::1/128"),         // Loopback
	netip.MustParsePrefix("fc00::/7"),        // Unique local
	netip.MustParsePrefix("fe80::/10"),       // Link-local
	netip.MustParsePrefix("ff00::/8"),        // Multicast
}

// ValidateURL enforces strict SSRF protection for browser navigation:
//   - Only http/https schemes are permitted (blocks file://, chrome://, data:, javascript:, etc.)
//   - Userinfo credentials in URLs are rejected
//   - Loopback, private RFC1918, link-local/metadata, CGNAT, and local hostnames are blocked
//     both for literal IPs and DNS-resolved IP addresses
//   - An exact scheme://host[:port] entry in allowedTestOrigins is permitted ONLY when explicitly
//     injected programmatically by unit/CI tests for local httptest servers (never in production).
func ValidateURL(ctx context.Context, rawURL string, allowedTestOrigins map[string]struct{}) (*url.URL, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return nil, fmt.Errorf("ssrf blocked: url is required")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("ssrf blocked: invalid url: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("ssrf blocked: scheme %q is not allowed (only http/https)", u.Scheme)
	}
	if u.User != nil {
		return nil, fmt.Errorf("ssrf blocked: url credentials are not allowed")
	}
	host := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(u.Hostname()), "."))
	if host == "" {
		return nil, fmt.Errorf("ssrf blocked: url host is required")
	}

	if len(allowedTestOrigins) > 0 {
		origin := normalizedOrigin(u)
		if _, ok := allowedTestOrigins[origin]; ok {
			return u, nil
		}
	}

	if isBlockedHostname(host) {
		return nil, fmt.Errorf("ssrf blocked: host %q is local or private", host)
	}

	if addr, err := netip.ParseAddr(host); err == nil {
		if !isPublicAddr(addr) {
			return nil, fmt.Errorf("ssrf blocked: ip address %s is not publicly routable", addr.String())
		}
		return u, nil
	}

	resolveCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupNetIP(resolveCtx, "ip", host)
	if err != nil {
		return nil, fmt.Errorf("ssrf blocked: dns lookup failed for %q: %w", host, err)
	}
	if len(addrs) == 0 {
		return nil, fmt.Errorf("ssrf blocked: host %q resolved to no IP addresses", host)
	}
	for _, addr := range addrs {
		if !isPublicAddr(addr) {
			return nil, fmt.Errorf("ssrf blocked: host %q resolved to private/loopback address %s", host, addr.String())
		}
	}
	return u, nil
}

func normalizedOrigin(u *url.URL) string {
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if port == "" {
		if scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	if strings.Contains(host, ":") {
		return fmt.Sprintf("%s://[%s]:%s", scheme, host, port)
	}
	return fmt.Sprintf("%s://%s:%s", scheme, host, port)
}

func isBlockedHostname(host string) bool {
	if host == "localhost" || host == "metadata" || host == "metadata.google.internal" || host == "ip6-localhost" || host == "ip6-loopback" {
		return true
	}
	for _, suffix := range []string{".localhost", ".local", ".internal", ".home.arpa", ".localdomain"} {
		if strings.HasSuffix(host, suffix) {
			return true
		}
	}
	return false
}

func isPublicAddr(addr netip.Addr) bool {
	if !addr.IsValid() {
		return false
	}
	addr = addr.Unmap()
	if addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsMulticast() || addr.IsUnspecified() || !addr.IsGlobalUnicast() {
		return false
	}
	for _, pfx := range blockedPrefixes {
		if pfx.Contains(addr) {
			return false
		}
	}
	return true
}
