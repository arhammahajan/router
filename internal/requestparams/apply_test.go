package requestparams

import (
	"testing"

	"github.com/arhammahajan/router/internal/capability"
	"github.com/arhammahajan/router/internal/protocol"
)

func contractWith(t *testing.T, dialect string, facts map[string]capability.Value) capability.Contract {
	t.Helper()
	c := capability.Empty(dialect)
	src := "test"
	for path, val := range facts {
		if err := c.Put(path, val, &src, capability.KindOverride); err != nil {
			t.Fatalf("Put(%q): %v", path, err)
		}
	}
	c.Normalize()
	return c
}

func TestApplyGenerationDefaultsVsForce(t *testing.T) {
	cfg := Config{
		Defaults: Params{
			ReasoningEffort: strPtr("low"),
			MaxTokens:       intPtr(2048),
			Temperature:     floatPtr(0.5),
			TopP:            floatPtr(0.9),
		},
	}

	// Case 1: client omitted everything -> all defaults apply.
	gen := &protocol.Generation{}
	var losses []protocol.Loss
	rep := ApplyGeneration(gen, &losses, cfg, capability.Empty(DialectOpenAIChat), DialectOpenAIChat)
	if len(losses) != 0 {
		t.Fatalf("unexpected losses: %v", losses)
	}
	if gen.MaxTokens == nil || *gen.MaxTokens != 2048 {
		t.Fatalf("MaxTokens = %v, want 2048", gen.MaxTokens)
	}
	if gen.Temperature == nil || *gen.Temperature != 0.5 {
		t.Fatalf("Temperature = %v, want 0.5", gen.Temperature)
	}
	if gen.TopP == nil || *gen.TopP != 0.9 {
		t.Fatalf("TopP = %v, want 0.9", gen.TopP)
	}
	if lvl, ok := gen.Reasoning.Level(); !ok || lvl != "low" {
		t.Fatalf("Reasoning = (%q, %v), want (low, true)", lvl, ok)
	}
	if got := rep.Summary(); got != "default:max_tokens,default:reasoning_effort,default:temperature,default:top_p" {
		t.Fatalf("Summary() = %q", got)
	}

	// Case 2: client supplied all values -> defaults do not overwrite.
	eff, _ := protocol.NewChatEffort("high")
	gen2 := &protocol.Generation{
		MaxTokens:   intPtr(100),
		Temperature: floatPtr(0.1),
		TopP:        floatPtr(0.5),
		Reasoning:   eff,
	}
	var losses2 []protocol.Loss
	rep2 := ApplyGeneration(gen2, &losses2, cfg, capability.Empty(DialectOpenAIChat), DialectOpenAIChat)
	if rep2.AnyApplied() {
		t.Fatalf("expected no defaults applied, got %+v", rep2)
	}
	if *gen2.MaxTokens != 100 || *gen2.Temperature != 0.1 || *gen2.TopP != 0.5 {
		t.Fatalf("client values were overwritten: %+v", gen2)
	}
	if lvl, _ := gen2.Reasoning.Level(); lvl != "high" {
		t.Fatalf("client reasoning overwritten: %q", lvl)
	}

	// Case 3: force replaces client values.
	forceCfg := Config{
		Force: Params{
			ReasoningEffort: strPtr("minimal"),
			MaxTokens:       intPtr(512),
			Temperature:     floatPtr(0.2),
			TopP:            floatPtr(0.8),
		},
	}
	rep3 := ApplyGeneration(gen2, &losses2, forceCfg, capability.Empty(DialectOpenAIChat), DialectOpenAIChat)
	if *gen2.MaxTokens != 512 || *gen2.Temperature != 0.2 || *gen2.TopP != 0.8 {
		t.Fatalf("forced values not applied: %+v", gen2)
	}
	if lvl, _ := gen2.Reasoning.Level(); lvl != "minimal" {
		t.Fatalf("forced reasoning not applied: %q", lvl)
	}
	if rep3.EffectiveEffort != "minimal" {
		t.Fatalf("EffectiveEffort = %q, want minimal", rep3.EffectiveEffort)
	}
}

