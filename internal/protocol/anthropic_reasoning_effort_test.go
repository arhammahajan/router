package protocol

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/arhammahajan/router/internal/capability"
)

func anthCapContract(t *testing.T, fn func(*capability.Contract)) capability.ReasoningCapabilities {
	t.Helper()
	c := capability.Empty("anthropic")
	if fn != nil {
		fn(&c)
	}
	c.Normalize()
	return capability.ReasoningFor(c)
}

func anthCapPut(t *testing.T, c *capability.Contract, path string, v capability.Value) {
	t.Helper()
	src := "test"
	if err := c.Put(path, v, &src, capability.KindOverride); err != nil {
		t.Fatalf("Put(%s): %v", path, err)
	}
}

func anthAdaptiveCaps(t *testing.T, values []string, withNative bool) capability.ReasoningCapabilities {
	t.Helper()
	return anthCapContract(t, func(c *capability.Contract) {
		anthCapPut(t, c, "reasoning.supported", capability.BoolValue(true))
		anthCapPut(t, c, "reasoning.toggle.supported", capability.BoolValue(true))
		anthCapPut(t, c, "reasoning.effort.supported", capability.BoolValue(true))
		if values != nil {
			v, ok := capability.StringListValue(values)
			if !ok {
				t.Fatalf("invalid values: %v", values)
			}
			anthCapPut(t, c, "reasoning.effort.values", v)
		}
		if withNative {
			np, ok := capability.NewNativeParam("anthropic", "output_config.effort", nil)
			if !ok {
				t.Fatalf("NewNativeParam failed")
			}
			anthCapPut(t, c, "reasoning.effort.native_parameter", capability.NativeValue(np))
		}
	})
}

func decodeJSONMap(t *testing.T, data []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("json.Unmarshal: %v (%s)", err, data)
	}
	return m
}

func TestAnthropicPlanDisableIntent(t *testing.T) {
	chatOff, _ := NewChatEffort("none")
	respOff, _ := NewResponsesEffort("none")
	gemOff, _ := NewGeminiBudget(0)
	intents := []struct {
		name   string
		intent ReasoningIntent
		origin string
	}{
		{"chat", chatOff, "reasoning_effort"},
		{"responses", respOff, "reasoning.effort"},
		{"gemini", gemOff, "generationConfig.thinkingConfig.thinkingBudget"},
	}

	// Unknown capability: emits thinking: {type: "disabled"} with no loss in both strict and lossy.
	unknown := anthCapContract(t, nil)
	for _, lossy := range []bool{false, true} {
		for _, tc := range intents {
			planned, losses := PlanEffort(tc.intent, unknown, OrdinaryAnthropicRoute(nil, lossy))
			if len(losses) != 0 || planned.Kind() != EffortOff {
				t.Fatalf("%s lossy=%v unknown disable: planned=%+v losses=%+v", tc.name, lossy, planned, losses)
			}
			// Short explicit max_tokens is unaffected by disable.
			small := 16
			planned, losses = PlanEffort(tc.intent, unknown, OrdinaryAnthropicRoute(&small, lossy))
			if len(losses) != 0 || planned.Kind() != EffortOff {
				t.Fatalf("%s lossy=%v small max_tokens disable: planned=%+v losses=%+v", tc.name, lossy, planned, losses)
			}
		}
	}

	// reasoning.supported = false: strips cleanly with no loss.
	unsupported := anthCapContract(t, func(c *capability.Contract) {
		anthCapPut(t, c, "reasoning.supported", capability.BoolValue(false))
	})
	for _, tc := range intents {
		planned, losses := PlanEffort(tc.intent, unsupported, OrdinaryAnthropicRoute(nil, false))
		if len(losses) != 0 || planned.IsPresent() {
			t.Fatalf("%s unsupported disable must strip cleanly: planned=%+v losses=%+v", tc.name, planned, losses)
		}
	}

	// Always-on thinking (toggle.supported = false): diagnosed dropped loss.
	alwaysOn := anthCapContract(t, func(c *capability.Contract) {
		anthCapPut(t, c, "reasoning.supported", capability.BoolValue(true))
		anthCapPut(t, c, "reasoning.toggle.supported", capability.BoolValue(false))
	})
	for _, tc := range intents {
		planned, losses := PlanEffort(tc.intent, alwaysOn, OrdinaryAnthropicRoute(nil, false))
		if planned.IsPresent() || len(losses) != 1 || losses[0].Field != tc.origin || losses[0].Action != "dropped" {
			t.Fatalf("%s always-on disable must drop: planned=%+v losses=%+v", tc.name, planned, losses)
		}
		if _, rerr := EnforcePolicy(losses, false); rerr == nil || rerr.Code != CodeTranslationLoss {
			t.Fatalf("%s always-on strict must 400 translation_loss: %v", tc.name, rerr)
		}
		if kept, rerr := EnforcePolicy(losses, true); rerr != nil || len(kept) != 1 {
			t.Fatalf("%s always-on lossy must keep loss: %+v %v", tc.name, kept, rerr)
		}
	}
}

