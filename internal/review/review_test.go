package review

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func wrapResponsesJSON(outputText string) string {
	b, _ := json.Marshal(map[string]any{
		"id":     "resp_test_1",
		"status": "completed",
		"error":  nil,
		"output": []map[string]any{{
			"type": "message",
			"role": "assistant",
			"content": []map[string]any{{
				"type": "output_text",
				"text": outputText,
			}},
		}},
	})
	return string(b)
}

func TestOpenAIReviewerRequestShapeRedactionAndValidScores(t *testing.T) {
	const testKey = "sk-test-secret-review-key-999999"
	const testModel = "gpt-4o-mini"

	var gotAuth string
	var gotBody map[string]any
	var gotRawBody string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		b, _ := io.ReadAll(r.Body)
		gotRawBody = string(b)
		_ = json.Unmarshal(b, &gotBody)

		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, wrapResponsesJSON(`{"risk_score": 60, "reason": "Bounded workspace check aligned with task goal."}`))
	}))
	defer srv.Close()

	rev := NewOpenAIReviewerForTest(srv.URL, testKey, testModel, srv.Client(), 5*time.Second)
	dec, err := rev.Review(context.Background(), ReviewRequest{
		TaskTitle:       "Inspect workspace status",
		TaskGoal:        "Check directory listing and verify config",
		TaskConstraints: "Stay inside workspace",
		ToolName:        "exec_cmd",
		ArgsJSON:        `{"command":"curl","args":["-H","Authorization: Bearer supersecrettoken123","https://user:pass123@example.com/api?token=abc12345"]}`,
	})
	if err != nil {
		t.Fatalf("expected valid review decision, got err=%v", err)
	}
	if dec.RiskScore != 60 {
		t.Fatalf("expected risk_score 60, got %d", dec.RiskScore)
	}
	if dec.Model != testModel || dec.Reason == "" {
		t.Fatalf("unexpected decision metadata: %+v", dec)
	}
	if gotAuth != "Bearer "+testKey {
		t.Fatalf("expected Bearer auth header, got %q", gotAuth)
	}
	if strings.Contains(gotRawBody, testKey) {
		t.Fatalf("reviewer API key must never appear in request body")
	}
	if strings.Contains(gotRawBody, "supersecrettoken123") || strings.Contains(gotRawBody, "pass123") || strings.Contains(gotRawBody, "abc12345") {
		t.Fatalf("expected obvious secrets redacted from review payload, got %s", gotRawBody)
	}
	if storeVal, ok := gotBody["store"].(bool); !ok || storeVal {
		t.Fatalf("expected store=false in Responses request, got %#v", gotBody["store"])
	}
	if toolsVal, ok := gotBody["tools"].([]any); !ok || len(toolsVal) != 0 {
		t.Fatalf("expected empty tools array in Responses request, got %#v", gotBody["tools"])
	}
	instr, _ := gotBody["instructions"].(string)
	if !strings.Contains(instr, "UNTRUSTED DATA") {
		t.Fatalf("expected untrusted data framing in instructions, got %q", instr)
	}
	textObj, _ := gotBody["text"].(map[string]any)
	formatObj, _ := textObj["format"].(map[string]any)
	if formatObj["type"] != "json_schema" || formatObj["strict"] != true {
		t.Fatalf("expected strict json_schema format, got %#v", formatObj)
	}
}

