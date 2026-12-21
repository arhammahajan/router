package router

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/arhammahajan/router/internal/capability"
	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/litellm"
)

func syntheticLiteLLMSnapshot(t *testing.T) *litellm.Snapshot {
	t.Helper()
	tr := true
	snap, err := litellm.NewSnapshot(map[string]litellm.Model{
		"claude-sonnet-4-5": {
			Provider:          "anthropic",
			MaxInputTokens:    200000,
			MaxOutputTokens:   64000,
			SupportsReasoning: &tr,
			DeprecationDate:   "2026-11-30",
		},
		"claude-haiku-5-5": {
			Provider:          "anthropic",
			MaxInputTokens:    111111,
			MaxOutputTokens:   22222,
			SupportsReasoning: &tr,
		},
		"opencode_go/gpt-4o": {
			Provider:        "opencode_go",
			MaxInputTokens:  128000,
			MaxOutputTokens: 16384,
			DeprecationDate: "2027-01-14",
		},
		"opencode_go/gemini-4-argon": {
			Provider:        "opencode_go",
			MaxInputTokens:  1048576,
			MaxOutputTokens: 65536,
		},
		"gemini/gemini-4-argon": {
			Provider:        "gemini",
			MaxInputTokens:  1048576,
			MaxOutputTokens: 65536,
			DeprecationDate: "2026-12-15",
		},
		"gpt-4o": {
			Provider:        "openai",
			MaxInputTokens:  128000,
			MaxOutputTokens: 16384,
			DeprecationDate: "2027-01-14",
		},
		"future-model": {
			Provider:        "openai",
			MaxInputTokens:  128000,
			MaxOutputTokens: 16384,
			DeprecationDate: "2028-06-01",
		},
	}, litellm.Provenance{
		SchemaVersion: 1,
		SourceURL:     litellm.DefaultSourceURL,
		LiteLLMCommit: "deadbeef1234",
		RetrievedDate: "2026-12-21",
		RetrievedAt:   "2026-12-21T00:00:00Z",
		TrimmedSHA256: "cafebabe",
		EntryCount:    4,
	})
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

func TestCatalogLiteLLMFallbackPrecedenceAndPrefixStrip(t *testing.T) {
	cfg := reviewCatalogCfg(t)
	admitted, err := capability.ValidateOverrides(map[string]any{
		"opencode-go/claude-sonnet-4-5": map[string]any{
			"reasoning": map[string]any{"supported": false},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg.CapabilityOverrides = admitted
	reg := NewRegistry(cfg)
	reg.SetLiteLLMSnapshot(syntheticLiteLLMSnapshot(t))

	entries := []CatalogEntry{
		// 1. Covered by bundled models.dev review (claude-haiku-5-5): review MUST win over LiteLLM.
		{Name: "claude-haiku-5-5", Provider: "up", Upstream: "claude-haiku-5-5"},
		// 2. Covered by live CLIProxyAPI probe (context_window only): probe wins on context_window, LiteLLM fills max_output_tokens.
		{
			Name:     "probed-sonnet",
			Provider: "up",
			Upstream: "opencode-go/claude-sonnet-4-5",
			Obs: capability.NewCLIProxyModelObs(capability.CLIProxyModelInfo{
				ContextLength: 555000,
			}),
		},
		// 3. Unreviewed, unprobed route with documented prefix strip + operator override on max_output_tokens.
		{Name: "opencode-go/claude-sonnet-4-5", Provider: "up", Upstream: "opencode-go/claude-sonnet-4-5"},
		// 4. Undocumented prefix MUST NOT match LiteLLM.
		{Name: "unknown-vendor/gpt-4o", Provider: "chat", Upstream: "unknown-vendor/gpt-4o"},
	}
	if err := commitCatalogShim(reg, entries, nil, 1000); err != nil {
		t.Fatal(err)
	}
	snap := reg.Current()

	// 1. Review wins completely; LiteLLM does not overwrite or attach provenance.
	haikuWire := renderBase(t, mustBase(t, snap, "claude-haiku-5-5"), "claude-haiku-5-5", snap, 1500)
	haikuCW := haikuWire["limits"].(map[string]any)["context_window"].(map[string]any)
	if haikuCW["value"] != float64(1000000) || haikuCW["kind"] != capability.KindReviewed {
		t.Fatalf("review must win over LiteLLM: %v", haikuCW)
	}
	if _, has := haikuWire["sources"].(map[string]any)["litellm"]; has {
		t.Fatalf("litellm source should not attach when review already covered all fields: %v", haikuWire["sources"])
	}

	// 2. Live probe wins on context_window; LiteLLM fills missing max_output_tokens.
	probedWire := renderBase(t, mustBase(t, snap, "probed-sonnet"), "probed-sonnet", snap, 1500)
	probedLims := probedWire["limits"].(map[string]any)
	if probedLims["context_window"].(map[string]any)["value"] != float64(555000) ||
		probedLims["context_window"].(map[string]any)["kind"] != capability.KindReported {
		t.Fatalf("live probe context_window must win: %v", probedLims["context_window"])
	}
	if probedLims["max_output_tokens"].(map[string]any)["value"] != float64(64000) ||
		probedLims["max_output_tokens"].(map[string]any)["kind"] != capability.KindFallback {
		t.Fatalf("LiteLLM must fill missing max_output_tokens: %v", probedLims["max_output_tokens"])
	}

	// 3. Prefix-strip match fills context_window + max_output_tokens, while operator override wins on reasoning.supported.
	sonnetWire := renderBase(t, mustBase(t, snap, "opencode-go/claude-sonnet-4-5"), "opencode-go/claude-sonnet-4-5", snap, 1500)
	sonnetLims := sonnetWire["limits"].(map[string]any)
	if sonnetLims["context_window"].(map[string]any)["value"] != float64(200000) ||
		sonnetLims["context_window"].(map[string]any)["kind"] != capability.KindFallback {
		t.Fatalf("expected LiteLLM context_window fallback: %v", sonnetLims["context_window"])
	}
	if sonnetLims["max_output_tokens"].(map[string]any)["value"] != float64(64000) ||
		sonnetLims["max_output_tokens"].(map[string]any)["kind"] != capability.KindFallback {
		t.Fatalf("expected LiteLLM max_output_tokens fallback: %v", sonnetLims["max_output_tokens"])
	}
	sonnetReas := sonnetWire["reasoning"].(map[string]any)["supported"].(map[string]any)
	if sonnetReas["value"] != false || sonnetReas["kind"] != capability.KindOverride {
		t.Fatalf("operator override must win over LiteLLM reasoning.supported: %v", sonnetReas)
	}
	litSrc := sonnetWire["sources"].(map[string]any)["litellm"].(map[string]any)
	if litSrc["model_source"] != "claude-sonnet-4-5" || litSrc["repository_revision"] != "deadbeef1234" {
		t.Fatalf("unexpected litellm provenance: %v", litSrc)
	}
	if _, hasDep := litSrc["deprecation_date"]; hasDep {
		t.Fatalf("stripped bare fallback must not carry another reseller's deprecation_date: %v", litSrc)
	}

	// 4. Undocumented prefix stays unknown.
	missWire := renderBase(t, mustBase(t, snap, "unknown-vendor/gpt-4o"), "unknown-vendor/gpt-4o", snap, 1500)
	if missWire["limits"].(map[string]any)["context_window"].(map[string]any)["value"] != nil {
		t.Fatalf("undocumented prefix must not match LiteLLM: %v", missWire["limits"])
	}

	// 5. CatalogStatus surfaces LiteLLM provenance.
	catStatus := snap.CatalogStatus(true, "http://127.0.0.1:9/models", nil, 60, Mono(1500))
	rawStatus, _ := json.Marshal(catStatus)
	var decoded map[string]any
	_ = json.Unmarshal(rawStatus, &decoded)
	ls, ok := decoded["litellm_snapshot"].(map[string]any)
	if !ok || ls["litellm_commit"] != "deadbeef1234" || ls["snapshot_sha256"] != "cafebabe" {
		t.Fatalf("CatalogStatus missing litellm_snapshot provenance: %s", rawStatus)
	}
}

func TestSnapshotDeprecationWarnings(t *testing.T) {
	cfg := &config.Config{
		Providers: map[string]*config.Provider{
			"up": {Name: "up", DefaultDialect: config.DialectOpenAIChat, BaseURL: "http://127.0.0.1:9"},
		},
		Models: []config.Model{
			// Exact match with past deprecation -> warns.
			{Name: "active-past", Provider: "up", Upstream: "claude-sonnet-4-5"},
			// Stripped bare fallback to a different reseller (opencode-go -> bare anthropic) -> must NOT warn.
			{Name: "reseller-stripped-fallback", Provider: "up", Upstream: "opencode-go/claude-sonnet-4-5"},
			// Disabled route -> must NOT warn.
			{Name: "disabled-past", Provider: "up", Upstream: "claude-sonnet-4-5", Disabled: true},
			// Far-future deprecation -> must NOT warn.
			{Name: "active-far", Provider: "up", Upstream: "future-model"},
		},
	}
	reg := NewRegistry(cfg)
	reg.SetLiteLLMSnapshot(syntheticLiteLLMSnapshot(t))
	if err := commitCatalogShim(reg, []CatalogEntry{
		// Namespace match (opencode-go/gpt-4o -> opencode_go/gpt-4o) with soon deprecation -> warns.
		{Name: "opencode-go/gpt-4o", Provider: "up", Upstream: "opencode-go/gpt-4o"},
		// Namespace match (opencode-go/gemini-4-argon -> opencode_go/gemini-4-argon, no deprecation)
		// must NOT inherit deprecation from gemini/gemini-4-argon.
		{Name: "opencode-go/gemini-4-argon", Provider: "up", Upstream: "opencode-go/gemini-4-argon"},
	}, nil, 1000); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	warnings := reg.Current().DeprecationWarnings(now)
	if len(warnings) != 2 {
		t.Fatalf("expected 2 deprecation warnings (exact static past + namespace catalog soon), got %d: %+v", len(warnings), warnings)
	}
	if warnings[0].Route != "active-past" || warnings[0].Source != "static" || warnings[0].Status != "deprecated" || warnings[0].LiteLLMModel != "claude-sonnet-4-5" {
		t.Fatalf("unexpected first warning: %+v", warnings[0])
	}
	if warnings[1].Route != "opencode-go/gpt-4o" || warnings[1].Source != "catalog" || warnings[1].Status != "deprecating_soon" || warnings[1].LiteLLMModel != "opencode_go/gpt-4o" || warnings[1].DaysUntil != 24 {
		t.Fatalf("unexpected second warning: %+v", warnings[1])
	}
}
