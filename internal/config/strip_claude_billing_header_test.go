package config

import (
	"strings"
	"testing"
)

func TestStripClaudeBillingHeaderConfigValidationAndPrecedence(t *testing.T) {
	cfg, err := loadPromptCacheTOML(t, `
[server]
auth_mode = "none"

[providers.def_on]
dialect = "openai-chat"
base_url = "https://chat.example/v1"
api_key = "k"

[providers.explicit_off]
dialect = "openai-chat"
base_url = "https://chat.example/v1"
api_key = "k"
strip_claude_billing_header = false

[providers.explicit_on]
dialect = "openai-responses"
base_url = "https://resp.example/v1"
api_key = "k"
strip_claude_billing_header = true

[providers.cliproxyapi]
base_url = "http://127.0.0.1:8317/v1"
api_key = "k"
strip_claude_billing_header = false

[providers.llama_cpp]
strip_claude_billing_header = false
servers = [
  { url = "http://127.0.0.1:9931", name = "llama-inherit-off" },
  { url = "http://127.0.0.1:9932", name = "llama-override-on", strip_claude_billing_header = true },
]

[providers.llama_swap]
strip_claude_billing_header = true
servers = [
  { url = "http://127.0.0.1:9933", name = "swap-inherit-on" },
  { url = "http://127.0.0.1:9934", name = "swap-override-off", strip_claude_billing_header = false },
]

[[models]]
name = "default-strip"
provider = "def_on"
model = "gpt-4o"

[[models]]
name = "route-off-over-default"
provider = "def_on"
model = "gpt-4o"
strip_claude_billing_header = false

[[models]]
name = "inherit-off"
provider = "explicit_off"
model = "gpt-4o"

[[models]]
name = "route-on-over-off"
provider = "explicit_off"
model = "gpt-4o"
strip_claude_billing_header = true

[[models]]
name = "route-off-over-on"
provider = "explicit_on"
model = "gpt-5"
strip_claude_billing_header = false
`)
	if err != nil {
		t.Fatalf("unexpected load error: %v", err)
	}

	if cfg.Providers["def_on"].StripClaudeBillingHeader != nil {
		t.Fatal("def_on should leave StripClaudeBillingHeader nil when omitted")
	}
	if !cfg.Providers["def_on"].EffectiveStripClaudeBillingHeader() {
		t.Fatal("def_on should default EffectiveStripClaudeBillingHeader to true")
	}
	if cfg.Providers["explicit_off"].EffectiveStripClaudeBillingHeader() {
		t.Fatal("explicit_off should have EffectiveStripClaudeBillingHeader=false")
	}
	if !cfg.Providers["explicit_on"].EffectiveStripClaudeBillingHeader() {
		t.Fatal("explicit_on should have EffectiveStripClaudeBillingHeader=true")
	}
	if cfg.Providers["cliproxyapi"].EffectiveStripClaudeBillingHeader() || cfg.CLIProxyAPI.StripClaudeBillingHeader == nil || *cfg.CLIProxyAPI.StripClaudeBillingHeader {
		t.Fatal("cliproxyapi should propagate strip_claude_billing_header=false")
	}

	lprovs := cfg.LlamaProviders()
	if lprovs["llama-inherit-off"].EffectiveStripClaudeBillingHeader() {
		t.Fatal("llama-inherit-off should inherit strip_claude_billing_header=false")
	}
	if !lprovs["llama-override-on"].EffectiveStripClaudeBillingHeader() {
		t.Fatal("llama-override-on should override strip_claude_billing_header=true")
	}
	if !lprovs["swap-inherit-on"].EffectiveStripClaudeBillingHeader() {
		t.Fatal("swap-inherit-on should inherit strip_claude_billing_header=true")
	}
	if lprovs["swap-override-off"].EffectiveStripClaudeBillingHeader() {
		t.Fatal("swap-override-off should override strip_claude_billing_header=false")
	}

	checkRoute := func(name string, want bool) {
		t.Helper()
		m, p, ok := cfg.LookupModel(name)
		if !ok {
			t.Fatalf("missing route %q", name)
		}
		if got := m.EffectiveStripClaudeBillingHeader(p); got != want {
			t.Fatalf("route %q EffectiveStripClaudeBillingHeader = %v, want %v", name, got, want)
		}
	}
	checkRoute("default-strip", true)
	checkRoute("route-off-over-default", false)
	checkRoute("inherit-off", false)
	checkRoute("route-on-over-off", true)
	checkRoute("route-off-over-on", false)

	// Bifrost, strata, and basalt accept strip_claude_billing_header too.
	otherCfg, err := loadPromptCacheTOML(t, `
[server]
auth_mode = "none"

[providers.bifrost]
base_url = "http://127.0.0.1:8080/v1"
strip_claude_billing_header = false

[providers.strata]
strip_claude_billing_header = false
servers = [{ url = "http://127.0.0.1:9941", name = "strata-a" }]

[providers.basalt]
strip_claude_billing_header = false
servers = [{ url = "http://127.0.0.1:9942", name = "basalt-a", strip_claude_billing_header = true }]
`)
	if err != nil {
		t.Fatalf("bifrost/strata/basalt load error: %v", err)
	}
	if otherCfg.Providers["bifrost"].EffectiveStripClaudeBillingHeader() || otherCfg.Bifrost.StripClaudeBillingHeader == nil || *otherCfg.Bifrost.StripClaudeBillingHeader {
		t.Fatal("bifrost should propagate strip_claude_billing_header=false")
	}
	oprovs := otherCfg.LlamaProviders()
	if oprovs["strata-a"].EffectiveStripClaudeBillingHeader() {
		t.Fatal("strata-a should inherit strip_claude_billing_header=false")
	}
	if !oprovs["basalt-a"].EffectiveStripClaudeBillingHeader() {
		t.Fatal("basalt-a should override strip_claude_billing_header=true")
	}
}