func TestAnthropicPlanStrictAllowsEnabledThinking(t *testing.T) {
	unknown := anthCapContract(t, nil)
	adaptive := anthAdaptiveCaps(t, []string{"low", "medium", "high", "max"}, true)

	chatMed, _ := NewChatEffort("medium")
	respHigh, _ := NewResponsesEffort("high")
	gemBudget, _ := NewGeminiBudget(2048)
	gemLevel, _ := NewGeminiLevel("low")

	for _, tc := range []struct {
		name       string
		intent     ReasoningIntent
		caps       capability.ReasoningCapabilities
		wantKind   EffortKind
		wantEffort string
		wantBudget int64
	}{
		{"chat-budget", chatMed, unknown, EffortBudget, "", 2048},
		{"chat-adaptive", chatMed, adaptive, EffortNamed, "medium", 0},
		{"resp-adaptive", respHigh, adaptive, EffortNamed, "high", 0},
		{"gem-budget", gemBudget, unknown, EffortBudget, "", 2048},
		{"gem-level", gemLevel, adaptive, EffortNamed, "low", 0},
	} {
		planned, losses := PlanEffort(tc.intent, tc.caps, OrdinaryAnthropicRoute(nil, false))
		if len(losses) != 0 || planned.Kind() != tc.wantKind {
			t.Fatalf("strict %s must plan thinking with no loss: planned=%+v losses=%+v", tc.name, planned, losses)
		}
		if tc.wantKind == EffortBudget {
			if got, ok := planned.Budget(); !ok || got != tc.wantBudget {
				t.Fatalf("strict %s budget=%d (%v), want %d", tc.name, got, ok, tc.wantBudget)
			}
		} else {
			if got, ok := planned.Effort(); !ok || got != tc.wantEffort {
				t.Fatalf("strict %s effort=%q (%v), want %q", tc.name, got, ok, tc.wantEffort)
			}
		}
		if _, rerr := EnforcePolicy(losses, false); rerr != nil {
			t.Fatalf("strict %s EnforcePolicy: %v", tc.name, rerr)
		}
	}
}

