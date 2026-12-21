package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func loadRoutingTOML(t *testing.T, body string) (*Config, error) {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "router.toml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return Load(p)
}

const routingBaseTOML = `
[server]
allow_dynamic_routes = false

[providers.p1]
dialect = "anthropic"
base_url = "https://api.example.invalid"

[providers.p2]
dialect = "openai-chat"
base_url = "https://chat.example.invalid/v1"

[[models]]
name = "claude-sonnet-4-5"
provider = "p1"
model = "claude-sonnet-4-5"

[[models]]
name = "long-ctx-model"
provider = "p2"
model = "gemini-2.5-pro"

[[models]]
name = "fast-subagent"
provider = "p1"
model = "claude-haiku-4-5"

[[models]]
name = "disabled-model"
provider = "p1"
model = "disabled-upstream"
enabled = false
`

func TestRoutingConfigValid(t *testing.T) {
	toml := routingBaseTOML + `
[routing]
context_window_check = "skip"
allowed_headers = ["X-Routing-Tier", "x-client-profile"]

[[routing.rules]]
name = "subagent-rule"
models = ["claude-sonnet-4-5", "claude-*"]
target = "fast-subagent"
context_window_check = "off"

[routing.rules.match]
ingress = ["anthropic", "openai-chat"]
client = ["claude-cli", "codex-*"]
claude_code_subagent = true
system_contains = "<CCR-SUBAGENT-MODEL>"
has_tools = true
has_images = false
has_thinking = true
stream = true
min_estimated_tokens = 100
max_estimated_tokens = 50000
min_body_bytes = 64
max_body_bytes = 1048576
header_present = ["X-Client-Profile"]
header = { "X-Routing-Tier" = "fast" }

[[routing.rules]]
name = "long-context"
models = ["claude-sonnet-4-5"]
target = "long-ctx-model"
enabled = false

[routing.rules.match]
ingress = "anthropic"
client = "claude-cli"
header_present = "x-routing-tier"
min_estimated_tokens = 100000
`
	cfg, err := loadRoutingTOML(t, toml)
	if err != nil {
		t.Fatalf("unexpected valid config error: %v", err)
	}
	if cfg.Routing == nil {
		t.Fatal("expected non-nil Routing")
	}
	if cfg.Routing.ContextWindowCheck != ContextWindowCheckSkip {
		t.Fatalf("context_window_check = %q, want skip", cfg.Routing.ContextWindowCheck)
	}
	if len(cfg.Routing.AllowedHeaders) != 2 || cfg.Routing.AllowedHeaders[0] != "x-client-profile" || cfg.Routing.AllowedHeaders[1] != "x-routing-tier" {
		t.Fatalf("allowed_headers = %v", cfg.Routing.AllowedHeaders)
	}
	if len(cfg.Routing.Rules) != 2 {
		t.Fatalf("rules len = %d, want 2", len(cfg.Routing.Rules))
	}
	r0 := cfg.Routing.Rules[0]
	if r0.Name != "subagent-rule" || r0.Target != "fast-subagent" || r0.Disabled {
		t.Fatalf("rule 0 mismatch: %+v", r0)
	}
	if cfg.Routing.EffectiveContextWindowCheck(&r0) != ContextWindowCheckOff {
		t.Fatalf("rule 0 override failed")
	}
	r1 := cfg.Routing.Rules[1]
	if !r1.Disabled || cfg.Routing.EffectiveContextWindowCheck(&r1) != ContextWindowCheckSkip {
		t.Fatalf("rule 1 mismatch: %+v", r1)
	}
	if r0.Match.Header["x-routing-tier"] != "fast" {
		t.Fatalf("rule 0 header map = %v", r0.Match.Header)
	}
}

