package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func loadTempConfig(t *testing.T, filename, content string) (*Config, error) {
	t.Helper()
	p := filepath.Join(t.TempDir(), filename)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return LoadWithOptions(p, LoadOptions{NoDefaultEnv: true})
}

func TestRequestParamsConfigTOMLAndJSON(t *testing.T) {
	tomlDoc := `
[providers.opencode]
dialect = "openai-chat"
base_url = "https://example.invalid/v1"
api_key = "sk-test"

[providers.opencode.defaults]
reasoning_effort = " LOW "
max_tokens = 4096

[providers.opencode.force]
temperature = 0.2

[[models]]
name = "opencode/kimi"
provider = "opencode"
model = "kimi-k2.5"

[models.defaults]
temperature = 0.7

[models.force]
reasoning_effort = "high"
top_p = 0.9

[providers.cliproxyapi]
base_url = "http://127.0.0.1:8317/v1"
api_key = "proxy-key"
[providers.cliproxyapi.defaults]
reasoning_effort = "minimal"

[providers.llama_cpp]
base_url = "http://127.0.0.1:9931"
[providers.llama_cpp.defaults]
reasoning_effort = "medium"
`
	cfg, err := loadTempConfig(t, "router.toml", tomlDoc)
	if err != nil {
		t.Fatalf("load TOML: %v", err)
	}
	p := cfg.Providers["opencode"]
	if p == nil {
		t.Fatalf("missing provider opencode")
	}
	if p.RequestParams.Defaults.ReasoningEffort == nil || *p.RequestParams.Defaults.ReasoningEffort != "low" {
		t.Fatalf("provider defaults.reasoning_effort = %v, want low", p.RequestParams.Defaults.ReasoningEffort)
	}
	if p.RequestParams.Defaults.MaxTokens == nil || *p.RequestParams.Defaults.MaxTokens != 4096 {
		t.Fatalf("provider defaults.max_tokens = %v, want 4096", p.RequestParams.Defaults.MaxTokens)
	}
	if p.RequestParams.Force.Temperature == nil || *p.RequestParams.Force.Temperature != 0.2 {
		t.Fatalf("provider force.temperature = %v, want 0.2", p.RequestParams.Force.Temperature)
	}

	m, _, ok := cfg.LookupModel("opencode/kimi")
	if !ok {
		t.Fatalf("missing model opencode/kimi")
	}
	if m.RequestParams.Defaults.Temperature == nil || *m.RequestParams.Defaults.Temperature != 0.7 {
		t.Fatalf("model defaults.temperature = %v, want 0.7", m.RequestParams.Defaults.Temperature)
	}
	if m.RequestParams.Force.ReasoningEffort == nil || *m.RequestParams.Force.ReasoningEffort != "high" {
		t.Fatalf("model force.reasoning_effort = %v, want high", m.RequestParams.Force.ReasoningEffort)
	}
	if m.RequestParams.Force.TopP == nil || *m.RequestParams.Force.TopP != 0.9 {
		t.Fatalf("model force.top_p = %v, want 0.9", m.RequestParams.Force.TopP)
	}

	cliProv := cfg.Providers["cliproxyapi"]
	if cliProv == nil || cliProv.RequestParams.Defaults.ReasoningEffort == nil || *cliProv.RequestParams.Defaults.ReasoningEffort != "minimal" {
		t.Fatalf("cliproxyapi provider defaults not propagated: %+v", cliProv)
	}
	llamaProvs := cfg.LlamaProviders()
	if len(llamaProvs) != 1 {
		t.Fatalf("expected 1 llama provider, got %d", len(llamaProvs))
	}
	for _, lp := range llamaProvs {
		if lp.RequestParams.Defaults.ReasoningEffort == nil || *lp.RequestParams.Defaults.ReasoningEffort != "medium" {
			t.Fatalf("llama provider defaults not propagated: %+v", lp.RequestParams)
		}
	}

	// JSON config equivalence
	jsonDoc := `{
		"providers": {
			"p": {
				"dialect": "anthropic",
				"base_url": "https://api.anthropic.com",
				"api_key": "k",
				"defaults": {"max_tokens": 2048, "temperature": 0},
				"force": {"top_p": 1}
			}
		},
		"models": [
			{
				"name": "claude",
				"provider": "p",
				"model": "claude-sonnet",
				"defaults": {"reasoning_effort": "xhigh"}
			}
		]
	}`
	jcfg, err := loadTempConfig(t, "router.json", jsonDoc)
	if err != nil {
		t.Fatalf("load JSON: %v", err)
	}
	if *jcfg.Providers["p"].RequestParams.Defaults.MaxTokens != 2048 ||
		*jcfg.Providers["p"].RequestParams.Defaults.Temperature != 0 ||
		*jcfg.Providers["p"].RequestParams.Force.TopP != 1 {
		t.Fatalf("unexpected JSON provider params: %+v", jcfg.Providers["p"].RequestParams)
	}
	jm, _, _ := jcfg.LookupModel("claude")
	if *jm.RequestParams.Defaults.ReasoningEffort != "xhigh" {
		t.Fatalf("unexpected JSON model params: %+v", jm.RequestParams)
	}
}