func TestAnthropicPlanNamedBudgetTableAndUnknownCaps(t *testing.T) {
	want := []struct {
		level      string
		budget     int64
		defaultMax int
	}{
		{"minimal", 1024, DefaultAnthropicMaxTokens},
		{"low", 1024, DefaultAnthropicMaxTokens},
		{"medium", 2048, DefaultAnthropicMaxTokens},
		{"high", 4096, 4096 + DefaultAnthropicMaxTokens},
		{"xhigh", 8192, 8192 + DefaultAnthropicMaxTokens},
		{"max", 16384, 16384 + DefaultAnthropicMaxTokens},
	}

	unknown := anthCapContract(t, nil)
	budgetOnly := anthCapContract(t, func(c *capability.Contract) {
		anthCapPut(t, c, "reasoning.supported", capability.BoolValue(true))
		anthCapPut(t, c, "reasoning.budget.supported", capability.BoolValue(true))
		anthCapPut(t, c, "reasoning.effort.supported", capability.BoolValue(false))
	})
	g := &Generation{
		Model:    "m",
		Messages: []Message{{Role: RoleUser, Texts: []TextContent{{Text: "hi"}}}},
	}

	for capName, caps := range map[string]capability.ReasoningCapabilities{"unknown": unknown, "budget-only": budgetOnly} {
		for _, tc := range want {
			intent, ok := NewChatEffort(tc.level)
			if !ok {
				t.Fatalf("NewChatEffort(%s) failed", tc.level)
			}
			planned, losses := PlanEffort(intent, caps, OrdinaryAnthropicRoute(nil, true))
			if len(losses) != 0 {
				t.Fatalf("%s/%s unexpected losses: %+v", capName, tc.level, losses)
			}
			got, ok := planned.Budget()
			if !ok || got != tc.budget {
				t.Fatalf("%s/%s budget=%d (%v), want %d", capName, tc.level, got, ok, tc.budget)
			}
			raw, rerr := EncodeAnthropicRequestWithPlan(g, planned, "up")
			if rerr != nil {
				t.Fatalf("%s/%s encode: %v", capName, tc.level, rerr)
			}
			wire := decodeJSONMap(t, raw)
			if int(wire["max_tokens"].(float64)) != tc.defaultMax {
				t.Fatalf("%s/%s max_tokens=%v want %d", capName, tc.level, wire["max_tokens"], tc.defaultMax)
			}
			thinking := wire["thinking"].(map[string]any)
			if thinking["type"] != "enabled" || int64(thinking["budget_tokens"].(float64)) != tc.budget {
				t.Fatalf("%s/%s thinking=%v", capName, tc.level, thinking)
			}
			if _, has := wire["output_config"]; has {
				t.Fatalf("%s/%s must not emit output_config: %s", capName, tc.level, raw)
			}
		}
	}

	// Unknown effort literal drops with value-free reason.
	bogus, _ := NewChatEffort("ultra")
	planned, losses := PlanEffort(bogus, unknown, OrdinaryAnthropicRoute(nil, true))
	if planned.IsPresent() || len(losses) != 1 || losses[0].Action != "dropped" || strings.Contains(losses[0].Reason, "ultra") {
		t.Fatalf("unknown effort must drop value-free: %+v %+v", planned, losses)
	}

	// Budget explicitly unsupported on non-adaptive route drops named effort.
	noBudget := anthCapContract(t, func(c *capability.Contract) {
		anthCapPut(t, c, "reasoning.supported", capability.BoolValue(true))
		anthCapPut(t, c, "reasoning.budget.supported", capability.BoolValue(false))
	})
	med, _ := NewChatEffort("medium")
	planned, losses = PlanEffort(med, noBudget, OrdinaryAnthropicRoute(nil, true))
	if planned.IsPresent() || len(losses) != 1 || losses[0].Action != "dropped" {
		t.Fatalf("budget.supported=false must drop: %+v %+v", planned, losses)
	}
}

