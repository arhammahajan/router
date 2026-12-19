package router

import (
	"reflect"
	"testing"

	"github.com/arhammahajan/router/internal/capability"
	"github.com/arhammahajan/router/internal/protocol"
)

func cliproxyTestObs() *capability.CLIProxyModelObs {
	return capability.NewCLIProxyModelObs(capability.CLIProxyModelInfo{
		ContextLength:       1000000,
		MaxCompletionTokens: 384000,
		InputModalities:     []string{"text"},
		Thinking:            &capability.CLIProxyThinking{Levels: []string{"high", "max"}},
		SupportedParameters: []string{"tools"},
	})
}

// Registry observations on catalog entries reach the stored base and the
// request contract; entries without one stay availability-only.
func TestCatalogCLIProxyObsPublished(t *testing.T) {
	reg := NewRegistry(catalogCfg())
	entries := []CatalogEntry{
		{Name: "exact-model", Provider: "up", Upstream: "exact-model", Obs: cliproxyTestObs()},
		{Name: "acme/plain", Provider: "up", Upstream: "acme/plain"},
	}
	if err := commitCatalogShim(reg, entries, nil, 1000); err != nil {
		t.Fatal(err)
	}
	// The registry owns a copy: mutating the caller's entry changes nothing.
	entries[0].Obs = nil

	snap := reg.Current()
	model, prov, fault := snap.Resolve("exact-model")
	if fault != Found {
		t.Fatalf("exact-model must resolve: %v", fault)
	}
	contract := snap.RequestCapability(model, prov)
	if v, _ := contract.Get("limits.context_window"); !v.Equal(capability.IntValue(1000000)) {
		t.Fatalf("context_window = %v", v)
	}
	if v, _ := contract.Get("tools.supported"); !v.Equal(capability.BoolValue(true)) {
		t.Fatalf("tools.supported = %v", v)
	}
	caps := capability.ReasoningFor(contract)
	if !caps.EffortValues.Set || !reflect.DeepEqual(caps.EffortValues.List, []string{"high", "max"}) {
		t.Fatalf("effort values = %+v", caps.EffortValues)
	}

	plain, ok := snap.CatalogBase("acme/plain")
	if !ok {
		t.Fatal("acme/plain must store a base")
	}
	if v, _ := plain.Get("limits.context_window"); !v.IsNull() {
		t.Fatalf("unobserved route must stay unknown, got %v", v)
	}
}

// A failed refresh keeps the observed facts; a later success without an
// observation (for example after a cache restore) drops them.
func TestCatalogCLIProxyObsRetention(t *testing.T) {
	reg := NewRegistry(catalogCfg())
	if err := commitCatalogShim(reg, []CatalogEntry{
		{Name: "exact-model", Provider: "up", Upstream: "exact-model", Obs: cliproxyTestObs()},
	}, nil, 1000); err != nil {
		t.Fatal(err)
	}
	if err := reg.CommitCatalog(CatalogAttempt{
		Event: SourceEvent{LastSuccess: reg.CatalogEvent().LastSuccess, Failures: 1, Err: "boom"},
	}); err != nil {
		t.Fatal(err)
	}
	base, _ := reg.Current().CatalogBase("exact-model")
	if v, _ := base.Get("limits.max_output_tokens"); !v.Equal(capability.IntValue(384000)) {
		t.Fatalf("failure must retain observed facts, got %v", v)
	}
	if err := commitCatalogShim(reg, []CatalogEntry{
		{Name: "exact-model", Provider: "up", Upstream: "exact-model"},
	}, nil, 2000); err != nil {
		t.Fatal(err)
	}
	base, _ = reg.Current().CatalogBase("exact-model")
	if v, _ := base.Get("limits.max_output_tokens"); !v.IsNull() {
		t.Fatalf("a success without an observation must not keep stale facts, got %v", v)
	}
}

// Published effort levels drive planning: a level outside the list is
// dropped with a diagnosed loss instead of being forwarded upstream.
func TestCatalogCLIProxyObsGatesEffort(t *testing.T) {
	reg := NewRegistry(catalogCfg())
	if err := commitCatalogShim(reg, []CatalogEntry{
		{Name: "exact-model", Provider: "up", Upstream: "exact-model", Obs: cliproxyTestObs()},
	}, nil, 1000); err != nil {
		t.Fatal(err)
	}
	snap := reg.Current()
	model, prov, _ := snap.Resolve("exact-model")
	caps := capability.ReasoningFor(snap.RequestCapability(model, prov))

	high, _ := protocol.NewChatEffort("high")
	planned, losses := protocol.PlanEffort(high, caps, protocol.OrdinaryRoute())
	if effort, ok := planned.Effort(); !ok || effort != "high" || len(losses) != 0 {
		t.Fatalf("listed level must pass: %v %v %v", effort, ok, losses)
	}
	low, _ := protocol.NewChatEffort("low")
	planned, losses = protocol.PlanEffort(low, caps, protocol.OrdinaryRoute())
	if planned.IsPresent() || len(losses) != 1 || losses[0].Action != "dropped" {
		t.Fatalf("unlisted level must drop: %v %v", planned, losses)
	}
}
