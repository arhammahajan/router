package protocol

// Bearer-compat effort policy: closed constructor origin and planning
// through OrdinaryAnthropicRoute. Hermetic, no I/O.

import (
	"testing"

	"github.com/arhammahajan/router/internal/capability"
)

func TestCompatEffortOrigin(t *testing.T) {
	intent, ok := NewCompatEffort("xhigh")
	if !ok || !intent.IsPresent() {
		t.Fatalf("xhigh must be accepted literally: %+v %v", intent, ok)
	}
	if lvl, _ := intent.Level(); lvl != "xhigh" {
		t.Fatalf("literal must be preserved: %q", lvl)
	}
	if intent.Origin() != "x-model-router-reasoning-effort" {
		t.Fatalf("origin must be the exact header name: %q", intent.Origin())
	}
	off, ok := NewCompatEffort("none")
	if !ok || !off.IsNone() {
		t.Fatalf("none must map to Off: %+v %v", off, ok)
	}
	if off.Origin() != "x-model-router-reasoning-effort" {
		t.Fatalf("off origin must be the header name: %q", off.Origin())
	}
	if _, ok := NewCompatEffort(""); ok {
		t.Fatalf("empty must be rejected")
	}
	// The Gemini level constructor must never express published xhigh/max:
	// compat keeps its own constructor for those literals.
	if _, ok := NewGeminiLevel("xhigh"); ok {
		t.Fatalf("GeminiLevel must not accept xhigh")
	}
}

func TestCompatAnthropicPlanned(t *testing.T) {
	intent, _ := NewCompatEffort("medium")
	planned, losses := PlanEffort(intent, capability.ReasoningCapabilities{}, OrdinaryAnthropicRoute(nil, false))
	if len(losses) != 0 {
		t.Fatalf("compat medium on Anthropic must carry no loss: %+v", losses)
	}
	if budget, ok := planned.Budget(); !ok || budget != 2048 {
		t.Fatalf("compat medium must plan budget 2048: %+v", planned)
	}
	if _, rerr := EnforcePolicy(losses, false); rerr != nil {
		t.Fatalf("strict must accept exact compat Anthropic mapping: %+v", rerr)
	}
	// Disable intent ("none") maps to Off with no loss.
	off, _ := NewCompatEffort("none")
	planned, losses = PlanEffort(off, capability.ReasoningCapabilities{}, OrdinaryAnthropicRoute(nil, false))
	if len(losses) != 0 || planned.Kind() != EffortOff {
		t.Fatalf("compat none must plan Off with no loss: %+v %+v", planned, losses)
	}
	// Absent stays absent through the Anthropic scope.
	planned, losses = PlanEffort(AbsentReasoning(), capability.ReasoningCapabilities{}, OrdinaryAnthropicRoute(nil, false))
	if planned.IsPresent() || len(losses) != 0 {
		t.Fatalf("absent must stay absent: %+v %+v", planned, losses)
	}
}
