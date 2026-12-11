package runtime

import (
	"math"
	"testing"

	"github.com/local/new-agent/internal/config"
	"github.com/local/new-agent/internal/provider"
)

func TestConfiguredPricingUsesProviderUsageWithoutTreatingUnknownAsFree(t *testing.T) {
	input, output := 2.0, 5.0
	price := config.ModelPrice{InputUSD: &input, OutputUSD: &output}

	usage := provider.Usage{PromptTokens: 10_000, CompletionTokens: 2_000, TokenBreakdownKnown: true}
	applyModelPricing(&usage, price)
	if usage.CostStatus != provider.CostEstimated || math.Abs(usage.CostUSD-0.03) > 1e-9 {
		t.Fatalf("estimated usage=%+v", usage)
	}
	confirmed := provider.Usage{PromptTokens: 10_000, TokenBreakdownKnown: true, CostStatus: provider.CostConfirmed}
	applyModelPricing(&confirmed, price)
	if confirmed.CostStatus != provider.CostConfirmed || confirmed.CostUSD != 0 {
		t.Fatalf("explicit zero should remain confirmed: %+v", confirmed)
	}
	unknown := provider.Usage{TotalTokens: 10_000}
	applyModelPricing(&unknown, price)
	if unknown.CostStatus != provider.CostUnknown {
		t.Fatalf("total tokens alone cannot establish a split price: %+v", unknown)
	}
}
