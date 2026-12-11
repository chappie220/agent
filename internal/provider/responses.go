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
)

// OpenAIResponses implements OpenAI's native Responses API (POST /responses)
// with typed input items (message, function_call, function_call_output), flat
// function tool definitions, reasoning effort configuration, and fail-closed
// SSE + non-stream JSON validation.
type OpenAIResponses struct {
	BaseURL string
	APIKey  string
	Caps    ResolvedCapabilities
	Client  *http.Client
}

func NewOpenAIResponses(baseURL, apiKey string, caps ResolvedCapabilities) *OpenAIResponses {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		baseURL = "https://api.openai.com/v1"
	}
	return &OpenAIResponses{
		BaseURL: baseURL,
		APIKey:  apiKey,
		Caps:    caps,
		Client:  &http.Client{Timeout: 120 * time.Second},
	}
}

func (p *OpenAIResponses) Name() string { return "openai-responses" }

func (p *OpenAIResponses) Complete(ctx context.Context, req CompletionRequest, onDelta func(string)) (CompletionResponse, error) {
	if p.APIKey == "" && !isLocalEndpoint(p.BaseURL) {
		return CompletionResponse{}, &ProviderError{
			StatusCode: 401,
			Retryable:  false,
			Message:    "provider API key is not configured",
		}
	}

	caps, err := ResolveCapabilities(p.Caps.ProviderName, string(ProtocolResponses), p.BaseURL, req.Model, p.Caps.ReasoningEffort)
	if err != nil {
		return CompletionResponse{}, &ProviderError{StatusCode: 400, Retryable: false, Message: err.Error()}
	}

	payload, err := buildResponsesPayload(req, caps)
	if err != nil {
		return CompletionResponse{}, err
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return CompletionResponse{}, err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.BaseURL+"/responses", bytes.NewReader(body))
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
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
		retryable := resp.StatusCode == 429 || resp.StatusCode >= 500
		return CompletionResponse{}, &ProviderError{
			StatusCode:              resp.StatusCode,
			Retryable:               retryable,
			Message:                 sanitizeProviderErrorBody(resp.StatusCode, b),
			PreviousResponseInvalid: isExpiredPreviousResponseBody(resp.StatusCode, b),
		}
	}

	ct := resp.Header.Get("Content-Type")
	if strings.Contains(ct, "application/json") {
		return decodeResponsesNonStreamJSON(resp.Body)
	}
	return decodeResponsesSSEStream(resp.Body, onDelta)
}

// Compactor is optionally implemented by providers that support stateless
// context compaction (such as OpenAI Responses API /responses/compact).
type Compactor interface {
	Compact(ctx context.Context, model, instructions string, inputItems []json.RawMessage) ([]json.RawMessage, error)
}

// Compact calls OpenAI's stateless Responses compaction endpoint (POST /responses/compact)
// to replace older reasoning/tool turns with opaque compaction items without exposing
// internal reasoning to users.
func (p *OpenAIResponses) Compact(ctx context.Context, model, instructions string, inputItems []json.RawMessage) ([]json.RawMessage, error) {
	if p.APIKey == "" && !isLocalEndpoint(p.BaseURL) {
		return nil, &ProviderError{StatusCode: 401, Retryable: false, Message: "provider API key is not configured"}
	}
	payload := map[string]any{
		"model": model,
		"input": inputItems,
	}
	if strings.TrimSpace(instructions) != "" {
		payload["instructions"] = strings.TrimSpace(instructions)
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.BaseURL+"/responses/compact", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if p.APIKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+p.APIKey)
	}
	client := safeProviderHTTPClient(p.Client, p.BaseURL)
	resp, err := client.Do(httpReq)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil, err
		}
		if errors.Is(err, errCrossOriginRedirect) {
			return nil, &ProviderError{StatusCode: 400, Retryable: false, Message: "provider cross-origin redirect blocked"}
		}
		return nil, &ProviderError{Retryable: true, Message: "provider compaction request failed"}
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return nil, &ProviderError{StatusCode: resp.StatusCode, Retryable: false, Message: fmt.Sprintf("provider returned unexpected HTTP %d redirect", resp.StatusCode)}
	}
	if resp.StatusCode >= 400 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
		return nil, &ProviderError{
			StatusCode: resp.StatusCode,
			Retryable:  resp.StatusCode == 429 || resp.StatusCode >= 500,
			Message:    sanitizeProviderErrorBody(resp.StatusCode, b),
		}
	}
	rawBody, err := io.ReadAll(io.LimitReader(resp.Body, maxNonStreamResponseBytes+1))
	if err != nil || len(rawBody) > maxNonStreamResponseBytes {
		return nil, &ProviderError{Retryable: true, Message: "failed to read compaction response"}
	}
	var out struct {
		Output []json.RawMessage `json:"output"`
	}
	if err := json.Unmarshal(rawBody, &out); err != nil || len(out.Output) == 0 {
		return nil, &ProviderError{Retryable: true, Message: "malformed or empty compaction response"}
	}
	return out.Output, nil
}

