package tools

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/local/new-agent/internal/provider"
	"github.com/local/new-agent/internal/review"
)

const (
	httpFetchTotalTimeout = 20 * time.Second
	httpFetchDialTimeout  = 5 * time.Second
	httpFetchMaxRedirects = 5
)

var httpFetchBlockedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),       // Unspecified / current network
	netip.MustParsePrefix("10.0.0.0/8"),      // RFC 1918 private
	netip.MustParsePrefix("100.64.0.0/10"),   // CGNAT (RFC 6598)
	netip.MustParsePrefix("127.0.0.0/8"),     // Loopback
	netip.MustParsePrefix("169.254.0.0/16"),  // Link-local & cloud metadata
	netip.MustParsePrefix("172.16.0.0/12"),   // RFC 1918 private
	netip.MustParsePrefix("192.0.0.0/24"),    // IETF protocol assignments
	netip.MustParsePrefix("192.0.2.0/24"),    // TEST-NET-1
	netip.MustParsePrefix("192.88.99.0/24"),  // 6to4 relay anycast
	netip.MustParsePrefix("192.168.0.0/16"),  // RFC 1918 private
	netip.MustParsePrefix("198.18.0.0/15"),   // Benchmarking
	netip.MustParsePrefix("198.51.100.0/24"), // TEST-NET-2
	netip.MustParsePrefix("203.0.113.0/24"),  // TEST-NET-3
	netip.MustParsePrefix("224.0.0.0/4"),     // Multicast
	netip.MustParsePrefix("240.0.0.0/4"),     // Reserved
	netip.MustParsePrefix("255.255.255.255/32"),
	netip.MustParsePrefix("::/128"),         // Unspecified
	netip.MustParsePrefix("::1/128"),        // Loopback
	netip.MustParsePrefix("64:ff9b::/96"),   // NAT64 well-known prefix
	netip.MustParsePrefix("64:ff9b:1::/48"), // NAT64 local-use
	netip.MustParsePrefix("100::/64"),       // Discard-only
	netip.MustParsePrefix("2001::/32"),      // Teredo
	netip.MustParsePrefix("2001:db8::/32"),  // Documentation
	netip.MustParsePrefix("fc00::/7"),       // Unique local
	netip.MustParsePrefix("fe80::/10"),      // Link-local
	netip.MustParsePrefix("ff00::/8"),       // Multicast
}

type httpFetchTool struct {
	// Optional test-only hooks for deterministic DNS rebinding & TLS SNI verification.
	resolver      func(ctx context.Context, host string) ([]netip.Addr, error)
	dialer        func(ctx context.Context, network, addr string) (net.Conn, error)
	tlsConfigHook func(base *tls.Config) *tls.Config
	timeout       time.Duration
	maxBytes      int64
}

// SetHTTPFetchTransportForTest supplies controlled DNS and network I/O while
// keeping the HTTP tool's address validation and redirect checks active.
func (r *Runner) SetHTTPFetchTransportForTest(
	resolve func(context.Context, string) ([]netip.Addr, error),
	dial func(context.Context, string, string) (net.Conn, error),
) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if tool, ok := r.tools["http_fetch"].(*httpFetchTool); ok {
		tool.resolver = resolve
		tool.dialer = dial
	}
}

func newHTTPFetchTool() *httpFetchTool {
	return &httpFetchTool{
		timeout:  httpFetchTotalTimeout,
		maxBytes: MaxToolOutputBytes,
	}
}

func (t *httpFetchTool) IsHeavy() bool { return false }

func (t *httpFetchTool) Definition() provider.ToolDef {
	return provider.ToolDef{
		Name:        "http_fetch",
		Description: "Fetch a public HTTP/HTTPS URL (GET) with strict SSRF, DNS-rebinding, redirect, timeout, and byte-size protections.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"url": map[string]any{"type": "string"},
			},
			"required": []string{"url"},
		},
	}
}

func (t *httpFetchTool) lookupAddrs(ctx context.Context, host string) ([]netip.Addr, error) {
	if t.resolver != nil {
		return t.resolver(ctx, host)
	}
	resolveCtx, cancel := context.WithTimeout(ctx, httpFetchDialTimeout)
	defer cancel()
	return net.DefaultResolver.LookupNetIP(resolveCtx, "ip", host)
}