func TestAnthropicPlanAdaptiveEffortAndApproximation(t *testing.T) {
	caps := anthAdaptiveCaps(t, []string{"low", "medium", "high", "max"}, true)
	g := &Generation{
		Model:    "m",
		Messages: []Message{{Role: RoleUser, Texts: []TextContent{{Text: "hi"}}}},
	}

	// Listed levels emit exact thinking: adaptive + output_config.effort with no loss (lossy route).
	for _, lvl := range []string{"low", "medium", "high", "max"} {
		intent, _ := NewResponsesEffort(lvl)
		planned, losses := PlanEffort(intent, caps, OrdinaryAnthropicRoute(nil, true))
		if len(losses) != 0 {
			t.Fatalf("%s must be exact: %+v", lvl, losses)
		}
		got, ok := planned.Effort()
		if !ok || got != lvl {
			t.Fatalf("%s planned=%+v", lvl, planned)
		}
		raw, rerr := EncodeAnthropicRequestWithPlan(g, planned, "up")
		if rerr != nil {
			t.Fatalf("encode %s: %v", lvl, rerr)
		}
		wire := decodeJSONMap(t, raw)
		thinking := wire["thinking"].(map[string]any)
		oc := wire["output_config"].(map[string]any)
		if thinking["type"] != "adaptive" || oc["effort"] != lvl {
			t.Fatalf("%s wire=%s", lvl, raw)
		}
		// Adaptive does not raise bridge-default max_tokens.
		if int(wire["max_tokens"].(float64)) != DefaultAnthropicMaxTokens {
			t.Fatalf("%s adaptive max_tokens=%v", lvl, wire["max_tokens"])
		}
	}

	// Unlisted recognized levels approximate to nearest listed level (conservative lower tie-break).
	for _, tc := range []struct {
		in   string
		want string
	}{
		{"minimal", "low"},
		{"xhigh", "high"}, // equidistant to high & max -> lower tie-break
	} {
		intent, _ := NewChatEffort(tc.in)
		planned, losses := PlanEffort(intent, caps, OrdinaryAnthropicRoute(nil, true))
		if len(losses) != 1 || losses[0].Action != "approximated" || losses[0].Field != "reasoning_effort" {
			t.Fatalf("%s expected approximated loss: %+v %+v", tc.in, planned, losses)
		}
		if strings.Contains(losses[0].Reason, tc.in) || strings.Contains(losses[0].Reason, tc.want) {
			t.Fatalf("loss reason must be value-free: %+v", losses[0])
		}
		if got, ok := planned.Effort(); !ok || got != tc.want {
			t.Fatalf("%s approximated=%q want %q", tc.in, got, tc.want)
		}
		if _, rerr := EnforcePolicy(losses, false); rerr == nil || rerr.Code != CodeTranslationLoss {
			t.Fatalf("%s strict must refuse approximation: %v", tc.in, rerr)
		}
	}

	// Unrecognized literal on adaptive route drops.
	turbo, _ := NewChatEffort("turbo")
	planned, losses := PlanEffort(turbo, caps, OrdinaryAnthropicRoute(nil, true))
	if planned.IsPresent() || len(losses) != 1 || losses[0].Action != "dropped" {
		t.Fatalf("unrecognized on adaptive must drop: %+v %+v", planned, losses)
	}

	// Known-empty effort enum drops every named level.
	emptyCaps := anthAdaptiveCaps(t, []string{}, true)
	low, _ := NewChatEffort("low")
	planned, losses = PlanEffort(low, emptyCaps, OrdinaryAnthropicRoute(nil, true))
	if planned.IsPresent() || len(losses) != 1 || losses[0].Action != "dropped" {
		t.Fatalf("known-empty adaptive enum must drop: %+v %+v", planned, losses)
	}

	// Adaptive declared without EffortValues list: low..max exact, minimal approximates to low.
	noEnumCaps := anthAdaptiveCaps(t, nil, true)
	for _, lvl := range []string{"low", "medium", "high", "xhigh", "max"} {
		in, _ := NewChatEffort(lvl)
		p, l := PlanEffort(in, noEnumCaps, OrdinaryAnthropicRoute(nil, true))
		if len(l) != 0 || p.Kind() != EffortNamed {
			t.Fatalf("no-enum %s must be exact: %+v %+v", lvl, p, l)
		}
	}
	minIn, _ := NewChatEffort("minimal")
	pMin, lMin := PlanEffort(minIn, noEnumCaps, OrdinaryAnthropicRoute(nil, true))
	if got, _ := pMin.Effort(); got != "low" || len(lMin) != 1 || lMin[0].Action != "approximated" {
		t.Fatalf("no-enum minimal must approximate to low: %+v %+v", pMin, lMin)
	}

	// Adaptive declared via EffortNative alone (EffortSupported unknown/nil) also activates adaptive.
	nativeOnly := anthCapContract(t, func(c *capability.Contract) {
		np, _ := capability.NewNativeParam("anthropic", "output_config.effort", nil)
		anthCapPut(t, c, "reasoning.effort.native_parameter", capability.NativeValue(np))
	})
	medIn, _ := NewChatEffort("medium")
	pNat, lNat := PlanEffort(medIn, nativeOnly, OrdinaryAnthropicRoute(nil, true))
	if got, _ := pNat.Effort(); got != "medium" || len(lNat) != 0 {
		t.Fatalf("native-only adaptive must emit Named medium: %+v %+v", pNat, lNat)
	}
}