// ResponsesUserMessageItem encodes a user text message as a Responses API input item.
func ResponsesUserMessageItem(text string) json.RawMessage {
	raw, _ := json.Marshal(map[string]any{
		"type": "message",
		"role": "user",
		"content": []map[string]any{
			{"type": "input_text", "text": text},
		},
	})
	return raw
}

// ResponsesFunctionCallOutputItem encodes a tool execution result bound to callID.
func ResponsesFunctionCallOutputItem(callID, output string) json.RawMessage {
	raw, _ := json.Marshal(map[string]any{
		"type":    "function_call_output",
		"call_id": callID,
		"output":  output,
	})
	return raw
}

// ExtractSystemInstructions returns the joined leading system messages from a ChatMessage slice.
func ExtractSystemInstructions(msgs []ChatMessage) string {
	var parts []string
	for _, m := range msgs {
		if strings.EqualFold(strings.TrimSpace(m.Role), "system") {
			if t := strings.TrimSpace(m.Content); t != "" {
				parts = append(parts, t)
			}
			continue
		}
		break
	}
	return strings.Join(parts, "\n\n")
}

func buildResponsesPayload(req CompletionRequest, caps ResolvedCapabilities) (map[string]any, error) {
	var sysParts []string
	for _, m := range req.Messages {
		if strings.EqualFold(strings.TrimSpace(m.Role), "system") {
			if trimmed := strings.TrimSpace(m.Content); trimmed != "" {
				sysParts = append(sysParts, trimmed)
			}
			continue
		}
		break
	}

	payload := map[string]any{
		"model":  req.Model,
		"stream": true,
	}
	if len(sysParts) > 0 {
		payload["instructions"] = strings.Join(sysParts, "\n\n")
	}

	switch {
	case !req.Stateless && strings.TrimSpace(req.PreviousResponseID) != "" && len(req.ContinuationInput) > 0:
		// Stateful multi-turn chaining via previous_response_id + new delta input items.
		payload["previous_response_id"] = strings.TrimSpace(req.PreviousResponseID)
		payload["input"] = req.ContinuationInput
		payload["store"] = true
	case len(req.ReplayInputItems) > 0:
		// Stateless or recovery replay with exact preserved output items
		// (reasoning with encrypted_content, compaction, function_call, function_call_output, message).
		payload["input"] = req.ReplayInputItems
		if req.Stateless {
			payload["store"] = false
			if caps.SendResponsesReasoning {
				payload["include"] = []string{"reasoning.encrypted_content"}
			}
		} else {
			payload["store"] = true
		}
	default:
		inputItems, err := buildResponsesInputItemsFromMessages(req.Messages)
		if err != nil {
			return nil, err
		}
		payload["input"] = inputItems
		if req.Stateless {
			payload["store"] = false
			if caps.SendResponsesReasoning {
				payload["include"] = []string{"reasoning.encrypted_content"}
			}
		} else {
			payload["store"] = true
		}
	}

	if len(req.Tools) > 0 {
		wireTools := make([]map[string]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			wireTools = append(wireTools, map[string]any{
				"type":        "function",
				"name":        t.Name,
				"description": t.Description,
				"parameters":  t.Parameters,
			})
		}
		payload["tools"] = wireTools
	}
	if caps.SendResponsesReasoning && caps.ReasoningEffort != "" {
		payload["reasoning"] = map[string]any{
			"effort": caps.ReasoningEffort,
		}
	}
	if req.CompactThreshold > 0 && caps.IsOpenAI {
		payload["context_management"] = []map[string]any{
			{
				"type":              "compaction",
				"compact_threshold": req.CompactThreshold,
			},
		}
	}
	if req.MaxTokens > 0 {
		payload["max_output_tokens"] = req.MaxTokens
	}
	if req.Temperature > 0 && caps.AllowTemperatureOnActive {
		payload["temperature"] = req.Temperature
	}
	return payload, nil
}

