package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/local/new-agent/internal/domain"
)

func TestResolveCapabilitiesAndRequestJSONProtocols(t *testing.T) {
	t.Run("openai_gpt6_luna_defaults_to_responses_with_medium_effort", func(t *testing.T) {
		caps, err := ResolveCapabilities("openai", "", "https://api.openai.com/v1", "gpt-6-luna", "")
		if err != nil {
			t.Fatalf("resolve caps: %v", err)
		}
		if caps.Protocol != ProtocolResponses || !caps.SendResponsesReasoning || caps.ReasoningEffort != "medium" {
			t.Fatalf("unexpected caps: %+v", caps)
		}
	})

	t.Run("openai_compatible_proxy_defaults_to_chat_without_reasoning_params", func(t *testing.T) {
		caps, err := ResolveCapabilities("openai-compatible", "", "http://127.0.0.1:8089/v1", "gpt-6-luna", "high")
		if err != nil {
			t.Fatalf("resolve caps: %v", err)
		}
		if caps.Protocol != ProtocolChatCompletions || caps.SendResponsesReasoning || caps.SendChatToolNoneEffort {
			t.Fatalf("non-OpenAI compatible provider must not get OpenAI reasoning params: %+v", caps)
		}
	})

	t.Run("responses_exact_request_json_with_tools_and_call_id_roundtrip", func(t *testing.T) {
		var gotPath string
		var gotBody map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
				t.Errorf("decode request body: %v", err)
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, "event: response.output_text.delta\n")
			_, _ = fmt.Fprint(w, `data: {"type":"response.output_text.delta","delta":"All "}`+"\n\n")
			_, _ = fmt.Fprint(w, "event: response.output_text.delta\n")
			_, _ = fmt.Fprint(w, `data: {"type":"response.output_text.delta","delta":"done."}`+"\n\n")
			_, _ = fmt.Fprint(w, "event: response.completed\n")
			_, _ = fmt.Fprint(w, `data: {"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"All done."}]}],"usage":{"input_tokens":21,"output_tokens":7,"total_tokens":28}}}`+"\n\n")
		}))
		defer srv.Close()

		prov, caps, err := NewFromConfig(domain.ProviderConfig{
			Name:            "openai",
			BaseURL:         srv.URL + "/v1",
			Model:           "gpt-6-luna",
			ReasoningEffort: "low",
			APIKey:          "sk-test-resp",
		})
		if err != nil {
			t.Fatalf("NewFromConfig: %v", err)
		}
		if caps.Protocol != ProtocolResponses || prov.Name() != "openai-responses" {
			t.Fatalf("expected openai-responses provider, got proto=%s name=%s", caps.Protocol, prov.Name())
		}

		var deltas []string
		resp, err := prov.Complete(context.Background(), CompletionRequest{
			Model: "gpt-6-luna",
			Messages: []ChatMessage{
				{Role: "system", Content: "System policy"},
				{Role: "user", Content: "Check report.txt"},
				{
					Role: "assistant",
					ToolCalls: []ToolCall{{
						ID:        "call_abc_123",
						Name:      "file_read",
						Arguments: `{"path":"report.txt"}`,
					}},
				},
				{Role: "tool", ToolCallID: "call_abc_123", Name: "file_read", Content: "PASS"},
			},
			Tools: []ToolDef{{
				Name:        "file_read",
				Description: "Read file",
				Parameters:  map[string]any{"type": "object"},
			}},
			MaxTokens: 512,
		}, func(d string) { deltas = append(deltas, d) })
		if err != nil {
			t.Fatalf("Complete failed: %v", err)
		}
		if gotPath != "/v1/responses" {
			t.Fatalf("expected /v1/responses, got %q", gotPath)
		}
		if resp.Content != "All done." || strings.Join(deltas, "") != "All done." {
			t.Fatalf("unexpected content=%q deltas=%v", resp.Content, deltas)
		}
		if resp.Usage.PromptTokens != 21 || resp.Usage.CompletionTokens != 7 || resp.Usage.TotalTokens != 28 {
			t.Fatalf("unexpected usage: %+v", resp.Usage)
		}

		if gotBody["model"] != "gpt-6-luna" || gotBody["instructions"] != "System policy" {
			t.Fatalf("unexpected model/instructions: %+v", gotBody)
		}
		if _, hasMsgs := gotBody["messages"]; hasMsgs {
			t.Fatalf("Responses API request must use input, not messages: %+v", gotBody)
		}
		reasoning, ok := gotBody["reasoning"].(map[string]any)
		if !ok || reasoning["effort"] != "low" {
			t.Fatalf("expected reasoning.effort=low, got %#v", gotBody["reasoning"])
		}
		if gotBody["max_output_tokens"] != float64(512) {
			t.Fatalf("expected max_output_tokens=512, got %#v", gotBody["max_output_tokens"])
		}
		tools, ok := gotBody["tools"].([]any)
		if !ok || len(tools) != 1 {
			t.Fatalf("expected 1 flat tool, got %#v", gotBody["tools"])
		}
		tool0 := tools[0].(map[string]any)
		if tool0["type"] != "function" || tool0["name"] != "file_read" {
			t.Fatalf("expected flat Responses tool definition, got %#v", tool0)
		}
		if _, nested := tool0["function"]; nested {
			t.Fatalf("Responses tool definition must not nest function object: %#v", tool0)
		}

		input, ok := gotBody["input"].([]any)
		if !ok || len(input) != 3 {
			t.Fatalf("expected 3 input items (user, function_call, function_call_output), got %#v", gotBody["input"])
		}
		fc := input[1].(map[string]any)
		if fc["type"] != "function_call" || fc["call_id"] != "call_abc_123" || fc["name"] != "file_read" {
			t.Fatalf("unexpected function_call input item: %#v", fc)
		}
		fco := input[2].(map[string]any)
		if fco["type"] != "function_call_output" || fco["call_id"] != "call_abc_123" || fco["output"] != "PASS" {
			t.Fatalf("unexpected function_call_output input item: %#v", fco)
		}
	})

	t.Run("explicit_chat_completions_openai_gpt6_luna_with_tools_sends_reasoning_effort_none_only_there", func(t *testing.T) {
		var payloads []map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			payloads = append(payloads, body)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"choices":[{"finish_reason":"stop","message":{"content":"ok"}}],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}`)
		}))
		defer srv.Close()

		// 1) Explicit Chat Completions with OpenAI GPT-6 Luna + tools -> reasoning_effort=none
		openAIChat, _, err := NewFromConfig(domain.ProviderConfig{
			Name:     "openai",
			Protocol: "chat_completions",
			BaseURL:  srv.URL + "/v1",
			Model:    "gpt-6-luna",
			APIKey:   "sk-openai",
		})
		if err != nil {
			t.Fatalf("NewFromConfig openai chat: %v", err)
		}
		_, err = openAIChat.Complete(context.Background(), CompletionRequest{
			Model:    "gpt-6-luna",
			Messages: []ChatMessage{{Role: "user", Content: "hi"}},
			Tools:    []ToolDef{{Name: "file_read", Description: "read", Parameters: map[string]any{"type": "object"}}},
		}, nil)
		if err != nil {
			t.Fatalf("openai chat with tools: %v", err)
		}
		if payloads[0]["reasoning_effort"] != "none" {
			t.Fatalf("expected reasoning_effort=none for OpenAI GPT-6 Luna Chat Completions + tools, got %#v", payloads[0])
		}

		// 2) Same provider without tools -> must NOT force reasoning_effort=none
		_, err = openAIChat.Complete(context.Background(), CompletionRequest{
			Model:    "gpt-6-luna",
			Messages: []ChatMessage{{Role: "user", Content: "hi"}},
		}, nil)
		if err != nil {
			t.Fatalf("openai chat without tools: %v", err)
		}
		if _, has := payloads[1]["reasoning_effort"]; has {
			t.Fatalf("did not expect reasoning_effort without tools, got %#v", payloads[1])
		}

		// 3) Non-OpenAI compatible provider with tools -> must NEVER send reasoning or reasoning_effort
		compat, _, err := NewFromConfig(domain.ProviderConfig{
			Name:            "openai-compatible",
			Protocol:        "chat_completions",
			BaseURL:         srv.URL + "/v1",
			Model:           "gpt-6-luna",
			ReasoningEffort: "medium",
			APIKey:          "sk-other",
		})
		if err != nil {
			t.Fatalf("NewFromConfig compat: %v", err)
		}
		_, err = compat.Complete(context.Background(), CompletionRequest{
			Model:    "gpt-6-luna",
			Messages: []ChatMessage{{Role: "user", Content: "hi"}},
			Tools:    []ToolDef{{Name: "file_read", Description: "read", Parameters: map[string]any{"type": "object"}}},
		}, nil)
		if err != nil {
			t.Fatalf("compat chat with tools: %v", err)
		}
		if _, hasRE := payloads[2]["reasoning_effort"]; hasRE {
			t.Fatalf("non-OpenAI compatible provider must never receive reasoning_effort: %#v", payloads[2])
		}
		if _, hasR := payloads[2]["reasoning"]; hasR {
			t.Fatalf("non-OpenAI compatible provider must never receive reasoning: %#v", payloads[2])
		}
	})
}

func TestResponsesDecodeStreamingAndFailClosedErrors(t *testing.T) {
	t.Run("streaming_function_call_preserves_call_id_and_fragmented_args", func(t *testing.T) {
		stream := strings.Join([]string{
			"event: response.output_item.added",
			`data: {"type":"response.output_item.added","output_index":0,"item":{"id":"fc_item_1","type":"function_call","call_id":"call_resp_77","name":"verify_file","arguments":""}}`,
			"",
			"event: response.function_call_arguments.delta",
			`data: {"type":"response.function_call_arguments.delta","output_index":0,"item_id":"fc_item_1","delta":"{\"path\":\"re"}`,
			"",
			"event: response.function_call_arguments.delta",
			`data: {"type":"response.function_call_arguments.delta","output_index":0,"item_id":"fc_item_1","delta":"port.txt\"}"}`,
			"",
			"event: response.completed",
			`data: {"type":"response.completed","response":{"id":"resp_fc","status":"completed","output":[{"type":"function_call","id":"fc_item_1","call_id":"call_resp_77","name":"verify_file","arguments":"{\"path\":\"report.txt\"}"}],"usage":{"input_tokens":15,"output_tokens":9,"total_tokens":24}}}`,
			"",
		}, "\n")

		resp, err := decodeResponsesSSEStream(strings.NewReader(stream), nil)
		if err != nil {
			t.Fatalf("decodeResponsesSSEStream: %v", err)
		}
		if resp.FinishReason != "tool_calls" || len(resp.ToolCalls) != 1 {
			t.Fatalf("unexpected response: %+v", resp)
		}
		if resp.ToolCalls[0].ID != "call_resp_77" || resp.ToolCalls[0].Name != "verify_file" || resp.ToolCalls[0].Arguments != `{"path":"report.txt"}` {
			t.Fatalf("unexpected tool call: %+v", resp.ToolCalls[0])
		}
	})

	t.Run("fail_closed_sse_error_cases", func(t *testing.T) {
		cases := []struct {
			name      string
			stream    string
			retryable bool
		}{
			{
				name:      "missing_response_completed",
				stream:    "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"partial\"}\n\n",
				retryable: true,
			},
			{
				name:      "malformed_json_frame",
				stream:    "data: {\"type\":\"response.output_text.delta\",SECRET_LEAK\n\n",
				retryable: true,
			},
			{
				name:      "response_incomplete",
				stream:    "event: response.incomplete\ndata: {\"type\":\"response.incomplete\",\"response\":{\"status\":\"incomplete\"}}\n\n",
				retryable: true,
			},
			{
				name:      "response_failed",
				stream:    "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"status\":\"failed\"}}\n\n",
				retryable: true,
			},
			{
				name:      "refusal_delta",
				stream:    "event: response.refusal.delta\ndata: {\"type\":\"response.refusal.delta\",\"delta\":\"cannot comply\"}\n\nevent: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output\":[]}}\n\n",
				retryable: false,
			},
			{
				name:      "missing_call_id_in_function_call",
				stream:    "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output\":[{\"type\":\"function_call\",\"name\":\"file_read\",\"arguments\":\"{\\\"path\\\":\\\"a.txt\\\"}\"}]}}\n\n",
				retryable: true,
			},
			{
				name:      "truncated_tool_arguments",
				stream:    "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output\":[{\"type\":\"function_call\",\"call_id\":\"call_1\",\"name\":\"file_read\",\"arguments\":\"{\\\"path\\\":\"}]}}\n\n",
				retryable: true,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := decodeResponsesSSEStream(strings.NewReader(tc.stream), nil)
				if err == nil {
					t.Fatalf("expected error for %s", tc.name)
				}
				var pe *ProviderError
				if !errors.As(err, &pe) {
					t.Fatalf("expected *ProviderError, got %T: %v", err, err)
				}
				if pe.Retryable != tc.retryable {
					t.Fatalf("expected retryable=%v, got %v (%v)", tc.retryable, pe.Retryable, pe)
				}
				if strings.Contains(pe.Message, "SECRET_LEAK") {
					t.Fatalf("error leaked payload: %q", pe.Message)
				}
			})
		}
	})

	t.Run("non_stream_json_valid_and_refusal", func(t *testing.T) {
		valid := `{"id":"resp_ok","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hello responses"}]}],"usage":{"input_tokens":10,"output_tokens":3,"total_tokens":13}}`
		resp, err := decodeResponsesNonStreamJSON(strings.NewReader(valid))
		if err != nil || resp.Content != "hello responses" || resp.FinishReason != "stop" {
			t.Fatalf("unexpected non-stream result: resp=%+v err=%v", resp, err)
		}

		refusal := `{"id":"resp_ref","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"refusal","refusal":"policy refused"}]}]}`
		_, err = decodeResponsesNonStreamJSON(strings.NewReader(refusal))
		var pe *ProviderError
		if !errors.As(err, &pe) || pe.Retryable {
			t.Fatalf("expected non-retryable refusal ProviderError, got %v", err)
		}
	})
}

