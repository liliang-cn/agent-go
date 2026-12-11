package pool

import (
	"math"
	"testing"

	"github.com/liliang-cn/agent-go/v3/pkg/domain"
)

func TestPricingTableEstimateCostUSD(t *testing.T) {
	pt := DefaultPricingTable()
	pt.Set("custom-fast", ModelPricing{
		InputPer1M:       1.00,
		OutputPer1M:      4.00,
		CachedInputPer1M: 0.10,
		CacheWritePer1M:  1.25,
	})

	// 1,000,000 prompt tokens of which 800,000 are cached + 200,000 uncached + 500,000 output:
	// uncached = 0.2 * $1.00 = $0.20
	// cached   = 0.8 * $0.10 = $0.08
	// output   = 0.5 * $4.00 = $2.00
	// total    = $2.28
	got := pt.EstimateCostUSD("custom-fast-2026", &domain.TokenUsage{
		PromptTokens:       1_000_000,
		CachedPromptTokens: 800_000,
		CompletionTokens:   500_000,
	})
	if math.Abs(got-2.28) > 1e-6 {
		t.Fatalf("expected $2.28, got $%.6f", got)
	}

	// Default deepseek-flash entry resolves cleanly.
	ds := pt.EstimateCostUSD("deepseek-flash", &domain.TokenUsage{
		PromptTokens:       10_000,
		CachedPromptTokens: 9_000,
		CompletionTokens:   1_000,
	})
	if ds <= 0 {
		t.Fatalf("expected positive deepseek-flash cost, got %f", ds)
	}
}