func buildResponsesInputItemsFromMessages(messages []ChatMessage) ([]map[string]any, error) {
	inputItems := make([]map[string]any, 0, len(messages))
	for i, m := range messages {
		role := strings.ToLower(strings.TrimSpace(m.Role))
		switch role {
		case "system":
			if len(inputItems) > 0 && strings.TrimSpace(m.Content) != "" {
				inputItems = append(inputItems, map[string]any{
					"type": "message",
					"role": "developer",
					"content": []map[string]any{
						{"type": "input_text", "text": m.Content},
					},
				})
			}
		case "developer":
			inputItems = append(inputItems, map[string]any{
				"type": "message",
				"role": "developer",
				"content": []map[string]any{
					{"type": "input_text", "text": m.Content},
				},
			})
		case "user":
			inputItems = append(inputItems, map[string]any{
				"type": "message",
				"role": "user",
				"content": []map[string]any{
					{"type": "input_text", "text": m.Content},
				},
			})
		case "assistant":
			if m.Content != "" {
				inputItems = append(inputItems, map[string]any{
					"type": "message",
					"role": "assistant",
					"content": []map[string]any{
						{"type": "output_text", "text": m.Content},
					},
				})
			}
			for _, tc := range m.ToolCalls {
				if strings.TrimSpace(tc.ID) == "" || strings.TrimSpace(tc.Name) == "" {
					return nil, fmt.Errorf("assistant message %d contains tool call missing call_id or name", i)
				}
				args := tc.Arguments
				if strings.TrimSpace(args) == "" {
					args = "{}"
				}
				inputItems = append(inputItems, map[string]any{
					"type":      "function_call",
					"call_id":   tc.ID,
					"name":      tc.Name,
					"arguments": args,
				})
			}
		case "tool":
			if strings.TrimSpace(m.ToolCallID) == "" {
				return nil, fmt.Errorf("tool message %d is missing tool_call_id for function_call_output", i)
			}
			inputItems = append(inputItems, map[string]any{
				"type":    "function_call_output",
				"call_id": m.ToolCallID,
				"output":  m.Content,
			})
		default:
			if strings.TrimSpace(m.Content) != "" {
				inputItems = append(inputItems, map[string]any{
					"type": "message",
					"role": "user",
					"content": []map[string]any{
						{"type": "input_text", "text": m.Content},
					},
				})
			}
		}
	}
	return inputItems, nil
}

type responsesWireObject struct {
	ID                string              `json:"id"`
	Status            string              `json:"status"`
	Error             json.RawMessage     `json:"error"`
	IncompleteDetails json.RawMessage     `json:"incomplete_details"`
	Output            []json.RawMessage   `json:"output"`
	Usage             *responsesWireUsage `json:"usage"`
}