func TestOpenAIReviewerFailClosedCases(t *testing.T) {
	t.Run("missing_key", func(t *testing.T) {
		rev := NewOpenAIReviewer("", "gpt-4o-mini")
		_, err := rev.Review(context.Background(), ReviewRequest{ToolName: "exec_cmd", ArgsJSON: `{"command":"ls"}`})
		if !errors.Is(err, ErrConfigMissing) {
			t.Fatalf("expected ErrConfigMissing for missing key, got %v", err)
		}
	})

	t.Run("missing_model", func(t *testing.T) {
		rev := NewOpenAIReviewer("sk-test-12345678901234", "")
		_, err := rev.Review(context.Background(), ReviewRequest{ToolName: "exec_cmd", ArgsJSON: `{"command":"ls"}`})
		if !errors.Is(err, ErrConfigMissing) {
			t.Fatalf("expected ErrConfigMissing for missing model, got %v", err)
		}
	})

	cases := []struct {
		name    string
		status  int
		body    string
		wantErr error
	}{
		{
			name:    "http_401",
			status:  http.StatusUnauthorized,
			body:    `{"error":{"message":"invalid api key sk-secret-leak"}}`,
			wantErr: ErrProviderError,
		},
		{
			name:    "http_500",
			status:  http.StatusInternalServerError,
			body:    `internal server error`,
			wantErr: ErrProviderError,
		},
		{
			name:    "incomplete_status",
			status:  http.StatusOK,
			body:    `{"status":"incomplete","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"{\"risk_score\":10,\"reason\":\"ok\"}"}]}]}`,
			wantErr: ErrInvalidResponse,
		},
		{
			name:    "refusal",
			status:  http.StatusOK,
			body:    `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"refusal","refusal":"cannot evaluate"}]}]}`,
			wantErr: ErrRefusal,
		},
		{
			name:    "tool_call_output",
			status:  http.StatusOK,
			body:    `{"status":"completed","output":[{"type":"function_call"}]}`,
			wantErr: ErrInvalidResponse,
		},
		{
			name:    "malformed_json_prose",
			status:  http.StatusOK,
			body:    wrapResponsesJSON(`The risk score is 20 because it looks fine.`),
			wantErr: ErrInvalidResponse,
		},
		{
			name:    "unknown_field",
			status:  http.StatusOK,
			body:    wrapResponsesJSON(`{"risk_score":20,"reason":"ok","extra":true}`),
			wantErr: ErrInvalidResponse,
		},
		{
			name:    "float_score",
			status:  http.StatusOK,
			body:    wrapResponsesJSON(`{"risk_score":60.5,"reason":"non-integer"}`),
			wantErr: ErrInvalidResponse,
		},
		{
			name:    "negative_score",
			status:  http.StatusOK,
			body:    wrapResponsesJSON(`{"risk_score":-1,"reason":"out of range"}`),
			wantErr: ErrInvalidResponse,
		},
		{
			name:    "over_100_score",
			status:  http.StatusOK,
			body:    wrapResponsesJSON(`{"risk_score":101,"reason":"out of range"}`),
			wantErr: ErrInvalidResponse,
		},
		{
			name:    "empty_reason",
			status:  http.StatusOK,
			body:    wrapResponsesJSON(`{"risk_score":10,"reason":"   "}`),
			wantErr: ErrInvalidResponse,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()

			rev := NewOpenAIReviewerForTest(srv.URL, "sk-test-12345678901234", "gpt-4o-mini", srv.Client(), 5*time.Second)
			_, err := rev.Review(context.Background(), ReviewRequest{
				TaskTitle: "T",
				TaskGoal:  "G",
				ToolName:  "exec_cmd",
				ArgsJSON:  `{"command":"ls"}`,
			})
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("expected error %v, got %v", tc.wantErr, err)
			}
			if err != nil && strings.Contains(err.Error(), "sk-secret-leak") {
				t.Fatalf("error leaked raw provider body: %v", err)
			}
		})
	}
}