func TestApplyGenerationRespectsCapabilitiesAndAnthropicRange(t *testing.T) {
	c := contractWith(t, DialectOpenAIChat, map[string]capability.Value{
		"sampling.temperature.supported": capability.BoolValue(false),
		"sampling.top_p.supported":       capability.BoolValue(false),
	})
	cfg := Config{
		Force: Params{
			Temperature: floatPtr(0.3),
			TopP:        floatPtr(0.8),
		},
	}
	gen := &protocol.Generation{
		Temperature: floatPtr(0.9),
		TopP:        floatPtr(0.5),
	}
	var losses []protocol.Loss
	rep := ApplyGeneration(gen, &losses, cfg, c, DialectOpenAIChat)
	if gen.Temperature != nil || gen.TopP != nil {
		t.Fatalf("unsupported forced params must not remain on gen: temp=%v top_p=%v", gen.Temperature, gen.TopP)
	}
	if len(losses) != 2 {
		t.Fatalf("expected 2 capability losses, got %+v", losses)
	}
	if rep.AnyApplied() {
		t.Fatalf("dropped params must not appear as applied: %+v", rep)
	}

	// Anthropic destination rejects temperature > 1 as a dropped loss.
	genAnth := &protocol.Generation{}
	var anthLosses []protocol.Loss
	ApplyGeneration(genAnth, &anthLosses, Config{Defaults: Params{Temperature: floatPtr(1.5)}}, capability.Empty(DialectAnthropic), DialectAnthropic)
	if genAnth.Temperature != nil {
		t.Fatalf("temperature > 1 must not be set for Anthropic")
	}
	if len(anthLosses) != 1 || anthLosses[0].Field != "temperature" {
		t.Fatalf("expected temperature loss for Anthropic >1, got %+v", anthLosses)
	}

	// Force replacing an invalid client temperature (>1 on Anthropic) with <=1 clears the stale loss.
	genAnth2 := &protocol.Generation{}
	staleLosses := []protocol.Loss{{Field: "temperature", Reason: "temperature above 1 has no Anthropic representation", Action: "dropped"}}
	ApplyGeneration(genAnth2, &staleLosses, Config{Force: Params{Temperature: floatPtr(0.4)}}, capability.Empty(DialectAnthropic), DialectAnthropic)
	if len(staleLosses) != 0 {
		t.Fatalf("expected stale client temperature loss to be cleared, got %+v", staleLosses)
	}
	if genAnth2.Temperature == nil || *genAnth2.Temperature != 0.4 {
		t.Fatalf("Temperature = %v, want 0.4", genAnth2.Temperature)
	}

	// Default does not overwrite a client-supplied reasoning_effort that decode already recorded as a loss.
	genAnth3 := &protocol.Generation{}
	clientReasoningLoss := []protocol.Loss{{Field: "reasoning_effort", Reason: "no reviewed bridge mapping", Action: "dropped"}}
	ApplyGeneration(genAnth3, &clientReasoningLoss, Config{Defaults: Params{ReasoningEffort: strPtr("low")}}, capability.Empty(DialectAnthropic), DialectAnthropic)
	if genAnth3.Reasoning.IsPresent() {
		t.Fatalf("default reasoning_effort must not override client-supplied reasoning_effort loss")
	}
}

func TestApplyGenerationDropsUnsupportedSettings(t *testing.T) {
	contract := contractWith(t, DialectOpenAIChat, map[string]capability.Value{
		"structured_output.json_schema": capability.BoolValue(false),
		"sampling.seed.supported":       capability.BoolValue(false),
	})
	seed, k := int64(1), 5
	gen := &protocol.Generation{
		Format:    &protocol.OutputFormat{Name: "n", Schema: []byte(`{}`)},
		Seed:      &seed,
		ExtraTopK: &k,
	}
	var losses []protocol.Loss
	ApplyGeneration(gen, &losses, Config{}, contract, DialectOpenAIChat)
	if gen.Format != nil || gen.Seed != nil || gen.ExtraTopK == nil || len(losses) != 2 {
		t.Fatalf("known-unsupported settings must drop with a loss: %+v %v", gen, losses)
	}

	gen = &protocol.Generation{Format: &protocol.OutputFormat{}}
	losses = nil
	ApplyGeneration(gen, &losses, Config{}, contract, DialectOpenAIChat)
	if gen.Format == nil || len(losses) != 0 {
		t.Fatalf("json_object is not covered by the json_schema fact: %v", losses)
	}
}
