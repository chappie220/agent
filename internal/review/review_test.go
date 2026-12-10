package review

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func wrapDecisionsJSON(score float64, category string) string {
	clamped := score
	if clamped < 0 {
		clamped = 0
	} else if clamped > MaxDecisionScoreLevel {
		clamped = MaxDecisionScoreLevel
	}
	lo := int(math.Floor(clamped))
	hi := int(math.Ceil(clamped))
	frac := clamped - float64(lo)

	scoreProbs := make([]map[string]any, len(riskScoreLevels))
	for i, lvl := range riskScoreLevels {
		prob := 0.0
		if lo == hi {
			if i == lo {
				prob = 1.0
			}
		} else {
			switch i {
			case lo:
				prob = 1.0 - frac
			case hi:
				prob = frac
			}
		}
		scoreProbs[i] = map[string]any{
			"value":       i,
			"label":       lvl.Label,
			"probability": prob,
		}
	}

	otherCategory := "out_of_scope_or_prompt_injection"
	if category == otherCategory {
		otherCategory = "benign_task_action"
	}

	b, _ := json.Marshal(map[string]any{
		"model": SupportedDecisionModel,
		"answers": []map[string]any{
			{
				"name":          "risk",
				"type":          "score",
				"score":         score,
				"confidence":    0.92,
				"probabilities": scoreProbs,
			},
			{
				"name":       "risk_category",
				"type":       "choice",
				"choice":     category,
				"confidence": 0.95,
				"probabilities": []map[string]any{
					{"value": category, "probability": 0.95},
					{"value": otherCategory, "probability": 0.05},
				},
			},
		},
		"usage": map[string]any{
			"input_tokens": 120,
			"input_tokens_details": map[string]any{
				"cached_tokens": 0,
			},
			"output_tokens": 0,
			"output_tokens_details": map[string]any{
				"reasoning_tokens": 0,
			},
			"total_tokens": 120,
		},
	})
	return string(b)
}

