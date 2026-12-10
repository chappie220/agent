package provider

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

type failingReader struct {
	err error
}

func (f failingReader) Read([]byte) (int, error) {
	return 0, f.err
}

func assertRetryableProviderError(t *testing.T, err error, forbidden string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error, got nil")
	}
	var pe *ProviderError
	if !errors.As(err, &pe) {
		t.Fatalf("expected *ProviderError, got %T: %v", err, err)
	}
	if !pe.Retryable {
		t.Fatalf("expected Retryable=true, got false (message=%q)", pe.Message)
	}
	if strings.TrimSpace(pe.Message) == "" {
		t.Fatalf("expected non-empty error message")
	}
	if forbidden != "" && strings.Contains(pe.Error(), forbidden) {
		t.Fatalf("error message leaked payload substring %q: %q", forbidden, pe.Error())
	}
}

func TestDecodeSSEStream_ValidTextWithDeltaCallback(t *testing.T) {
	stream := strings.Join([]string{
		`: keep-alive`,
		`data: {"choices":[{"delta":{"role":"assistant","content":"Hello, "},"finish_reason":null}]}`,
		``,
		`data: {"choices":[{"delta":{"content":"world!"},"finish_reason":null}]}`,
		``,
		`data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":12,"completion_tokens":4,"total_tokens":16}}`,
		``,
		`data: [DONE]`,
		``,
	}, "\n")

	var deltas []string
	resp, err := decodeSSEStream(strings.NewReader(stream), func(delta string) {
		deltas = append(deltas, delta)
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	wantDeltas := []string{"Hello, ", "world!"}
	if !slices.Equal(deltas, wantDeltas) {
		t.Fatalf("deltas = %v, want %v", deltas, wantDeltas)
	}
	if resp.Content != "Hello, world!" {
		t.Fatalf("content = %q, want %q", resp.Content, "Hello, world!")
	}
	if resp.FinishReason != "stop" {
		t.Fatalf("finish_reason = %q, want %q", resp.FinishReason, "stop")
	}
	if len(resp.ToolCalls) != 0 {
		t.Fatalf("tool_calls = %d, want 0", len(resp.ToolCalls))
	}
	if resp.Usage.TotalTokens != 16 {
		t.Fatalf("total_tokens = %d, want 16", resp.Usage.TotalTokens)
	}
}

func TestDecodeSSEStream_ValidFragmentedToolCallsSortedByIndex(t *testing.T) {
	stream := strings.Join([]string{
		`data: {"choices":[{"delta":{"tool_calls":[{"index":1,"id":"call_second","function":{"name":"read_","arguments":"{\"path\":"}}]},"finish_reason":null}]}`,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_first","function":{"name":"get_weather","arguments":""}}]},"finish_reason":null}]}`,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"city\":"}}]},"finish_reason":null}]}`,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":1,"function":{"name":"file","arguments":"\"notes.md\"}"}}]},"finish_reason":null}]}`,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"Tokyo\"}"}}]},"finish_reason":null}]}`,
		`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
		`data: [DONE]`,
		``,
	}, "\n")

	resp, err := decodeSSEStream(strings.NewReader(stream), nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.FinishReason != "tool_calls" {
		t.Fatalf("finish_reason = %q, want %q", resp.FinishReason, "tool_calls")
	}
	if len(resp.ToolCalls) != 2 {
		t.Fatalf("tool_calls = %d, want 2", len(resp.ToolCalls))
	}
	if tc := resp.ToolCalls[0]; tc.ID != "call_first" || tc.Name != "get_weather" || tc.Arguments != `{"city":"Tokyo"}` {
		t.Fatalf("tool_calls[0] = %+v", tc)
	}
	if tc := resp.ToolCalls[1]; tc.ID != "call_second" || tc.Name != "read_file" || tc.Arguments != `{"path":"notes.md"}` {
		t.Fatalf("tool_calls[1] = %+v", tc)
	}
}

