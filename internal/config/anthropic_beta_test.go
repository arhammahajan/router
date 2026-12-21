package config

import (
	"reflect"
	"strings"
	"testing"
)

func TestProviderAnthropicBetaDefaultsAndValid(t *testing.T) {
	body := `
[server]
auth_mode = "none"

[providers.custom_default]
dialect = "anthropic"
base_url = "https://api.anthropic.com"

[providers.custom_passthrough]
dialect = "anthropic"
base_url = "https://api.anthropic.com"
anthropic_beta = "passthrough"

[providers.custom_drop]
dialect = "anthropic"
base_url = "http://127.0.0.1:9991/v1"
anthropic_beta = "drop"

[providers.custom_allow]
dialect = "anthropic"
base_url = "http://127.0.0.1:9992/v1"
anthropic_beta = "allowlist"
anthropic_beta_allow = [
  "prompt-caching-2024-07-31",
  "interleaved-thinking-2025-05-14",
  "bash_20250124",
  "v1.2-beta",
]

[providers.cliproxyapi]
passthrough = true
anthropic_beta = "allowlist"
anthropic_beta_allow = ["prompt-caching-2024-07-31"]

[providers.llama_cpp]
anthropic_beta = "drop"
servers = [
  "http://127.0.0.1:9931",
  { url = "http://127.0.0.1:9932", name = "llama-allow", anthropic_beta = "allowlist", anthropic_beta_allow = ["prompt-caching-2024-07-31"] },
  { url = "http://127.0.0.1:9933", name = "llama-pass", anthropic_beta = "passthrough" },
]

[providers.strata]
base_url = "http://127.0.0.1:9934"
anthropic_beta = "allowlist"
anthropic_beta_allow = ["interleaved-thinking-2025-05-14"]

[providers.basalt]
base_url = "http://127.0.0.1:9935"
anthropic_beta = "drop"
`
	cfg, err := Load(writeCfg(t, body))
	if err != nil {
		t.Fatalf("Load valid anthropic_beta config: %v", err)
	}

	def := cfg.Providers["custom_default"]
	if def == nil || def.AnthropicBeta != AnthropicBetaPassthrough || def.EffectiveAnthropicBeta() != AnthropicBetaPassthrough || len(def.AnthropicBetaAllow) != 0 {
		t.Fatalf("custom_default wrong: %+v", def)
	}
	pass := cfg.Providers["custom_passthrough"]
	if pass == nil || pass.AnthropicBeta != AnthropicBetaPassthrough || len(pass.AnthropicBetaAllow) != 0 {
		t.Fatalf("custom_passthrough wrong: %+v", pass)
	}
	drop := cfg.Providers["custom_drop"]
	if drop == nil || drop.AnthropicBeta != AnthropicBetaDrop || len(drop.AnthropicBetaAllow) != 0 {
		t.Fatalf("custom_drop wrong: %+v", drop)
	}
	allow := cfg.Providers["custom_allow"]
	wantAllow := []string{"prompt-caching-2024-07-31", "interleaved-thinking-2025-05-14", "bash_20250124", "v1.2-beta"}
	if allow == nil || allow.AnthropicBeta != AnthropicBetaAllowlist || !reflect.DeepEqual(allow.AnthropicBetaAllow, wantAllow) {
		t.Fatalf("custom_allow wrong: %+v", allow)
	}

	cli := cfg.Providers[CLIProxyAPIProviderName]
	if cli == nil || cli.AnthropicBeta != AnthropicBetaAllowlist || !reflect.DeepEqual(cli.AnthropicBetaAllow, []string{"prompt-caching-2024-07-31"}) {
		t.Fatalf("cliproxyapi wrong: %+v", cli)
	}

	local := cfg.LlamaProviders()
	if got := local["llama-allow"]; got == nil || got.AnthropicBeta != AnthropicBetaAllowlist || !reflect.DeepEqual(got.AnthropicBetaAllow, []string{"prompt-caching-2024-07-31"}) {
		t.Fatalf("llama-allow override wrong: %+v", got)
	}
	if got := local["llama-pass"]; got == nil || got.AnthropicBeta != AnthropicBetaPassthrough || len(got.AnthropicBetaAllow) != 0 {
		t.Fatalf("llama-pass override wrong: %+v", got)
	}
	var sawLlamaInherited, sawStrata, sawBasalt bool
	for name, p := range local {
		switch {
		case strings.HasPrefix(name, "llama-") && name != "llama-allow" && name != "llama-pass":
			sawLlamaInherited = true
			if p.AnthropicBeta != AnthropicBetaDrop || len(p.AnthropicBetaAllow) != 0 {
				t.Fatalf("llama inherited policy wrong: %+v", p)
			}
		case strings.HasPrefix(name, "strata-"):
			sawStrata = true
			if p.AnthropicBeta != AnthropicBetaAllowlist || !reflect.DeepEqual(p.AnthropicBetaAllow, []string{"interleaved-thinking-2025-05-14"}) {
				t.Fatalf("strata policy wrong: %+v", p)
			}
		case strings.HasPrefix(name, "basalt-"):
			sawBasalt = true
			if p.AnthropicBeta != AnthropicBetaDrop || len(p.AnthropicBetaAllow) != 0 {
				t.Fatalf("basalt policy wrong: %+v", p)
			}
		}
	}
	if !sawLlamaInherited || !sawStrata || !sawBasalt {
		t.Fatalf("missing local providers: llama=%v strata=%v basalt=%v", sawLlamaInherited, sawStrata, sawBasalt)
	}
}

