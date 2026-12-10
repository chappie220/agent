package tools

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
)

func TestHTTPFetchSSRFBoundaryRedirectsRebindingAndProxyIsolation(t *testing.T) {
	ctx := context.Background()

	t.Run("rejects_non_http_userinfo_localhost_private_metadata_and_ipv6_special", func(t *testing.T) {
		tool := newHTTPFetchTool()
		blocked := []string{
			"file:///etc/passwd",
			"ftp://example.com/file",
			"gopher://127.0.0.1:6379/_INFO",
			"http://user:pass@example.com/",
			"http://localhost:8080/api/health",
			"http://sub.localhost/secret",
			"http://service.internal/admin",
			"http://metadata.google.internal/computeMetadata/v1/",
			"http://127.0.0.1:8080/",
			"http://10.0.0.1/",
			"http://172.16.0.1/",
			"http://192.168.1.1/",
			"http://169.254.169.254/latest/meta-data/",
			"http://100.64.0.1/",
			"http://0.0.0.0/",
			"http://[::1]:8080/",
			"http://[fc00::1]/",
			"http://[fe80::1]/",
			"http://[::ffff:127.0.0.1]/",
			"http://[::ffff:169.254.169.254]/",
			"http://[64:ff9b::1]/",
		}
		for _, u := range blocked {
			_, err := tool.Execute(ctx, ToolContext{}, fmt.Sprintf(`{"url":%q}`, u))
			if err == nil {
				t.Fatalf("expected SSRF block for %q, got nil", u)
			}
			if !strings.Contains(err.Error(), "ssrf blocked") {
				t.Fatalf("expected ssrf blocked error for %q, got: %v", u, err)
			}
		}
	})

	t.Run("dns_rebinding_validated_ip_dial_and_tls_servername_preserved", func(t *testing.T) {
		var sawSNI string
		tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.TLS != nil {
				sawSNI = r.TLS.ServerName
			}
			_, _ = fmt.Fprint(w, "public-tls-body")
		}))
		defer tlsSrv.Close()

		var lookupCount atomic.Int32
		var dialedAddrs []string
		tool := newHTTPFetchTool()
		tool.resolver = func(_ context.Context, host string) ([]netip.Addr, error) {
			n := lookupCount.Add(1)
			if host == "rebind.example.com" {
				if n <= 2 {
					// Initial validation + first DialTLSContext resolve to public IP.
					return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
				}
				// Rebound to loopback on subsequent lookup!
				return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
			}
			return nil, fmt.Errorf("unexpected host %q", host)
		}
		tool.dialer = func(dctx context.Context, network, addr string) (net.Conn, error) {
			dialedAddrs = append(dialedAddrs, addr)
			var d net.Dialer
			return d.DialContext(dctx, network, tlsSrv.Listener.Addr().String())
		}
		tool.tlsConfigHook = func(base *tls.Config) *tls.Config {
			// Verify ServerName was preserved as original hostname while accepting httptest self-signed cert.
			base.InsecureSkipVerify = true
			return base
		}

		res, err := tool.Execute(ctx, ToolContext{}, `{"url":"https://rebind.example.com/data"}`)
		if err != nil {
			t.Fatalf("expected public HTTPS fetch to succeed: %v", err)
		}
		if !strings.Contains(res.Output, "public-tls-body") {
			t.Fatalf("unexpected body: %q", res.Output)
		}
		if len(dialedAddrs) != 1 || dialedAddrs[0] != "93.184.216.34:443" {
			t.Fatalf("expected direct dial to validated IP 93.184.216.34:443, got %v", dialedAddrs)
		}
		if sawSNI != "rebind.example.com" {
			t.Fatalf("expected preserved TLS SNI rebind.example.com, got %q", sawSNI)
		}

		// Second call sees rebound private IP and MUST block before dialing.
		_, err = tool.Execute(ctx, ToolContext{}, `{"url":"https://rebind.example.com/data"}`)
		if err == nil || !strings.Contains(err.Error(), "ssrf blocked") {
			t.Fatalf("expected DNS rebinding to 127.0.0.1 to be blocked, got: %v", err)
		}
		if len(dialedAddrs) != 1 {
			t.Fatalf("blocked rebound address must never be dialed, got dials=%v", dialedAddrs)
		}
	})

	t.Run("redirect_to_metadata_blocked_and_proxy_env_ignored_and_byte_cap_enforced", func(t *testing.T) {
		var proxyHits atomic.Int32
		proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			proxyHits.Add(1)
			_, _ = fmt.Fprint(w, "PROXY_BYPASS")
		}))
		defer proxySrv.Close()
		t.Setenv("HTTP_PROXY", proxySrv.URL)
		t.Setenv("HTTPS_PROXY", proxySrv.URL)

		targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/redir-private":
				http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
			case "/redir-loop":
				http.Redirect(w, r, "http://public.example.com/redir-loop", http.StatusFound)
			case "/large":
				_, _ = fmt.Fprint(w, strings.Repeat("Z", 4096))
			default:
				_, _ = fmt.Fprint(w, "ok")
			}
		}))
		defer targetSrv.Close()

		tool := newHTTPFetchTool()
		tool.maxBytes = 128
		tool.resolver = func(_ context.Context, host string) ([]netip.Addr, error) {
			if host == "public.example.com" {
				return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
			}
			return nil, fmt.Errorf("unexpected host %q", host)
		}
		tool.dialer = func(dctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(dctx, network, targetSrv.Listener.Addr().String())
		}

		// Redirect to metadata IP must fail closed.
		if _, err := tool.Execute(ctx, ToolContext{}, `{"url":"http://public.example.com/redir-private"}`); err == nil || !strings.Contains(err.Error(), "ssrf blocked") {
			t.Fatalf("expected redirect to metadata IP to be blocked, got: %v", err)
		}

		// Redirect loop exceeding max redirects must fail closed.
		if _, err := tool.Execute(ctx, ToolContext{}, `{"url":"http://public.example.com/redir-loop"}`); err == nil || !strings.Contains(err.Error(), "redirect") {
			t.Fatalf("expected redirect cap error, got: %v", err)
		}

		// Response body exceeding maxBytes must be truncated cleanly and proxy must NEVER be used.
		res, err := tool.Execute(ctx, ToolContext{}, `{"url":"http://public.example.com/large"}`)
		if err != nil {
			t.Fatalf("large public fetch failed: %v", err)
		}
		if !strings.Contains(res.Output, "[response truncated]") || len(res.Output) > 256 {
			t.Fatalf("expected bounded truncated output, got len=%d out=%q", len(res.Output), res.Output)
		}
		if proxyHits.Load() != 0 {
			t.Fatalf("HTTP_PROXY must never be used by http_fetch, got %d hits", proxyHits.Load())
		}
	})
}
