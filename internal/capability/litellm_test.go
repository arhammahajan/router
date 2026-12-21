package capability

import (
	"encoding/json"
	"testing"

	"github.com/arhammahajan/router/internal/litellm"
)

func testLiteLLMSnapshot(t *testing.T) *litellm.Snapshot {
	t.Helper()
	tr := true
	fa := false
	snap, err := litellm.NewSnapshot(map[string]litellm.Model{
		"claude-sonnet-4-5": {
			Provider:          "anthropic",
			MaxInputTokens:    200000,
			MaxOutputTokens:   64000,
			SupportsReasoning: &tr,
			DeprecationDate:   "2026-11-30",
		},
		"opencode_go/hy4-flash": {
			Provider:          "opencode_go",
			MaxInputTokens:    983040,
			MaxOutputTokens:   65536,
			SupportsReasoning: &tr,
			DeprecationDate:   "2026-12-01",
		},
		"gpt-4o": {
			Provider:          "openai",
			MaxInputTokens:    128000,
			MaxOutputTokens:   16384,
			SupportsReasoning: &fa,
		},
		"no-reasoning-flag": {
			Provider:       "openai",
			MaxInputTokens: 64000,
		},
	}, litellm.Provenance{
		SchemaVersion: 1,
		SourceURL:     litellm.DefaultSourceURL,
		LiteLLMCommit: "ac4ced3216def44742aae650f4cbbdab70a8b4a6",
		RetrievedDate: "2026-12-21",
		RetrievedAt:   "2026-12-21T00:00:00Z",
		TrimmedSHA256: "0123456789abcdef",
		EntryCount:    3,
	})
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

func TestApplyLiteLLMFallbackFillsMissingAndSetsProvenance(t *testing.T) {
	snap := testLiteLLMSnapshot(t)
	// Exact match carries deprecation_date; namespace match carries deprecation_date;
	// stripped bare-name fallback fills limits/reasoning but omits deprecation_date.
	c := Empty("anthropic")
	if !c.ApplyLiteLLMFallback("claude-sonnet-4-5", snap) {
		t.Fatal("expected ApplyLiteLLMFallback to apply")
	}

	rendered := Render(c, nil, StaticDiscovery(), 1800000000)
	raw, err := json.Marshal(rendered)
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]any
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}

	lims := wire["limits"].(map[string]any)
	cw := lims["context_window"].(map[string]any)
	if cw["value"] != float64(200000) || cw["kind"] != KindFallback || cw["source"] != "litellm.max_input_tokens" {
		t.Fatalf("unexpected context_window: %v", cw)
	}
	mo := lims["max_output_tokens"].(map[string]any)
	if mo["value"] != float64(64000) || mo["kind"] != KindFallback || mo["source"] != "litellm.max_output_tokens" {
		t.Fatalf("unexpected max_output_tokens: %v", mo)
	}

	reasoning := wire["reasoning"].(map[string]any)
	rsup := reasoning["supported"].(map[string]any)
	if rsup["value"] != true || rsup["kind"] != KindFallback || rsup["source"] != "litellm.supports_reasoning" {
		t.Fatalf("unexpected reasoning.supported: %v", rsup)
	}
	// Must never invent effort values, defaults, budgets, or toggles.
	effort := reasoning["effort"].(map[string]any)
	if effort["supported"].(map[string]any)["value"] != nil || effort["values"].(map[string]any)["value"] != nil {
		t.Fatalf("litellm must not invent effort capabilities: %v", effort)
	}
	budget := reasoning["budget"].(map[string]any)
	if budget["supported"].(map[string]any)["value"] != nil {
		t.Fatalf("litellm must not invent budget capabilities: %v", budget)
	}

	// Provenance source must be present with full fields on exact match.
	src, ok := wire["sources"].(map[string]any)["litellm"].(map[string]any)
	if !ok {
		t.Fatalf("missing litellm source: %v", wire["sources"])
	}
	if src["model_source"] != "claude-sonnet-4-5" ||
		src["source"] != litellm.DefaultSourceURL ||
		src["repository_revision"] != "ac4ced3216def44742aae650f4cbbdab70a8b4a6" ||
		src["reviewed_on"] != "2026-12-21" ||
		src["snapshot_sha256"] != "0123456789abcdef" ||
		src["litellm_provider"] != "anthropic" ||
		src["deprecation_date"] != "2026-11-30" {
		t.Fatalf("unexpected litellm provenance: %v", src)
	}
	// Static bundled fallback must not mark itself stale.
	if src["stale"] != nil {
		t.Fatalf("expected null stale on litellm fallback source, got %v", src["stale"])
	}

	// Namespace match carries deprecation_date from the matched reseller entry.
	cNS := Empty("openai-chat")
	if !cNS.ApplyLiteLLMFallback("opencode-go/hy4-flash", snap) {
		t.Fatal("expected namespace match to apply")
	}
	nsRaw, _ := json.Marshal(Render(cNS, nil, StaticDiscovery(), 1800000000))
	var nsWire map[string]any
	_ = json.Unmarshal(nsRaw, &nsWire)
	nsSrc := nsWire["sources"].(map[string]any)["litellm"].(map[string]any)
	if nsSrc["model_source"] != "opencode_go/hy4-flash" || nsSrc["deprecation_date"] != "2026-12-01" {
		t.Fatalf("namespace match provenance mismatch: %v", nsSrc)
	}

	// Stripped fallback fills limits/reasoning but must NOT carry another reseller's deprecation_date.
	cStrip := Empty("anthropic")
	if !cStrip.ApplyLiteLLMFallback("opencode-go/claude-sonnet-4-5", snap) {
		t.Fatal("expected stripped fallback to apply limits/reasoning")
	}
	stripRaw, _ := json.Marshal(Render(cStrip, nil, StaticDiscovery(), 1800000000))
	var stripWire map[string]any
	_ = json.Unmarshal(stripRaw, &stripWire)
	stripSrc := stripWire["sources"].(map[string]any)["litellm"].(map[string]any)
	if stripSrc["model_source"] != "claude-sonnet-4-5" {
		t.Fatalf("stripped fallback model_source = %v", stripSrc["model_source"])
	}
	if _, hasDep := stripSrc["deprecation_date"]; hasDep {
		t.Fatalf("stripped fallback must not attach another reseller's deprecation_date: %v", stripSrc)
	}
}

