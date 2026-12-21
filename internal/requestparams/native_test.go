package requestparams

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/arhammahajan/router/internal/capability"
	"github.com/arhammahajan/router/internal/protocol"
)

func TestApplyNativeByteIdenticalWhenNothingApplies(t *testing.T) {
	// Deliberate whitespace, unsorted keys, vendor field, large integer > 2^53.
	rawChat := []byte(`{  "z_custom": 9007199254740993, "model": "m", "temperature": 0.7, "top_p": 0.9, "max_completion_tokens": 500, "reasoning_effort": "high", "messages": [{"role":"user","content":"hi"}] }`)

	// 1. Zero config -> byte-identical.
	out, losses, rep, rerr := ApplyNative(DialectOpenAIChat, rawChat, Config{}, capability.Empty(DialectOpenAIChat), protocol.OrdinaryRoute(), false)
	if rerr != nil || len(losses) != 0 || rep.AnyApplied() {
		t.Fatalf("unexpected result: losses=%v rep=%+v err=%v", losses, rep, rerr)
	}
	if !bytes.Equal(out, rawChat) {
		t.Fatalf("zero config mutated native body:\ngot:  %s\nwant: %s", out, rawChat)
	}

	// 2. Defaults configured, but client already sent every field (including max_completion_tokens) -> byte-identical!
	defCfg := Config{Defaults: Params{
		ReasoningEffort: strPtr("low"),
		MaxTokens:       intPtr(2048),
		Temperature:     floatPtr(0.2),
		TopP:            floatPtr(0.5),
	}}
	out, losses, rep, rerr = ApplyNative(DialectOpenAIChat, rawChat, defCfg, capability.Empty(DialectOpenAIChat), protocol.OrdinaryRoute(), false)
	if rerr != nil || len(losses) != 0 || rep.AnyApplied() {
		t.Fatalf("unexpected result when client supplied all fields: losses=%v rep=%+v err=%v", losses, rep, rerr)
	}
	if !bytes.Equal(out, rawChat) {
		t.Fatalf("defaults mutated native body despite all fields present:\ngot:  %s\nwant: %s", out, rawChat)
	}
}

func TestApplyNativeChatPreservesLargeIntAndMutatesMinimally(t *testing.T) {
	raw := []byte(`{"model":"m","seed":9007199254740993,"max_completion_tokens":999,"messages":[{"role":"user","content":"hi"}]}`)
	cfg := Config{
		Defaults: Params{ReasoningEffort: strPtr("low")},
		Force:    Params{MaxTokens: intPtr(256), Temperature: floatPtr(0.25)},
	}
	out, losses, rep, rerr := ApplyNative(DialectOpenAIChat, raw, cfg, capability.Empty(DialectOpenAIChat), protocol.OrdinaryRoute(), false)
	if rerr != nil || len(losses) != 0 {
		t.Fatalf("unexpected error/losses: err=%v losses=%v", rerr, losses)
	}
	if !bytes.Contains(out, []byte("9007199254740993")) {
		t.Fatalf("large integer corrupted in native mutation: %s", out)
	}
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	if m["reasoning_effort"] != "low" {
		t.Fatalf("reasoning_effort = %v, want low", m["reasoning_effort"])
	}
	if m["max_tokens"] != float64(256) {
		t.Fatalf("max_tokens = %v, want 256", m["max_tokens"])
	}
	if _, has := m["max_completion_tokens"]; has {
		t.Fatalf("forced max_tokens must strip max_completion_tokens")
	}
	if m["temperature"] != 0.25 {
		t.Fatalf("temperature = %v, want 0.25", m["temperature"])
	}
	if rep.EffectiveEffort != "low" || rep.Summary() != "default:reasoning_effort,force:max_tokens,force:temperature" {
		t.Fatalf("unexpected report: %+v", rep)
	}
}

