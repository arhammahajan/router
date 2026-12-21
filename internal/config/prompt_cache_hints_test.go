package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func loadPromptCacheTOML(t *testing.T, body string) (*Config, error) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	p := filepath.Join(t.TempDir(), "router.toml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return Load(p)
}

func TestPromptCacheHintsConfigValidationAndPrecedence(t *testing.T) {
	cfg, err := loadPromptCacheTOML(t, `
[server]
auth_mode = "none"

[providers.anth_on]
dialect = "anthropic"
base_url = "https://anth.example/v1"
api_key = "k"
prompt_cache_hints = true

[providers.anth_off]
dialect = "anthropic"
base_url = "https://anth.example/v1"
api_key = "k"

[providers.cliproxyapi]
base_url = "http://127.0.0.1:8317/v1"
api_key = "k"
prompt_cache_hints = true

[providers.llama_cpp]
prompt_cache_hints = true
servers = [
  { url = "http://127.0.0.1:9931", name = "llama-inherit" },
  { url = "http://127.0.0.1:9932", name = "llama-off", prompt_cache_hints = false },
]

[[models]]
name = "inherit-on"
provider = "anth_on"
model = "claude-sonnet-4-5"

[[models]]
name = "override-off"
provider = "anth_on"
model = "claude-sonnet-4-5"
prompt_cache_hints = false

[[models]]
name = "override-on"
provider = "anth_off"
model = "claude-sonnet-4-5"
prompt_cache_hints = true

[[models]]
name = "inherit-off"
provider = "anth_off"
model = "claude-sonnet-4-5"
`)
	if err != nil {
		t.Fatalf("unexpected load error: %v", err)
	}

	if !cfg.Providers["anth_on"].PromptCacheHints {
		t.Fatal("anth_on should have PromptCacheHints=true")
	}
	if cfg.Providers["anth_off"].PromptCacheHints {
		t.Fatal("anth_off should default to PromptCacheHints=false")
	}
	if !cfg.Providers["cliproxyapi"].PromptCacheHints || !cfg.CLIProxyAPI.PromptCacheHints {
		t.Fatal("cliproxyapi should propagate PromptCacheHints=true")
	}
	lprovs := cfg.LlamaProviders()
	if !lprovs["llama-inherit"].PromptCacheHints {
		t.Fatal("llama-inherit should inherit PromptCacheHints=true")
	}
	if lprovs["llama-off"].PromptCacheHints {
		t.Fatal("llama-off should override PromptCacheHints=false")
	}

	checkRoute := func(name string, want bool) {
		t.Helper()
		m, p, ok := cfg.LookupModel(name)
		if !ok {
			t.Fatalf("missing route %q", name)
		}
		if got := m.EffectivePromptCacheHints(p); got != want {
			t.Fatalf("route %q EffectivePromptCacheHints = %v, want %v", name, got, want)
		}
	}
	checkRoute("inherit-on", true)
	checkRoute("override-off", false)
	checkRoute("override-on", true)
	checkRoute("inherit-off", false)

	// Bifrost accepts prompt_cache_hints too.
	bcfg, err := loadPromptCacheTOML(t, `
[server]
auth_mode = "none"

[providers.bifrost]
base_url = "http://127.0.0.1:8080/v1"
prompt_cache_hints = true
`)
	if err != nil {
		t.Fatalf("bifrost load error: %v", err)
	}
	if !bcfg.Providers["bifrost"].PromptCacheHints || !bcfg.Bifrost.PromptCacheHints {
		t.Fatal("bifrost should propagate PromptCacheHints=true")
	}
}

func TestPromptCacheHintsConfigRejectsInvalidTypesAndUnknownKeys(t *testing.T) {
	cases := []struct {
		name    string
		toml    string
		wantSub string
	}{
		{
			name: "provider non-bool string",
			toml: `
[providers.up]
dialect = "anthropic"
base_url = "https://up.example/v1"
prompt_cache_hints = "yes"
`,
			wantSub: "prompt_cache_hints",
		},
		{
			name: "provider non-bool int",
			toml: `
[providers.up]
dialect = "openai-chat"
base_url = "https://up.example/v1"
prompt_cache_hints = 1
`,
			wantSub: "prompt_cache_hints",
		},
		{
			name: "model non-bool",
			toml: `
[providers.up]
dialect = "anthropic"
base_url = "https://up.example/v1"

[[models]]
name = "m"
provider = "up"
model = "claude-sonnet-4-5"
prompt_cache_hints = "true"
`,
			wantSub: "prompt_cache_hints",
		},
		{
			name: "local server non-bool",
			toml: `
[providers.llama_cpp]
servers = [{ url = "http://127.0.0.1:9931", prompt_cache_hints = 1 }]
`,
			wantSub: "prompt_cache_hints",
		},
		{
			name: "unknown provider key still rejected",
			toml: `
[providers.up]
dialect = "anthropic"
base_url = "https://up.example/v1"
prompt_cache_hint = true
`,
			wantSub: "prompt_cache_hint",
		},
		{
			name: "unknown model key still rejected",
			toml: `
[providers.up]
dialect = "anthropic"
base_url = "https://up.example/v1"

[[models]]
name = "m"
provider = "up"
model = "claude-sonnet-4-5"
prompt_cache_hint = true
`,
			wantSub: "prompt_cache_hint",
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
