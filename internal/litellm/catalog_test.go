package litellm

import (
	"math"
	"strings"
	"testing"
	"time"
)

func almostEqual(a, b float64) bool {
	return math.Abs(a-b) < 1e-12
}

func TestEmbeddedSnapshotIntegrityAndKnownModels(t *testing.T) {
	snap, err := LoadEmbedded()
	if err != nil {
		t.Fatalf("LoadEmbedded failed: %v", err)
	}
	prov := snap.Provenance()
	if prov.SchemaVersion != 1 || prov.SourceURL == "" || prov.LiteLLMCommit == "" || prov.RetrievedDate == "" || prov.TrimmedSHA256 == "" || prov.CompressedSHA256 == "" {
		t.Fatalf("incomplete provenance: %+v", prov)
	}
	if snap.Len() == 0 || snap.Len() != prov.EntryCount {
		t.Fatalf("entry count mismatch: len=%d prov=%d", snap.Len(), prov.EntryCount)
	}
	if Embedded() == nil {
		t.Fatal("Embedded() returned nil")
	}

	// Spot-check real models in the checked-in snapshot.
	key, claude, kind := snap.LookupMatch("opencode-go/claude-sonnet-4-5")
	if kind != MatchStripped || key != "claude-sonnet-4-5" {
		t.Fatalf("opencode-go/claude-sonnet-4-5 lookup = (%q, %v), want (claude-sonnet-4-5, MatchStripped)", key, kind)
	}
	if claude.MaxInputTokens != 200000 || claude.MaxOutputTokens != 64000 {
		t.Fatalf("unexpected claude-sonnet-4-5 limits: in=%d out=%d", claude.MaxInputTokens, claude.MaxOutputTokens)
	}
	if claude.SupportsReasoning == nil || !*claude.SupportsReasoning {
		t.Fatalf("expected supports_reasoning=true on claude-sonnet-4-5")
	}
	if claude.SupportsPromptCaching == nil || !*claude.SupportsPromptCaching {
		t.Fatalf("expected supports_prompt_caching=true on claude-sonnet-4-5")
	}
	if claude.PromptCacheMinTokens != 1024 {
		t.Fatalf("expected prompt_cache_min_tokens=1024 on claude-sonnet-4-5, got %d", claude.PromptCacheMinTokens)
	}
	if _, h45, ok := snap.Lookup("claude-haiku-4-5-20251001"); !ok || h45.PromptCacheMinTokens != 4096 || h45.SupportsPromptCaching == nil || !*h45.SupportsPromptCaching {
		t.Fatalf("expected claude-haiku-4-5-20251001 prompt caching (true, 4096), got ok=%v model=%+v", ok, h45)
	}
	if _, o47, ok := snap.Lookup("claude-opus-4-7"); !ok || o47.PromptCacheMinTokens != 2048 {
		t.Fatalf("expected claude-opus-4-7 prompt_cache_min_tokens=2048, got ok=%v model=%+v", ok, o47)
	}
	if _, noCache, ok := snap.Lookup("gpt-5-chat-latest"); !ok || noCache.SupportsPromptCaching == nil || *noCache.SupportsPromptCaching {
		t.Fatalf("expected gpt-5-chat-latest supports_prompt_caching=false, got ok=%v model=%+v", ok, noCache)
	}
	if claude.Pricing == nil || claude.Pricing.CacheWrite1h == nil || *claude.Pricing.CacheWrite1h <= 0 {
		t.Fatalf("expected 1h cache write pricing on claude-sonnet-4-5: %+v", claude.Pricing)
	}

	// Real snapshot namespace mapping: opencode-go/<id> -> opencode_go/<id>
	// takes precedence over bare first-party keys and resolves opencode_go-only entries.
	key, hy4, kind := snap.LookupMatch("opencode-go/hy4-flash")
	if kind != MatchNamespace || key != "opencode_go/hy4-flash" || hy4.Provider != "opencode_go" {
		t.Fatalf("opencode-go/hy4-flash = (%q, prov=%q, kind=%v), want opencode_go/hy4-flash MatchNamespace", key, hy4.Provider, kind)
	}
	if hy4.MaxInputTokens != 983040 || hy4.MaxOutputTokens != 65536 {
		t.Fatalf("unexpected opencode_go/hy4-flash limits: in=%d out=%d", hy4.MaxInputTokens, hy4.MaxOutputTokens)
	}
	key, haiku, kind := snap.LookupMatch("opencode-go/claude-haiku-5-5")
	if kind != MatchNamespace || key != "opencode_go/claude-haiku-5-5" || haiku.Provider != "opencode_go" {
		t.Fatalf("opencode-go/claude-haiku-5-5 must match opencode_go namespace over bare anthropic: key=%q prov=%q kind=%v", key, haiku.Provider, kind)
	}
	for _, prodID := range []string{
		"opencode-go/hy4-flash",
		"opencode-go/deepseek-v4.1-flash",
		"opencode-go/glm-5.3",
		"opencode-go/kimi-k3.1-pro",
		"opencode-go/gemini-4-argon",
		"opencode-go/qwen3.8-flash",
		"opencode-go/minimax-m4",
		"opencode-go/claude-haiku-5-5",
		"opencode-go/gpt-6-luna",
	} {
		wantKey := "opencode_go/" + strings.TrimPrefix(prodID, "opencode-go/")
		gotKey, m, gotKind := snap.LookupMatch(prodID)
		if gotKind != MatchNamespace || gotKey != wantKey || m.Provider != "opencode_go" {
			t.Fatalf("%s: got (%q, prov=%q, kind=%v), want (%q, opencode_go, MatchNamespace)", prodID, gotKey, m.Provider, gotKind, wantKey)
		}
		if m.DeprecationDate != "" {
			t.Fatalf("%s unexpectedly carries deprecation_date %q", prodID, m.DeprecationDate)
		}
	}

	// Long-context tier model: gemini/gemini-2.5-pro has >200k tier.
	key, gem, ok := snap.Lookup("gemini/gemini-2.5-pro")
	if !ok || key != "gemini/gemini-2.5-pro" {
		t.Fatalf("gemini/gemini-2.5-pro lookup = (%q, %v)", key, ok)
	}
	if gem.Pricing == nil || len(gem.Pricing.Tiers) == 0 {
		t.Fatalf("expected long-context tiers on gemini/gemini-2.5-pro: %+v", gem.Pricing)
	}
	baseRates := gem.Pricing.EffectiveRates(200_000)
	longRates := gem.Pricing.EffectiveRates(200_001)
	if longRates.Input <= baseRates.Input {
		t.Fatalf("expected >200k input rate (%v) > base rate (%v)", longRates.Input, baseRates.Input)
	}
}

