package capability

import (
	"encoding/json"
	"reflect"
	"testing"
)

func cliproxyWire(t *testing.T, c Contract) map[string]any {
	t.Helper()
	raw, err := json.Marshal(Render(c, nil, StaticDiscovery(), 2000))
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]any
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	return wire
}

func cliproxyLeaf(t *testing.T, wire map[string]any, path ...string) map[string]any {
	t.Helper()
	var cur any = wire
	for _, k := range path {
		m, ok := cur.(map[string]any)
		if !ok {
			t.Fatalf("%v: not an object at %q", path, k)
		}
		cur = m[k]
	}
	leaf, ok := cur.(map[string]any)
	if !ok {
		t.Fatalf("%v: missing leaf", path)
	}
	return leaf
}

func mustGet(t *testing.T, c Contract, path string) Value {
	t.Helper()
	v, ok := c.Get(path)
	if !ok {
		t.Fatalf("%s: unknown path", path)
	}
	return v
}

// A fully described registry model: limits, MIME modalities, thinking
// levels with an off switch, budgets and tools all become reported facts.
func TestCLIProxyObsFullModel(t *testing.T) {
	obs := NewCLIProxyModelObs(CLIProxyModelInfo{
		ContextLength:       272000,
		InputTokenLimit:     200000,
		MaxCompletionTokens: 128000,
		InputModalities:     []string{"text", "image/png", "IMAGE/jpeg", "application/pdf", "video/mp4", "x-unknown"},
		OutputModalities:    []string{"text"},
		Thinking:            &CLIProxyThinking{Min: 1024, Max: 32000, Levels: []string{" Low", "medium", "high", "low", "none", ""}},
		SupportedParameters: []string{"temperature", "Tools"},
	})
	c := Empty("openai-chat")
	c.ApplyCLIProxyObs(obs, 1000)

	ints := map[string]int64{
		"limits.context_window":       272000,
		"limits.max_input_tokens":     200000,
		"limits.max_output_tokens":    128000,
		"reasoning.budget.max_tokens": 32000,
		"reasoning.budget.min_tokens": 1024,
	}
	for path, want := range ints {
		if got, ok := mustGet(t, c, path).Int(); !ok || got != want {
			t.Fatalf("%s = %v, want %d", path, got, want)
		}
	}
	bools := map[string]bool{
		"modalities.input.text":      true,
		"modalities.input.image":     true,
		"modalities.input.pdf":       true,
		"modalities.input.video":     true,
		"modalities.input.audio":     false,
		"modalities.input.embedding": false,
		"modalities.output.text":     true,
		"modalities.output.image":    false,
		"reasoning.supported":        true,
		"reasoning.effort.supported": true,
		"reasoning.budget.supported": true,
		"reasoning.toggle.supported": true,
		"tools.supported":            true,
	}
	for path, want := range bools {
		if got, ok := mustGet(t, c, path).Bool(); !ok || got != want {
			t.Fatalf("%s = %v (ok=%v), want %v", path, got, ok, want)
		}
	}
	levels, ok := mustGet(t, c, "reasoning.effort.values").StringList()
	if !ok || !reflect.DeepEqual(levels, []string{"low", "medium", "high", "none"}) {
		t.Fatalf("effort values = %v", levels)
	}

	wire := cliproxyWire(t, c)
	ctx := cliproxyLeaf(t, wire, "limits", "context_window")
	if ctx["kind"] != "reported" || ctx["source"] != "cliproxy.registry.context_length" {
		t.Fatalf("context_window provenance = %v", ctx)
	}
	eff := cliproxyLeaf(t, wire, "reasoning", "effort", "values")
	if eff["source"] != "cliproxy.registry.thinking.levels" {
		t.Fatalf("effort provenance = %v", eff)
	}
	src := cliproxyLeaf(t, wire, "sources", "cliproxy")
	if src["retrieved_at"] != float64(1000) || src["verification"] != "reported by the embedded CLIProxyAPI model registry" {
		t.Fatalf("cliproxy source = %v", src)
	}
	// Configured transport facts survive the layer.
	if got, _ := mustGet(t, c, "protocols.native.openai-chat").Bool(); !got {
		t.Fatal("configured dialect fact was lost")
	}
}

