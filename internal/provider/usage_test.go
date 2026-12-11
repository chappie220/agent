package provider

import (
	"strings"
	"testing"
)

func TestUsageCostAliasesInBothProtocols(t *testing.T) {
	for _, test := range []struct {
		name, value, status string
		cost                float64
	}{
		{"explicit_zero", `{"cost_usd":0,"cost":1}`, CostConfirmed, 0},
		{"vendor_alias", `{"cost":"0.125"}`, CostConfirmed, 0.125},
		{"invalid_cost", `{"cost_usd":"NaN","cost":-1}`, CostUnknown, 0},
		{"missing_cost", `{}`, CostUnknown, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			chat, err := decodeNonStreamJSON(strings.NewReader(`{"choices":[{"finish_reason":"stop","message":{"content":"ok"}}],"usage":` + test.value + `}`))
			if err != nil || chat.Usage.CostStatus != test.status || chat.Usage.CostUSD != test.cost {
				t.Fatalf("Chat usage=%+v err=%v", chat.Usage, err)
			}
			responses, err := decodeResponsesNonStreamJSON(strings.NewReader(`{"id":"resp_1","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":` + test.value + `}`))
			if err != nil || responses.Usage.CostStatus != test.status || responses.Usage.CostUSD != test.cost {
				t.Fatalf("Responses usage=%+v err=%v", responses.Usage, err)
			}
		})
	}
}