func TestApplyNativeResponsesPreservesReasoningSiblings(t *testing.T) {
	raw := []byte(`{"model":"o3","input":"hi","reasoning":{"summary":"auto","big":9007199254740993}}`)
	cfg := Config{
		Defaults: Params{ReasoningEffort: strPtr("medium"), MaxTokens: intPtr(1024)},
	}
	out, losses, rep, rerr := ApplyNative(DialectOpenAIResponses, raw, cfg, capability.Empty(DialectOpenAIResponses), protocol.OrdinaryResponsesRoute(), false)
	if rerr != nil || len(losses) != 0 {
		t.Fatalf("err=%v losses=%v", rerr, losses)
	}
	if !bytes.Contains(out, []byte("9007199254740993")) {
		t.Fatalf("large integer corrupted: %s", out)
	}
	var m map[string]any
	_ = json.Unmarshal(out, &m)
	if m["max_output_tokens"] != float64(1024) {
		t.Fatalf("max_output_tokens = %v, want 1024", m["max_output_tokens"])
	}
	rm, _ := m["reasoning"].(map[string]any)
	if rm["effort"] != "medium" || rm["summary"] != "auto" {
		t.Fatalf("reasoning = %+v", rm)
	}
	if rep.EffectiveEffort != "medium" {
		t.Fatalf("EffectiveEffort = %q", rep.EffectiveEffort)
	}
}

