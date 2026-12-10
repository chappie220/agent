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
	"strings"
	"time"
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
	Model       string        `json:"model"`
	Messages    []ChatMessage `json:"messages"`
	Tools       []ToolDef     `json:"tools,omitempty"`
	Temperature float64       `json:"temperature,omitempty"`
	MaxTokens   int           `json:"max_tokens,omitempty"`
}

type Usage struct {
	PromptTokens     int64   `json:"prompt_tokens"`
	CompletionTokens int64   `json:"completion_tokens"`
	TotalTokens      int64   `json:"total_tokens"`
	CostUSD          float64 `json:"cost_usd,omitempty"`
}

type CompletionResponse struct {
	Content      string     `json:"content"`
	ToolCalls    []ToolCall `json:"tool_calls,omitempty"`
	FinishReason string     `json:"finish_reason"`
	Usage        Usage      `json:"usage"`
}

type ProviderError struct {
	StatusCode int
	Retryable  bool
	Message    string
}

func (e *ProviderError) Error() string {
	return fmt.Sprintf("provider error (status=%d retryable=%v): %s", e.StatusCode, e.Retryable, e.Message)
}

type Provider interface {
	Name() string
	Complete(ctx context.Context, req CompletionRequest, onDelta func(string)) (CompletionResponse, error)
}

type OpenAICompatible struct {
	BaseURL string
	APIKey  string
	Client  *http.Client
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

	payload := map[string]any{
		"model":    req.Model,
		"messages": msgs,
		"stream":   true,
	}
	if len(tools) > 0 {
		payload["tools"] = tools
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

	resp, err := p.Client.Do(httpReq)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return CompletionResponse{}, err
		}
		return CompletionResponse{}, &ProviderError{Retryable: true, Message: err.Error()}
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
		retryable := resp.StatusCode == 429 || resp.StatusCode >= 500
		return CompletionResponse{}, &ProviderError{
			StatusCode: resp.StatusCode,
			Retryable:  retryable,
			Message:    strings.TrimSpace(string(b)),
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

func decodeNonStreamJSON(r io.Reader) (CompletionResponse, error) {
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
	}
	if err := json.NewDecoder(io.LimitReader(r, 2<<20)).Decode(&raw); err != nil {
		return CompletionResponse{}, err
	}
	if len(raw.Choices) == 0 {
		return CompletionResponse{}, fmt.Errorf("empty choices in provider response")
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
	return out, nil
}

func decodeSSEStream(r io.Reader, onDelta func(string)) (CompletionResponse, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 2*1024*1024)

	var contentBuf strings.Builder
	var finishReason string
	var usage Usage
	tcMap := map[int]*ToolCall{}
	maxIdx := -1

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
			break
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
		}
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			continue
		}
		if chunk.Usage != nil {
			usage = *chunk.Usage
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
				entry, ok := tcMap[tc.Index]
				if !ok {
					entry = &ToolCall{}
					tcMap[tc.Index] = entry
					if tc.Index > maxIdx {
						maxIdx = tc.Index
					}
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
		return CompletionResponse{}, &ProviderError{Retryable: true, Message: err.Error()}
	}
	out := CompletionResponse{
		Content:      contentBuf.String(),
		FinishReason: finishReason,
		Usage:        usage,
	}
	for i := 0; i <= maxIdx; i++ {
		if tc, ok := tcMap[i]; ok {
			if tc.ID == "" {
				tc.ID = fmt.Sprintf("call_%d", i)
			}
			out.ToolCalls = append(out.ToolCalls, *tc)
		}
	}
	if out.Usage.TotalTokens == 0 {
		out.Usage.CompletionTokens = int64(len(out.Content)/4 + 1)
		out.Usage.TotalTokens = out.Usage.PromptTokens + out.Usage.CompletionTokens
	}
	return out, nil
}
