package runtime

import (
	"math"

	"github.com/local/new-agent/internal/config"
	"github.com/local/new-agent/internal/provider"
)

func applyModelPricing(usage *provider.Usage, price config.ModelPrice) {
	if usage.CostStatus == provider.CostConfirmed || usage.CostUSD > 0 {
		usage.CostStatus = provider.CostConfirmed
		return
	}
	usage.CostStatus = provider.CostUnknown
	if !usage.TokenBreakdownKnown || price.InputUSD == nil || price.OutputUSD == nil {
		return
	}
	cost := float64(usage.PromptTokens)/1_000_000*(*price.InputUSD) +
		float64(usage.CompletionTokens)/1_000_000*(*price.OutputUSD)
	if !math.IsInf(cost, 0) && !math.IsNaN(cost) && cost >= 0 {
		usage.CostUSD = cost
		usage.CostStatus = provider.CostEstimated
	}
}
