package provider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/local/new-agent/internal/review"
)

type ToolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

type ToolCall struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type ChatMessage struct {
	Role       string     `json:"role"`
	Content    string     `json:"content,omitempty"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	Name       string     `json:"name,omitempty"`
}

type CompletionRequest struct {
	Model              string            `json:"model"`
	Messages           []ChatMessage     `json:"messages"`
	Tools              []ToolDef         `json:"tools,omitempty"`
	Temperature        float64           `json:"temperature,omitempty"`
	MaxTokens          int               `json:"max_tokens,omitempty"`
	PreviousResponseID string            `json:"previous_response_id,omitempty"`
	ContinuationInput  []json.RawMessage `json:"continuation_input,omitempty"`
	ReplayInputItems   []json.RawMessage `json:"replay_input_items,omitempty"`
	Stateless          bool              `json:"stateless,omitempty"`
	CompactThreshold   int               `json:"compact_threshold,omitempty"`
}

type Usage struct {
	PromptTokens        int64   `json:"prompt_tokens"`
	CompletionTokens    int64   `json:"completion_tokens"`
	TotalTokens         int64   `json:"total_tokens"`
	CostUSD             float64 `json:"cost_usd,omitempty"`
	CostStatus          string  `json:"cost_status"`
	TokenBreakdownKnown bool    `json:"-"`
}

type CompletionResponse struct {
	Content        string            `json:"content"`
	ToolCalls      []ToolCall        `json:"tool_calls,omitempty"`
	FinishReason   string            `json:"finish_reason"`
	Usage          Usage             `json:"usage"`
	ResponseID     string            `json:"response_id,omitempty"`
	RawOutputItems []json.RawMessage `json:"raw_output_items,omitempty"`
}

type ProviderError struct {
	StatusCode              int
	Retryable               bool
	Message                 string
	PreviousResponseInvalid bool
}

func (e *ProviderError) Error() string {
	// Never allow credentials to escape through ProviderError.Error().
	safeMsg := strings.TrimSpace(review.RedactSecrets(e.Message))
	if safeMsg == "" {
		return fmt.Sprintf("provider error (status=%d retryable=%v)", e.StatusCode, e.Retryable)
	}
	return fmt.Sprintf("provider error (status=%d retryable=%v): %s", e.StatusCode, e.Retryable, safeMsg)
}

type Provider interface {
	Name() string
	Complete(ctx context.Context, req CompletionRequest, onDelta func(string)) (CompletionResponse, error)
}

type OpenAICompatible struct {
	BaseURL         string
	APIKey          string
	ProviderName    string
	Protocol        string
	ReasoningEffort string
	Client          *http.Client
}

func NewOpenAICompatible(baseURL, apiKey string) *OpenAICompatible {
	baseURL = strings.TrimRight(baseURL, "/")
	if baseURL == "" {
		baseURL = "https://api.openai.com/v1"
	}
	return &OpenAICompatible{
		BaseURL: baseURL,
		APIKey:  apiKey,
		Client:  &http.Client{Timeout: 120 * time.Second},
	}
}

func (p *OpenAICompatible) Name() string { return "openai-compatible" }

func (p *OpenAICompatible) Complete(ctx context.Context, req CompletionRequest, onDelta func(string)) (CompletionResponse, error) {
	if p.APIKey == "" && !isLocalEndpoint(p.BaseURL) {
		return CompletionResponse{}, &ProviderError{
			StatusCode: 401,
			Retryable:  false,
			Message:    "provider API key is not configured",
		}
	}

	type wireTool struct {
		Type     string `json:"type"`
		Function struct {
			Name        string         `json:"name"`
			Description string         `json:"description"`
			Parameters  map[string]any `json:"parameters"`
		} `json:"function"`
	}
	type wireToolCall struct {
		ID       string `json:"id"`
		Type     string `json:"type"`
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	}
	type wireMsg struct {
		Role       string         `json:"role"`
		Content    any            `json:"content,omitempty"`
		ToolCalls  []wireToolCall `json:"tool_calls,omitempty"`
		ToolCallID string         `json:"tool_call_id,omitempty"`
		Name       string         `json:"name,omitempty"`
	}

	msgs := make([]wireMsg, 0, len(req.Messages))
	for _, m := range req.Messages {
		wm := wireMsg{
			Role:       m.Role,
			ToolCallID: m.ToolCallID,
			Name:       m.Name,
		}
		if m.Content != "" || len(m.ToolCalls) == 0 {
			wm.Content = m.Content
		}
		for _, tc := range m.ToolCalls {
			wtc := wireToolCall{ID: tc.ID, Type: "function"}
			wtc.Function.Name = tc.Name
			wtc.Function.Arguments = tc.Arguments
			wm.ToolCalls = append(wm.ToolCalls, wtc)
		}
		msgs = append(msgs, wm)
	}

	tools := make([]wireTool, 0, len(req.Tools))
	for _, t := range req.Tools {
		var wt wireTool
		wt.Type = "function"
		wt.Function.Name = t.Name
		wt.Function.Description = t.Description
		wt.Function.Parameters = t.Parameters
		tools = append(tools, wt)
	}

	caps, err := ResolveCapabilities(p.ProviderName, string(ProtocolChatCompletions), p.BaseURL, req.Model, p.ReasoningEffort)
	if err != nil {
		return CompletionResponse{}, &ProviderError{StatusCode: 400, Retryable: false, Message: err.Error()}
	}

	payload := map[string]any{
		"model":    req.Model,
		"messages": msgs,
		"stream":   true,
	}
	if len(tools) > 0 {
		payload["tools"] = tools
		if caps.SendChatToolNoneEffort {
			// OpenAI GPT-6 Luna in Chat Completions with function tools requires reasoning_effort="none".
			// Never sent to non-OpenAI compatible providers.
			payload["reasoning_effort"] = "none"
		}
	}
	if req.Temperature > 0 {
		payload["temperature"] = req.Temperature
	}
	if req.MaxTokens > 0 {
		payload["max_tokens"] = req.MaxTokens
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return CompletionResponse{}, err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.BaseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return CompletionResponse{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if p.APIKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+p.APIKey)
	}

	client := safeProviderHTTPClient(p.Client, p.BaseURL)
	resp, err := client.Do(httpReq)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return CompletionResponse{}, err
		}
		if errors.Is(err, errCrossOriginRedirect) {
			return CompletionResponse{}, &ProviderError{
				StatusCode: 400,
				Retryable:  false,
				Message:    "provider cross-origin redirect blocked",
			}
		}
		return CompletionResponse{}, &ProviderError{Retryable: true, Message: "provider request failed"}
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return CompletionResponse{}, &ProviderError{
			StatusCode: resp.StatusCode,
			Retryable:  false,
			Message:    fmt.Sprintf("provider returned unexpected HTTP %d redirect", resp.StatusCode),
		}
	}

	if resp.StatusCode >= 400 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		retryable := resp.StatusCode == 429 || resp.StatusCode >= 500
		return CompletionResponse{}, &ProviderError{
			StatusCode: resp.StatusCode,
			Retryable:  retryable,
			Message:    fmt.Sprintf("provider returned HTTP %d", resp.StatusCode),
		}
	}

	ct := resp.Header.Get("Content-Type")
	if strings.Contains(ct, "application/json") {
		return decodeNonStreamJSON(resp.Body)
	}
	return decodeSSEStream(resp.Body, onDelta)
}

func isLocalEndpoint(u string) bool {
	return strings.HasPrefix(u, "http://127.0.0.1") || strings.HasPrefix(u, "http://localhost")
}

const (
	maxNonStreamResponseBytes = 2 << 20
	maxSSELineBytes           = 2 << 20
	maxSSEStreamBytes         = 16 << 20
	maxToolArgumentsBytes     = 256 << 10
	maxToolCallBatchBytes     = 512 << 10
)

func decodeNonStreamJSON(r io.Reader) (CompletionResponse, error) {
	body, err := io.ReadAll(io.LimitReader(r, maxNonStreamResponseBytes+1))
	if err != nil {
		return CompletionResponse{}, &ProviderError{Retryable: true, Message: "failed to read provider response"}
	}
	if len(body) > maxNonStreamResponseBytes {
		return CompletionResponse{}, &ProviderError{Retryable: true, Message: "provider response exceeded maximum size"}
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return CompletionResponse{}, &ProviderError{Retryable: true, Message: "empty JSON response"}
	}

	var raw struct {
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content   string `json:"content"`
				ToolCalls []struct {
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
		Usage Usage `json:"usage"`
		costFields
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	if err := dec.Decode(&raw); err != nil {
		return CompletionResponse{}, &ProviderError{Retryable: true, Message: "malformed or truncated JSON response"}
	}
	var trailing json.RawMessage
	if err := dec.Decode(&trailing); err != io.EOF {
		return CompletionResponse{}, &ProviderError{Retryable: true, Message: "malformed JSON response: unexpected trailing data"}
	}
	if len(raw.Choices) == 0 {
		return CompletionResponse{}, &ProviderError{Retryable: true, Message: "incomplete response: missing choices"}
	}
	if raw.Usage.CostStatus != CostConfirmed {
		raw.costFields.apply(&raw.Usage)
	}
	c := raw.Choices[0]
	out := CompletionResponse{
		Content:      c.Message.Content,
		FinishReason: c.FinishReason,
		Usage:        raw.Usage,
	}
	for _, tc := range c.Message.ToolCalls {
		out.ToolCalls = append(out.ToolCalls, ToolCall{
			ID:        tc.ID,
			Name:      tc.Function.Name,
			Arguments: tc.Function.Arguments,
		})
	}
	if err := validateCompletionResponse(out); err != nil {
		return CompletionResponse{}, err
	}
	return out, nil
}

func decodeSSEStream(r io.Reader, onDelta func(string)) (CompletionResponse, error) {
	limited := &io.LimitedReader{R: r, N: maxSSEStreamBytes + 1}
	scanner := bufio.NewScanner(limited)
	scanner.Buffer(make([]byte, 0, 64*1024), maxSSELineBytes)

	var contentBuf strings.Builder
	var finishReason string
	usage := Usage{CostStatus: CostUnknown}
	tcMap := map[int]*ToolCall{}
	sawDone := false

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, ":") {
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			sawDone = true
			break
		}
		if data == "" {
			return CompletionResponse{}, &ProviderError{Retryable: true, Message: "malformed JSON in SSE data frame"}
		}
		var chunk struct {
			Choices []struct {
				FinishReason string `json:"finish_reason"`
				Delta        struct {
					Content   string `json:"content"`
					ToolCalls []struct {
						Index    int    `json:"index"`
						ID       string `json:"id"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
			} `json:"choices"`
			Usage *Usage `json:"usage"`
			costFields
		}
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			return CompletionResponse{}, &ProviderError{Retryable: true, Message: "malformed JSON in SSE data frame"}
		}
		if chunk.Usage != nil {
			previousCost := usage
			usage = *chunk.Usage
			if usage.CostStatus != CostConfirmed && previousCost.CostStatus == CostConfirmed {
				usage.CostStatus, usage.CostUSD = previousCost.CostStatus, previousCost.CostUSD
			}
		}
		if usage.CostStatus != CostConfirmed {
			chunk.costFields.apply(&usage)
		}
		if len(chunk.Choices) > 0 {
			ch := chunk.Choices[0]
			if ch.FinishReason != "" {
				finishReason = ch.FinishReason
			}
			if ch.Delta.Content != "" {
				contentBuf.WriteString(ch.Delta.Content)
				if onDelta != nil {
					onDelta(ch.Delta.Content)
				}
			}
			for _, tc := range ch.Delta.ToolCalls {
				if tc.Index < 0 {
					return CompletionResponse{}, &ProviderError{Retryable: true, Message: "malformed SSE data frame: invalid tool call index"}
				}
				entry, ok := tcMap[tc.Index]
				if !ok {
					entry = &ToolCall{}
					tcMap[tc.Index] = entry
				}
				if tc.ID != "" {
					entry.ID = tc.ID
				}
				if tc.Function.Name != "" {
					entry.Name += tc.Function.Name
				}
				if tc.Function.Arguments != "" {
					entry.Arguments += tc.Function.Arguments
				}
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return CompletionResponse{}, &ProviderError{Retryable: true, Message: "failed to read SSE stream"}
	}
	if limited.N <= 0 {
		return CompletionResponse{}, &ProviderError{Retryable: true, Message: "SSE stream exceeded maximum size"}
	}
	if !sawDone {
		return CompletionResponse{}, &ProviderError{Retryable: true, Message: "incomplete SSE stream: missing [DONE] terminator"}
	}

	out := CompletionResponse{
		Content:      contentBuf.String(),
		FinishReason: finishReason,
		Usage:        usage,
	}
	indices := make([]int, 0, len(tcMap))
	for idx := range tcMap {
		indices = append(indices, idx)
	}
	slices.Sort(indices)
	for _, idx := range indices {
		out.ToolCalls = append(out.ToolCalls, *tcMap[idx])
	}
	if err := validateCompletionResponse(out); err != nil {
		return CompletionResponse{}, err
	}
	if out.Usage.TotalTokens == 0 {
		out.Usage.CompletionTokens = int64(len(out.Content)/4 + 1)
		out.Usage.TotalTokens = out.Usage.PromptTokens + out.Usage.CompletionTokens
	}
	return out, nil
}