func sanitizeHTTPFetchErr(prefix string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%s: %w", prefix, context.DeadlineExceeded)
	}
	var uerr *url.Error
	if errors.As(err, &uerr) && uerr.Err != nil {
		inner := review.RedactSecrets(uerr.Err.Error())
		if prefix != "" {
			return fmt.Errorf("%s: %s", prefix, inner)
		}
		if uerr.Op != "" {
			return fmt.Errorf("http %s failed: %s", uerr.Op, inner)
		}
		return errors.New(inner)
	}
	safe := review.RedactSecrets(err.Error())
	if prefix != "" {
		return fmt.Errorf("%s: %s", prefix, safe)
	}
	return errors.New(safe)
}

func (t *httpFetchTool) validateURLAndResolve(ctx context.Context, rawURL string) (*url.URL, netip.Addr, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return nil, netip.Addr{}, fmt.Errorf("ssrf blocked: url is required")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, netip.Addr{}, sanitizeHTTPFetchErr("ssrf blocked: invalid url", err)
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if scheme != "http" && scheme != "https" {
		return nil, netip.Addr{}, fmt.Errorf("ssrf blocked: scheme %q is not allowed (only http/https)", u.Scheme)
	}
	if u.User != nil {
		return nil, netip.Addr{}, fmt.Errorf("ssrf blocked: url credentials are not allowed")
	}
	host := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(u.Hostname()), "."))
	if host == "" {
		return nil, netip.Addr{}, fmt.Errorf("ssrf blocked: url host is required")
	}
	if isBlockedFetchHostname(host) {
		return nil, netip.Addr{}, fmt.Errorf("ssrf blocked: host %q is local or private", host)
	}

	if addr, perr := netip.ParseAddr(host); perr == nil {
		addr = addr.Unmap()
		if !isPublicFetchAddr(addr) {
			return nil, netip.Addr{}, fmt.Errorf("ssrf blocked: ip address %s is not publicly routable", addr.String())
		}
		return u, addr, nil
	}

	addrs, err := t.lookupAddrs(ctx, host)
	if err != nil {
		return nil, netip.Addr{}, fmt.Errorf("ssrf blocked: dns lookup failed for %q: %w", host, err)
	}
	if len(addrs) == 0 {
		return nil, netip.Addr{}, fmt.Errorf("ssrf blocked: host %q resolved to no IP addresses", host)
	}
	var selected netip.Addr
	for _, a := range addrs {
		a = a.Unmap()
		if !isPublicFetchAddr(a) {
			return nil, netip.Addr{}, fmt.Errorf("ssrf blocked: host %q resolved to blocked address %s", host, a.String())
		}
		if !selected.IsValid() {
			selected = a
		}
	}
	return u, selected, nil
}

func (t *httpFetchTool) dialValidated(ctx context.Context, network, address string) (net.Conn, string, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, "", fmt.Errorf("ssrf blocked: invalid dial address %q", address)
	}
	origHost := strings.TrimSuffix(strings.TrimSpace(host), ".")
	cleanHost := strings.ToLower(origHost)
	if cleanHost == "" || isBlockedFetchHostname(cleanHost) {
		return nil, "", fmt.Errorf("ssrf blocked: host %q is local or private", cleanHost)
	}

	var selected netip.Addr
	if addr, perr := netip.ParseAddr(cleanHost); perr == nil {
		addr = addr.Unmap()
		if !isPublicFetchAddr(addr) {
			return nil, "", fmt.Errorf("ssrf blocked: ip address %s is not publicly routable", addr.String())
		}
		selected = addr
	} else {
		addrs, lerr := t.lookupAddrs(ctx, cleanHost)
		if lerr != nil {
			return nil, "", fmt.Errorf("ssrf blocked: dns lookup failed for %q: %w", cleanHost, lerr)
		}
		if len(addrs) == 0 {
			return nil, "", fmt.Errorf("ssrf blocked: host %q resolved to no IP addresses", cleanHost)
		}
		for _, a := range addrs {
			a = a.Unmap()
			if !isPublicFetchAddr(a) {
				return nil, "", fmt.Errorf("ssrf blocked: host %q resolved to blocked address %s", cleanHost, a.String())
			}
			if !selected.IsValid() {
				selected = a
			}
		}
	}

	targetAddr := net.JoinHostPort(selected.String(), port)
	dialFn := t.dialer
	if dialFn == nil {
		d := &net.Dialer{Timeout: httpFetchDialTimeout, KeepAlive: 15 * time.Second}
		dialFn = d.DialContext
	}
	conn, err := dialFn(ctx, network, targetAddr)
	if err != nil {
		return nil, "", err
	}
	return conn, origHost, nil
}

