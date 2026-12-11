package runtime

import (
	"encoding/json"
	"strings"

	"github.com/local/new-agent/internal/store"

	"github.com/local/new-agent/internal/provider"
)

// Restore tool outputs durably recorded after the last provider checkpoint.
// A new run may also encounter an interrupted batch with unexecuted calls.
func recoverResponsesToolObservations(items []json.RawMessage, messages []provider.ChatMessage) []json.RawMessage {
	outputs := make(map[string]string)
	for _, msg := range messages {
		if msg.Role == "tool" {
			outputs[msg.ToolCallID] = msg.Content
		}
	}
	var outstanding []string
	seen := make(map[string]bool)
	for _, raw := range items {
		var item struct {
			Type   string `json:"type"`
			CallID string `json:"call_id"`
		}
		if json.Unmarshal(raw, &item) != nil || item.CallID == "" {
			continue
		}
		switch item.Type {
		case "function_call":
			outstanding = append(outstanding, item.CallID)
		case "function_call_output":
			seen[item.CallID] = true
		}
	}
	for _, callID := range outstanding {
		if seen[callID] {
			continue
		}
		output, ok := outputs[callID]
		if !ok {
			output = "Tool call interrupted before a result was recorded."
		}
		items = append(items, provider.ResponsesFunctionCallOutputItem(callID, output))
		seen[callID] = true
	}
	return items
}

// Refresh user controls and the current subtask result projection from SQLite.
// Changing replay inputs requires dropping the server-side continuation ID.
func refreshResponsesInputs(items []json.RawMessage, messages []provider.ChatMessage) ([]json.RawMessage, bool) {
	var currentSummary string
	var controls []string
	for _, msg := range messages {
		if msg.Role != "user" {
			continue
		}
		switch {
		case strings.HasPrefix(msg.Content, store.SubtaskResultsPrefix):
			currentSummary = msg.Content
		case strings.HasPrefix(msg.Content, "[User control: "):
			controls = append(controls, msg.Content)
		}
	}
	if currentSummary == "" && len(controls) == 0 {
		return items, false
	}
	out := make([]json.RawMessage, 0, len(items)+1)
	seen := make(map[string]bool)
	changed := false
	for _, raw := range items {
		var item struct {
			Role    string `json:"role"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		}
		if json.Unmarshal(raw, &item) == nil && item.Role == "user" && len(item.Content) == 1 {
			content := item.Content[0].Text
			if strings.HasPrefix(content, store.SubtaskResultsPrefix) && currentSummary != "" && content != currentSummary {
				changed = true
				continue
			}
			seen[content] = true
		}
		out = append(out, raw)
	}
	for _, text := range append(controls, currentSummary) {
		if text != "" && !seen[text] {
			out = append(out, provider.ResponsesUserMessageItem(text))
			seen[text] = true
			changed = true
		}
	}
	return out, changed
}