// What the registry does not state stays unknown: no thinking object, no
// tools parameter, zero limits and unrecognized modality lists never
// become false.
func TestCLIProxyObsAbsentStaysUnknown(t *testing.T) {
	obs := NewCLIProxyModelObs(CLIProxyModelInfo{
		ContextLength:       -5,
		MaxCompletionTokens: 0,
		InputModalities:     []string{"x-unknown"},
		SupportedParameters: []string{"temperature"},
	})
	c := Empty("openai-chat")
	c.ApplyCLIProxyObs(obs, 1000)
	for _, path := range []string{
		"limits.context_window", "limits.max_output_tokens", "limits.max_input_tokens",
		"modalities.input.text", "modalities.input.image", "modalities.output.text",
		"reasoning.supported", "reasoning.effort.values", "reasoning.toggle.supported",
		"reasoning.budget.supported", "tools.supported",
	} {
		if v := mustGet(t, c, path); !v.IsNull() {
			t.Fatalf("%s must stay unknown, got %v", path, v)
		}
	}
	// The provenance source is still stamped: the registry was read.
	if _, ok := cliproxyWire(t, c)["sources"].(map[string]any)["cliproxy"]; !ok {
		t.Fatal("cliproxy source must be stamped for an observed model")
	}
}

// A thinking object alone proves reasoning support; without levels, budget
// or an off switch nothing more is claimed. Inverted budgets drop the min.
func TestCLIProxyObsThinkingEdges(t *testing.T) {
	c := Empty("openai-chat")
	c.ApplyCLIProxyObs(NewCLIProxyModelObs(CLIProxyModelInfo{Thinking: &CLIProxyThinking{}}), 1)
	if got, _ := mustGet(t, c, "reasoning.supported").Bool(); !got {
		t.Fatal("thinking object must report reasoning support")
	}
	for _, path := range []string{"reasoning.effort.supported", "reasoning.effort.values", "reasoning.toggle.supported", "reasoning.budget.supported"} {
		if v := mustGet(t, c, path); !v.IsNull() {
			t.Fatalf("%s must stay unknown, got %v", path, v)
		}
	}

	c2 := Empty("openai-chat")
	c2.ApplyCLIProxyObs(NewCLIProxyModelObs(CLIProxyModelInfo{Thinking: &CLIProxyThinking{Min: 9000, Max: 100, ZeroAllowed: true}}), 1)
	if got, _ := mustGet(t, c2, "reasoning.budget.max_tokens").Int(); got != 100 {
		t.Fatalf("budget max = %d", got)
	}
	if v := mustGet(t, c2, "reasoning.budget.min_tokens"); !v.IsNull() {
		t.Fatalf("inverted min must be dropped, got %v", v)
	}
	if got, _ := mustGet(t, c2, "reasoning.toggle.supported").Bool(); !got {
		t.Fatal("zero_allowed must report the off switch")
	}
}

func TestCLIProxyObsNilAndClone(t *testing.T) {
	c := Empty("openai-chat")
	before := cliproxyWire(t, c)
	c.ApplyCLIProxyObs(nil, 1000)
	if !reflect.DeepEqual(before, cliproxyWire(t, c)) {
		t.Fatal("nil observation must leave the contract unchanged")
	}
	var nilObs *CLIProxyModelObs
	if nilObs.Clone() != nil {
		t.Fatal("nil clone must stay nil")
	}

	obs := NewCLIProxyModelObs(CLIProxyModelInfo{
		ContextLength: 10, InputModalities: []string{"text"},
		Thinking: &CLIProxyThinking{Max: 5, Levels: []string{"low"}},
	})
	cp := obs.Clone()
	*cp.contextWindow = 99
	cp.in[0] = "video"
	cp.levels[0] = "max"
	*cp.budgetMax = 1
	if *obs.contextWindow != 10 || obs.in[0] != "text" || obs.levels[0] != "low" || *obs.budgetMax != 5 {
		t.Fatal("clone shares state with the original")
	}
}

// Live registry facts layer over bundled review facts, keeping the
// displaced evidence as a conflict.
func TestCLIProxyObsOverReview(t *testing.T) {
	asset, err := LoadReviewAsset(EmbeddedReviewBytes())
	if err != nil {
		t.Fatal(err)
	}
	c := CatalogReview("glm-5.3-flash", "openai-chat", asset)
	reviewed, _ := mustGet(t, c, "limits.context_window").Int()
	c.ApplyCLIProxyObs(NewCLIProxyModelObs(CLIProxyModelInfo{ContextLength: int(reviewed) + 1}), 1000)
	leaf := cliproxyLeaf(t, cliproxyWire(t, c), "limits", "context_window")
	if leaf["value"] != float64(reviewed+1) || leaf["source"] != "cliproxy.registry.context_length" {
		t.Fatalf("registry fact must win: %v", leaf)
	}
	confs, _ := leaf["conflicts"].([]any)
	if len(confs) != 1 || confs[0].(map[string]any)["kind"] != "reviewed" {
		t.Fatalf("review evidence must be retained: %v", leaf["conflicts"])
	}
}
