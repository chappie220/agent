package browser

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/local/new-agent/internal/review"
	"github.com/local/new-agent/internal/store"
	"github.com/local/new-agent/internal/tools"
)

type staticBrowserTestReviewer struct {
	score  int
	reason string
}

func (r staticBrowserTestReviewer) Review(_ context.Context, _ review.ReviewRequest) (review.ReviewDecision, error) {
	return review.ReviewDecision{
		RiskScore:  r.score,
		Reason:     r.reason,
		Model:      "test-reviewer",
		ReviewedAt: time.Now().UTC(),
	}, nil
}

func TestBrowserSSRFValidation(t *testing.T) {
	ctx := context.Background()

	blocked := []string{
		"",
		"file:///etc/passwd",
		"javascript:alert(1)",
		"data:text/html,<h1>hi</h1>",
		"chrome://settings",
		"ftp://example.com/file",
		"http://user:pass@1.1.1.1/",
		"http://127.0.0.1:8080/admin",
		"http://localhost:8080/",
		"http://sub.localhost/",
		"http://[::1]:8080/",
		"http://169.254.169.254/latest/meta-data/",
		"http://10.0.0.5/",
		"http://172.16.0.1/",
		"http://192.168.1.1/",
		"http://100.64.0.1/",
		"http://0.0.0.0/",
		"http://metadata.google.internal/",
	}
	for _, raw := range blocked {
		if _, err := ValidateURL(ctx, raw, nil); err == nil {
			t.Fatalf("expected SSRF guard to block %q, but it was allowed", raw)
		}
	}

	// Literal public IPv4 should pass.
	if _, err := ValidateURL(ctx, "https://93.184.216.34/", nil); err != nil {
		t.Fatalf("expected public IP URL to pass SSRF validation, got %v", err)
	}

	// Test-injected httptest origin allows ONLY that exact origin and still blocks other local ports & file://.
	tool := NewTool(Options{}, WithTestAllowedOrigin("http://127.0.0.1:43210"))
	if _, err := ValidateURL(ctx, "http://127.0.0.1:43210/page", tool.testAllowedOrigins); err != nil {
		t.Fatalf("expected exact test origin to pass, got %v", err)
	}
	if _, err := ValidateURL(ctx, "http://127.0.0.1:43211/page", tool.testAllowedOrigins); err == nil {
		t.Fatalf("expected non-matching loopback port to remain blocked")
	}
	if _, err := ValidateURL(ctx, "file:///etc/passwd", tool.testAllowedOrigins); err == nil {
		t.Fatalf("expected file:// to remain blocked even when test origin is configured")
	}
}

// TestBrowserRealHeadlessNavigateClickScreenshot executes a real headless Chrome/Chromium
// Navigate + Type + Click + Screenshot workflow against a local httptest page.
// Gated by NEW_AGENT_RUN_BROWSER_TEST=1 so it runs in GitHub Actions CI and never launches
// Chromium unintentionally on constrained local hosts.
func TestBrowserRealHeadlessNavigateClickScreenshot(t *testing.T) {
	if os.Getenv("NEW_AGENT_RUN_BROWSER_TEST") != "1" {
		t.Skip("skipping real headless Chrome test (set NEW_AGENT_RUN_BROWSER_TEST=1 in CI)")
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html>
<html>
<head><title>Initial Page</title></head>
<body>
  <h1 id="heading">Browser Fixture</h1>
  <input id="note" type="text" value="" />
  <button id="apply" onclick="document.title='Clicked Page'; document.getElementById('status').textContent='Updated: ' + document.getElementById('note').value;">Apply</button>
  <p id="status">Idle</p>
</body>
</html>`))
	}))
	defer ts.Close()

	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "agent.db"), filepath.Join(dir, "artifacts"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	ctx := context.Background()
	task, _, err := st.CreateTask(ctx, store.CreateTaskInput{SessionID: "browser-ci", Goal: "Verify browser navigate click screenshot"})
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	run, _, err := st.StartRun(ctx, task.ID, task.Revision)
	if err != nil {
		t.Fatalf("start run: %v", err)
	}

	tr, err := tools.NewRunner(st, filepath.Join(dir, "ws"), 1)
	if err != nil {
		t.Fatalf("new runner: %v", err)
	}
	tr.SetReviewer(staticBrowserTestReviewer{
		score:  15,
		reason: "CI local httptest browser verification matches task goal.",
	})

	bt := NewTool(Options{
		ChromePath:     os.Getenv("NEW_AGENT_CHROME_PATH"),
		MaxConcurrent:  1,
		DefaultTimeout: 25 * time.Second,
	}, WithTestAllowedOrigin(ts.URL))
	tr.Register(bt)

	args, _ := json.Marshal(map[string]any{
		"url": ts.URL + "/demo",
		"actions": []map[string]any{
			{"type": "type", "selector": "#note", "text": "CI-OK"},
			{"type": "click", "selector": "#apply"},
		},
		"read_selector":   "#status",
		"screenshot":      true,
		"screenshot_name": "ci_click_proof.png",
	})

	_, res, err := tr.Run(ctx, tools.ToolContext{
		SessionID: task.SessionID,
		TaskID:    task.ID,
		RunID:     run.ID,
	}, "act-browser-ci-1", "browser_interact", string(args))
	if err != nil {
		t.Fatalf("browser_interact failed: %v", err)
	}
	if !res.Verified || len(res.ArtifactIDs) != 1 {
		t.Fatalf("expected 1 verified screenshot artifact, got verified=%v ids=%v", res.Verified, res.ArtifactIDs)
	}

	var out interactResponse
	if err := json.Unmarshal([]byte(res.Output), &out); err != nil {
		t.Fatalf("unmarshal browser output: %v (raw=%s)", err, res.Output)
	}
	if out.Title != "Clicked Page" {
		t.Fatalf("expected updated title 'Clicked Page', got %q", out.Title)
	}
	if !strings.Contains(out.Text, "Updated: CI-OK") {
		t.Fatalf("expected updated DOM text containing 'Updated: CI-OK', got %q", out.Text)
	}

	art, err := st.GetArtifact(ctx, res.ArtifactIDs[0])
	if err != nil {
		t.Fatalf("get screenshot artifact: %v", err)
	}
	if art.Kind != "screenshot" || art.MimeType != "image/png" || !art.Verified || art.SizeBytes <= 0 {
		t.Fatalf("unexpected screenshot artifact metadata: %+v", art)
	}
	pngBytes, err := os.ReadFile(art.Path)
	if err != nil {
		t.Fatalf("read screenshot file %s: %v", art.Path, err)
	}
	pngMagic := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}
	if !bytes.HasPrefix(pngBytes, pngMagic) {
		t.Fatalf("artifact file %s does not start with PNG magic bytes", art.Path)
	}
}