func TestAnthropicPlanExplicitGeminiBudgetAndBounds(t *testing.T) {
	unknown := anthCapContract(t, nil)

	// Valid positive budget >= 1024 maps directly on lossy route.
	b2048, _ := NewGeminiBudget(2048)
	planned, losses := PlanEffort(b2048, unknown, OrdinaryAnthropicRoute(nil, true))
	if len(losses) != 0 {
		t.Fatalf("valid budget must be exact: %+v", losses)
	}
	if got, ok := planned.Budget(); !ok || got != 2048 {
		t.Fatalf("got budget %d (%v)", got, ok)
	}

	// Below Anthropic 1024 minimum drops.
	b512, _ := NewGeminiBudget(512)
	planned, losses = PlanEffort(b512, unknown, OrdinaryAnthropicRoute(nil, true))
	if planned.IsPresent() || len(losses) != 1 || losses[0].Action != "dropped" ||
		losses[0].Field != "generationConfig.thinkingConfig.thinkingBudget" {
		t.Fatalf("budget < 1024 must drop: %+v %+v", planned, losses)
	}

	// Model budget min/max enforced on explicit Gemini budgets.
	bounded := anthCapContract(t, func(c *capability.Contract) {
		anthCapPut(t, c, "reasoning.supported", capability.BoolValue(true))
		anthCapPut(t, c, "reasoning.budget.supported", capability.BoolValue(true))
		anthCapPut(t, c, "reasoning.budget.min_tokens", capability.IntValue(2048))
		anthCapPut(t, c, "reasoning.budget.max_tokens", capability.IntValue(8192))
	})
	b1500, _ := NewGeminiBudget(1500)
	if p, l := PlanEffort(b1500, bounded, OrdinaryAnthropicRoute(nil, true)); p.IsPresent() || len(l) != 1 || l[0].Action != "dropped" {
		t.Fatalf("below BudgetMin must drop: %+v %+v", p, l)
	}
	b9000, _ := NewGeminiBudget(9000)
	if p, l := PlanEffort(b9000, bounded, OrdinaryAnthropicRoute(nil, true)); p.IsPresent() || len(l) != 1 || l[0].Action != "dropped" {
		t.Fatalf("above BudgetMax must drop: %+v %+v", p, l)
	}
	b4096, _ := NewGeminiBudget(4096)
	if p, l := PlanEffort(b4096, bounded, OrdinaryAnthropicRoute(nil, true)); len(l) != 0 {
		t.Fatalf("within bounds must succeed: %+v %+v", p, l)
	}

	// Derived budget clamps to model budget bounds with approximated loss.
	maxEffort, _ := NewChatEffort("max") // 16384 > 8192
	pMax, lMax := PlanEffort(maxEffort, bounded, OrdinaryAnthropicRoute(nil, true))
	if got, _ := pMax.Budget(); got != 8192 || len(lMax) != 1 || lMax[0].Action != "approximated" {
		t.Fatalf("derived above BudgetMax must clamp: %+v %+v", pMax, lMax)
	}
	lowEffort, _ := NewChatEffort("low") // 1024 < 2048
	pLow, lLow := PlanEffort(lowEffort, bounded, OrdinaryAnthropicRoute(nil, true))
	if got, _ := pLow.Budget(); got != 2048 || len(lLow) != 1 || lLow[0].Action != "approximated" {
		t.Fatalf("derived below BudgetMin must clamp: %+v %+v", pLow, lLow)
	}
}