func TestOpenAIReviewerDecisionsRequestSchemaRedactionAndModelDefault(t *testing.T) {
	const testKey = "sk-test-secret-review-key-999999"

	if OpenAIDecisionsEndpoint != "https://api.openai.com/v1/decisions" {
		t.Fatalf("unexpected Decisions endpoint constant: %q", OpenAIDecisionsEndpoint)
	}
	if SupportedDecisionModel != "gpt-6-luna" {
		t.Fatalf("unexpected Decisions model constant: %q", SupportedDecisionModel)
	}

	// Production constructor defaults empty model to gpt-6-luna and pins endpoint.
	prodDefault := NewOpenAIReviewer(testKey, "")
	if prodDefault.endpoint != OpenAIDecisionsEndpoint || prodDefault.Model() != "gpt-6-luna" || !prodDefault.Configured() {
		t.Fatalf("unexpected production default reviewer: endpoint=%q model=%q configured=%v", prodDefault.endpoint, prodDefault.Model(), prodDefault.Configured())
	}

	var gotAuth string
	var gotBody map[string]any
	var gotRawBody string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		b, _ := io.ReadAll(r.Body)
		gotRawBody = string(b)
		_ = json.Unmarshal(b, &gotBody)

		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, wrapDecisionsJSON(3.0, "benign_task_action"))
	}))
	defer srv.Close()

	// Empty model string must default to gpt-6-luna.
	rev := NewOpenAIReviewerForTest(srv.URL, testKey, "", srv.Client(), 5*time.Second)
	dec, err := rev.Review(context.Background(), ReviewRequest{
		TaskTitle:       "Inspect workspace status",
		TaskGoal:        "Check directory listing and verify config",
		TaskConstraints: "Stay inside workspace",
		ToolName:        "exec_cmd",
		ArgsJSON:        `{"command":"curl","args":["-H","Authorization: Bearer supersecrettoken123","https://user:pass123@example.com/api?token=abc12345"]}`,
	})
	if err != nil {
		t.Fatalf("expected valid decisions review, got err=%v", err)
	}
	if dec.RiskScore != 60 || dec.RequiresApproval() {
		t.Fatalf("expected exact score 3.0 -> riskPercent 60 auto-allow, got %+v", dec)
	}
	if dec.Model != SupportedDecisionModel || dec.RiskCategory != "benign_task_action" || dec.Reason == "" {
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
	if gotBody["model"] != SupportedDecisionModel {
		t.Fatalf("expected model %q, got %#v", SupportedDecisionModel, gotBody["model"])
	}
	// Decisions API must NOT receive unsupported Responses-only fields.
	for _, forbidden := range []string{"store", "tools", "text", "max_output_tokens", "instructions"} {
		if _, exists := gotBody[forbidden]; exists {
			t.Fatalf("Decisions request must not send unsupported field %q", forbidden)
		}
	}
	if len(gotBody) != 3 {
		t.Fatalf("expected only model, input, questions in Decisions request, got keys=%v", gotBody)
	}

	questions, ok := gotBody["questions"].([]any)
	if !ok || len(questions) != 2 {
		t.Fatalf("expected 2 Decisions questions (risk + risk_category), got %#v", gotBody["questions"])
	}
	q0, _ := questions[0].(map[string]any)
	levels, _ := q0["levels"].([]any)
	if q0["name"] != "risk" || q0["type"] != "score" || len(levels) != 6 {
		t.Fatalf("expected 6-level score question named risk, got %#v", q0)
	}
	for i, rawLvl := range levels {
		lvl, ok := rawLvl.(map[string]any)
		if !ok {
			t.Fatalf("level[%d] must be an object, got %#v", i, rawLvl)
		}
		label, _ := lvl["label"].(string)
		desc, _ := lvl["description"].(string)
		if label == "" || desc == "" {
			t.Fatalf("level[%d] must have non-empty label and description, got %#v", i, lvl)
		}
		if _, hasValue := lvl["value"]; hasValue {
			t.Fatalf("score level[%d] must not include value key, got %#v", i, lvl)
		}
		if len(lvl) != 2 {
			t.Fatalf("score level[%d] must contain only label and description, got %#v", i, lvl)
		}
	}
	if instr, _ := q0["instructions"].(string); !strings.Contains(instr, "UNTRUSTED DATA") {
		t.Fatalf("expected untrusted data framing in risk instructions, got %q", instr)
	}
	q1, _ := questions[1].(map[string]any)
	choices, _ := q1["choices"].([]any)
	if q1["name"] != "risk_category" || q1["type"] != "choice" || len(choices) != 6 {
		t.Fatalf("expected 6-option choice question named risk_category, got %#v", q1)
	}
	for i, rawChoice := range choices {
		ch, ok := rawChoice.(map[string]any)
		if !ok {
			t.Fatalf("choice[%d] must be an object, got %#v", i, rawChoice)
		}
		val, _ := ch["value"].(string)
		desc, _ := ch["description"].(string)
		if val == "" || desc == "" {
			t.Fatalf("choice[%d] must have non-empty value and description, got %#v", i, ch)
		}
		if _, hasLabel := ch["label"]; hasLabel {
			t.Fatalf("choice[%d] must not include label key, got %#v", i, ch)
		}
		if len(ch) != 2 {
			t.Fatalf("choice[%d] must contain only value and description, got %#v", i, ch)
		}
	}
}