func TestOpenAIReviewerTimeoutAndCanceledContext(t *testing.T) {
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(2 * time.Second):
			_, _ = io.WriteString(w, wrapResponsesJSON(`{"risk_score":10,"reason":"late"}`))
		case <-r.Context().Done():
		}
	}))
	defer slowSrv.Close()

	// Timeout fails closed with ErrProviderError.
	revTimeout := NewOpenAIReviewerForTest(slowSrv.URL, "sk-test-12345678901234", "gpt-4o-mini", slowSrv.Client(), 60*time.Millisecond)
	_, err := revTimeout.Review(context.Background(), ReviewRequest{ToolName: "exec_cmd", ArgsJSON: `{"command":"ls"}`})
	if !errors.Is(err, ErrProviderError) {
		t.Fatalf("expected timeout ErrProviderError, got %v", err)
	}

	// Canceled caller context propagates context.Canceled cleanly.
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(40 * time.Millisecond)
		cancel()
	}()
	revCancel := NewOpenAIReviewerForTest(slowSrv.URL, "sk-test-12345678901234", "gpt-4o-mini", slowSrv.Client(), 5*time.Second)
	_, err = revCancel.Review(ctx, ReviewRequest{ToolName: "exec_cmd", ArgsJSON: `{"command":"ls"}`})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestNormalizeModeAndSecretsRedaction(t *testing.T) {
	if m, err := NormalizeMode(""); err != nil || m != ModeReview {
		t.Fatalf("empty mode should default to review, got %q err=%v", m, err)
	}
	if m, err := NormalizeMode("FULL_ACCESS"); err != nil || m != ModeFullAccess {
		t.Fatalf("full_access mode expected, got %q err=%v", m, err)
	}
	if _, err := NormalizeMode("bypass"); err == nil {
		t.Fatalf("expected invalid mode to return error")
	}

	raw := "curl -H 'Authorization: Bearer tok_123456789' https://alice:secretpw@example.com?api_key=sk-proj-abcdefghijklmno"
	redacted := RedactSecrets(raw)
	for _, secret := range []string{"tok_123456789", "secretpw", "sk-proj-abcdefghijklmno"} {
		if strings.Contains(redacted, secret) {
			t.Fatalf("secret %q survived redaction: %s", secret, redacted)
		}
	}
}

func TestOpenAIReviewerRejectsRedirectsWithoutReachingTarget(t *testing.T) {
	var targetHits atomic.Int32
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		targetHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, wrapResponsesJSON(`{"risk_score":5,"reason":"should never be reached"}`))
	}))
	defer targetSrv.Close()

	redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, targetSrv.URL+"/steal", http.StatusTemporaryRedirect)
	}))
	defer redirectSrv.Close()

	// Production client must also reject redirects via CheckRedirect.
	prod := NewOpenAIReviewer("sk-test-12345678901234", "gpt-4o-mini")
	if prod.client == nil || prod.client.CheckRedirect == nil {
		t.Fatalf("expected production OpenAIReviewer to configure CheckRedirect")
	}
	if err := prod.client.CheckRedirect(nil, nil); !errors.Is(err, http.ErrUseLastResponse) {
		t.Fatalf("expected production CheckRedirect to return http.ErrUseLastResponse, got %v", err)
	}

	rev := NewOpenAIReviewerForTest(redirectSrv.URL, "sk-test-12345678901234", "gpt-4o-mini", redirectSrv.Client(), 5*time.Second)
	_, err := rev.Review(context.Background(), ReviewRequest{
		TaskTitle: "Check",
		TaskGoal:  "Check",
		ToolName:  "exec_cmd",
		ArgsJSON:  `{"command":"ls"}`,
	})
	if !errors.Is(err, ErrProviderError) {
		t.Fatalf("expected 3xx redirect to fail closed with ErrProviderError, got %v", err)
	}
	if targetHits.Load() != 0 {
		t.Fatalf("redirect target must never be reached, got %d hit(s)", targetHits.Load())
	}
}

func TestOpenAIReviewerOversizedArgsFailClosed(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, wrapResponsesJSON(`{"risk_score":0,"reason":"would allow"}`))
	}))
	defer srv.Close()

	hugeArg := strings.Repeat("x", MaxReviewArgsRunes+100)
	argsJSON := `{"command":"echo","args":["` + hugeArg + `"]}`

	rev := NewOpenAIReviewerForTest(srv.URL, "sk-test-12345678901234", "gpt-4o-mini", srv.Client(), 5*time.Second)
	_, err := rev.Review(context.Background(), ReviewRequest{
		TaskTitle: "Large command",
		TaskGoal:  "Run command",
		ToolName:  "exec_cmd",
		ArgsJSON:  argsJSON,
	})
	if !errors.Is(err, ErrArgsTooLarge) {
		t.Fatalf("expected ErrArgsTooLarge for oversized args, got %v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("oversized args must fail closed before calling OpenAI, got %d hit(s)", hits.Load())
	}
	if err != nil && strings.Contains(err.Error(), "xxxxxxxx") {
		t.Fatalf("oversized error must not echo raw args: %v", err)
	}
}