func TestParseRawFilteringTiersAndValidation(t *testing.T) {
	raw := `{
		"sample_spec": {
			"mode": "chat",
			"max_input_tokens": 999999
		},
		"embed-model": {
			"mode": "embedding",
			"max_input_tokens": 8192,
			"input_cost_per_token": 1e-7,
			"output_cost_per_token": 0
		},
		"flat-tiered": {
			"mode": "chat",
			"litellm_provider": "anthropic",
			"max_input_tokens": 1000000,
			"max_output_tokens": 64000,
			"supports_reasoning": true,
			"deprecation_date": "2026-11-30",
			"input_cost_per_token": 3e-6,
			"output_cost_per_token": 1.5e-5,
			"cache_read_input_token_cost": 3e-7,
			"cache_creation_input_token_cost": 3.75e-6,
			"cache_creation_input_token_cost_above_1hr": 6e-6,
			"input_cost_per_token_above_200k_tokens": 6e-6,
			"output_cost_per_token_above_200k_tokens": 2.25e-5,
			"cache_creation_input_token_cost_above_1hr_above_200k_tokens": 1.2e-5,
			"input_cost_per_token_above_200k_tokens_batches": 3e-6
		},
		"table-tiered": {
			"mode": "responses",
			"litellm_provider": "dashscope",
			"max_input_tokens": 1000000,
			"max_output_tokens": 32000,
			"supports_reasoning": false,
			"tiered_pricing": [
				{
					"range": [256000, 1000000],
					"input_cost_per_token": 2.5e-7,
					"output_cost_per_token": 2e-6,
					"cache_read_input_token_cost": 5e-8
				},
				{
					"range": [0, 32000],
					"input_cost_per_token": 3e-8,
					"output_cost_per_token": 1.3e-7,
					"cache_read_input_token_cost": 6e-9
				},
				{
					"range": [32000, 256000],
					"input_cost_per_token": 1e-7,
					"output_cost_per_token": 4e-7,
					"cache_read_input_token_cost": 2e-8
				}
			]
		}
	}`

	models, err := ParseRaw(strings.NewReader(raw))
	if err != nil {
		t.Fatalf("ParseRaw error: %v", err)
	}
	if len(models) != 2 {
		t.Fatalf("expected 2 chat/responses models, got %d: %v", len(models), models)
	}
	if _, has := models["sample_spec"]; has {
		t.Fatal("sample_spec must be skipped")
	}
	if _, has := models["embed-model"]; has {
		t.Fatal("embedding model must be skipped")
	}

	ft := models["flat-tiered"]
	if ft.Provider != "anthropic" || ft.MaxInputTokens != 1000000 || ft.MaxOutputTokens != 64000 {
		t.Fatalf("flat-tiered metadata mismatch: %+v", ft)
	}
	if ft.SupportsReasoning == nil || !*ft.SupportsReasoning {
		t.Fatalf("flat-tiered supports_reasoning = %v", ft.SupportsReasoning)
	}
	if ft.DeprecationDate != "2026-11-30" {
		t.Fatalf("flat-tiered deprecation_date = %q", ft.DeprecationDate)
	}
	if ft.Pricing == nil || len(ft.Pricing.Tiers) != 1 {
		t.Fatalf("flat-tiered tiers = %+v", ft.Pricing)
	}
	tier := ft.Pricing.Tiers[0]
	if tier.AboveInputTokens != 200000 {
		t.Fatalf("tier AboveInputTokens = %d, want 200000", tier.AboveInputTokens)
	}
	if !almostEqual(tier.Input, 6e-6) || !almostEqual(tier.Output, 2.25e-5) {
		t.Fatalf("tier input/output mismatch: %+v", tier.Rates)
	}
	// Inherited cache_read/cache_write from base when omitted on tier, overridden 1h rate.
	if tier.CacheRead == nil || !almostEqual(*tier.CacheRead, 3e-7) {
		t.Fatalf("tier CacheRead must inherit base 3e-7, got %v", tier.CacheRead)
	}
	if tier.CacheWrite1h == nil || !almostEqual(*tier.CacheWrite1h, 1.2e-5) {
		t.Fatalf("tier CacheWrite1h = %v, want 1.2e-5", tier.CacheWrite1h)
	}

	// Tier selection boundary checks.
	rBase := ft.Pricing.EffectiveRates(200000)
	if !almostEqual(rBase.Input, 3e-6) || !almostEqual(*rBase.CacheWrite1h, 6e-6) {
		t.Fatalf("at 200k boundary expected base tier, got %+v", rBase)
	}
	rHigh := ft.Pricing.EffectiveRates(200001)
	if !almostEqual(rHigh.Input, 6e-6) || !almostEqual(*rHigh.CacheWrite1h, 1.2e-5) {
		t.Fatalf("above 200k expected tier 1, got %+v", rHigh)
	}

	// Multi-tier tiered_pricing sorting and selection.
	tt := models["table-tiered"]
	if tt.SupportsReasoning == nil || *tt.SupportsReasoning {
		t.Fatalf("expected supports_reasoning=false on table-tiered")
	}
	if tt.Pricing == nil || len(tt.Pricing.Tiers) != 2 {
		t.Fatalf("expected 2 tiers on table-tiered, got %+v", tt.Pricing)
	}
	if tt.Pricing.Tiers[0].AboveInputTokens != 32000 || tt.Pricing.Tiers[1].AboveInputTokens != 256000 {
		t.Fatalf("tiers out of order: %+v", tt.Pricing.Tiers)
	}
	if !almostEqual(tt.Pricing.EffectiveRates(32000).Input, 3e-8) {
		t.Fatalf("32k boundary should stay base tier")
	}
	if !almostEqual(tt.Pricing.EffectiveRates(32001).Input, 1e-7) {
		t.Fatalf("32001 should pick 32k tier")
	}
	if !almostEqual(tt.Pricing.EffectiveRates(300000).Input, 2.5e-7) {
		t.Fatalf("300k should pick 256k tier")
	}
}