func TestRequestParamsConfigStartupValidationErrors(t *testing.T) {
	baseProvider := `
[providers.up]
dialect = "openai-chat"
base_url = "https://example.invalid/v1"
api_key = "k"
`
	cases := []struct {
		name    string
		toml    string
		wantSub string
	}{
		{
			name: "unknown key in model defaults",
			toml: baseProvider + `
[[models]]
name = "m"
provider = "up"
[models.defaults]
top_k = 40
`,
			wantSub: "models[0].defaults.top_k: unsupported parameter",
		},
		{
			name: "unknown key in provider force",
			toml: baseProvider + `
[providers.up.force]
seed = 123
`,
			wantSub: "providers.up.force.seed: unsupported parameter",
		},
		{
			name: "invalid effort name",
			toml: baseProvider + `
[[models]]
name = "m"
provider = "up"
[models.defaults]
reasoning_effort = "turbo"
`,
			wantSub: "reasoning_effort: unsupported effort level",
		},
		{
			name: "empty effort name",
			toml: baseProvider + `
[providers.up.defaults]
reasoning_effort = "   "
`,
			wantSub: "reasoning_effort: unsupported effort level",
		},
		{
			name: "max_tokens non-positive",
			toml: baseProvider + `
[[models]]
name = "m"
provider = "up"
[models.force]
max_tokens = 0
`,
			wantSub: "max_tokens",
		},
		{
			name: "max_tokens float rejected",
			toml: baseProvider + `
[[models]]
name = "m"
provider = "up"
[models.force]
max_tokens = 512.0
`,
			wantSub: "max_tokens",
		},
		{
			name: "temperature out of range",
			toml: baseProvider + `
[providers.up.defaults]
temperature = 2.5
`,
			wantSub: "temperature",
		},
		{
			name: "top_p out of range",
			toml: baseProvider + `
[providers.up.force]
top_p = 1.2
`,
			wantSub: "top_p",
		},
		{
			name: "same param in both model defaults and force",
			toml: baseProvider + `
[[models]]
name = "m"
provider = "up"
[models.defaults]
max_tokens = 1000
[models.force]
max_tokens = 2000
`,
			wantSub: `cannot be set in both 'defaults' and 'force'`,
		},
		{
			name: "same param in both provider defaults and force",
			toml: baseProvider + `
[providers.up.defaults]
temperature = 0.3
[providers.up.force]
temperature = 0.5
`,
			wantSub: `cannot be set in both 'defaults' and 'force'`,
		},
		{
			name: "model defaults not a table",
			toml: baseProvider + `
[[models]]
name = "m"
provider = "up"
defaults = "low"
`,
			wantSub: "models[0].defaults: must be a table",
		},
		{
			name: "bifrost unknown force param",
			toml: `
[providers.bifrost]
base_url = "http://127.0.0.1:8080/v1"
[providers.bifrost.force]
frequency_penalty = 0.5
`,
			wantSub: "providers.bifrost.force.frequency_penalty: unsupported parameter",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadTempConfig(t, "router.toml", tc.toml)
			if err == nil {
				t.Fatalf("expected startup error containing %q, got nil", tc.wantSub)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantSub)
			}
		})
	}
}