func TestRoutingConfigValidationErrors(t *testing.T) {
	cases := []struct {
		name    string
		extra   string
		wantErr string
	}{
		{
			name: "unknown top-level key in routing",
			extra: `
[routing]
bogus = true
`,
			wantErr: "bogus",
		},
		{
			name: "unknown key in rule",
			extra: `
[[routing.rules]]
name = "r1"
models = ["claude-sonnet-4-5"]
target = "long-ctx-model"
unknown_field = 1
`,
			wantErr: "unknown_field",
		},
		{
			name: "unknown key in match",
			extra: `
[[routing.rules]]
name = "r1"
models = ["claude-sonnet-4-5"]
target = "long-ctx-model"
[routing.rules.match]
nope = true
`,
			wantErr: "nope",
		},
		{
			name: "missing rule name",
			extra: `
[[routing.rules]]
models = ["claude-sonnet-4-5"]
target = "long-ctx-model"
`,
			wantErr: "missing required 'name'",
		},
		{
			name: "invalid rule name chars",
			extra: `
[[routing.rules]]
name = "bad name/with spaces"
models = ["claude-sonnet-4-5"]
target = "long-ctx-model"
`,
			wantErr: "must match",
		},
		{
			name: "duplicate rule name",
			extra: `
[[routing.rules]]
name = "dup"
models = ["claude-sonnet-4-5"]
target = "long-ctx-model"

[[routing.rules]]
name = "dup"
models = ["claude-sonnet-4-5"]
target = "fast-subagent"
`,
			wantErr: "duplicate rule name",
		},
		{
			name: "missing models scope",
			extra: `
[[routing.rules]]
name = "r1"
target = "long-ctx-model"
`,
			wantErr: "missing required 'models'",
		},
		{
			name: "bare wildcard models rejected",
			extra: `
[[routing.rules]]
name = "r1"
models = ["*"]
target = "long-ctx-model"
`,
			wantErr: "non-wildcard",
		},
		{
			name: "all wildcards rejected",
			extra: `
[[routing.rules]]
name = "r1"
models = ["**?"]
target = "long-ctx-model"
`,
			wantErr: "non-wildcard",
		},
		{
			name: "target references disabled model",
			extra: `
[[routing.rules]]
name = "r1"
models = ["claude-sonnet-4-5"]
target = "disabled-model"
`,
			wantErr: "disabled [[models]] route",
		},
		{
			name: "target unknown when dynamic and discovery off",
			extra: `
[[routing.rules]]
name = "r1"
models = ["claude-sonnet-4-5"]
target = "does-not-exist"
`,
			wantErr: "does not match any enabled [[models]] route",
		},
		{
			name: "target is an [aliases] name",
			extra: `
[aliases.global]
sonnet-alias = "claude-sonnet-4-5"

[[routing.rules]]
name = "r1"
models = ["claude-sonnet-4-5"]
target = "sonnet-alias"
`,
			wantErr: "is an [aliases] name",
		},
		{
			name: "sensitive header rejected in allowed_headers",
			extra: `
[routing]
allowed_headers = ["Authorization"]
`,
			wantErr: "sensitive",
		},
		{
			name: "header not in allowed_headers",
			extra: `
[[routing.rules]]
name = "r1"
models = ["claude-sonnet-4-5"]
target = "long-ctx-model"
[routing.rules.match]
header = { "x-unlisted" = "1" }
`,
			wantErr: "not listed in routing.allowed_headers",
		},
		{
			name: "header_present not in allowed_headers",
			extra: `
[[routing.rules]]
name = "r1"
models = ["claude-sonnet-4-5"]
target = "long-ctx-model"
[routing.rules.match]
header_present = "x-unlisted"
`,
			wantErr: "not listed in routing.allowed_headers",
		},
		{
			name: "min_estimated_tokens > max_estimated_tokens",
			extra: `
[[routing.rules]]
name = "r1"
models = ["claude-sonnet-4-5"]
target = "long-ctx-model"
[routing.rules.match]
min_estimated_tokens = 500
max_estimated_tokens = 100
`,
			wantErr: "min_estimated_tokens must not exceed",
		},
		{
			name: "min_body_bytes > max_body_bytes",
			extra: `
[[routing.rules]]
name = "r1"
models = ["claude-sonnet-4-5"]
target = "long-ctx-model"
[routing.rules.match]
min_body_bytes = 500
max_body_bytes = 100
`,
			wantErr: "min_body_bytes must not exceed",
		},
		{
			name: "invalid ingress dialect",
			extra: `
[[routing.rules]]
name = "r1"
models = ["claude-sonnet-4-5"]
target = "long-ctx-model"
[routing.rules.match]
ingress = ["unknown-dialect"]
`,
			wantErr: "unknown dialect",
		},
		{
			name: "invalid context_window_check",
			extra: `
[routing]
context_window_check = "warn"
`,
			wantErr: "must be 'off', 'skip', or 'refuse'",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadRoutingTOML(t, routingBaseTOML+tc.extra)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantErr)
			}
		})
	}
}

func TestRoutingConfigDynamicAndDiscoveryTargets(t *testing.T) {
	// Dynamic provider/model target validates when allow_dynamic_routes = true.
	dynTOML := `
[server]
allow_dynamic_routes = true

[providers.p1]
dialect = "openai-chat"
base_url = "https://chat.example.invalid/v1"

[[routing.rules]]
name = "dyn"
models = ["virtual-*"]
target = "p1/gpt-5"
`
	if _, err := loadRoutingTOML(t, dynTOML); err != nil {
		t.Fatalf("valid dynamic target failed: %v", err)
	}

	// Unknown provider in dynamic target fails when no discovery is configured.
	badDyn := strings.ReplaceAll(dynTOML, `target = "p1/gpt-5"`, `target = "unknown-prov/gpt-5"`)
	if _, err := loadRoutingTOML(t, badDyn); err == nil {
		t.Fatal("expected unknown dynamic provider target to fail")
	}

	// Discovered target allowed at startup when [catalog] is configured.
	catTOML := `
[server]
allow_dynamic_routes = false

[providers.p1]
dialect = "openai-chat"
base_url = "https://chat.example.invalid/v1"

[catalog]
url = "https://catalog.example.invalid/models"
model_providers = { "discovered/model-id" = "p1" }

[[routing.rules]]
name = "cat-rule"
models = ["claude-sonnet-4-5"]
target = "discovered/model-id"
`
	if _, err := loadRoutingTOML(t, catTOML); err != nil {
		t.Fatalf("catalog-backed runtime target should validate at startup: %v", err)
	}
}