func TestParseRawRejectsInvalid(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{"negative_rate", `{"m":{"mode":"chat","input_cost_per_token":-1,"output_cost_per_token":1}}`},
		{"negative_limit", `{"m":{"mode":"chat","max_input_tokens":-10}}`},
		{"bad_deprecation_date", `{"m":{"mode":"chat","deprecation_date":"2026/12/01"}}`},
		{"negative_cache_min_tokens", `{"m":{"mode":"chat","prompt_cache_min_tokens":-1}}`},
		{"fractional_cache_min_tokens", `{"m":{"mode":"chat","prompt_cache_min_tokens":1024.5}}`},
		{"string_cache_min_tokens", `{"m":{"mode":"chat","prompt_cache_min_tokens":"1024"}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseRaw(strings.NewReader(tc.raw)); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}
}

func TestParseRawPromptCacheFieldsAndClone(t *testing.T) {
	raw := `{
		"int-min": {
			"mode": "chat",
			"litellm_provider": "anthropic",
			"supports_prompt_caching": true,
			"prompt_cache_min_tokens": 4096
		},
		"float-min": {
			"mode": "responses",
			"litellm_provider": "vertex_ai",
			"supports_prompt_caching": true,
			"prompt_cache_min_tokens": 2048.0
		},
		"unsupported": {
			"mode": "chat",
			"litellm_provider": "openai",
			"supports_prompt_caching": false,
			"prompt_cache_min_tokens": null
		}
	}`
	models, err := ParseRaw(strings.NewReader(raw))
	if err != nil {
		t.Fatalf("ParseRaw: %v", err)
	}
	if m := models["int-min"]; m.SupportsPromptCaching == nil || !*m.SupportsPromptCaching || m.PromptCacheMinTokens != 4096 {
		t.Fatalf("int-min = %+v", m)
	}
	if m := models["float-min"]; m.SupportsPromptCaching == nil || !*m.SupportsPromptCaching || m.PromptCacheMinTokens != 2048 {
		t.Fatalf("float-min = %+v", m)
	}
	if m := models["unsupported"]; m.SupportsPromptCaching == nil || *m.SupportsPromptCaching || m.PromptCacheMinTokens != 0 {
		t.Fatalf("unsupported = %+v", m)
	}
	// Clone must deep-copy SupportsPromptCaching pointer.
	orig := models["int-min"]
	cp := orig.Clone()
	*cp.SupportsPromptCaching = false
	if !*orig.SupportsPromptCaching {
		t.Fatal("Model.Clone aliased SupportsPromptCaching pointer")
	}
}

func TestConservativeLookupAndPrefixStrip(t *testing.T) {
	tr := true
	snap, err := NewSnapshot(map[string]Model{
		"gpt-4o":                       {Provider: "openai", MaxInputTokens: 128000, MaxOutputTokens: 16384},
		"claude-sonnet-4-5":            {Provider: "anthropic", MaxInputTokens: 200000, SupportsReasoning: &tr},
		"claude-haiku-5-5":             {Provider: "anthropic", MaxInputTokens: 200000, MaxOutputTokens: 64000},
		"opencode_go/claude-haiku-5-5": {Provider: "opencode_go", MaxInputTokens: 1000000, MaxOutputTokens: 128000},
		"opencode_go/hy4-flash":        {Provider: "opencode_go", MaxInputTokens: 983040, MaxOutputTokens: 65536},
		"gemini/gemini-2.5-pro":        {Provider: "gemini", MaxInputTokens: 1048576},
		"gemini-2.5-pro":               {Provider: "vertex_ai", MaxInputTokens: 1048576},
	}, Provenance{SchemaVersion: 1, SourceURL: DefaultSourceURL, LiteLLMCommit: "abc", RetrievedDate: "2026-12-21", TrimmedSHA256: "deadbeef"})
	if err != nil {
		t.Fatal(err)
	}

	// Exact match wins before any namespace mapping or stripping.
	if k, m, kind := snap.LookupMatch("gemini/gemini-2.5-pro"); kind != MatchExact || k != "gemini/gemini-2.5-pro" || m.Provider != "gemini" {
		t.Fatalf("exact match must win over stripped: k=%q prov=%q kind=%v", k, m.Provider, kind)
	}
	// Namespace match takes precedence over bare key when both exist.
	if k, m, kind := snap.LookupMatch("opencode-go/claude-haiku-5-5"); kind != MatchNamespace || k != "opencode_go/claude-haiku-5-5" || m.Provider != "opencode_go" || m.MaxInputTokens != 1000000 {
		t.Fatalf("namespace must win over bare: k=%q prov=%q in=%d kind=%v", k, m.Provider, m.MaxInputTokens, kind)
	}
	// Namespace match resolves entries that have no bare key.
	if k, m, kind := snap.LookupMatch("opencode-go/hy4-flash"); kind != MatchNamespace || k != "opencode_go/hy4-flash" || m.MaxInputTokens != 983040 {
		t.Fatalf("namespace-only entry lookup failed: k=%q in=%d kind=%v", k, m.MaxInputTokens, kind)
	}
	// Gateway prefix strip fallback runs only when no namespace entry exists.
	if k, _, kind := snap.LookupMatch("opencode-go/claude-sonnet-4-5"); kind != MatchStripped || k != "claude-sonnet-4-5" {
		t.Fatalf("opencode-go prefix strip failed: k=%q kind=%v", k, kind)
	}
	// Vendor prefix strip: openai/gpt-4o -> gpt-4o.
	if k, _, kind := snap.LookupMatch("openai/gpt-4o"); kind != MatchStripped || k != "gpt-4o" {
		t.Fatalf("openai prefix strip failed: k=%q kind=%v", k, kind)
	}
	// Transparent transport prefixes (cliproxyapi/bifrost) are not mapped as namespaces,
	// but stripping them still reaches nested vendor/gateway entries.
	if nsMap := DocumentedNamespaceMap(); len(nsMap["cliproxyapi"]) != 0 || len(nsMap["bifrost"]) != 0 {
		t.Fatalf("transports must not appear in namespace map: %v", nsMap)
	}
	if k, _, kind := snap.LookupMatch("bifrost/openai/gpt-4o"); kind != MatchStripped || k != "gpt-4o" {
		t.Fatalf("gateway+vendor prefix strip failed: k=%q kind=%v", k, kind)
	}
	if k, m, kind := snap.LookupMatch("cliproxyapi/opencode-go/hy4-flash"); kind != MatchStripped || k != "opencode_go/hy4-flash" || m.Provider != "opencode_go" {
		t.Fatalf("transport strip to namespace entry failed: k=%q prov=%q kind=%v", k, m.Provider, kind)
	}
	// Gateway strip lands on exact vendor-prefixed LiteLLM key first.
	if k, m, kind := snap.LookupMatch("cliproxyapi/gemini/gemini-2.5-pro"); kind != MatchStripped || k != "gemini/gemini-2.5-pro" || m.Provider != "gemini" {
		t.Fatalf("gateway strip to vendor-prefixed key failed: k=%q prov=%q kind=%v", k, m.Provider, kind)
	}
	// Undocumented prefix MUST NOT match.
	if k, _, ok := snap.Lookup("custom-vendor/gpt-4o"); ok {
		t.Fatalf("undocumented prefix must not match, got %q", k)
	}
	// Fuzzy/version/substring MUST NOT match.
	for _, miss := range []string{"gpt-4o-custom", "gpt-4o-2024-08-06", "claude-sonnet-4", "GPT-4O", "", "   "} {
		if k, _, ok := snap.Lookup(miss); ok {
			t.Fatalf("non-exact %q must not fuzzy-match, got %q", miss, k)
		}
	}
}

func TestDeprecationStatus(t *testing.T) {
	now := time.Date(2026, 12, 21, 15, 30, 0, 0, time.UTC)

	past := Model{DeprecationDate: "2026-11-30"}
	if status, days, warn := past.DeprecationStatus(now, DefaultDeprecationSoonWindow); !warn || status != "deprecated" || days != -21 {
		t.Fatalf("past deprecation = (%q, %d, %v), want (deprecated, -21, true)", status, days, warn)
	}

	today := Model{DeprecationDate: "2026-12-21"}
	if status, days, warn := today.DeprecationStatus(now, DefaultDeprecationSoonWindow); !warn || status != "deprecated" || days != 0 {
		t.Fatalf("today deprecation = (%q, %d, %v), want (deprecated, 0, true)", status, days, warn)
	}

	soon := Model{DeprecationDate: "2027-01-14"}
	if status, days, warn := soon.DeprecationStatus(now, DefaultDeprecationSoonWindow); !warn || status != "deprecating_soon" || days != 24 {
		t.Fatalf("soon deprecation = (%q, %d, %v), want (deprecating_soon, 24, true)", status, days, warn)
	}

	far := Model{DeprecationDate: "2027-06-01"}
	if status, _, warn := far.DeprecationStatus(now, DefaultDeprecationSoonWindow); warn || status != "" {
		t.Fatalf("far deprecation must not warn, got (%q, %v)", status, warn)
	}

	none := Model{}
	if status, days, warn := none.DeprecationStatus(now, DefaultDeprecationSoonWindow); warn || status != "" || days != 0 {
		t.Fatalf("empty deprecation must not warn, got (%q, %d, %v)", status, days, warn)
	}
}

func TestEncodeAndLoadTrimmedGZHashMismatch(t *testing.T) {
	models := map[string]Model{"gpt-4o": {Provider: "openai", MaxInputTokens: 128000}}
	j, gz, err := EncodeTrimmed(models)
	if err != nil {
		t.Fatal(err)
	}
	badProv := `{"schema_version":1,"source_url":"https://example.test","litellm_commit":"abc","retrieved_date":"2026-12-21","trimmed_sha256":"0000","compressed_sha256":"` + SHA256Hex(gz) + `","entry_count":1}`
	if _, err := LoadTrimmedGZ(gz, []byte(badProv)); err == nil {
		t.Fatal("expected trimmed sha256 mismatch error")
	}
	goodProv := `{"schema_version":1,"source_url":"https://example.test","litellm_commit":"abc","retrieved_date":"2026-12-21","trimmed_sha256":"` + SHA256Hex(j) + `","compressed_sha256":"` + SHA256Hex(gz) + `","entry_count":1}`
	loaded, err := LoadTrimmedGZ(gz, []byte(goodProv))
	if err != nil {
		t.Fatalf("LoadTrimmedGZ failed: %v", err)
	}
	if loaded.Len() != 1 {
		t.Fatalf("loaded len = %d, want 1", loaded.Len())
	}
}