func TestAnthropicPlanMaxTokensInterplay(t *testing.T) {
	unknown := anthCapContract(t, nil)
	high, _ := NewChatEffort("high") // budget 4096

	// Explicit max_tokens > budget: exact, no loss (lossy route).
	mt5000 := 5000
	p, l := PlanEffort(high, unknown, OrdinaryAnthropicRoute(&mt5000, true))
	if len(l) != 0 {
		t.Fatalf("max_tokens > budget must be exact: %+v", l)
	}
	if b, _ := p.Budget(); b != 4096 {
		t.Fatalf("budget=%d want 4096", b)
	}

	// Explicit max_tokens == budget (> 1024): clamped to max_tokens - 1 with approximated loss.
	mt4096 := 4096
	p, l = PlanEffort(high, unknown, OrdinaryAnthropicRoute(&mt4096, true))
	if len(l) != 1 || l[0].Action != "approximated" || l[0].Field != "reasoning_effort" {
		t.Fatalf("max_tokens == budget must clamp with approximated loss: %+v %+v", p, l)
	}
	if b, _ := p.Budget(); b != 4095 {
		t.Fatalf("clamped budget=%d want 4095", b)
	}

	// Explicit max_tokens in (1024, budget): clamped to max_tokens - 1.
	mt2000 := 2000
	p, l = PlanEffort(high, unknown, OrdinaryAnthropicRoute(&mt2000, true))
	if len(l) != 1 || l[0].Action != "approximated" {
		t.Fatalf("max_tokens 2000 must clamp: %+v %+v", p, l)
	}
	if b, _ := p.Budget(); b != 1999 {
		t.Fatalf("clamped budget=%d want 1999", b)
	}
	g := &Generation{
		Model:     "m",
		MaxTokens: &mt2000,
		Messages:  []Message{{Role: RoleUser, Texts: []TextContent{{Text: "hi"}}}},
	}
	raw, rerr := EncodeAnthropicRequestWithPlan(g, p, "up")
	if rerr != nil {
		t.Fatalf("encode clamped: %v", rerr)
	}
	wire := decodeJSONMap(t, raw)
	if int(wire["max_tokens"].(float64)) != 2000 {
		t.Fatalf("explicit max_tokens must not be inflated: %s", raw)
	}
	if int64(wire["thinking"].(map[string]any)["budget_tokens"].(float64)) != 1999 {
		t.Fatalf("clamped budget_tokens wrong: %s", raw)
	}

	// Explicit max_tokens <= 1024: dropped with loss.
	for _, small := range []int{16, 512, 1024} {
		mt := small
		p, l = PlanEffort(high, unknown, OrdinaryAnthropicRoute(&mt, true))
		if p.IsPresent() || len(l) != 1 || l[0].Action != "dropped" {
			t.Fatalf("max_tokens=%d must drop thinking: %+v %+v", small, p, l)
		}
		if _, rerr := EnforcePolicy(l, false); rerr == nil || rerr.Code != CodeTranslationLoss {
			t.Fatalf("strict must reject max_tokens=%d: %v", small, rerr)
		}
	}

	// Adaptive route is NOT limited by budget_tokens < max_tokens.
	adaptive := anthAdaptiveCaps(t, []string{"low", "medium", "high"}, true)
	mt512 := 512
	p, l = PlanEffort(high, adaptive, OrdinaryAnthropicRoute(&mt512, true))
	if len(l) != 0 || p.Kind() != EffortNamed {
		t.Fatalf("adaptive must not be blocked by small max_tokens: %+v %+v", p, l)
	}
}