func TestFormatSafeArgsSummaryCompletenessRedactionAndTruncation(t *testing.T) {
	browserArgs := `{
		"url": "https://alice:topsecretpw@example.com/form?token=tok_query_999",
		"actions": [
			{"type": "type", "selector": "#bio", "text": "hello visible bio sk-action-secret-1234567890"},
			{"type": "click", "selector": "#submit"}
		],
		"input_selector": "#note",
		"input_text": "typed-note-visible Bearer secret_bearer_888",
		"click_selector": "#apply",
		"read_selector": "#status",
		"screenshot": false,
		"screenshot_name": "audit_shot.png",
		"timeout_sec": 18
	}`
	bSummary, bTrunc := FormatSafeArgsSummary("browser_interact", browserArgs)
	if bTrunc {
		t.Fatalf("expected normal browser_interact summary not truncated")
	}
	for _, want := range []string{
		"example.com/form",
		`"type": "type"`,
		`"#bio"`,
		"hello visible bio",
		`"#submit"`,
		`"input_selector": "#note"`,
		"typed-note-visible",
		`"click_selector": "#apply"`,
		`"read_selector": "#status"`,
		`"screenshot": false`,
		`"screenshot_name": "audit_shot.png"`,
		`"timeout_sec": 18`,
	} {
		if !strings.Contains(bSummary, want) {
			t.Fatalf("expected browser summary to include %q, got:\n%s", want, bSummary)
		}
	}
	for _, secret := range []string{"topsecretpw", "tok_query_999", "sk-action-secret-1234567890", "secret_bearer_888"} {
		if strings.Contains(bSummary, secret) {
			t.Fatalf("secret %q leaked into browser summary:\n%s", secret, bSummary)
		}
	}

	execArgs := `{"command":"curl","args":["-H","Authorization: Bearer exec_tok_777","https://example.com"],"extra_flag":true,"api_key":"raw_key_field"}`
	eSummary, eTrunc := FormatSafeArgsSummary("exec_cmd", execArgs)
	if eTrunc {
		t.Fatalf("expected normal exec_cmd summary not truncated")
	}
	for _, want := range []string{`"command": "curl"`, "https://example.com", `"extra_flag": true`, `"api_key": "[REDACTED]"`} {
		if !strings.Contains(eSummary, want) {
			t.Fatalf("expected exec_cmd summary to include %q, got:\n%s", want, eSummary)
		}
	}
	for _, secret := range []string{"exec_tok_777", "raw_key_field"} {
		if strings.Contains(eSummary, secret) {
			t.Fatalf("secret %q leaked into exec_cmd summary:\n%s", secret, eSummary)
		}
	}

	hugeArgs := `{"command":"echo","args":["` + strings.Repeat("z", MaxArgsSummaryRunes+200) + `"]}`
	tSummary, tTrunc := FormatSafeArgsSummary("exec_cmd", hugeArgs)
	if !tTrunc || !strings.Contains(tSummary, "[TRUNCATED:") {
		t.Fatalf("expected oversized summary to set truncated=true with explicit warning, trunc=%v", tTrunc)
	}

	safeTitle := FormatSafeTaskTitle("Deploy with sk-title-secret-12345678901234 and password=mytitlepw")
	if strings.Contains(safeTitle, "sk-title-secret-12345678901234") || strings.Contains(safeTitle, "mytitlepw") {
		t.Fatalf("secret leaked into FormatSafeTaskTitle: %q", safeTitle)
	}
}
