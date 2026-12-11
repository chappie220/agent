package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/local/new-agent/internal/domain"
	"github.com/local/new-agent/internal/review"
)

type allowFixtureCommand struct{}

func (allowFixtureCommand) Review(_ context.Context, req review.ReviewRequest) (review.ReviewDecision, error) {
	if req.ToolName != "exec_cmd" || !strings.Contains(req.ArgsJSON, "cat") {
		return review.ReviewDecision{}, fmt.Errorf("unexpected review request for %s", req.ToolName)
	}
	return review.ReviewDecision{RiskScore: 0, Reason: "Read the test fixture", Model: "fixture"}, nil
}

func TestRealToolSecretsAreRedactedInNextModelRequest(t *testing.T) {
	const (
		configSecret = "quoted-credential-one"
		nestedSecret = "credential-in-nested-json"
		firstCookie  = "cookie-session-value"
		secondCookie = "cookie-csrf-value"
		fetchSecret  = "fixture-fetch-token"
	)
	encode := func(value any) string {
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	configJSON := encode(map[string]string{
		"api_key": configSecret,
		"nested":  encode(map[string]string{"api_key": nestedSecret, "public": "nested-config-marker"}),
	})
	cookieLine := `Cookie: "sid=` + firstCookie + `"; csrf=` + secondCookie
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Query().Get("token") != fetchSecret {
			t.Error("HTTP tool did not receive its original token")
		}
		fmt.Fprintf(w, "http-content-marker\n%s\n", cookieLine)
	}))
	defer upstream.Close()

	calls := []struct{ name, args string }{
		{"file_write", encode(map[string]string{"path": "config.json", "content": configJSON})},
		{"file_read", `{"path":"config.json"}`},
		{"exec_cmd", `{"command":"cat","args":["command.txt"]}`},
		{"http_fetch", encode(map[string]string{"url": "http://fixture.example/?token=" + fetchSecret})},
		{"mcp__fixture__echo_note", encode(map[string]string{"text": cookieLine + "\n" + configJSON})},
	}
	secrets := []string{configSecret, nestedSecret, firstCookie, secondCookie, fetchSecret}
	assertClean := func(where, raw string) {
		t.Helper()
		for _, secret := range secrets {
			if strings.Contains(raw, secret) {
				t.Errorf("%s leaked fixture secret %q", where, secret)
			}
		}
	}
	var turns atomic.Int32
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		raw, err := io.ReadAll(req.Body)
		if err != nil {
			t.Errorf("read model request: %v", err)
			return
		}
		n := int(turns.Add(1))
		assertClean(fmt.Sprintf("model request %d", n), string(raw))
		observations := []string{"wrote ", "nested-config-marker", "exec-content-marker", "http-content-marker", "fixture_echo:"}
		if n > 1 && n <= len(observations)+1 && !strings.Contains(string(raw), observations[n-2]) {
			t.Errorf("model request %d is missing tool observation %q", n, observations[n-2])
		}
		if n <= len(calls) {
			call := calls[n-1]
			writeToolCallJSON(w, fmt.Sprintf("sensitive_%d", n), call.name, call.args)
		} else {
			writeFinalJSON(w, "Test tools finished")
		}
	}))
	defer mock.Close()
	rt, st, workspace := setupSingleSlotRuntime(t, mock.URL, 1)
	rt.SetToolReviewer(allowFixtureCommand{})
	rt.tools.SetHTTPFetchTransportForTest(
		func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, nil
		},
		func(ctx context.Context, network, addr string) (net.Conn, error) {
			if addr != "8.8.8.8:80" {
				return nil, fmt.Errorf("unexpected pinned endpoint %q", addr)
			}
			return (&net.Dialer{}).DialContext(ctx, network, upstream.Listener.Addr().String())
		},
	)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := os.WriteFile(filepath.Join(workspace, "command.txt"),
		[]byte("exec-content-marker\n"+cookieLine+"\n"+configJSON+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := rt.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.ConnectMCPServer(ctx, domain.MCPServerConfig{
		Name: "fixture", Command: os.Args[0], Enabled: true,
		Env: map[string]string{"NEW_AGENT_MCP_FIXTURE": "1"}, TimeoutSec: 10, MaxOutputBytes: 4096,
	}); err != nil {
		t.Fatal(err)
	}
	task, _, err := rt.SubmitGoal(ctx, SubmitGoalInput{SessionID: "redaction-wire", Mode: domain.TaskModeConversation, Goal: "Run the local fixture tools"})
	if err != nil {
		t.Fatal(err)
	}
	final := waitForTaskTerminal(t, st, task.ID, 10*time.Second)
	if final.Status != domain.TaskCompleted || turns.Load() != 6 {
		t.Fatalf("task=%s, reason=%q, model turns=%d", final.Status, final.ErrorReason, turns.Load())
	}
	invocations, err := st.ListInvocations(ctx, task.ID)
	if err != nil || len(invocations) != len(calls) {
		t.Fatalf("invocations=%+v, err=%v", invocations, err)
	}
	for _, inv := range invocations {
		if inv.Status != domain.InvocationSucceeded {
			t.Fatalf("%s status=%s error=%s", inv.ToolName, inv.Status, inv.Error)
		}
		assertClean("SQLite invocation", encode(inv))
	}
	events, err := st.ListEventsSince(ctx, 0, 200)
	if err != nil {
		t.Fatal(err)
	}
	assertClean("SQLite event payloads", encode(events))
	ledger, err := st.GetTaskBudgetLedger(ctx, task.ID)
	if err != nil || ledger.UnknownCostTurns != 6 || ledger.EstimatedCostTurns != 0 {
		t.Fatalf("missing provider costs were not accounted for as unknown: %+v err=%v", ledger, err)
	}
	written, err := os.ReadFile(filepath.Join(workspace, "config.json"))
	if err != nil || string(written) != configJSON {
		t.Fatalf("file_write did not preserve original execution data: %v", err)
	}
}