type responsesOutputItem struct {
	ID        string                 `json:"id"`
	Type      string                 `json:"type"`
	Role      string                 `json:"role"`
	Status    string                 `json:"status"`
	CallID    string                 `json:"call_id"`
	Name      string                 `json:"name"`
	Arguments string                 `json:"arguments"`
	Content   []responsesContentPart `json:"content"`
}

type responsesContentPart struct {
	Type    string `json:"type"`
	Text    string `json:"text"`
	Refusal string `json:"refusal"`
}

type responsesWireUsage struct {
	InputTokens  int64 `json:"input_tokens"`
	OutputTokens int64 `json:"output_tokens"`
	TotalTokens  int64 `json:"total_tokens"`
}

func isJSONNullOrEmpty(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null"))
}

func decodeResponsesNonStreamJSON(r io.Reader) (CompletionResponse, error) {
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

	var raw responsesWireObject
	dec := json.NewDecoder(bytes.NewReader(body))
	if err := dec.Decode(&raw); err != nil {
		return CompletionResponse{}, &ProviderError{Retryable: true, Message: "malformed or truncated JSON response"}
	}
	var trailing json.RawMessage
	if err := dec.Decode(&trailing); err != io.EOF {
		return CompletionResponse{}, &ProviderError{Retryable: true, Message: "malformed JSON response: unexpected trailing data"}
	}
	return parseResponsesObject(raw, "", nil)
}