func TestApplyLiteLLMFallbackNeverOverridesHigherSources(t *testing.T) {
	snap := testLiteLLMSnapshot(t)

	// 1. Live probe (CLIProxyAPI) sets context_window, leaves max_output_tokens unknown.
	c := Empty("anthropic")
	obs := NewCLIProxyModelObs(CLIProxyModelInfo{
		ContextLength: 999999,
		Thinking:      &CLIProxyThinking{Levels: []string{"low", "high"}},
	})
	c.ApplyCLIProxyObs(obs, 1000)

	if !c.ApplyLiteLLMFallback("claude-sonnet-4-5", snap) {
		t.Fatal("expected LiteLLM to fill missing max_output_tokens")
	}
	if v, _ := c.Get("limits.context_window"); !v.Equal(IntValue(999999)) {
		t.Fatalf("live probe context_window overwritten: %v", v)
	}
	if v, _ := c.Get("limits.max_output_tokens"); !v.Equal(IntValue(64000)) {
		t.Fatalf("missing max_output_tokens not filled: %v", v)
	}
	// Live probe reasoning.supported=true and effort.values must stay intact.
	caps := ReasoningFor(c)
	if caps.Supported == nil || !*caps.Supported || !caps.EffortValues.Set || len(caps.EffortValues.List) != 2 {
		t.Fatalf("live probe reasoning altered: %+v", caps)
	}

	// 2. When all LiteLLM fields are already filled by higher source, LiteLLM is a no-op.
	c2 := Empty("anthropic")
	if err := c2.Put("limits.context_window", IntValue(500000), strPtr("go.review.limits.context_window"), KindReviewed); err != nil {
		t.Fatal(err)
	}
	if err := c2.Put("limits.max_output_tokens", IntValue(32000), strPtr("go.review.limits.max_output_tokens"), KindReviewed); err != nil {
		t.Fatal(err)
	}
	if err := c2.Put("reasoning.supported", BoolValue(false), strPtr("go.review.reasoning.supported"), KindReviewed); err != nil {
		t.Fatal(err)
	}
	if c2.ApplyLiteLLMFallback("claude-sonnet-4-5", snap) {
		t.Fatal("expected no-op when all fields already populated")
	}
	if _, has := c2.sources["litellm"]; has {
		t.Fatal("expected no litellm source when no fields were filled")
	}

	// 3. Operator overrides applied at Render win over LiteLLM fallback.
	c3 := Empty("anthropic")
	c3.ApplyLiteLLMFallback("claude-sonnet-4-5", snap)
	rendered := Render(c3, Overrides{
		"limits.context_window": IntValue(400000),
		"reasoning.supported":   BoolValue(false),
	}, StaticDiscovery(), 1800000000)
	if v, _ := rendered.Get("limits.context_window"); !v.Equal(IntValue(400000)) {
		t.Fatalf("override did not win over LiteLLM context_window: %v", v)
	}
	if v, _ := rendered.Get("reasoning.supported"); !v.Equal(BoolValue(false)) {
		t.Fatalf("override did not win over LiteLLM reasoning.supported: %v", v)
	}

	// 4. LiteLLM supports_reasoning=false does not clobber an existing positive reasoning.effort.supported.
	c4 := Empty("openai-chat")
	if err := c4.Put("reasoning.effort.supported", BoolValue(true), strPtr("override.reasoning.effort.supported"), KindOverride); err != nil {
		t.Fatal(err)
	}
	c4.ApplyLiteLLMFallback("gpt-4o", snap)
	c4.Normalize()
	if v, _ := c4.Get("reasoning.effort.supported"); !v.Equal(BoolValue(true)) {
		t.Fatalf("LiteLLM false must not trigger suppression of higher-source reasoning.effort.supported: %v", v)
	}
}