func (t *httpFetchTool) Execute(ctx context.Context, _ ToolContext, argsJSON string) (ToolResult, error) {
	var args struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
		return ToolResult{}, fmt.Errorf("invalid args: %w", err)
	}

	parsedURL, _, err := t.validateURLAndResolve(ctx, args.URL)
	if err != nil {
		return ToolResult{}, err
	}

	timeout := t.timeout
	if timeout <= 0 {
		timeout = httpFetchTotalTimeout
	}
	maxBytes := t.maxBytes
	if maxBytes <= 0 {
		maxBytes = MaxToolOutputBytes
	}

	transport := &http.Transport{
		// Explicitly nil Proxy prevents HTTP_PROXY/HTTPS_PROXY bypasses of SSRF checks.
		Proxy:                 nil,
		DisableKeepAlives:     true,
		TLSHandshakeTimeout:   httpFetchDialTimeout,
		ResponseHeaderTimeout: timeout,
		DialContext: func(dctx context.Context, network, addr string) (net.Conn, error) {
			conn, _, derr := t.dialValidated(dctx, network, addr)
			return conn, derr
		},
		DialTLSContext: func(dctx context.Context, network, addr string) (net.Conn, error) {
			rawConn, serverName, derr := t.dialValidated(dctx, network, addr)
			if derr != nil {
				return nil, derr
			}
			tlsCfg := &tls.Config{
				ServerName: serverName,
				MinVersion: tls.VersionTLS12,
			}
			if t.tlsConfigHook != nil {
				tlsCfg = t.tlsConfigHook(tlsCfg)
			}
			tlsConn := tls.Client(rawConn, tlsCfg)
			if herr := tlsConn.HandshakeContext(dctx); herr != nil {
				_ = rawConn.Close()
				return nil, herr
			}
			return tlsConn, nil
		},
	}
	defer transport.CloseIdleConnections()

	client := &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= httpFetchMaxRedirects {
				return fmt.Errorf("ssrf blocked: exceeded maximum redirect limit (%d)", httpFetchMaxRedirects)
			}
			if _, _, verr := t.validateURLAndResolve(req.Context(), req.URL.String()); verr != nil {
				return verr
			}
			return nil
		},
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, parsedURL.String(), nil)
	if err != nil {
		return ToolResult{}, sanitizeHTTPFetchErr("http_fetch request error", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return ToolResult{}, sanitizeHTTPFetchErr("http_fetch failed", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return ToolResult{}, sanitizeHTTPFetchErr("http_fetch read error", err)
	}
	output := review.RedactSecrets(string(body))
	truncatedNote := ""
	if int64(len(body)) > maxBytes || int64(len(output)) > maxBytes {
		if int64(len(output)) > maxBytes {
			output = output[:maxBytes]
		}
		truncatedNote = "\n...[response truncated]"
	}
	return ToolResult{Output: fmt.Sprintf("HTTP %d\n%s%s", resp.StatusCode, output, truncatedNote)}, nil
}

func isBlockedFetchHostname(host string) bool {
	if host == "localhost" || host == "metadata" || host == "metadata.google.internal" || host == "metadata.goog" || host == "ip6-localhost" || host == "ip6-loopback" {
		return true
	}
	for _, suffix := range []string{".localhost", ".local", ".internal", ".home.arpa", ".localdomain"} {
		if strings.HasSuffix(host, suffix) {
			return true
		}
	}
	return false
}

func isPublicFetchAddr(addr netip.Addr) bool {
	if !addr.IsValid() {
		return false
	}
	addr = addr.Unmap()
	if addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsMulticast() || addr.IsUnspecified() || !addr.IsGlobalUnicast() {
		return false
	}
	for _, pfx := range httpFetchBlockedPrefixes {
		if pfx.Contains(addr) {
			return false
		}
	}
	return true
}
