package provider

import (
	"encoding/json"
	"math"
	"strconv"
	"strings"
)

const (
	CostConfirmed = "confirmed"
	CostEstimated = "estimated"
	CostUnknown   = "unknown"
)

type costFields struct {
	CostUSD json.RawMessage `json:"cost_usd"`
	Cost    json.RawMessage `json:"cost"`
}

func (f costFields) apply(usage *Usage) {
	for _, raw := range []json.RawMessage{f.CostUSD, f.Cost} {
		if len(raw) == 0 {
			continue
		}
		value, err := strconv.ParseFloat(strings.Trim(string(raw), `"`), 64)
		if err == nil && value >= 0 && !math.IsInf(value, 0) && !math.IsNaN(value) {
			usage.CostUSD = value
			usage.CostStatus = CostConfirmed
			return
		}
	}
	if usage.CostStatus == "" {
		usage.CostStatus = CostUnknown
	}
}

func (u *Usage) UnmarshalJSON(data []byte) error {
	var wire struct {
		PromptTokens     *int64 `json:"prompt_tokens"`
		CompletionTokens *int64 `json:"completion_tokens"`
		InputTokens      *int64 `json:"input_tokens"`
		OutputTokens     *int64 `json:"output_tokens"`
		TotalTokens      int64  `json:"total_tokens"`
		costFields
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	*u = Usage{TotalTokens: max(0, wire.TotalTokens)}
	if wire.PromptTokens == nil {
		wire.PromptTokens = wire.InputTokens
	}
	if wire.CompletionTokens == nil {
		wire.CompletionTokens = wire.OutputTokens
	}
	if wire.PromptTokens != nil {
		u.PromptTokens = max(0, *wire.PromptTokens)
	}
	if wire.CompletionTokens != nil {
		u.CompletionTokens = max(0, *wire.CompletionTokens)
	}
	u.TokenBreakdownKnown = wire.PromptTokens != nil && wire.CompletionTokens != nil
	if u.TotalTokens == 0 {
		u.TotalTokens = u.PromptTokens + u.CompletionTokens
	}
	wire.costFields.apply(u)
	return nil
}