func TestPromptCacheFor(t *testing.T) {
	tr := true
	fa := false
	snap, err := litellm.NewSnapshot(map[string]litellm.Model{
		"claude-haiku-4-5-20251001": {
			Provider:              "anthropic",
			SupportsPromptCaching: &tr,
			PromptCacheMinTokens:  4096,
		},
		"gpt-5-chat-latest": {
			Provider:              "openai",
			SupportsPromptCaching: &fa,
		},
		"opencode_go/claude-sonnet-4-5": {
			Provider:              "opencode_go",
			SupportsPromptCaching: &tr,
			PromptCacheMinTokens:  2048,
		},
	}, litellm.Provenance{
		SchemaVersion: 1,
		SourceURL:     litellm.DefaultSourceURL,
		LiteLLMCommit: "abc",
		RetrievedDate: "2026-12-21",
		TrimmedSHA256: "deadbeef",
	})
	if err != nil {
		t.Fatal(err)
	}

	got := PromptCacheFor("claude-haiku-4-5-20251001", snap)
	if got.Supported == nil || !*got.Supported || got.KnownUnsupported() || got.MinTokens != 4096 {
		t.Fatalf("exact match: %+v", got)
	}
	gotNS := PromptCacheFor("opencode-go/claude-sonnet-4-5", snap)
	if gotNS.Supported == nil || !*gotNS.Supported || gotNS.MinTokens != 2048 {
		t.Fatalf("namespace match: %+v", gotNS)
	}
	gotStrip := PromptCacheFor("anthropic/claude-haiku-4-5-20251001", snap)
	if gotStrip.Supported == nil || !*gotStrip.Supported || gotStrip.MinTokens != 4096 {
		t.Fatalf("stripped match: %+v", gotStrip)
	}
	gotNo := PromptCacheFor("gpt-5-chat-latest", snap)
	if !gotNo.KnownUnsupported() || gotNo.MinTokens != 0 {
		t.Fatalf("unsupported match: %+v", gotNo)
	}
	gotUnknown := PromptCacheFor("custom-unknown-model", snap)
	if gotUnknown.Supported != nil || gotUnknown.KnownUnsupported() || gotUnknown.MinTokens != 0 {
		t.Fatalf("unknown model: %+v", gotUnknown)
	}
	if z := PromptCacheFor("claude-haiku-4-5-20251001", nil); z.Supported != nil || z.MinTokens != 0 {
		t.Fatalf("nil snapshot: %+v", z)
	}
}