func TestAnthropicDecodeChatTemperatureAboveOne(t *testing.T) {
	// temperature == 1 is exact.
	g, losses, rerr := DecodeChatRequest([]byte(`{"model":"m","messages":[{"role":"user","content":"hi"}],"temperature":1}`), DefaultLimits())
	if rerr != nil || len(losses) != 0 || g.Temperature == nil || *g.Temperature != 1 {
		t.Fatalf("temperature=1 must be exact: g=%+v losses=%+v err=%v", g, losses, rerr)
	}
	// temperature in (1, 2]: diagnosed loss and dropped (never clamped).
	g, losses, rerr = DecodeChatRequest([]byte(`{"model":"m","messages":[{"role":"user","content":"hi"}],"temperature":1.5}`), DefaultLimits())
	if rerr != nil {
		t.Fatalf("temperature=1.5 must decode: %v", rerr)
	}
	if len(losses) != 1 || losses[0].Field != "temperature" || losses[0].Action != "dropped" {
		t.Fatalf("temperature=1.5 must diagnose dropped loss: %+v", losses)
	}
	if g.Temperature != nil {
		t.Fatalf("temperature=1.5 must be dropped, got %v", *g.Temperature)
	}
	if _, rerr := EnforcePolicy(losses, false); rerr == nil || rerr.Code != CodeTranslationLoss {
		t.Fatalf("strict must refuse temperature=1.5: %v", rerr)
	}
	out, rerr := EncodeAnthropicRequest(g, "up")
	if rerr != nil || strings.Contains(string(out), "temperature") {
		t.Fatalf("dropped temperature must not reach wire: %s %v", out, rerr)
	}
	// Out-of-range > 2 remains 400 invalid_request.
	if _, _, rerr := DecodeChatRequest([]byte(`{"model":"m","messages":[{"role":"user","content":"hi"}],"temperature":2.5}`), DefaultLimits()); rerr == nil || rerr.Status != 400 || rerr.Code != CodeInvalidRequest {
		t.Fatalf("temperature=2.5 must 400 invalid_request: %v", rerr)
	}
}

func TestAnthropicDecodeChatConflictAndDefaultedIntent(t *testing.T) {
	// Chat reasoning_effort wins over extra_body.thinking.
	raw := `{"model":"m","messages":[{"role":"user","content":"hi"}],"reasoning_effort":"medium","extra_body":{"thinking":{"type":"enabled","budget_tokens":1024}}}`
	if g, losses, rerr := DecodeChatRequest([]byte(raw), DefaultLimits()); rerr != nil || g.Reasoning.Origin() != "reasoning_effort" || len(losses) != 1 {
		t.Fatalf("effort must win over extra_body.thinking: %v %v", losses, rerr)
	}

	// Simulating route-defaulted effort set on typed Generation before PlanEffort.
	g, losses, rerr := DecodeChatRequest([]byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`), DefaultLimits())
	if rerr != nil || len(losses) != 0 || g.Reasoning.IsPresent() {
		t.Fatalf("baseline decode: %+v %+v %v", g, losses, rerr)
	}
	def, ok := NewChatEffort("none")
	if !ok {
		t.Fatal("NewChatEffort(none) failed")
	}
	g.Reasoning = def
	planned, planLosses := PlanEffort(g.Reasoning, anthCapContract(t, nil), OrdinaryAnthropicRoute(g.MaxTokens, false))
	if len(planLosses) != 0 || planned.Kind() != EffortOff {
		t.Fatalf("defaulted none must plan Off: %+v %+v", planned, planLosses)
	}
	out, rerr := EncodeAnthropicRequestWithPlan(g, planned, "up")
	if rerr != nil {
		t.Fatalf("encode defaulted: %v", rerr)
	}
	if !strings.Contains(string(out), `"thinking":{"type":"disabled"}`) {
		t.Fatalf("expected disabled thinking on wire: %s", out)
	}
}