func decodeResponsesSSEStream(r io.Reader, onDelta func(string)) (CompletionResponse, error) {
	limited := &io.LimitedReader{R: r, N: maxSSEStreamBytes + 1}
	scanner := bufio.NewScanner(limited)
	scanner.Buffer(make([]byte, 0, 64*1024), maxSSELineBytes)

	var (
		currentEvent  string
		contentBuf    strings.Builder
		completedResp *responsesWireObject
		fcByIndex     = map[int]*ToolCall{}
		itemIDToIndex = map[string]int{}
		sawRefusal    bool
	)

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			currentEvent = ""
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "event:") {
			currentEvent = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			continue
		}
		if data == "" {
			return CompletionResponse{}, &ProviderError{Retryable: true, Message: "malformed JSON in Responses SSE data frame"}
		}

		var ev struct {
			Type        string               `json:"type"`
			Delta       string               `json:"delta"`
			Arguments   string               `json:"arguments"`
			Name        string               `json:"name"`
			CallID      string               `json:"call_id"`
			ItemID      string               `json:"item_id"`
			OutputIndex *int                 `json:"output_index"`
			Item        *responsesOutputItem `json:"item"`
			Response    *responsesWireObject `json:"response"`
			Error       json.RawMessage      `json:"error"`
		}
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			return CompletionResponse{}, &ProviderError{Retryable: true, Message: "malformed JSON in Responses SSE data frame"}
		}
		evType := strings.TrimSpace(ev.Type)
		if evType == "" {
			evType = currentEvent
		}

		switch evType {
		case "response.output_text.delta":
			if ev.Delta != "" {
				contentBuf.WriteString(ev.Delta)
				if onDelta != nil {
					onDelta(ev.Delta)
				}
			}
		case "response.refusal.delta", "response.refusal.done":
			sawRefusal = true
		case "response.output_item.added", "response.output_item.done":
			if ev.Item == nil {
				continue
			}
			idx := 0
			if ev.OutputIndex != nil {
				if *ev.OutputIndex < 0 {
					return CompletionResponse{}, &ProviderError{Retryable: true, Message: "malformed Responses SSE frame: invalid output_index"}
				}
				idx = *ev.OutputIndex
			}
			switch ev.Item.Type {
			case "function_call":
				entry, ok := fcByIndex[idx]
				if !ok {
					entry = &ToolCall{}
					fcByIndex[idx] = entry
				}
				if ev.Item.ID != "" {
					itemIDToIndex[ev.Item.ID] = idx
				}
				if ev.Item.CallID != "" {
					entry.ID = ev.Item.CallID
				}
				if ev.Item.Name != "" {
					entry.Name = ev.Item.Name
				}
				if ev.Item.Arguments != "" {
					entry.Arguments = ev.Item.Arguments
				}
			case "message":
				for _, part := range ev.Item.Content {
					if part.Type == "refusal" || strings.TrimSpace(part.Refusal) != "" {
						sawRefusal = true
					}
				}
			}
		case "response.function_call_arguments.delta":
			idx, ok := resolveResponsesFCIndex(ev.OutputIndex, ev.ItemID, itemIDToIndex)
			if !ok {
				return CompletionResponse{}, &ProviderError{Retryable: true, Message: "malformed Responses SSE frame: invalid function_call output index"}
			}
			entry, exists := fcByIndex[idx]
			if !exists {
				entry = &ToolCall{}
				fcByIndex[idx] = entry
			}
			if ev.Delta != "" {
				entry.Arguments += ev.Delta
			}
		case "response.function_call_arguments.done":
			idx, ok := resolveResponsesFCIndex(ev.OutputIndex, ev.ItemID, itemIDToIndex)
			if !ok {
				return CompletionResponse{}, &ProviderError{Retryable: true, Message: "malformed Responses SSE frame: invalid function_call output index"}
			}
			entry, exists := fcByIndex[idx]
			if !exists {
				entry = &ToolCall{}
				fcByIndex[idx] = entry
			}
			if ev.CallID != "" {
				entry.ID = ev.CallID
			}
			if ev.Name != "" {
				entry.Name = ev.Name
			}
			if ev.Arguments != "" {
				entry.Arguments = ev.Arguments
			}
		case "response.completed":
			if ev.Response == nil {
				return CompletionResponse{}, &ProviderError{Retryable: true, Message: "incomplete Responses SSE event: missing response payload"}
			}
			completedResp = ev.Response
		case "response.incomplete":
			return CompletionResponse{}, &ProviderError{Retryable: true, Message: "incomplete provider response: status was incomplete"}
		case "response.failed":
			return CompletionResponse{}, &ProviderError{Retryable: true, Message: "provider response failed"}
		case "error":
			return CompletionResponse{}, &ProviderError{Retryable: true, Message: "provider stream reported an error"}
		}
	}

	if err := scanner.Err(); err != nil {
		return CompletionResponse{}, &ProviderError{Retryable: true, Message: "failed to read Responses SSE stream"}
	}
	if limited.N <= 0 {
		return CompletionResponse{}, &ProviderError{Retryable: true, Message: "Responses SSE stream exceeded maximum size"}
	}
	if sawRefusal {
		return CompletionResponse{}, &ProviderError{Retryable: false, Message: "provider refused the request"}
	}
	if completedResp == nil {
		return CompletionResponse{}, &ProviderError{Retryable: true, Message: "incomplete Responses SSE stream: missing response.completed event"}
	}

	indices := make([]int, 0, len(fcByIndex))
	for idx := range fcByIndex {
		indices = append(indices, idx)
	}
	slices.Sort(indices)
	streamedCalls := make([]ToolCall, 0, len(indices))
	for _, idx := range indices {
		streamedCalls = append(streamedCalls, *fcByIndex[idx])
	}

	return parseResponsesObject(*completedResp, contentBuf.String(), streamedCalls)
}

func resolveResponsesFCIndex(outIdx *int, itemID string, itemIDToIndex map[string]int) (int, bool) {
	if outIdx != nil {
		if *outIdx < 0 {
			return 0, false
		}
		return *outIdx, true
	}
	if itemID != "" {
		if idx, ok := itemIDToIndex[itemID]; ok {
			return idx, true
		}
	}
	return 0, true
}