func TestApplyNativeAnthropicEffortCapabilityAndLossPolicy(t *testing.T) {
	raw := []byte(`{"model":"claude","max_tokens":1024,"messages":[{"role":"user","content":"hi"}],"output_config":{"format":{"type":"json_schema","schema":{}}}}`)

	// 1. Unknown capability contract: named effort is unmappable -> strict 400, lossy drops with loss record.
	cfg := Config{Defaults: Params{ReasoningEffort: strPtr("low")}}
	_, _, _, rerr := ApplyNative(DialectAnthropic, raw, cfg, capability.Empty(DialectAnthropic), protocol.OrdinaryAnthropicRoute(nil, false), false)
	if rerr == nil || rerr.Status != 400 || rerr.Code != protocol.CodeTranslationLoss {
		t.Fatalf("strict unmappable Anthropic effort = %+v, want 400 translation_loss", rerr)
	}
	out, losses, rep, rerr := ApplyNative(DialectAnthropic, raw, cfg, capability.Empty(DialectAnthropic), protocol.OrdinaryAnthropicRoute(nil, false), true)
	if rerr != nil || len(losses) != 1 || losses[0].Field != "reasoning_effort" {
		t.Fatalf("lossy unmappable Anthropic effort: losses=%+v err=%v", losses, rerr)
	}
	if !bytes.Equal(out, raw) || rep.AnyApplied() {
		t.Fatalf("lossy dropped default must keep body byte-identical and report nothing applied")
	}

	// 2. Capability contract declaring output_config.effort -> maps to thinking adaptive + output_config.effort, preserving format.
	np, _ := capability.NewNativeParam(DialectAnthropic, "output_config.effort", nil)
	effortList, _ := capability.StringListValue([]string{"low", "medium", "high"})
	capsAdaptive := contractWith(t, DialectAnthropic, map[string]capability.Value{
		"reasoning.supported":               capability.BoolValue(true),
		"reasoning.effort.supported":        capability.BoolValue(true),
		"reasoning.effort.values":           effortList,
		"reasoning.effort.native_parameter": capability.NativeValue(np),
	})
	out, losses, rep, rerr = ApplyNative(DialectAnthropic, raw, cfg, capsAdaptive, protocol.OrdinaryAnthropicRoute(nil, false), false)
	if rerr != nil || len(losses) != 0 {
		t.Fatalf("adaptive Anthropic effort failed: losses=%v err=%v", losses, rerr)
	}
	var m map[string]any
	_ = json.Unmarshal(out, &m)
	think, _ := m["thinking"].(map[string]any)
	oc, _ := m["output_config"].(map[string]any)
	if think["type"] != "adaptive" || oc["effort"] != "low" || oc["format"] == nil {
		t.Fatalf("unexpected Anthropic adaptive body: %s", out)
	}
	if rep.EffectiveEffort != "low" {
		t.Fatalf("EffectiveEffort = %q", rep.EffectiveEffort)
	}

	// 3. Capability contract declaring thinking.budget_tokens with values map -> maps to enabled budget.
	budgetNP, _ := capability.NewNativeParam(DialectAnthropic, "thinking.budget_tokens", map[string]capability.NativeScalar{
		"low":  capability.IntScalar(2048),
		"high": capability.IntScalar(16384),
	})
	capsBudget := contractWith(t, DialectAnthropic, map[string]capability.Value{
		"reasoning.supported":               capability.BoolValue(true),
		"reasoning.effort.supported":        capability.BoolValue(true),
		"reasoning.effort.values":           effortList,
		"reasoning.effort.native_parameter": capability.NativeValue(budgetNP),
	})
	out, losses, _, rerr = ApplyNative(DialectAnthropic, raw, Config{Force: Params{ReasoningEffort: strPtr("high")}}, capsBudget, protocol.OrdinaryAnthropicRoute(nil, false), false)
	if rerr != nil || len(losses) != 0 {
		t.Fatalf("budget Anthropic effort failed: losses=%v err=%v", losses, rerr)
	}
	m = nil
	_ = json.Unmarshal(out, &m)
	think, _ = m["thinking"].(map[string]any)
	if think["type"] != "enabled" || think["budget_tokens"] != float64(16384) {
		t.Fatalf("unexpected Anthropic budget body: %s", out)
	}

	// 4. Disable thinking ("none") -> thinking = {"type":"disabled"} and strips output_config.effort on force.
	rawWithEffort := []byte(`{"model":"claude","max_tokens":1024,"messages":[{"role":"user","content":"hi"}],"thinking":{"type":"adaptive"},"output_config":{"effort":"high"}}`)
	out, losses, _, rerr = ApplyNative(DialectAnthropic, rawWithEffort, Config{Force: Params{ReasoningEffort: strPtr("none")}}, capsAdaptive, protocol.OrdinaryAnthropicRoute(nil, false), false)
	if rerr != nil || len(losses) != 0 {
		t.Fatalf("disable Anthropic thinking failed: losses=%v err=%v", losses, rerr)
	}
	m = nil
	_ = json.Unmarshal(out, &m)
	think, _ = m["thinking"].(map[string]any)
	if think["type"] != "disabled" {
		t.Fatalf("expected thinking disabled: %s", out)
	}
	if _, hasOC := m["output_config"]; hasOC {
		t.Fatalf("expected empty output_config removed after stripping effort: %s", out)
	}
}