func TestDecodeSSEStream_RejectsInvalidCompletions(t *testing.T) {
	tests := []struct {
		name      string
		stream    string
		forbidden string
	}{
		{
			name:   "empty_stream",
			stream: "",
		},
		{
			name:   "missing_done",
			stream: "data: {\"choices\":[{\"delta\":{\"content\":\"Hello\"},\"finish_reason\":\"stop\"}]}\n",
		},
		{
			name:   "missing_finish_reason",
			stream: "data: {\"choices\":[{\"delta\":{\"content\":\"Hello\"},\"finish_reason\":null}]}\ndata: [DONE]\n",
		},
		{
			name:   "finish_reason_length",
			stream: "data: {\"choices\":[{\"delta\":{\"content\":\"Partial\"},\"finish_reason\":\"length\"}]}\ndata: [DONE]\n",
		},
		{
			name:   "finish_reason_content_filter",
			stream: "data: {\"choices\":[{\"delta\":{\"content\":\"Filtered\"},\"finish_reason\":\"content_filter\"}]}\ndata: [DONE]\n",
		},
		{
			name:      "finish_reason_unsupported",
			stream:    "data: {\"choices\":[{\"delta\":{\"content\":\"Hi\"},\"finish_reason\":\"secret-reason-value\"}]}\ndata: [DONE]\n",
			forbidden: "secret-reason-value",
		},
		{
			name:   "empty_response",
			stream: "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\ndata: [DONE]\n",
		},
		{
			name:   "finish_reason_tool_calls_without_tool_calls",
			stream: "data: {\"choices\":[{\"delta\":{\"content\":\"Thinking\"},\"finish_reason\":\"tool_calls\"}]}\ndata: [DONE]\n",
		},
		{
			name:      "malformed_data_frame",
			stream:    "data: {\"choices\":[{\"delta\":{\"content\":\"secret-sse-payload\"}\ndata: [DONE]\n",
			forbidden: "secret-sse-payload",
		},
		{
			name:   "empty_data_frame",
			stream: "data: \ndata: [DONE]\n",
		},
		{
			name: "negative_tool_call_index",
			stream: strings.Join([]string{
				`data: {"choices":[{"delta":{"tool_calls":[{"index":-1,"id":"call_1","function":{"name":"read_file","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`,
				`data: [DONE]`,
			}, "\n") + "\n",
		},
		{
			name: "truncated_tool_call_arguments",
			stream: strings.Join([]string{
				`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"read_file","arguments":"{\"path\":"}}]},"finish_reason":null}]}`,
				`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
				`data: [DONE]`,
			}, "\n") + "\n",
		},
		{
			name: "invalid_tool_call_arguments_json",
			stream: strings.Join([]string{
				`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"read_file","arguments":"not-json"}}]},"finish_reason":null}]}`,
				`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
				`data: [DONE]`,
			}, "\n") + "\n",
		},
		{
			name: "incomplete_tool_call_missing_id",
			stream: strings.Join([]string{
				`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"read_file","arguments":"{}"}}]},"finish_reason":null}]}`,
				`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
				`data: [DONE]`,
			}, "\n") + "\n",
		},
		{
			name: "incomplete_tool_call_missing_name",
			stream: strings.Join([]string{
				`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"arguments":"{}"}}]},"finish_reason":null}]}`,
				`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
				`data: [DONE]`,
			}, "\n") + "\n",
		},
		{
			name: "incomplete_tool_call_missing_arguments",
			stream: strings.Join([]string{
				`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"read_file","arguments":""}}]},"finish_reason":null}]}`,
				`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
				`data: [DONE]`,
			}, "\n") + "\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := decodeSSEStream(strings.NewReader(tt.stream), nil)
			assertRetryableProviderError(t, err, tt.forbidden)
		})
	}
}

func TestDecodeSSEStream_ReadErrorIsRetryable(t *testing.T) {
	_, err := decodeSSEStream(failingReader{err: errors.New("connection reset: secret-stream-err")}, nil)
	assertRetryableProviderError(t, err, "secret-stream-err")
}

func TestDecodeNonStreamJSON_Valid(t *testing.T) {
	t.Run("text", func(t *testing.T) {
		body := `{"choices":[{"finish_reason":"stop","message":{"content":"hello"}}],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}`
		resp, err := decodeNonStreamJSON(strings.NewReader(body))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if resp.Content != "hello" || resp.FinishReason != "stop" || resp.Usage.TotalTokens != 7 {
			t.Fatalf("unexpected response: %+v", resp)
		}
	})

	t.Run("tool_call", func(t *testing.T) {
		body := `{"choices":[{"finish_reason":"tool_calls","message":{"tool_calls":[{"id":"call_1","function":{"name":"ping","arguments":"{\"host\":\"example.com\"}"}}]}}]}`
		resp, err := decodeNonStreamJSON(strings.NewReader(body))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if resp.FinishReason != "tool_calls" || len(resp.ToolCalls) != 1 {
			t.Fatalf("unexpected response: %+v", resp)
		}
		tc := resp.ToolCalls[0]
		if tc.ID != "call_1" || tc.Name != "ping" || tc.Arguments != `{"host":"example.com"}` {
			t.Fatalf("unexpected tool call: %+v", tc)
		}
	})
}

func TestDecodeNonStreamJSON_RejectsInvalid(t *testing.T) {
	tests := []struct {
		name      string
		body      string
		forbidden string
	}{
		{
			name: "empty_body",
			body: "",
		},
		{
			name: "empty_choices",
			body: `{"choices":[]}`,
		},
		{
			name: "missing_finish_reason",
			body: `{"choices":[{"message":{"content":"hello"}}]}`,
		},
		{
			name: "finish_reason_length",
			body: `{"choices":[{"finish_reason":"length","message":{"content":"partial"}}]}`,
		},
		{
			name: "finish_reason_content_filter",
			body: `{"choices":[{"finish_reason":"content_filter","message":{"content":"filtered"}}]}`,
		},
		{
			name: "empty_content",
			body: `{"choices":[{"finish_reason":"stop","message":{"content":"   "}}]}`,
		},
		{
			name:      "malformed_truncated_json",
			body:      `{"choices":[{"finish_reason":"stop","message":{"content":"secret-json-payload"`,
			forbidden: "secret-json-payload",
		},
		{
			name:      "trailing_data",
			body:      `{"choices":[{"finish_reason":"stop","message":{"content":"ok"}}]} secret-trailing`,
			forbidden: "secret-trailing",
		},
		{
			name: "tool_call_missing_id",
			body: `{"choices":[{"finish_reason":"tool_calls","message":{"tool_calls":[{"function":{"name":"ping","arguments":"{}"}}]}}]}`,
		},
		{
			name: "tool_call_missing_name",
			body: `{"choices":[{"finish_reason":"tool_calls","message":{"tool_calls":[{"id":"call_1","function":{"arguments":"{}"}}]}}]}`,
		},
		{
			name: "tool_call_missing_arguments",
			body: `{"choices":[{"finish_reason":"tool_calls","message":{"tool_calls":[{"id":"call_1","function":{"name":"ping","arguments":""}}]}}]}`,
		},
		{
			name: "tool_call_invalid_arguments_json",
			body: `{"choices":[{"finish_reason":"tool_calls","message":{"tool_calls":[{"id":"call_1","function":{"name":"ping","arguments":"{\"host\":"}}]}}]}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := decodeNonStreamJSON(strings.NewReader(tt.body))
			assertRetryableProviderError(t, err, tt.forbidden)
		})
	}
}

func TestDecodeNonStreamJSON_ReadErrorIsRetryable(t *testing.T) {
	_, err := decodeNonStreamJSON(failingReader{err: errors.New("broken pipe: secret-body-err")})
	assertRetryableProviderError(t, err, "secret-body-err")
}

func TestValidateCompletionResponseBoundsToolCallArguments(t *testing.T) {
	largeArg := `"` + strings.Repeat("a", maxToolArgumentsBytes) + `"`
	err := validateCompletionResponse(CompletionResponse{
		FinishReason: "tool_calls",
		ToolCalls:    []ToolCall{{ID: "call_large", Name: "file_write", Arguments: largeArg}},
	})
	if err == nil || !strings.Contains(err.Error(), "arguments exceeded maximum size") {
		t.Fatalf("expected oversized tool arguments to be rejected, got %v", err)
	}

	underIndividualCap := `"` + strings.Repeat("b", 180<<10) + `"`
	batchErr := validateCompletionResponse(CompletionResponse{
		FinishReason: "tool_calls",
		ToolCalls: []ToolCall{
			{ID: "call_1", Name: "file_write", Arguments: underIndividualCap},
			{ID: "call_2", Name: "file_write", Arguments: underIndividualCap},
			{ID: "call_3", Name: "file_write", Arguments: underIndividualCap},
		},
	})
	if batchErr == nil || !strings.Contains(batchErr.Error(), "tool call batch exceeded maximum size") {
		t.Fatalf("expected oversized tool-call batch to be rejected, got %v", batchErr)
	}
}