func parseResponsesObject(raw responsesWireObject, streamedText string, streamedCalls []ToolCall) (CompletionResponse, error) {
	if !isJSONNullOrEmpty(raw.Error) {
		return CompletionResponse{}, &ProviderError{Retryable: true, Message: "provider response contained an error"}
	}
	status := strings.ToLower(strings.TrimSpace(raw.Status))
	switch status {
	case "completed":
	case "incomplete":
		return CompletionResponse{}, &ProviderError{Retryable: true, Message: "incomplete provider response: status was incomplete"}
	case "failed", "cancelled":
		return CompletionResponse{}, &ProviderError{Retryable: true, Message: "provider response did not complete: status was " + status}
	default:
		return CompletionResponse{}, &ProviderError{Retryable: true, Message: "incomplete provider response: missing or unsupported status"}
	}

	var objText strings.Builder
	var objCalls []ToolCall
	rawItems := make([]json.RawMessage, 0, len(raw.Output))
	for _, rawItem := range raw.Output {
		trimmed := bytes.TrimSpace(rawItem)
		if len(trimmed) == 0 {
			continue
		}
		var item responsesOutputItem
		if err := json.Unmarshal(trimmed, &item); err != nil {
			return CompletionResponse{}, &ProviderError{Retryable: true, Message: "malformed output item in provider response"}
		}
		// Preserve exact opaque output items (reasoning with encrypted_content, compaction,
		// function_call, message) for stateless/recovery multi-round replay without ever
		// exposing internal reasoning or compaction blobs in user-visible Content.
		rawItems = append(rawItems, append(json.RawMessage(nil), trimmed...))
		switch item.Type {
		case "message":
			for _, part := range item.Content {
				if part.Type == "refusal" || strings.TrimSpace(part.Refusal) != "" {
					return CompletionResponse{}, &ProviderError{Retryable: false, Message: "provider refused the request"}
				}
				if part.Type == "output_text" || part.Type == "text" {
					objText.WriteString(part.Text)
				}
			}
		case "function_call":
			objCalls = append(objCalls, ToolCall{
				ID:        item.CallID,
				Name:      item.Name,
				Arguments: item.Arguments,
			})
		case "reasoning", "compaction":
			// Intentionally preserved in RawOutputItems only — never added to user-visible Content.
		}
	}

	content := streamedText
	if content == "" {
		content = objText.String()
	}
	toolCalls := objCalls
	if len(toolCalls) == 0 && len(streamedCalls) > 0 {
		toolCalls = streamedCalls
	}

	finishReason := "stop"
	if len(toolCalls) > 0 {
		finishReason = "tool_calls"
	}

	var usage Usage
	if raw.Usage != nil {
		usage = Usage{
			PromptTokens:     raw.Usage.InputTokens,
			CompletionTokens: raw.Usage.OutputTokens,
			TotalTokens:      raw.Usage.TotalTokens,
		}
		if usage.TotalTokens == 0 {
			usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
		}
	}

	out := CompletionResponse{
		Content:        content,
		ToolCalls:      toolCalls,
		FinishReason:   finishReason,
		Usage:          usage,
		ResponseID:     strings.TrimSpace(raw.ID),
		RawOutputItems: rawItems,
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

func sanitizeProviderErrorBody(status int, body []byte) string {
	_ = body // Upstream error payloads are untrusted and may contain credentials.
	return fmt.Sprintf("provider returned HTTP %d", status)
}

// isExpiredPreviousResponseBody classifies a 400/404 Responses API error internally
// without ever copying untrusted upstream bytes into ProviderError.Message or logs.
func isExpiredPreviousResponseBody(status int, body []byte) bool {
	if status != http.StatusBadRequest && status != http.StatusNotFound {
		return false
	}
	var parsed struct {
		Error struct {
			Message string `json:"message"`
			Code    string `json:"code"`
			Param   string `json:"param"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return false
	}
	combined := strings.ToLower(parsed.Error.Param + " " + parsed.Error.Code + " " + parsed.Error.Message)
	return strings.Contains(combined, "previous_response") ||
		strings.Contains(combined, "not found") ||
		strings.Contains(combined, "expired") ||
		strings.Contains(combined, "unknown response")
}
