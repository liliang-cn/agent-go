package pool

import (
	"math"
	"strings"
	"sync"

	"github.com/liliang-cn/agent-go/v3/pkg/domain"
)

// ModelPricing holds USD prices per 1 million tokens for one model.
type ModelPricing struct {
	InputPer1M       float64 `json:"input_per_1m"`
	OutputPer1M      float64 `json:"output_per_1m"`
	CachedInputPer1M float64 `json:"cached_input_per_1m,omitempty"`
	CacheWritePer1M  float64 `json:"cache_write_per_1m,omitempty"`
}

// PricingTable maps model identifiers (exact or longest prefix, case-insensitive)
// to per-million-token USD rates for automatic execution cost accounting.
type PricingTable struct {
	mu     sync.RWMutex
	models map[string]ModelPricing
}

// NewPricingTable creates an empty PricingTable.
func NewPricingTable() *PricingTable {
	return &PricingTable{models: map[string]ModelPricing{}}
}

// DefaultPricingTable returns a PricingTable populated with representative
// USD-per-1M-token rates for common models; callers may override or add models
// via Set.
func DefaultPricingTable() *PricingTable {
	t := NewPricingTable()
	t.Set("deepseek-flash", ModelPricing{InputPer1M: 0.14, OutputPer1M: 0.28, CachedInputPer1M: 0.014})
	t.Set("deepseek-chat", ModelPricing{InputPer1M: 0.27, OutputPer1M: 1.10, CachedInputPer1M: 0.07})
	t.Set("deepseek-reasoner", ModelPricing{InputPer1M: 0.55, OutputPer1M: 2.19, CachedInputPer1M: 0.14})
	t.Set("deepseek-v4-pro", ModelPricing{InputPer1M: 0.55, OutputPer1M: 2.19, CachedInputPer1M: 0.14})
	t.Set("gpt-4o-mini", ModelPricing{InputPer1M: 0.15, OutputPer1M: 0.60, CachedInputPer1M: 0.075})
	t.Set("gpt-4o", ModelPricing{InputPer1M: 2.50, OutputPer1M: 10.00, CachedInputPer1M: 1.25})
	t.Set("claude-sonnet", ModelPricing{InputPer1M: 3.00, OutputPer1M: 15.00, CachedInputPer1M: 0.30, CacheWritePer1M: 3.75})
	t.Set("claude-opus", ModelPricing{InputPer1M: 15.00, OutputPer1M: 75.00, CachedInputPer1M: 1.50, CacheWritePer1M: 18.75})
	t.Set("gemini-2.5-flash", ModelPricing{InputPer1M: 0.15, OutputPer1M: 0.60, CachedInputPer1M: 0.0375})
	t.Set("gemini-2.5-pro", ModelPricing{InputPer1M: 1.25, OutputPer1M: 10.00, CachedInputPer1M: 0.3125})
	return t
}

// Set registers or updates pricing for a model name or prefix.
func (t *PricingTable) Set(model string, pricing ModelPricing) {
	if t == nil {
		return
	}
	key := strings.ToLower(strings.TrimSpace(model))
	if key == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.models == nil {
		t.models = map[string]ModelPricing{}
	}
	t.models[key] = pricing
}

// Lookup finds pricing by exact model name first, then by longest matching prefix.
func (t *PricingTable) Lookup(model string) (ModelPricing, bool) {
	if t == nil {
		return ModelPricing{}, false
	}
	key := strings.ToLower(strings.TrimSpace(model))
	if key == "" {
		return ModelPricing{}, false
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	if p, ok := t.models[key]; ok {
		return p, true
	}
	bestLen := 0
	var best ModelPricing
	for prefix, p := range t.models {
		if strings.HasPrefix(key, prefix) && len(prefix) > bestLen {
			bestLen = len(prefix)
			best = p
		}
	}
	return best, bestLen > 0
}

// EstimateCostUSD computes USD cost for a TokenUsage under the matched model
// pricing. Uncached input tokens are billed at InputPer1M; cached reads use
// CachedInputPer1M (falling back to InputPer1M if unset); cache writes use
// CacheWritePer1M; completion tokens use OutputPer1M.
func (t *PricingTable) EstimateCostUSD(model string, u *domain.TokenUsage) float64 {
	if t == nil || u == nil {
		return 0
	}
	p, ok := t.Lookup(model)
	if !ok {
		return 0
	}
	cached := u.CachedPromptTokens
	if cached > u.PromptTokens {
		cached = u.PromptTokens
	}
	uncached := u.PromptTokens - cached
	cachedRate := p.CachedInputPer1M
	if cachedRate <= 0 {
		cachedRate = p.InputPer1M
	}
	writeRate := p.CacheWritePer1M
	if writeRate <= 0 {
		writeRate = p.InputPer1M
	}
	cost := (float64(uncached)*p.InputPer1M +
		float64(cached)*cachedRate +
		float64(u.CacheWriteTokens)*writeRate +
		float64(u.CompletionTokens)*p.OutputPer1M) / 1_000_000.0
	if cost < 0 {
		return 0
	}
	return math.Round(cost*1_000_000) / 1_000_000
}