func TestApplyNativeGeminiSnakeCaseAndThinkingConfig(t *testing.T) {
	// Preserves snake_case generation_config container and large int seed.
	raw := []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generation_config":{"seed":9007199254740993}}`)
	cfg := Config{
		Defaults: Params{
			ReasoningEffort: strPtr("low"),
			MaxTokens:       intPtr(512),
			Temperature:     floatPtr(0.3),
			TopP:            floatPtr(0.8),
		},
	}
	out, losses, rep, rerr := ApplyNative(DialectGemini, raw, cfg, capability.Empty(DialectGemini), protocol.OrdinaryGeminiRoute(), false)
	if rerr != nil || len(losses) != 0 {
		t.Fatalf("err=%v losses=%v", rerr, losses)
	}
	if !bytes.Contains(out, []byte("9007199254740993")) {
		t.Fatalf("large int corrupted: %s", out)
	}
	var m map[string]any
	_ = json.Unmarshal(out, &m)
	if _, hasCamel := m["generationConfig"]; hasCamel {
		t.Fatalf("must preserve existing generation_config container spelling: %s", out)
	}
	gc, _ := m["generation_config"].(map[string]any)
	if gc["maxOutputTokens"] != float64(512) || gc["temperature"] != 0.3 || gc["topP"] != 0.8 {
		t.Fatalf("unexpected generation_config: %+v", gc)
	}
	tc, _ := gc["thinkingConfig"].(map[string]any)
	if tc["thinkingLevel"] != "LOW" {
		t.Fatalf("thinkingConfig = %+v, want LOW", tc)
	}
	if rep.EffectiveEffort != "low" {
		t.Fatalf("EffectiveEffort = %q", rep.EffectiveEffort)
	}

	// Force "none" replaces thinkingLevel with thinkingBudget: 0.
	out2, losses2, _, rerr2 := ApplyNative(DialectGemini, out, Config{Force: Params{ReasoningEffort: strPtr("none")}}, capability.Empty(DialectGemini), protocol.OrdinaryGeminiRoute(), false)
	if rerr2 != nil || len(losses2) != 0 {
		t.Fatalf("err=%v losses=%v", rerr2, losses2)
	}
	m = nil
	_ = json.Unmarshal(out2, &m)
	gc, _ = m["generation_config"].(map[string]any)
	tc, _ = gc["thinkingConfig"].(map[string]any)
	if tc["thinkingBudget"] != float64(0) {
		t.Fatalf("expected thinkingBudget=0, got %+v", tc)
	}
	if _, hasLvl := tc["thinkingLevel"]; hasLvl {
		t.Fatalf("thinkingLevel must be stripped when forcing thinkingBudget=0: %+v", tc)
	}

	// "max" is outside Gemini thinkingLevel enum -> strict 400, lossy drops.
	_, _, _, rerr3 := ApplyNative(DialectGemini, raw, Config{Defaults: Params{ReasoningEffort: strPtr("max")}}, capability.Empty(DialectGemini), protocol.OrdinaryGeminiRoute(), false)
	if rerr3 == nil || rerr3.Status != 400 || !strings.Contains(rerr3.Msg, "reasoning_effort") {
		t.Fatalf("expected strict 400 for Gemini max effort, got %+v", rerr3)
	}
}

func TestApplyNativeAnthropicUnknownCapabilityUsesSharedBudgetTable(t *testing.T) {
	raw := []byte(`{"model":"claude","max_tokens":8000,"messages":[{"role":"user","content":"hi"}],"output_config":{"format":{"type":"json_schema","schema":{}}}}`)
	cfg := Config{Defaults: Params{ReasoningEffort: strPtr("medium")}}
	out, losses, rep, rerr := ApplyNative(DialectAnthropic, raw, cfg, capability.Empty(DialectAnthropic), protocol.OrdinaryAnthropicRoute(nil, false), false)
	if rerr != nil || len(losses) != 0 || rep.EffectiveEffort != "medium" {
		t.Fatalf("unknown-capability native effort: losses=%+v rep=%+v err=%v", losses, rep, rerr)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	think, _ := got["thinking"].(map[string]any)
	if think["type"] != "enabled" || think["budget_tokens"] != float64(2048) {
		t.Fatalf("thinking = %v, want enabled/2048", got["thinking"])
	}
	if oc, _ := got["output_config"].(map[string]any); oc == nil || oc["format"] == nil {
		t.Fatalf("output_config siblings must be preserved: %v", got["output_config"])
	}

	// max_tokens at or below the 1024 floor cannot host a thinking budget: dropped with a loss, body unchanged.
	small := []byte(`{"model":"claude","max_tokens":512,"messages":[{"role":"user","content":"hi"}]}`)
	out, losses, rep, rerr = ApplyNative(DialectAnthropic, small, cfg, capability.Empty(DialectAnthropic), protocol.OrdinaryAnthropicRoute(nil, false), true)
	if rerr != nil || len(losses) != 1 || rep.AnyApplied() || !bytes.Equal(out, small) {
		t.Fatalf("small max_tokens: losses=%+v rep=%+v err=%v out=%s", losses, rep, rerr, out)
	}
}
