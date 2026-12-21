package router

import (
	"net/http"
	"strings"
	"testing"

	"github.com/arhammahajan/router/internal/capability"
	"github.com/arhammahajan/router/internal/config"
)

func boolPtr(b bool) *bool    { return &b }
func int64Ptr(n int64) *int64 { return &n }

func routingTestConfig(rules []config.RoutingRule, cwCheck string, allowedHdrs []string) *config.Config {
	return &config.Config{
		Server: config.Server{
			AllowDynamicRoutes: false,
		},
		Providers: map[string]*config.Provider{
			"anth": {Name: "anth", DefaultDialect: config.DialectAnthropic, BaseURL: "https://anth.example.invalid"},
			"chat": {Name: "chat", DefaultDialect: config.DialectOpenAIChat, BaseURL: "https://chat.example.invalid/v1"},
			"resp": {Name: "resp", DefaultDialect: config.DialectOpenAIResponses, BaseURL: "https://resp.example.invalid/v1"},
			"gem":  {Name: "gem", DefaultDialect: config.DialectGemini, BaseURL: "https://gem.example.invalid/v1beta"},
		},
		Models: []config.Model{
			{Name: "claude-sonnet-4-5", Provider: "anth", Upstream: "claude-sonnet-4-5"},
			{Name: "small-8k", Provider: "chat", Upstream: "small-8k-up"},
			{Name: "long-200k", Provider: "gem", Upstream: "gemini-2.5-pro"},
			{Name: "subagent-haiku", Provider: "anth", Upstream: "claude-haiku-4-5"},
			{Name: "vision-model", Provider: "chat", Upstream: "gpt-vision"},
			{Name: "thinking-model", Provider: "resp", Upstream: "o3-mini"},
		},
		CapabilityOverrides: map[string]capability.Overrides{
			"small-8k": {
				"limits.context_window": capability.IntValue(100),
			},
			"long-200k": {
				"limits.context_window": capability.IntValue(200000),
				"reasoning.supported":   capability.BoolValue(true),
			},
		},
		Routing: &config.Routing{
			ContextWindowCheck: cwCheck,
			AllowedHeaders:     allowedHdrs,
			Rules:              rules,
		},
	}
}

