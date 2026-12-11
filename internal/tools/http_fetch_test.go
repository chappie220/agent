package tools

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/local/new-agent/internal/store"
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

func TestSensitiveDataRedactionInToolPersistenceAndExecution(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "agent.db"), filepath.Join(dir, "artifacts"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	tr, err := NewRunner(st, filepath.Join(dir, "workspace"), 1)
	if err != nil {
		t.Fatalf("new runner: %v", err)
	}
	task, _, err := st.CreateTask(ctx, store.CreateTaskInput{
		SessionID: "redact-session",
		Goal:      "Verify sensitive data redaction across tool persistence",
	})
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	run, _, err := st.StartRun(ctx, task.ID, task.Revision)
	if err != nil {
		t.Fatalf("start run: %v", err)
	}
	tc := ToolContext{SessionID: task.SessionID, TaskID: task.ID, RunID: run.ID}

	// 1. Known repro: invalid http_fetch URL containing a fake token must NEVER persist
	// the token in tool_invocations.args_json, tool_invocations.error, or returned error.
	const invalidToken = "SENTINEL_INVALID_URL_TOKEN_9911"
	const invalidUserPass = "SENTINEL_USERINFO_PASS_8822"
	badArgs := fmt.Sprintf(`{"url":"http://[::1:bad?token=%s&password=%s"}`, invalidToken, invalidUserPass)
	inv, _, runErr := tr.Run(ctx, tc, "act-invalid-url-1", "http_fetch", badArgs)
	if runErr == nil {
		t.Fatalf("expected invalid URL error from http_fetch")
	}
	if strings.Contains(runErr.Error(), invalidToken) || strings.Contains(runErr.Error(), invalidUserPass) {
		t.Fatalf("returned error leaked secret token: %q", runErr.Error())
	}
	if strings.Contains(inv.ArgsJSON, invalidToken) || strings.Contains(inv.ArgsJSON, invalidUserPass) {
		t.Fatalf("returned invocation args_json leaked secret token: %q", inv.ArgsJSON)
	}
	if strings.Contains(inv.Error, invalidToken) || strings.Contains(inv.Error, invalidUserPass) {
		t.Fatalf("returned invocation error leaked secret token: %q", inv.Error)
	}
	// Verify valid JSON preserved in persisted args_json and absent from SQLite row.
	var parsedArgs map[string]any
	if err := json.Unmarshal([]byte(inv.ArgsJSON), &parsedArgs); err != nil {
		t.Fatalf("redacted args_json must remain valid JSON, got %q: %v", inv.ArgsJSON, err)
	}
	invs, err := st.ListInvocations(ctx, task.ID)
	if err != nil {
		t.Fatalf("list invocations: %v", err)
	}
	if len(invs) != 1 {
		t.Fatalf("expected 1 persisted invocation, got %d", len(invs))
	}
	if strings.Contains(invs[0].ArgsJSON, invalidToken) || strings.Contains(invs[0].ArgsJSON, invalidUserPass) {
		t.Fatalf("SQLite tool_invocations.args_json leaked secret: %q", invs[0].ArgsJSON)
	}
	if strings.Contains(invs[0].Error, invalidToken) || strings.Contains(invs[0].Error, invalidUserPass) {
		t.Fatalf("SQLite tool_invocations.error leaked secret: %q", invs[0].Error)
	}
	if strings.Contains(invs[0].ResultJSON, invalidToken) || strings.Contains(invs[0].ResultJSON, invalidUserPass) {
		t.Fatalf("SQLite tool_invocations.result_json leaked secret: %q", invs[0].ResultJSON)
	}

	// 2. Valid tool execution receives raw unmutated args (preserving execution & ActionID idempotency),
	// while persisted args_json and echoed response secrets are redacted everywhere.
	const liveQueryToken = "SENTINEL_LIVE_QUERY_TOKEN_7733"
	const echoedBearer = "SENTINEL_ECHO_BEARER_6644"
	var sawQueryToken string
	var serverHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serverHits.Add(1)
		sawQueryToken = r.URL.Query().Get("token")
		_, _ = fmt.Fprintf(w, "ok Authorization: Bearer %s", echoedBearer)
	}))
	defer srv.Close()

	customFetch := newHTTPFetchTool()
	customFetch.resolver = func(_ context.Context, host string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
	}
	customFetch.dialer = func(dctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(dctx, network, srv.Listener.Addr().String())
	}
	tr.Register(customFetch)

	validArgs := fmt.Sprintf(`{"url":"http://public.example.com/v1?token=%s"}`, liveQueryToken)
	inv2, res2, err := tr.Run(ctx, tc, "act-valid-url-1", "http_fetch", validArgs)
	if err != nil {
		t.Fatalf("valid http_fetch failed: %v", err)
	}
	if sawQueryToken != liveQueryToken {
		t.Fatalf("execution must receive raw unmutated token %q, got %q", liveQueryToken, sawQueryToken)
	}
	if strings.Contains(res2.Output, echoedBearer) || strings.Contains(res2.Output, liveQueryToken) {
		t.Fatalf("tool output leaked secret: %q", res2.Output)
	}
	if strings.Contains(inv2.ArgsJSON, liveQueryToken) || strings.Contains(inv2.ResultJSON, echoedBearer) {
		t.Fatalf("persisted invocation leaked secret: args=%q res=%q", inv2.ArgsJSON, inv2.ResultJSON)
	}

	// Replaying the exact same ActionID returns cached redacted result without re-executing upstream.
	_, resReplay, err := tr.Run(ctx, tc, "act-valid-url-1", "http_fetch", validArgs)
	if err != nil {
		t.Fatalf("idempotent replay failed: %v", err)
	}
	if serverHits.Load() != 1 {
		t.Fatalf("idempotent replay must not re-execute upstream, got %d hits", serverHits.Load())
	}
	if strings.Contains(resReplay.Output, echoedBearer) || !strings.Contains(resReplay.Output, "[REDACTED]") {
		t.Fatalf("idempotent replay output should remain redacted, got %q", resReplay.Output)
	}
}