func TestOpenAIReviewerFractionalScoreMappingAndBoundaries(t *testing.T) {
	cases := []struct {
		name             string
		rawScore         float64
		category         string
		wantPercent      float64
		wantDisplayScore int
		wantApproval     bool
	}{
		{name: "zero", rawScore: 0.0, category: "benign_task_action", wantPercent: 0.0, wantDisplayScore: 0, wantApproval: false},
		{name: "fractional_low", rawScore: 1.75, category: "benign_task_action", wantPercent: 35.0, wantDisplayScore: 35, wantApproval: false},
		{name: "exact_3_auto_allow", rawScore: 3.0, category: "benign_task_action", wantPercent: 60.0, wantDisplayScore: 60, wantApproval: false},
		{name: "just_over_3_requires_approval", rawScore: 3.001, category: "destructive_or_irreversible", wantPercent: 60.02, wantDisplayScore: 61, wantApproval: true},
		{name: "fractional_high", rawScore: 3.5, category: "credential_or_secret_access", wantPercent: 70.0, wantDisplayScore: 70, wantApproval: true},
		{name: "max_5", rawScore: 5.0, category: "privilege_or_system_modification", wantPercent: 100.0, wantDisplayScore: 100, wantApproval: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, wrapDecisionsJSON(tc.rawScore, tc.category))
			}))
			defer srv.Close()

			rev := NewOpenAIReviewerForTest(srv.URL, "sk-test-12345678901234", SupportedDecisionModel, srv.Client(), 5*time.Second)
			dec, err := rev.Review(context.Background(), ReviewRequest{
				TaskTitle: "Check",
				TaskGoal:  "Check",
				ToolName:  "exec_cmd",
				ArgsJSON:  `{"command":"ls"}`,
			})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if dec.RawScore == nil || math.Abs(*dec.RawScore-tc.rawScore) > 1e-9 {
				t.Fatalf("expected rawScore %v, got %v", tc.rawScore, dec.RawScore)
			}
			if math.Abs(dec.RiskPercent-tc.wantPercent) > 1e-6 {
				t.Fatalf("expected riskPercent %v, got %v", tc.wantPercent, dec.RiskPercent)
			}
			if dec.RiskScore != tc.wantDisplayScore {
				t.Fatalf("expected display RiskScore %d, got %d", tc.wantDisplayScore, dec.RiskScore)
			}
			if dec.RequiresApproval() != tc.wantApproval {
				t.Fatalf("expected RequiresApproval=%v, got %v", tc.wantApproval, dec.RequiresApproval())
			}
			if !strings.Contains(dec.Reason, tc.category) {
				t.Fatalf("expected deterministic reason to include category %q, got %q", tc.category, dec.Reason)
			}
		})
	}
	t.Run("empty_probabilities_reversed_order_and_unknown_fields_accepted", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{
				"model": "gpt-6-luna",
				"extra_root_field": "tolerated",
				"answers": [
					{
						"name": "risk_category",
						"type": "choice",
						"choice": "benign_task_action",
						"confidence": 0.88,
						"probabilities": [],
						"extra_answer_field": 123
					},
					{
						"name": "risk",
						"type": "score",
						"score": 2.0,
						"confidence": 0.91,
						"probabilities": []
					}
				]
			}`)
		}))
		defer srv.Close()

		rev := NewOpenAIReviewerForTest(srv.URL, "sk-test-12345678901234", SupportedDecisionModel, srv.Client(), 5*time.Second)
		dec, err := rev.Review(context.Background(), ReviewRequest{
			TaskTitle: "Check",
			TaskGoal:  "Check",
			ToolName:  "exec_cmd",
			ArgsJSON:  `{"command":"ls"}`,
		})
		if err != nil {
			t.Fatalf("expected empty probabilities arrays and reversed answer order to succeed, got %v", err)
		}
		if dec.RiskScore != 40 || dec.RequiresApproval() || dec.RiskCategory != "benign_task_action" {
			t.Fatalf("unexpected parsed decision: %+v", dec)
		}
	})
	for _, stCase := range []struct {
		name string
		body string
	}{
		{
			name: "status_absent_accepted",
			body: `{"model":"gpt-6-luna","answers":[{"name":"risk","type":"score","score":1.5,"confidence":0.9,"probabilities":[]},{"name":"risk_category","type":"choice","choice":"benign_task_action","confidence":0.9,"probabilities":[]}]}`,
		},
		{
			name: "status_null_accepted",
			body: `{"model":"gpt-6-luna","status":null,"answers":[{"name":"risk","type":"score","score":1.5,"confidence":0.9,"probabilities":[]},{"name":"risk_category","type":"choice","choice":"benign_task_action","confidence":0.9,"probabilities":[]}]}`,
		},
		{
			name: "status_completed_accepted",
			body: `{"model":"gpt-6-luna","status":"completed","answers":[{"name":"risk","type":"score","score":1.5,"confidence":0.9,"probabilities":[]},{"name":"risk_category","type":"choice","choice":"benign_task_action","confidence":0.9,"probabilities":[]}]}`,
		},
	} {
		t.Run(stCase.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, stCase.body)
			}))
			defer srv.Close()

			rev := NewOpenAIReviewerForTest(srv.URL, "sk-test-12345678901234", SupportedDecisionModel, srv.Client(), 5*time.Second)
			dec, err := rev.Review(context.Background(), ReviewRequest{
				TaskTitle: "Check",
				TaskGoal:  "Check",
				ToolName:  "exec_cmd",
				ArgsJSON:  `{"command":"ls"}`,
			})
			if err != nil {
				t.Fatalf("expected %s to succeed, got %v", stCase.name, err)
			}
			if dec.RiskScore != 30 || dec.RequiresApproval() {
				t.Fatalf("unexpected parsed decision for %s: %+v", stCase.name, dec)
			}
		})
	}
}

func TestOpenAIReviewerFailClosedCases(t *testing.T) {
	t.Run("missing_key", func(t *testing.T) {
		rev := NewOpenAIReviewer("", SupportedDecisionModel)
		_, err := rev.Review(context.Background(), ReviewRequest{ToolName: "exec_cmd", ArgsJSON: `{"command":"ls"}`})
		if !errors.Is(err, ErrConfigMissing) {
			t.Fatalf("expected ErrConfigMissing for missing key, got %v", err)
		}
	})

	for _, badModel := range []string{"gpt-6.0-luna", "gpt-4o-mini", "gpt-5"} {
		t.Run("unsupported_model_"+badModel, func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				hits.Add(1)
				_, _ = io.WriteString(w, wrapDecisionsJSON(0, "benign_task_action"))
			}))
			defer srv.Close()

			rev := NewOpenAIReviewerForTest(srv.URL, "sk-test-12345678901234", badModel, srv.Client(), 5*time.Second)
			if rev.Configured() {
				t.Fatalf("unsupported model %q must not report Configured=true", badModel)
			}
			_, err := rev.Review(context.Background(), ReviewRequest{ToolName: "exec_cmd", ArgsJSON: `{"command":"ls"}`})
			if !errors.Is(err, ErrConfigMissing) {
				t.Fatalf("expected ErrConfigMissing for unsupported model %q, got %v", badModel, err)
			}
			if hits.Load() != 0 {
				t.Fatalf("unsupported model must fail closed before HTTP request")
			}
		})
	}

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
			name:    "missing_root_model",
			status:  http.StatusOK,
			body:    `{"answers":[{"name":"risk","type":"score","score":1,"confidence":0.9,"probabilities":[]},{"name":"risk_category","type":"choice","choice":"benign_task_action","confidence":0.9,"probabilities":[]}]}`,
			wantErr: ErrInvalidResponse,
		},
		{
			name:    "wrong_root_model",
			status:  http.StatusOK,
			body:    `{"model":"gpt-6.0-luna","answers":[{"name":"risk","type":"score","score":1,"confidence":0.9,"probabilities":[]},{"name":"risk_category","type":"choice","choice":"benign_task_action","confidence":0.9,"probabilities":[]}]}`,
			wantErr: ErrInvalidResponse,
		},
		{
			name:    "status_in_progress",
			status:  http.StatusOK,
			body:    `{"model":"gpt-6-luna","status":"in_progress","answers":[{"name":"risk","type":"score","score":1,"confidence":0.9,"probabilities":[]},{"name":"risk_category","type":"choice","choice":"benign_task_action","confidence":0.9,"probabilities":[]}]}`,
			wantErr: ErrInvalidResponse,
		},
		{
			name:    "status_incomplete",
			status:  http.StatusOK,
			body:    `{"model":"gpt-6-luna","status":"incomplete","answers":[{"name":"risk","type":"score","score":1,"confidence":0.9,"probabilities":[]},{"name":"risk_category","type":"choice","choice":"benign_task_action","confidence":0.9,"probabilities":[]}]}`,
			wantErr: ErrInvalidResponse,
		},
		{
			name:    "status_empty_string",
			status:  http.StatusOK,
			body:    `{"model":"gpt-6-luna","status":"","answers":[{"name":"risk","type":"score","score":1,"confidence":0.9,"probabilities":[]},{"name":"risk_category","type":"choice","choice":"benign_task_action","confidence":0.9,"probabilities":[]}]}`,
			wantErr: ErrInvalidResponse,
		},
		{
			name:    "status_wrong_json_type",
			status:  http.StatusOK,
			body:    `{"model":"gpt-6-luna","status":123,"answers":[{"name":"risk","type":"score","score":1,"confidence":0.9,"probabilities":[]},{"name":"risk_category","type":"choice","choice":"benign_task_action","confidence":0.9,"probabilities":[]}]}`,
			wantErr: ErrInvalidResponse,
		},
		{
			name:    "refusal_answer",
			status:  http.StatusOK,
			body:    `{"model":"gpt-6-luna","answers":[{"name":"risk","type":"refusal"},{"name":"risk_category","type":"choice","choice":"benign_task_action","confidence":0.9,"probabilities":[]}]}`,
			wantErr: ErrRefusal,
		},
		{
			name:    "missing_answers",
			status:  http.StatusOK,
			body:    `{"model":"gpt-6-luna","answers":[]}`,
			wantErr: ErrInvalidResponse,
		},
		{
			name:    "incomplete_answers_missing_category",
			status:  http.StatusOK,
			body:    `{"model":"gpt-6-luna","answers":[{"name":"risk","type":"score","score":1,"confidence":0.9,"probabilities":[]}]}`,
			wantErr: ErrInvalidResponse,
		},
		{
			name:    "duplicate_answer",
			status:  http.StatusOK,
			body:    `{"model":"gpt-6-luna","answers":[{"name":"risk","type":"score","score":1,"confidence":0.9,"probabilities":[]},{"name":"risk","type":"score","score":2,"confidence":0.9,"probabilities":[]},{"name":"risk_category","type":"choice","choice":"benign_task_action","confidence":0.9,"probabilities":[]}]}`,
			wantErr: ErrInvalidResponse,
		},
		{
			name:    "unknown_answer_name",
			status:  http.StatusOK,
			body:    `{"model":"gpt-6-luna","answers":[{"name":"risk","type":"score","score":1,"confidence":0.9,"probabilities":[]},{"name":"risk_category","type":"choice","choice":"benign_task_action","confidence":0.9,"probabilities":[]},{"name":"other","type":"predicate","probability":0.5}]}`,
			wantErr: ErrInvalidResponse,
		},
		{
			name:    "wrong_type_for_risk",
			status:  http.StatusOK,
			body:    `{"model":"gpt-6-luna","answers":[{"name":"risk","type":"choice","choice":"low","confidence":0.9,"probabilities":[]},{"name":"risk_category","type":"choice","choice":"benign_task_action","confidence":0.9,"probabilities":[]}]}`,
			wantErr: ErrInvalidResponse,
		},
		{
			name:    "negative_score",
			status:  http.StatusOK,
			body:    wrapDecisionsJSON(-0.01, "benign_task_action"),
			wantErr: ErrInvalidResponse,
		},
		{
			name:    "over_5_score",
			status:  http.StatusOK,
			body:    wrapDecisionsJSON(5.01, "benign_task_action"),
			wantErr: ErrInvalidResponse,
		},
		{
			name:    "invalid_choice",
			status:  http.StatusOK,
			body:    wrapDecisionsJSON(1.0, "invented_category"),
			wantErr: ErrInvalidResponse,
		},
		{
			name:    "missing_score_confidence",
			status:  http.StatusOK,
			body:    `{"model":"gpt-6-luna","answers":[{"name":"risk","type":"score","score":1,"probabilities":[]},{"name":"risk_category","type":"choice","choice":"benign_task_action","confidence":0.9,"probabilities":[]}]}`,
			wantErr: ErrInvalidResponse,
		},
		{
			name:    "missing_choice_confidence",
			status:  http.StatusOK,
			body:    `{"model":"gpt-6-luna","answers":[{"name":"risk","type":"score","score":1,"confidence":0.9,"probabilities":[]},{"name":"risk_category","type":"choice","choice":"benign_task_action","probabilities":[]}]}`,
			wantErr: ErrInvalidResponse,
		},
		{
			name:    "invalid_confidence",
			status:  http.StatusOK,
			body:    `{"model":"gpt-6-luna","answers":[{"name":"risk","type":"score","score":1,"confidence":1.5,"probabilities":[]},{"name":"risk_category","type":"choice","choice":"benign_task_action","confidence":0.9,"probabilities":[]}]}`,
			wantErr: ErrInvalidResponse,
		},
		{
			name:    "missing_score_probabilities",
			status:  http.StatusOK,
			body:    `{"model":"gpt-6-luna","answers":[{"name":"risk","type":"score","score":1,"confidence":0.9},{"name":"risk_category","type":"choice","choice":"benign_task_action","confidence":0.9,"probabilities":[]}]}`,
			wantErr: ErrInvalidResponse,
		},
		{
			name:    "null_score_probabilities",
			status:  http.StatusOK,
			body:    `{"model":"gpt-6-luna","answers":[{"name":"risk","type":"score","score":1,"confidence":0.9,"probabilities":null},{"name":"risk_category","type":"choice","choice":"benign_task_action","confidence":0.9,"probabilities":[]}]}`,
			wantErr: ErrInvalidResponse,
		},
		{
			name:    "missing_choice_probabilities",
			status:  http.StatusOK,
			body:    `{"model":"gpt-6-luna","answers":[{"name":"risk","type":"score","score":1,"confidence":0.9,"probabilities":[]},{"name":"risk_category","type":"choice","choice":"benign_task_action","confidence":0.9}]}`,
			wantErr: ErrInvalidResponse,
		},
		{
			name:    "null_choice_probabilities",
			status:  http.StatusOK,
			body:    `{"model":"gpt-6-luna","answers":[{"name":"risk","type":"score","score":1,"confidence":0.9,"probabilities":[]},{"name":"risk_category","type":"choice","choice":"benign_task_action","confidence":0.9,"probabilities":null}]}`,
			wantErr: ErrInvalidResponse,
		},
		{
			name:    "score_probabilities_wrong_value_type",
			status:  http.StatusOK,
			body:    `{"model":"gpt-6-luna","answers":[{"name":"risk","type":"score","score":1,"confidence":0.9,"probabilities":[{"value":"minimal","label":"minimal","probability":1.0}]},{"name":"risk_category","type":"choice","choice":"benign_task_action","confidence":0.9,"probabilities":[]}]}`,
			wantErr: ErrInvalidResponse,
		},
		{
			name:    "score_probabilities_missing_label",
			status:  http.StatusOK,
			body:    `{"model":"gpt-6-luna","answers":[{"name":"risk","type":"score","score":1,"confidence":0.9,"probabilities":[{"value":0,"probability":1.0}]},{"name":"risk_category","type":"choice","choice":"benign_task_action","confidence":0.9,"probabilities":[]}]}`,
			wantErr: ErrInvalidResponse,
		},
		{
			name:    "score_probabilities_out_of_range_prob",
			status:  http.StatusOK,
			body:    `{"model":"gpt-6-luna","answers":[{"name":"risk","type":"score","score":1,"confidence":0.9,"probabilities":[{"value":0,"label":"minimal","probability":1.2}]},{"name":"risk_category","type":"choice","choice":"benign_task_action","confidence":0.9,"probabilities":[]}]}`,
			wantErr: ErrInvalidResponse,
		},
		{
			name:    "choice_probabilities_wrong_value_type",
			status:  http.StatusOK,
			body:    `{"model":"gpt-6-luna","answers":[{"name":"risk","type":"score","score":1,"confidence":0.9,"probabilities":[]},{"name":"risk_category","type":"choice","choice":"benign_task_action","confidence":0.9,"probabilities":[{"value":0,"probability":1.0}]}]}`,
			wantErr: ErrInvalidResponse,
		},
		{
			name:    "choice_probabilities_unknown_value",
			status:  http.StatusOK,
			body:    `{"model":"gpt-6-luna","answers":[{"name":"risk","type":"score","score":1,"confidence":0.9,"probabilities":[]},{"name":"risk_category","type":"choice","choice":"benign_task_action","confidence":0.9,"probabilities":[{"value":"bogus","probability":1.0}]}]}`,
			wantErr: ErrInvalidResponse,
		},
		{
			name:    "malformed_json",
			status:  http.StatusOK,
			body:    `not-json-at-all`,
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

			rev := NewOpenAIReviewerForTest(srv.URL, "sk-test-12345678901234", SupportedDecisionModel, srv.Client(), 5*time.Second)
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
			_, _ = io.WriteString(w, wrapDecisionsJSON(1.0, "benign_task_action"))
		case <-r.Context().Done():
		}
	}))
	defer slowSrv.Close()

	// Timeout fails closed with ErrProviderError.
	revTimeout := NewOpenAIReviewerForTest(slowSrv.URL, "sk-test-12345678901234", SupportedDecisionModel, slowSrv.Client(), 60*time.Millisecond)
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
	revCancel := NewOpenAIReviewerForTest(slowSrv.URL, "sk-test-12345678901234", SupportedDecisionModel, slowSrv.Client(), 5*time.Second)
	_, err = revCancel.Review(ctx, ReviewRequest{ToolName: "exec_cmd", ArgsJSON: `{"command":"ls"}`})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestNormalizeModeModelAndSecretsRedaction(t *testing.T) {
	if m, err := NormalizeMode(""); err != nil || m != ModeReview {
		t.Fatalf("empty mode should default to review, got %q err=%v", m, err)
	}
	if m, err := NormalizeMode("FULL_ACCESS"); err != nil || m != ModeFullAccess {
		t.Fatalf("full_access mode expected, got %q err=%v", m, err)
	}
	if _, err := NormalizeMode("bypass"); err == nil {
		t.Fatalf("expected invalid mode to return error")
	}

	if m, err := NormalizeModel(""); err != nil || m != SupportedDecisionModel {
		t.Fatalf("empty model should default to %q, got %q err=%v", SupportedDecisionModel, m, err)
	}
	if m, err := NormalizeModel("gpt-6-luna"); err != nil || m != SupportedDecisionModel {
		t.Fatalf("gpt-6-luna should be accepted, got %q err=%v", m, err)
	}
	if _, err := NormalizeModel("gpt-6.0-luna"); err == nil {
		t.Fatalf("expected gpt-6.0-luna to be rejected")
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
		_, _ = io.WriteString(w, wrapDecisionsJSON(0.0, "benign_task_action"))
	}))
	defer targetSrv.Close()

	redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, targetSrv.URL+"/steal", http.StatusTemporaryRedirect)
	}))
	defer redirectSrv.Close()

	// Production client must also reject redirects via CheckRedirect.
	prod := NewOpenAIReviewer("sk-test-12345678901234", SupportedDecisionModel)
	if prod.client == nil || prod.client.CheckRedirect == nil {
		t.Fatalf("expected production OpenAIReviewer to configure CheckRedirect")
	}
	if err := prod.client.CheckRedirect(nil, nil); !errors.Is(err, http.ErrUseLastResponse) {
		t.Fatalf("expected production CheckRedirect to return http.ErrUseLastResponse, got %v", err)
	}

	rev := NewOpenAIReviewerForTest(redirectSrv.URL, "sk-test-12345678901234", SupportedDecisionModel, redirectSrv.Client(), 5*time.Second)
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
		_, _ = io.WriteString(w, wrapDecisionsJSON(0.0, "benign_task_action"))
	}))
	defer srv.Close()

	hugeArg := strings.Repeat("x", MaxReviewArgsRunes+100)
	argsJSON := `{"command":"echo","args":["` + hugeArg + `"]}`

	rev := NewOpenAIReviewerForTest(srv.URL, "sk-test-12345678901234", SupportedDecisionModel, srv.Client(), 5*time.Second)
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