func validateCompletionResponse(out CompletionResponse) error {
	finishReason := strings.TrimSpace(out.FinishReason)
	if finishReason == "" {
		return &ProviderError{Retryable: true, Message: "incomplete response: missing finish_reason"}
	}
	switch finishReason {
	case "stop", "tool_calls":
	case "length", "content_filter":
		return &ProviderError{Retryable: true, Message: "incomplete response: finish_reason was " + finishReason}
	default:
		return &ProviderError{Retryable: true, Message: "incomplete response: unsupported finish_reason"}
	}

	hasContent := strings.TrimSpace(out.Content) != ""
	hasToolCalls := len(out.ToolCalls) > 0
	if !hasContent && !hasToolCalls {
		return &ProviderError{Retryable: true, Message: "incomplete response: empty content and no tool calls"}
	}
	if finishReason == "tool_calls" && !hasToolCalls {
		return &ProviderError{Retryable: true, Message: "incomplete response: finish_reason tool_calls without tool calls"}
	}

	totalToolCallBytes := 0
	for _, tc := range out.ToolCalls {
		if strings.TrimSpace(tc.ID) == "" {
			return &ProviderError{Retryable: true, Message: "incomplete response: tool call missing id"}
		}
		if strings.TrimSpace(tc.Name) == "" {
			return &ProviderError{Retryable: true, Message: "incomplete response: tool call missing name"}
		}
		args := strings.TrimSpace(tc.Arguments)
		if len(args) > maxToolArgumentsBytes {
			return &ProviderError{Retryable: false, Message: "tool call arguments exceeded maximum size"}
		}
		totalToolCallBytes += len(tc.ID) + len(tc.Name) + len(args)
		if totalToolCallBytes > maxToolCallBatchBytes {
			return &ProviderError{Retryable: false, Message: "tool call batch exceeded maximum size"}
		}
		if args == "" {
			return &ProviderError{Retryable: true, Message: "incomplete response: tool call missing arguments"}
		}
		if !json.Valid([]byte(args)) {
			return &ProviderError{Retryable: true, Message: "incomplete response: tool call has invalid JSON arguments"}
		}
	}
	return nil
}
