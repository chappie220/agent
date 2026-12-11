package runtime

import (
	"encoding/json"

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
