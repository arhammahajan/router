package telemetry

import (
	"testing"

	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/litellm"
)

func floatPtr(v float64) *float64 { return &v }

func testPricingLiteLLMSnapshot(t *testing.T) *litellm.Snapshot {
	t.Helper()
	snap, err := litellm.NewSnapshot(map[string]litellm.Model{
		"claude-sonnet-4-5": {
			Provider: "anthropic",
			Pricing: &litellm.Pricing{
				Rates: litellm.Rates{
					Input:        3e-6,
					Output:       15e-6,
					CacheRead:    floatPtr(0.3e-6),
					CacheWrite:   floatPtr(3.75e-6),
					CacheWrite1h: floatPtr(6e-6),
				},
				Tiers: []litellm.Tier{
					{
						AboveInputTokens: 200_000,
						Rates: litellm.Rates{
							Input:        6e-6,
							Output:       22.5e-6,
							CacheRead:    floatPtr(0.6e-6),
							CacheWrite:   floatPtr(7.5e-6),
							CacheWrite1h: floatPtr(12e-6),
						},
					},
				},
			},
		},
		"gemini/gemini-2.5-pro": {
			Provider: "gemini",
			Pricing: &litellm.Pricing{
				Rates: litellm.Rates{
					Input:     1.25e-6,
					Output:    10e-6,
					CacheRead: floatPtr(0.125e-6),
				},
				Tiers: []litellm.Tier{
					{
						AboveInputTokens: 200_000,
						Rates: litellm.Rates{
							Input:     2.5e-6,
							Output:    15e-6,
							CacheRead: floatPtr(0.25e-6),
						},
					},
				},
			},
		},
		"litellm-only-model": {
			Provider: "openai",
			Pricing: &litellm.Pricing{
				Rates: litellm.Rates{
					Input:  1e-6,
					Output: 4e-6,
				},
			},
		},
	}, litellm.Provenance{
		SchemaVersion: 1,
		SourceURL:     litellm.DefaultSourceURL,
		LiteLLMCommit: "abc123",
		RetrievedDate: "2026-12-21",
		TrimmedSHA256: "feedface",
		EntryCount:    3,
	})
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

func TestCostWithLongContextAnd1hCacheWriteTiers(t *testing.T) {
	p := NewPricerWithLiteLLM(nil, testPricingLiteLLMSnapshot(t))

	// 1. At 200k total input boundary (base tier):
	// uncached=100k ($3/M = $0.30), cacheRead=50k ($0.30/M = $0.015),
	// cacheWrite5m=30k ($3.75/M = $0.1125), cacheWrite1h=20k ($6/M = $0.12),
	// output=10k ($15/M = $0.15). Total input = 150k + 50k = 200k -> base tier!
	baseRec := RequestRecord{
		Model:              "opencode-go/claude-sonnet-4-5",
		ProviderKind:       "anthropic",
		InputTokens:        150_000, // 100k uncached + 50k cache read
		CacheReadTokens:    50_000,
		CacheWriteTokens:   50_000, // 30k 5m + 20k 1h
		CacheWrite1hTokens: 20_000,
		OutputTokens:       10_000,
	}
	gotBase := p.ComputeCost(baseRec)
	wantBase := 0.30 + 0.015 + 0.1125 + 0.12 + 0.15
	if !almostEqual(gotBase, wantBase) {
		t.Fatalf("base tier cost = %.8f, want %.8f", gotBase, wantBase)
	}

	// 2. Above 200k total input (long-context tier):
	// totalInput = 200_000 + 50_000 = 250_000 > 200_000 -> tier rates!
	// uncached=150k ($6/M = $0.90), cacheRead=50k ($0.60/M = $0.03),
	// cacheWrite5m=30k ($7.50/M = $0.225), cacheWrite1h=20k ($12/M = $0.24),
	// output=10k ($22.5/M = $0.225).
	longRec := RequestRecord{
		Model:              "opencode-go/claude-sonnet-4-5",
		ProviderKind:       "anthropic",
		InputTokens:        200_000, // 150k uncached + 50k cache read
		CacheReadTokens:    50_000,
		CacheWriteTokens:   50_000, // 30k 5m + 20k 1h
		CacheWrite1hTokens: 20_000,
		OutputTokens:       10_000,
	}
	gotLong := p.ComputeCost(longRec)
	wantLong := 0.90 + 0.03 + 0.225 + 0.24 + 0.225
	if !almostEqual(gotLong, wantLong) {
		t.Fatalf("long-context tier cost = %.8f, want %.8f", gotLong, wantLong)
	}

	// 3. Multi-tier selection on unsorted tiers picks the highest matching threshold.
	multi := PriceRate{
		InputPerM:  1.0,
		OutputPerM: 2.0,
		Tiers: []PriceTier{
			{AboveInputTokens: 256_000, InputPerM: 4.0, OutputPerM: 8.0},
			{AboveInputTokens: 32_000, InputPerM: 2.0, OutputPerM: 4.0},
		},
	}
	if got := multi.CostUSD(32_000, 0, 0, 1_000_000, 0); !almostEqual(got, 0.032+2.0) {
		t.Fatalf("32k boundary = %.6f", got)
	}
	if got := multi.CostUSD(100_000, 0, 0, 1_000_000, 0); !almostEqual(got, 0.20+4.0) {
		t.Fatalf("100k middle tier = %.6f", got)
	}
	if got := multi.CostUSD(300_000, 0, 0, 1_000_000, 0); !almostEqual(got, 1.20+8.0) {
		t.Fatalf("300k top tier = %.6f", got)
	}

	// 4. Flat PriceRate without tiers/1h remains identical to legacy behavior
	// (default cache read = 10% input, default cache write = 125% input).
	flat := PriceRate{InputPerM: 2.0, OutputPerM: 10.0}
	gotFlat := flat.CostUSD(1_000_000, 500_000, 200_000, 100_000, 50_000)
	wantFlat := (500_000*2.0 + 500_000*0.2 + 200_000*2.5 + 150_000*10.0) / 1_000_000.0
	if !almostEqual(gotFlat, wantFlat) {
		t.Fatalf("flat legacy cost = %.8f, want %.8f", gotFlat, wantFlat)
	}
}

func TestPricerLiteLLMFallbackPrecedence(t *testing.T) {
	snap := testPricingLiteLLMSnapshot(t)
	p := NewPricerWithLiteLLM(map[string]config.ModelPriceOverride{
		"claude-sonnet-4-5": {InputPerM: 4.0, OutputPerM: 20.0, CacheWrite1hPerM: 9.0},
	}, snap)

	// 1. Config override wins over LiteLLM.
	r, src, ok := p.LookupWithSource("opencode-go/claude-sonnet-4-5", "anthropic")
	if !ok || src != "config" || !almostEqual(r.InputPerM, 4.0) || !almostEqual(r.CacheWrite1hPerM, 9.0) {
		t.Fatalf("config must win over LiteLLM: rate=%+v src=%q ok=%v", r, src, ok)
	}

	// 2. Synced OpenRouter rate wins over LiteLLM.
	p.SetSyncedRates(map[string]PriceRate{
		"litellm-only-model": {InputPerM: 1.5, OutputPerM: 5.0},
	})
	r, src, ok = p.LookupWithSource("litellm-only-model", "openai")
	if !ok || src != "synced" || !almostEqual(r.InputPerM, 1.5) {
		t.Fatalf("synced must win over LiteLLM: rate=%+v src=%q ok=%v", r, src, ok)
	}

	// 3. DB override wins over config, synced, and LiteLLM.
	p.SetOverride("claude-sonnet-4-5", PriceRate{InputPerM: 7.0, OutputPerM: 35.0})
	r, src, ok = p.LookupWithSource("claude-sonnet-4-5", "anthropic")
	if !ok || src != "override" || !almostEqual(r.InputPerM, 7.0) {
		t.Fatalf("db override must win: rate=%+v src=%q ok=%v", r, src, ok)
	}

	// 4. LiteLLM fallback applies when no override/config/synced matches,
	// preserving long-context tiers.
	r, src, ok = p.LookupWithSource("gemini/gemini-2.5-pro", "gemini")
	if !ok || src != "litellm" || len(r.Tiers) != 1 || r.Tiers[0].AboveInputTokens != 200_000 {
		t.Fatalf("expected LiteLLM tiered rate for gemini/gemini-2.5-pro: rate=%+v src=%q ok=%v", r, src, ok)
	}

	// 5. Local inference providers still price at $0 (never fall back to LiteLLM).
	if _, _, ok := p.LookupWithSource("gemini/gemini-2.5-pro", "llama_cpp"); ok {
		t.Fatal("local llama_cpp provider must not fall back to LiteLLM pricing")
	}

	// 6. Provenance exposed on Pricer.
	prov := p.LiteLLMProvenance()
	if prov == nil || prov.LiteLLMCommit != "abc123" || prov.TrimmedSHA256 != "feedface" {
		t.Fatalf("unexpected LiteLLMProvenance: %+v", prov)
	}
}