func TestBifrostAnthropicBeta(t *testing.T) {
	body := `
[server]
auth_mode = "none"

[providers.bifrost]
passthrough = true
anthropic_beta = "allowlist"
anthropic_beta_allow = ["prompt-caching-2024-07-31", "interleaved-thinking-2025-05-14"]
`
	cfg, err := Load(writeCfg(t, body))
	if err != nil {
		t.Fatalf("Load bifrost anthropic_beta: %v", err)
	}
	bf := cfg.Providers[BifrostProviderName]
	want := []string{"prompt-caching-2024-07-31", "interleaved-thinking-2025-05-14"}
	if bf == nil || bf.AnthropicBeta != AnthropicBetaAllowlist || !reflect.DeepEqual(bf.AnthropicBetaAllow, want) {
		t.Fatalf("bifrost anthropic_beta wrong: %+v", bf)
	}
}

func TestProviderAnthropicBetaRejected(t *testing.T) {
	overlong := strings.Repeat("a", 257)
	cases := []struct {
		name string
		toml string
	}{
		{
			name: "allowlist missing anthropic_beta_allow",
			toml: `
[server]
auth_mode = "none"
[providers.up]
dialect = "anthropic"
base_url = "http://127.0.0.1:9"
anthropic_beta = "allowlist"
`,
		},
		{
			name: "allowlist empty array",
			toml: `
[server]
auth_mode = "none"
[providers.up]
dialect = "anthropic"
base_url = "http://127.0.0.1:9"
anthropic_beta = "allowlist"
anthropic_beta_allow = []
`,
		},
		{
			name: "anthropic_beta_allow without anthropic_beta",
			toml: `
[server]
auth_mode = "none"
[providers.up]
dialect = "anthropic"
base_url = "http://127.0.0.1:9"
anthropic_beta_allow = ["prompt-caching-2024-07-31"]
`,
		},
		{
			name: "anthropic_beta_allow with passthrough",
			toml: `
[server]
auth_mode = "none"
[providers.up]
dialect = "anthropic"
base_url = "http://127.0.0.1:9"
anthropic_beta = "passthrough"
anthropic_beta_allow = ["prompt-caching-2024-07-31"]
`,
		},
		{
			name: "anthropic_beta_allow with drop",
			toml: `
[server]
auth_mode = "none"
[providers.up]
dialect = "anthropic"
base_url = "http://127.0.0.1:9"
anthropic_beta = "drop"
anthropic_beta_allow = ["prompt-caching-2024-07-31"]
`,
		},
		{
			name: "unknown mode value",
			toml: `
[server]
auth_mode = "none"
[providers.up]
dialect = "anthropic"
base_url = "http://127.0.0.1:9"
anthropic_beta = "blocklist"
`,
		},
		{
			name: "empty mode value",
			toml: `
[server]
auth_mode = "none"
[providers.up]
dialect = "anthropic"
base_url = "http://127.0.0.1:9"
anthropic_beta = ""
`,
		},
		{
			name: "uppercase mode value",
			toml: `
[server]
auth_mode = "none"
[providers.up]
dialect = "anthropic"
base_url = "http://127.0.0.1:9"
anthropic_beta = "DROP"
`,
		},
		{
			name: "whitespace padded mode value",
			toml: `
[server]
auth_mode = "none"
[providers.up]
dialect = "anthropic"
base_url = "http://127.0.0.1:9"
anthropic_beta = " drop "
`,
		},
		{
			name: "non-string mode bool",
			toml: `
[server]
auth_mode = "none"
[providers.up]
dialect = "anthropic"
base_url = "http://127.0.0.1:9"
anthropic_beta = false
`,
		},
		{
			name: "non-string mode array",
			toml: `
[server]
auth_mode = "none"
[providers.up]
dialect = "anthropic"
base_url = "http://127.0.0.1:9"
anthropic_beta = ["prompt-caching-2024-07-31"]
`,
		},
		{
			name: "anthropic_beta_allow not an array",
			toml: `
[server]
auth_mode = "none"
[providers.up]
dialect = "anthropic"
base_url = "http://127.0.0.1:9"
anthropic_beta = "allowlist"
anthropic_beta_allow = "prompt-caching-2024-07-31"
`,
		},
		{
			name: "anthropic_beta_allow non-string element",
			toml: `
[server]
auth_mode = "none"
[providers.up]
dialect = "anthropic"
base_url = "http://127.0.0.1:9"
anthropic_beta = "allowlist"
anthropic_beta_allow = [123]
`,
		},
		{
			name: "token empty string",
			toml: `
[server]
auth_mode = "none"
[providers.up]
dialect = "anthropic"
base_url = "http://127.0.0.1:9"
anthropic_beta = "allowlist"
anthropic_beta_allow = [""]
`,
		},
		{
			name: "token with whitespace padding",
			toml: `
[server]
auth_mode = "none"
[providers.up]
dialect = "anthropic"
base_url = "http://127.0.0.1:9"
anthropic_beta = "allowlist"
anthropic_beta_allow = [" prompt-caching-2024-07-31 "]
`,
		},
		{
			name: "token with internal space",
			toml: `
[server]
auth_mode = "none"
[providers.up]
dialect = "anthropic"
base_url = "http://127.0.0.1:9"
anthropic_beta = "allowlist"
anthropic_beta_allow = ["prompt caching"]
`,
		},
		{
			name: "token with comma",
			toml: `
[server]
auth_mode = "none"
[providers.up]
dialect = "anthropic"
base_url = "http://127.0.0.1:9"
anthropic_beta = "allowlist"
anthropic_beta_allow = ["beta-a,beta-b"]
`,
		},
		{
			name: "token with wildcard",
			toml: `
[server]
auth_mode = "none"
[providers.up]
dialect = "anthropic"
base_url = "http://127.0.0.1:9"
anthropic_beta = "allowlist"
anthropic_beta_allow = ["*"]
`,
		},
		{
			name: "token starting with punctuation",
			toml: `
[server]
auth_mode = "none"
[providers.up]
dialect = "anthropic"
base_url = "http://127.0.0.1:9"
anthropic_beta = "allowlist"
anthropic_beta_allow = ["-leading-dash"]
`,
		},
		{
			name: "token with newline",
			toml: `
[server]
auth_mode = "none"
[providers.up]
dialect = "anthropic"
base_url = "http://127.0.0.1:9"
anthropic_beta = "allowlist"
anthropic_beta_allow = ["beta-a\nbeta-b"]
`,
		},
		{
			name: "token exceeds max length",
			toml: `
[server]
auth_mode = "none"
[providers.up]
dialect = "anthropic"
base_url = "http://127.0.0.1:9"
anthropic_beta = "allowlist"
anthropic_beta_allow = ["` + overlong + `"]
`,
		},
		{
			name: "duplicate tokens in allowlist",
			toml: `
[server]
auth_mode = "none"
[providers.up]
dialect = "anthropic"
base_url = "http://127.0.0.1:9"
anthropic_beta = "allowlist"
anthropic_beta_allow = ["prompt-caching-2024-07-31", "prompt-caching-2024-07-31"]
`,
		},
		{
			name: "cliproxyapi allowlist without list",
			toml: `
[server]
auth_mode = "none"
[providers.cliproxyapi]
anthropic_beta = "allowlist"
`,
		},
		{
			name: "bifrost list without allowlist mode",
			toml: `
[server]
auth_mode = "none"
[providers.bifrost]
anthropic_beta = "drop"
anthropic_beta_allow = ["prompt-caching-2024-07-31"]
`,
		},
		{
			name: "llama_cpp server allow without server mode even when fleet is allowlist",
			toml: `
[server]
auth_mode = "none"
[providers.llama_cpp]
anthropic_beta = "allowlist"
anthropic_beta_allow = ["prompt-caching-2024-07-31"]
servers = [{ url = "http://127.0.0.1:9931", anthropic_beta_allow = ["interleaved-thinking-2025-05-14"] }]
`,
		},
		{
			name: "llama_cpp server invalid token",
			toml: `
[server]
auth_mode = "none"
[providers.llama_cpp]
servers = [{ url = "http://127.0.0.1:9931", anthropic_beta = "allowlist", anthropic_beta_allow = ["bad,token"] }]
`,
		},
		{
			name: "strata allowlist missing list",
			toml: `
[server]
auth_mode = "none"
[providers.strata]
anthropic_beta = "allowlist"
`,
		},
		{
			name: "basalt invalid mode",
			toml: `
[server]
auth_mode = "none"
[providers.basalt]
anthropic_beta = "strip"
`,
		},
		{
			name: "unknown key still rejected alongside anthropic_beta",
			toml: `
[server]
auth_mode = "none"
[providers.up]
dialect = "anthropic"
base_url = "http://127.0.0.1:9"
anthropic_beta = "drop"
anthropic_beta_extra = ["x"]
`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Load(writeCfg(t, tc.toml)); err == nil {
				t.Fatalf("expected startup validation failure for %s", tc.name)
			}
		})
	}
}
