package router

import (
	"testing"

	"github.com/arhammahajan/router/internal/config"
)

func TestSnapshotAnthropicBetaAllowImmutable(t *testing.T) {
	cfg := &config.Config{
		Providers: map[string]*config.Provider{
			"anth": {
				Name:               "anth",
				DefaultDialect:     config.DialectAnthropic,
				BaseURL:            "https://up.example",
				AnthropicBeta:      config.AnthropicBetaAllowlist,
				AnthropicBetaAllow: []string{"prompt-caching-2024-07-31", "interleaved-thinking-2025-05-14"},
			},
		},
		Models: []config.Model{
			{Name: "m", Provider: "anth", Upstream: "m"},
		},
	}
	snap := New(cfg)
	// Mutate caller config slice after snapshot build.
	cfg.Providers["anth"].AnthropicBetaAllow[0] = "mutated-config"

	_, p, fault := snap.Resolve("m")
	if fault != Found || p == nil {
		t.Fatalf("Resolve(m) failed: fault=%v", fault)
	}
	if p.AnthropicBeta != config.AnthropicBetaAllowlist || len(p.AnthropicBetaAllow) != 2 || p.AnthropicBetaAllow[0] != "prompt-caching-2024-07-31" {
		t.Fatalf("snapshot did not copy config AnthropicBetaAllow: %+v", p.AnthropicBetaAllow)
	}
	// Mutate returned provider slice.
	p.AnthropicBetaAllow[0] = "mutated-returned"
	_, p2, fault2 := snap.Resolve("m")
	if fault2 != Found || p2 == nil || p2.AnthropicBetaAllow[0] != "prompt-caching-2024-07-31" {
		t.Fatalf("snapshot must remain immutable after mutating returned provider: %+v", p2.AnthropicBetaAllow)
	}
}