func TestNormalizeOriginValidation(t *testing.T) {
	good := []struct {
		in         string
		wantBase   string
		wantOrigin string
	}{
		{"https://api.openai.com/v1/", "https://api.openai.com/v1", "https://api.openai.com:443"},
		{"HTTPS://API.OPENAI.COM:443/v1", "https://api.openai.com/v1", "https://api.openai.com:443"},
		{"http://127.0.0.1:8080/v1/", "http://127.0.0.1:8080/v1", "http://127.0.0.1:8080"},
		{"http://localhost/v1", "http://localhost/v1", "http://localhost:80"},
		{"http://[::1]:9000/v1/", "http://[::1]:9000/v1", "http://[::1]:9000"},
	}
	for _, tc := range good {
		base, origin, err := NormalizeOrigin(tc.in)
		if err != nil {
			t.Fatalf("NormalizeOrigin(%q) unexpected error: %v", tc.in, err)
		}
		if base != tc.wantBase || origin != tc.wantOrigin {
			t.Fatalf("NormalizeOrigin(%q) = (%q, %q), want (%q, %q)", tc.in, base, origin, tc.wantBase, tc.wantOrigin)
		}
	}

	bad := []string{
		"",
		"file:///etc/passwd",
		"ftp://example.com/v1",
		"https://user:secret@api.openai.com/v1",
		"https://api.openai.com/v1?key=abc",
		"https://api.openai.com/v1#frag",
		"http://169.254.169.254/latest/meta-data",
		"http://metadata.google.internal/v1",
		"http://0.0.0.0:8080/v1",
		"http://example.com:99999/v1",
	}
	for _, raw := range bad {
		if _, _, err := NormalizeOrigin(raw); err == nil {
			t.Fatalf("expected NormalizeOrigin(%q) to fail", raw)
		}
	}
}