func TestStripClaudeBillingHeaderConfigRejectsInvalidTypesAndUnknownKeys(t *testing.T) {
	cases := []struct {
		name    string
		toml    string
		wantSub string
	}{
		{
			name: "generic provider non-bool string",
			toml: `
[providers.up]
dialect = "openai-chat"
base_url = "https://up.example/v1"
strip_claude_billing_header = "yes"
`,
			wantSub: "strip_claude_billing_header",
		},
		{
			name: "generic provider non-bool int",
			toml: `
[providers.up]
dialect = "gemini"
base_url = "https://up.example/v1beta"
strip_claude_billing_header = 0
`,
			wantSub: "strip_claude_billing_header",
		},
		{
			name: "cliproxyapi non-bool",
			toml: `
[providers.cliproxyapi]
base_url = "http://127.0.0.1:8317/v1"
strip_claude_billing_header = "false"
`,
			wantSub: "strip_claude_billing_header",
		},
		{
			name: "bifrost non-bool",
			toml: `
[providers.bifrost]
base_url = "http://127.0.0.1:8080/v1"
strip_claude_billing_header = 1
`,
			wantSub: "strip_claude_billing_header",
		},
		{
			name: "llama_cpp server non-bool",
			toml: `
[providers.llama_cpp]
servers = [{ url = "http://127.0.0.1:9931", strip_claude_billing_header = "no" }]
`,
			wantSub: "strip_claude_billing_header",
		},
		{
			name: "llama_swap server non-bool",
			toml: `
[providers.llama_swap]
servers = [{ url = "http://127.0.0.1:9931", strip_claude_billing_header = 1 }]
`,
			wantSub: "strip_claude_billing_header",
		},
		{
			name: "model non-bool",
			toml: `
[providers.up]
dialect = "openai-chat"
base_url = "https://up.example/v1"

[[models]]
name = "m"
provider = "up"
model = "gpt-4o"
strip_claude_billing_header = "false"
`,
			wantSub: "strip_claude_billing_header",
		},
		{
			name: "unknown model key error lists strip_claude_billing_header",
			toml: `
[providers.up]
dialect = "openai-chat"
base_url = "https://up.example/v1"

[[models]]
name = "m"
provider = "up"
model = "gpt-4o"
strip_claude_billing_headers = false
`,
			wantSub: "strip_claude_billing_header",
		},
		{
			name: "unknown cliproxyapi key error lists strip_claude_billing_header",
			toml: `
[providers.cliproxyapi]
base_url = "http://127.0.0.1:8317/v1"
unknown_flag = true
`,
			wantSub: "strip_claude_billing_header",
		},
		{
			name: "unknown bifrost key error lists strip_claude_billing_header",
			toml: `
[providers.bifrost]
base_url = "http://127.0.0.1:8080/v1"
unknown_flag = true
`,
			wantSub: "strip_claude_billing_header",
		},
		{
			name: "unknown llama_swap key error lists strip_claude_billing_header",
			toml: `
[providers.llama_swap]
unknown_flag = true
`,
			wantSub: "strip_claude_billing_header",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadPromptCacheTOML(t, tc.toml)
			if err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("error %q missing substring %q", err.Error(), tc.wantSub)
			}
		})
	}
}