func TestRoutingConditionKinds(t *testing.T) {
	t.Run("input size tokens and body bytes excluding base64 image blobs", func(t *testing.T) {
		cfg := routingTestConfig([]config.RoutingRule{
			{
				Name:   "large-tokens",
				Models: []string{"claude-sonnet-4-5"},
				Target: "long-200k",
				Match: config.RoutingMatch{
					MinEstimatedTokens: int64Ptr(50),
				},
			},
		}, config.ContextWindowCheckOff, nil)
		snap := New(cfg)

		// Short text + huge base64 image must NOT inflate estimated tokens past 50.
		hugeB64 := strings.Repeat("A", 10000)
		imgBody := []byte(`{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":[{"type":"text","text":"hi"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + hugeB64 + `"}}]}]}`)
		dec := snap.EvaluateRules(RouteRequest{
			Ingress: config.DialectAnthropic,
			Model:   "claude-sonnet-4-5",
			Body:    imgBody,
		})
		if dec.Matched {
			t.Fatalf("base64 image payload should not trigger min_estimated_tokens: %+v", dec)
		}

		// 240 chars of text -> ~60 estimated tokens -> matches >= 50.
		longText := strings.Repeat("hello world ", 20)
		textBody := []byte(`{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"` + longText + `"}]}`)
		dec = snap.EvaluateRules(RouteRequest{
			Ingress: config.DialectAnthropic,
			Model:   "claude-sonnet-4-5",
			Body:    textBody,
		})
		if !dec.Matched || dec.RuleName != "large-tokens" || dec.Target != "long-200k" {
			t.Fatalf("expected large-tokens match, got %+v", dec)
		}
	})

	t.Run("claude_code_subagent detections and system_contains", func(t *testing.T) {
		cfg := routingTestConfig([]config.RoutingRule{
			{
				Name:   "subagent",
				Models: []string{"claude-*"},
				Target: "subagent-haiku",
				Match: config.RoutingMatch{
					ClaudeCodeSubagent: boolPtr(true),
				},
			},
			{
				Name:   "custom-marker",
				Models: []string{"claude-*"},
				Target: "vision-model",
				Match: config.RoutingMatch{
					SystemContains: "MY_CUSTOM_MARKER",
				},
			},
		}, config.ContextWindowCheckOff, nil)
		snap := New(cfg)

		subCases := []struct {
			name    string
			ingress string
			headers http.Header
			body    string
		}{
			{
				name:    "ccr tag in anthropic system",
				ingress: config.DialectAnthropic,
				body:    `{"model":"claude-sonnet-4-5","system":"<CCR-SUBAGENT-MODEL>fast</CCR-SUBAGENT-MODEL>\nYou are a helper","messages":[{"role":"user","content":"hi"}]}`,
			},
			{
				name:    "ccr tag in first user message",
				ingress: config.DialectAnthropic,
				body:    `{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"<CCR-SUBAGENT-MODEL>fast</CCR-SUBAGENT-MODEL>\nsearch"}]}`,
			},
			{
				name:    "anthropic billing header semicolon cc_is_subagent=true",
				ingress: config.DialectAnthropic,
				body:    `{"model":"claude-sonnet-4-5","system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1; cc_is_subagent=true"}],"messages":[{"role":"user","content":"hi"}]}`,
			},
			{
				name:    "anthropic billing header json cc_is_subagent true",
				ingress: config.DialectAnthropic,
				body:    `{"model":"claude-sonnet-4-5","system":[{"type":"text","text":"x-anthropic-billing-header: {\"cc_is_subagent\":true}"}],"messages":[{"role":"user","content":"hi"}]}`,
			},
			{
				name:    "x-claude-code-subagent header",
				ingress: config.DialectOpenAIChat,
				headers: http.Header{"X-Claude-Code-Subagent": {"true"}},
				body:    `{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hi"}]}`,
			},
		}
		for _, sc := range subCases {
			dec := snap.EvaluateRules(RouteRequest{
				Ingress: sc.ingress,
				Model:   "claude-sonnet-4-5",
				Headers: sc.headers,
				Body:    []byte(sc.body),
			})
			if !dec.Matched || dec.RuleName != "subagent" {
				t.Errorf("%s: expected subagent match, got %+v", sc.name, dec)
			}
		}

		// Non-subagent with custom marker in Chat system message hits second rule.
		dec := snap.EvaluateRules(RouteRequest{
			Ingress: config.DialectOpenAIChat,
			Model:   "claude-sonnet-4-5",
			Body:    []byte(`{"model":"claude-sonnet-4-5","messages":[{"role":"system","content":"prefix MY_CUSTOM_MARKER suffix"},{"role":"user","content":"hi"}]}`),
		})
		if !dec.Matched || dec.RuleName != "custom-marker" {
			t.Fatalf("expected custom-marker match, got %+v", dec)
		}
	})

	t.Run("client identity, ingress, and allowlisted headers", func(t *testing.T) {
		cfg := routingTestConfig([]config.RoutingRule{
			{
				Name:   "claude-cli-pro",
				Models: []string{"claude-sonnet-4-5"},
				Target: "long-200k",
				Match: config.RoutingMatch{
					Ingress:       []string{config.DialectAnthropic},
					Client:        []string{"claude-cli"},
					HeaderPresent: []string{"x-profile"},
					Header:        map[string]string{"x-tier": "pro"},
				},
			},
		}, config.ContextWindowCheckOff, []string{"x-profile", "x-tier"})
		snap := New(cfg)

		h := http.Header{
			"User-Agent": {"claude-cli/2.1.42 (external, cli)"},
			"X-Profile":  {"dev"},
			"X-Tier":     {"pro"},
		}
		dec := snap.EvaluateRules(RouteRequest{
			Ingress: config.DialectAnthropic,
			Model:   "claude-sonnet-4-5",
			Headers: h,
			Body:    []byte(`{"model":"claude-sonnet-4-5"}`),
		})
		if !dec.Matched || dec.RuleName != "claude-cli-pro" {
			t.Fatalf("expected match, got %+v", dec)
		}
		// Wrong header value must fail.
		h2 := h.Clone()
		h2.Set("X-Tier", "free")
		if dec2 := snap.EvaluateRules(RouteRequest{Ingress: config.DialectAnthropic, Model: "claude-sonnet-4-5", Headers: h2}); dec2.Matched {
			t.Fatalf("wrong header value should not match: %+v", dec2)
		}
		// Wrong ingress must fail.
		if dec3 := snap.EvaluateRules(RouteRequest{Ingress: config.DialectOpenAIChat, Model: "claude-sonnet-4-5", Headers: h}); dec3.Matched {
			t.Fatalf("wrong ingress should not match: %+v", dec3)
		}
	})

	t.Run("request features across all 4 dialects", func(t *testing.T) {
		cfg := routingTestConfig([]config.RoutingRule{
			{
				Name:   "all-features",
				Models: []string{"claude-sonnet-4-5"},
				Target: "thinking-model",
				Match: config.RoutingMatch{
					HasTools:    boolPtr(true),
					HasImages:   boolPtr(true),
					HasThinking: boolPtr(true),
					Stream:      boolPtr(true),
				},
			},
		}, config.ContextWindowCheckOff, nil)
		snap := New(cfg)

		cases := []struct {
			name    string
			ingress string
			stream  *bool
			body    string
		}{
			{
				name:    "openai-chat",
				ingress: config.DialectOpenAIChat,
				body:    `{"model":"claude-sonnet-4-5","stream":true,"reasoning_effort":"high","tools":[{"type":"function","function":{"name":"f"}}],"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://img"}}]}]}`,
			},
			{
				name:    "openai-responses",
				ingress: config.DialectOpenAIResponses,
				body:    `{"model":"claude-sonnet-4-5","stream":true,"reasoning":{"effort":"medium"},"tools":[{"type":"function","name":"f"}],"input":[{"role":"user","content":[{"type":"input_image","image_url":"https://img"}]}]}`,
			},
			{
				name:    "anthropic",
				ingress: config.DialectAnthropic,
				body:    `{"model":"claude-sonnet-4-5","stream":true,"thinking":{"type":"enabled","budget_tokens":2048},"tools":[{"name":"f","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AA=="}}]}]}`,
			},
			{
				name:    "gemini",
				ingress: config.DialectGemini,
				stream:  boolPtr(true),
				body:    `{"tools":[{"functionDeclarations":[{"name":"f"}]}],"generationConfig":{"thinkingConfig":{"thinkingBudget":1024}},"contents":[{"role":"user","parts":[{"inlineData":{"mimeType":"image/png","data":"AA=="}}]}]}`,
			},
		}
		for _, tc := range cases {
			dec := snap.EvaluateRules(RouteRequest{
				Ingress: tc.ingress,
				Model:   "claude-sonnet-4-5",
				Stream:  tc.stream,
				Body:    []byte(tc.body),
			})
			if !dec.Matched || dec.RuleName != "all-features" {
				t.Errorf("%s: expected all-features match, got %+v", tc.name, dec)
			}
		}
	})
}

func TestRoutingFirstMatchAndScoping(t *testing.T) {
	cfg := routingTestConfig([]config.RoutingRule{
		{
			Name:     "disabled-first",
			Models:   []string{"claude-sonnet-4-5"},
			Target:   "vision-model",
			Disabled: true,
		},
		{
			Name:   "first-winner",
			Models: []string{"claude-*"},
			Target: "subagent-haiku",
			Match:  config.RoutingMatch{Stream: boolPtr(true)},
		},
		{
			Name:   "second-rule",
			Models: []string{"claude-sonnet-4-5"},
			Target: "long-200k",
			Match:  config.RoutingMatch{Stream: boolPtr(true)},
		},
	}, config.ContextWindowCheckOff, nil)
	snap := New(cfg)

	// First enabled matching rule wins.
	dec := snap.EvaluateRules(RouteRequest{
		Ingress: config.DialectAnthropic,
		Model:   "claude-sonnet-4-5",
		Body:    []byte(`{"model":"claude-sonnet-4-5","stream":true}`),
	})
	if !dec.Matched || dec.RuleName != "first-winner" || dec.Target != "subagent-haiku" {
		t.Fatalf("expected first-winner, got %+v", dec)
	}

	// Unrelated model name is never hijacked.
	decOther := snap.EvaluateRules(RouteRequest{
		Ingress: config.DialectAnthropic,
		Model:   "small-8k",
		Body:    []byte(`{"model":"small-8k","stream":true}`),
	})
	if decOther.Matched {
		t.Fatalf("unrelated model must not match: %+v", decOther)
	}
}

func TestRoutingContextWindowPreCallCheck(t *testing.T) {
	// small-8k has limits.context_window = 100 in routingTestConfig.
	// 600 chars -> ~150 estimated tokens -> exceeds 100, fits in long-200k (200000).
	bigBody := []byte(`{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"` + strings.Repeat("a", 600) + `"}]}`)

	t.Run("skip falls through to next rule", func(t *testing.T) {
		cfg := routingTestConfig([]config.RoutingRule{
			{
				Name:   "prefer-small",
				Models: []string{"claude-sonnet-4-5"},
				Target: "small-8k",
			},
			{
				Name:   "fallback-long",
				Models: []string{"claude-sonnet-4-5"},
				Target: "long-200k",
			},
		}, config.ContextWindowCheckSkip, nil)
		snap := New(cfg)
		dec := snap.EvaluateRulesTrace(RouteRequest{
			Ingress:     config.DialectAnthropic,
			Model:       "claude-sonnet-4-5",
			Body:        bigBody,
			AllowRefuse: true,
		})
		if !dec.Matched || dec.RuleName != "fallback-long" || dec.Target != "long-200k" {
			t.Fatalf("expected skip to fallback-long, got %+v", dec)
		}
		if len(dec.SkippedRules) != 1 || dec.SkippedRules[0].RuleName != "prefer-small" || dec.SkippedRules[0].TargetContextWindow != 100 {
			t.Fatalf("expected skipped rule trace, got %+v", dec.SkippedRules)
		}
	})

	t.Run("refuse blocks generation but not count_tokens", func(t *testing.T) {
		cfg := routingTestConfig([]config.RoutingRule{
			{
				Name:               "strict-small",
				Models:             []string{"claude-sonnet-4-5"},
				Target:             "small-8k",
				ContextWindowCheck: config.ContextWindowCheckRefuse,
			},
		}, config.ContextWindowCheckOff, nil)
		snap := New(cfg)

		decGen := snap.EvaluateRules(RouteRequest{
			Ingress:     config.DialectAnthropic,
			Model:       "claude-sonnet-4-5",
			Body:        bigBody,
			AllowRefuse: true,
		})
		if !decGen.Refused || decGen.Matched || decGen.RuleName != "strict-small" {
			t.Fatalf("expected generation refusal, got %+v", decGen)
		}

		// count_tokens (AllowRefuse=false) does not heuristically refuse.
		decCount := snap.EvaluateRules(RouteRequest{
			Ingress:     config.DialectAnthropic,
			Model:       "claude-sonnet-4-5",
			Body:        bigBody,
			AllowRefuse: false,
		})
		if decCount.Refused || !decCount.Matched || decCount.Target != "small-8k" {
			t.Fatalf("count_tokens should route without heuristic refusal, got %+v", decCount)
		}
	})
}

func TestExplainUsesSameResolutionAndCapabilities(t *testing.T) {
	cfg := routingTestConfig([]config.RoutingRule{
		{
			Name:   "prefer-small",
			Models: []string{"claude-sonnet-4-5"},
			Target: "small-8k",
		},
		{
			Name:   "long-ctx",
			Models: []string{"claude-sonnet-4-5"},
			Target: "long-200k",
			Match:  config.RoutingMatch{HasTools: boolPtr(true)},
		},
	}, config.ContextWindowCheckSkip, nil)
	cfg.Aliases = &config.Aliases{
		Scopes: map[string]map[string]string{
			config.AliasScopeGlobal: {"sonnet-alias": "claude-sonnet-4-5"},
		},
	}
	snap := New(cfg)
	sample := Sample{Mono: 10, Wall: 1700000000}

	// Rule match + skip + translated mode + capability overrides
	bigToolsBody := []byte(`{"model":"claude-sonnet-4-5","tools":[{"name":"t","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"` + strings.Repeat("x", 600) + `"}]}`)
	ex := snap.Explain(RouteRequest{
		Ingress: config.DialectAnthropic,
		Model:   "claude-sonnet-4-5",
		Body:    bigToolsBody,
	}, 0, 0, sample)
	if !ex.Resolved || ex.CanonicalModel != "long-200k" || ex.UpstreamModel != "gemini-2.5-pro" ||
		ex.Provider != "gem" || ex.UpstreamDialect != config.DialectGemini || ex.Mode != "translated" {
		t.Fatalf("unexpected explain result: %+v", ex)
	}
	if ex.Routing == nil || !ex.Routing.Matched || ex.Routing.RuleName != "long-ctx" || len(ex.Routing.SkippedRules) != 1 {
		t.Fatalf("unexpected routing trace: %+v", ex.Routing)
	}
	if len(ex.CapabilityOverrides) != 2 {
		t.Fatalf("expected 2 capability overrides, got %+v", ex.CapabilityOverrides)
	}
	if ex.Capabilities == nil {
		t.Fatal("expected capabilities contract")
	}
	cw, ok := ex.Capabilities.Get("limits.context_window")
	if !ok {
		t.Fatal("expected limits.context_window in capabilities")
	}
	if n, _ := cw.Int(); n != 200000 {
		t.Fatalf("context_window = %d, want 200000", n)
	}

	// Alias resolution (no rule scoped to sonnet-alias)
	exAlias := snap.Explain(RouteRequest{
		Ingress: config.DialectAnthropic,
		Model:   "sonnet-alias",
	}, 0, 0, sample)
	if !exAlias.Resolved || !exAlias.Alias.Matched || exAlias.Alias.Scope != config.AliasScopeGlobal ||
		exAlias.CanonicalModel != "claude-sonnet-4-5" || exAlias.Mode != "native" {
		t.Fatalf("unexpected alias explain: %+v", exAlias)
	}

	// Missing model reports failure reason cleanly
	exMissing := snap.Explain(RouteRequest{
		Ingress: config.DialectOpenAIResponses,
		Model:   "no-such-model",
	}, 0, 0, sample)
	if exMissing.Resolved || exMissing.ErrorCode != "model_not_found" || exMissing.ErrorReason == "" {
		t.Fatalf("unexpected missing explain: %+v", exMissing)
	}
}

func TestExplainIncludesFallbackConfiguration(t *testing.T) {
	cfg := routingTestConfig(nil, config.ContextWindowCheckOff, nil)
	cfg.Models = append(cfg.Models,
		config.Model{
			Name:                       "primary-fb",
			Provider:                   "anth",
			Upstream:                   "claude-sonnet-4-5",
			Fallbacks:                  []string{"small-8k", "missing-target"},
			ContextWindowFallbacks:     []string{"long-200k"},
			FallbackStrategy:           config.FallbackStrategyQuota,
			StickySession:              true,
			StickySessionTTL:           600,
			FallbackOnFirstByteTimeout: true,
		},
	)
	snap := New(cfg)
	snap.unreachable["chat"] = struct{}{}
	sample := Sample{Mono: 10, Wall: 1700000000}

	// Route without fallback config omits Fallbacks completely.
	exPlain := snap.Explain(RouteRequest{
		Ingress: config.DialectAnthropic,
		Model:   "small-8k",
	}, 0, 0, sample)
	if !exPlain.Resolved || exPlain.Fallbacks != nil {
		t.Fatalf("expected nil Fallbacks on plain route, got %+v", exPlain.Fallbacks)
	}

	// Route with fallbacks, context_window_fallbacks, quota strategy, sticky, and first-byte fallback.
	ex := snap.Explain(RouteRequest{
		Ingress: config.DialectAnthropic,
		Model:   "primary-fb",
	}, 0, 0, sample)
	if !ex.Resolved || ex.Fallbacks == nil {
		t.Fatalf("expected Fallbacks section, got %+v", ex)
	}
	fb := ex.Fallbacks
	if fb.Strategy != config.FallbackStrategyQuota || !fb.StickySession || fb.StickySessionTTL != 600 || !fb.FallbackOnFirstByteTimeout {
		t.Fatalf("unexpected fallback settings: %+v", fb)
	}
	if len(fb.Targets) != 2 {
		t.Fatalf("expected 2 targets, got %+v", fb.Targets)
	}
	t0 := fb.Targets[0]
	if !t0.Resolved || t0.Route != "small-8k" || t0.Provider != "chat" || t0.UpstreamDialect != config.DialectOpenAIChat || t0.Mode != "translated" || t0.Healthy {
		t.Fatalf("unexpected target[0]: %+v", t0)
	}
	t1 := fb.Targets[1]
	if t1.Resolved || t1.Route != "missing-target" || t1.ErrorCode != "model_not_found" || t1.Healthy {
		t.Fatalf("unexpected target[1]: %+v", t1)
	}
	if len(fb.ContextWindowTargets) != 1 {
		t.Fatalf("expected 1 context_window target, got %+v", fb.ContextWindowTargets)
	}
	cw0 := fb.ContextWindowTargets[0]
	if !cw0.Resolved || cw0.Route != "long-200k" || cw0.Provider != "gem" || cw0.UpstreamDialect != config.DialectGemini || cw0.Mode != "translated" || !cw0.Healthy {
		t.Fatalf("unexpected context_window_targets[0]: %+v", cw0)
	}
}
