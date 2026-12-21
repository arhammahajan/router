package requestparams

import (
	"math"
	"strings"
	"testing"
)

func strPtr(s string) *string     { return &s }
func intPtr(n int) *int           { return &n }
func floatPtr(f float64) *float64 { return &f }

func TestNormalizeReasoningEffort(t *testing.T) {
	valid := []struct {
		in   string
		want string
	}{
		{"none", "none"},
		{"minimal", "minimal"},
		{"low", "low"},
		{"medium", "medium"},
		{"high", "high"},
		{"xhigh", "xhigh"},
		{"max", "max"},
		{"  LOW  ", "low"},
		{"XHigh", "xhigh"},
	}
	for _, tc := range valid {
		got, ok := NormalizeReasoningEffort(tc.in)
		if !ok || got != tc.want {
			t.Errorf("NormalizeReasoningEffort(%q) = (%q, %v), want (%q, true)", tc.in, got, ok, tc.want)
		}
	}
	for _, bad := range []string{"", "   ", "ultra", "auto", "off", "enabled"} {
		if got, ok := NormalizeReasoningEffort(bad); ok {
			t.Errorf("NormalizeReasoningEffort(%q) = (%q, true), want false", bad, got)
		}
	}
}

func TestParseConfigValidAndErrors(t *testing.T) {
	cfg, err := ParseConfig(map[string]any{
		"defaults": map[string]any{
			"reasoning_effort": " LOW ",
			"max_tokens":       int64(4096),
		},
		"force": map[string]any{
			"temperature": int64(0),
			"top_p":       0.95,
		},
	}, "models[0]")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Defaults.ReasoningEffort == nil || *cfg.Defaults.ReasoningEffort != "low" {
		t.Fatalf("defaults.reasoning_effort = %v, want low", cfg.Defaults.ReasoningEffort)
	}
	if cfg.Defaults.MaxTokens == nil || *cfg.Defaults.MaxTokens != 4096 {
		t.Fatalf("defaults.max_tokens = %v, want 4096", cfg.Defaults.MaxTokens)
	}
	if cfg.Force.Temperature == nil || *cfg.Force.Temperature != 0 {
		t.Fatalf("force.temperature = %v, want 0", cfg.Force.Temperature)
	}
	if cfg.Force.TopP == nil || *cfg.Force.TopP != 0.95 {
		t.Fatalf("force.top_p = %v, want 0.95", cfg.Force.TopP)
	}

	errCases := []struct {
		name    string
		raw     map[string]any
		wantSub string
	}{
		{
			name:    "defaults not table",
			raw:     map[string]any{"defaults": "low"},
			wantSub: "models[0].defaults: must be a table",
		},
		{
			name:    "force not table",
			raw:     map[string]any{"force": []any{}},
			wantSub: "models[0].force: must be a table",
		},
		{
			name:    "unknown key",
			raw:     map[string]any{"defaults": map[string]any{"seed": int64(42)}},
			wantSub: "unsupported parameter",
		},
		{
			name:    "bad effort level",
			raw:     map[string]any{"defaults": map[string]any{"reasoning_effort": "extreme"}},
			wantSub: "unsupported effort level",
		},
		{
			name:    "effort wrong type",
			raw:     map[string]any{"force": map[string]any{"reasoning_effort": int64(1)}},
			wantSub: "must be a string",
		},
		{
			name:    "max_tokens zero",
			raw:     map[string]any{"defaults": map[string]any{"max_tokens": int64(0)}},
			wantSub: "max_tokens",
		},
		{
			name:    "max_tokens float",
			raw:     map[string]any{"defaults": map[string]any{"max_tokens": 100.0}},
			wantSub: "max_tokens",
		},
		{
			name:    "max_tokens overflow int32",
			raw:     map[string]any{"defaults": map[string]any{"max_tokens": int64(math.MaxInt32) + 1}},
			wantSub: "max_tokens",
		},
		{
			name:    "temperature negative",
			raw:     map[string]any{"defaults": map[string]any{"temperature": -0.1}},
			wantSub: "temperature",
		},
		{
			name:    "temperature above 2",
			raw:     map[string]any{"force": map[string]any{"temperature": 2.01}},
			wantSub: "temperature",
		},
		{
			name:    "temperature NaN",
			raw:     map[string]any{"force": map[string]any{"temperature": math.NaN()}},
			wantSub: "temperature",
		},
		{
			name:    "temperature bool",
			raw:     map[string]any{"force": map[string]any{"temperature": true}},
			wantSub: "temperature",
		},
		{
			name:    "top_p negative",
			raw:     map[string]any{"defaults": map[string]any{"top_p": -0.01}},
			wantSub: "top_p",
		},
		{
			name:    "top_p above 1",
			raw:     map[string]any{"force": map[string]any{"top_p": 1.1}},
			wantSub: "top_p",
		},
		{
			name: "disjoint same key in defaults and force",
			raw: map[string]any{
				"defaults": map[string]any{"reasoning_effort": "low"},
				"force":    map[string]any{"reasoning_effort": "high"},
			},
			wantSub: "cannot be set in both 'defaults' and 'force'",
		},
	}
	for _, tc := range errCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseConfig(tc.raw, "models[0]")
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantSub)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantSub)
			}
		})
	}
}

func TestConfigLayerPrecedence(t *testing.T) {
	prov := Config{
		Defaults: Params{
			ReasoningEffort: strPtr("low"),
			MaxTokens:       intPtr(2048),
		},
		Force: Params{
			Temperature: floatPtr(0.2),
			TopP:        floatPtr(0.8),
		},
	}
	route := Config{
		Defaults: Params{
			// Route default overrides provider force for temperature!
			Temperature: floatPtr(0.7),
		},
		Force: Params{
			// Route force overrides provider default for reasoning_effort!
			ReasoningEffort: strPtr("high"),
		},
	}
	eff := Effective(prov, route)
	if eff.Defaults.ReasoningEffort != nil {
		t.Fatalf("expected defaults.reasoning_effort cleared, got %q", *eff.Defaults.ReasoningEffort)
	}
	if eff.Force.ReasoningEffort == nil || *eff.Force.ReasoningEffort != "high" {
		t.Fatalf("force.reasoning_effort = %v, want high", eff.Force.ReasoningEffort)
	}
	if eff.Force.Temperature != nil {
		t.Fatalf("expected force.temperature cleared by route default, got %v", *eff.Force.Temperature)
	}
	if eff.Defaults.Temperature == nil || *eff.Defaults.Temperature != 0.7 {
		t.Fatalf("defaults.temperature = %v, want 0.7", eff.Defaults.Temperature)
	}
	// Unspecified keys inherit from provider
	if eff.Defaults.MaxTokens == nil || *eff.Defaults.MaxTokens != 2048 {
		t.Fatalf("defaults.max_tokens = %v, want 2048", eff.Defaults.MaxTokens)
	}
	if eff.Force.TopP == nil || *eff.Force.TopP != 0.8 {
		t.Fatalf("force.top_p = %v, want 0.8", eff.Force.TopP)
	}

	// Mutating returned config must not mutate originals.
	*eff.Defaults.MaxTokens = 9999
	if *prov.Defaults.MaxTokens != 2048 {
		t.Fatalf("provider config was mutated through Effective result")
	}
}
