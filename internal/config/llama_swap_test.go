package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/arhammahajan/router/internal/provider"
)

func loadTOMLString(t *testing.T, body string) (*Config, error) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "router.toml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return Load(p)
}

func TestLlamaSwapConfigDefaultsAndOptions(t *testing.T) {
	t.Setenv("LLAMA_SWAP_URL", "")
	cfg, err := loadTOMLString(t, `
[server]
auth_mode = "none"

[providers.llama_swap]
base_url = "http://127.0.0.1:8080/v1/"
prefix = "swap/"
aliases = true
compatibility = "lossy"
timeout = 300
load_timeout = 240
probe_timeout = 3.5
refresh_seconds = 15
probe_loaded_props = false
api_key = "swap-secret"
auth_header = "x-api-key"
anthropic_beta = "drop"
context_fallback = 32768

[providers.llama_swap.headers]
X-Custom = "val"

[providers.llama_swap.defaults]
temperature = 0.7

[providers.llama_swap.force]
max_tokens = 2048

[providers.llama_swap.limit_overrides."qwen-7b"]
context_window = 65536
`)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Llama == nil || len(cfg.Llama.Servers) != 1 {
		t.Fatalf("expected 1 llama_swap server, got %+v", cfg.Llama)
	}
	s := cfg.Llama.Servers[0]
	if s.Kind != provider.KindLlamaSwap {
		t.Fatalf("Kind = %q, want %q", s.Kind, provider.KindLlamaSwap)
	}
	if s.URL != "http://127.0.0.1:8080" || s.BaseURL != "http://127.0.0.1:8080/v1" {
		t.Fatalf("URLs = (%q, %q)", s.URL, s.BaseURL)
	}
	if !strings.HasPrefix(s.Name, "llama-swap-") {
		t.Fatalf("generated name = %q, want llama-swap-*", s.Name)
	}
	if s.Prefix != "swap/" || !s.ExposeAliases || !s.Lossy || s.ProbeLoadedProps || s.TelemetrySlots {
		t.Fatalf("unexpected flags: %+v", s)
	}
	if s.Timeout != 300 || s.FirstByteTimeout != 240 || s.ProbeTimeout != 3.5 || s.RefreshSeconds != 15 {
		t.Fatalf("unexpected timeouts: %+v", s)
	}
	if s.APIKey != "swap-secret" || s.AuthHeader != "x-api-key" || s.AnthropicBeta != AnthropicBetaDrop {
		t.Fatalf("unexpected auth/beta: %+v", s)
	}
	if s.ContextFallback == nil || *s.ContextFallback != 32768 {
		t.Fatalf("ContextFallback = %v", s.ContextFallback)
	}
	if s.LimitOverrides["qwen-7b"]["context_window"] == nil || *s.LimitOverrides["qwen-7b"]["context_window"] != 65536 {
		t.Fatalf("LimitOverrides = %+v", s.LimitOverrides)
	}
	provs := cfg.LlamaProviders()
	p := provs[s.Name]
	if p == nil || p.Kind != provider.KindLlamaSwap || p.FirstByteTimeout != 240 || p.DefaultDialect != DialectOpenAIChat {
		t.Fatalf("generated provider = %+v", p)
	}
	if !p.SupportsDialect(DialectOpenAIChat) || !p.SupportsDialect(DialectAnthropic) || p.SupportsDialect(DialectOpenAIResponses) {
		t.Fatalf("SupportedDialects = %v", p.SupportedDialects)
	}
}

func TestLlamaSwapDefaultLoadTimeoutAndEnvFallback(t *testing.T) {
	t.Setenv("LLAMA_SWAP_URL", "http://127.0.0.1:9292")
	cfg, err := loadTOMLString(t, `
[server]
auth_mode = "none"

[providers.llama_swap]
`)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	s := cfg.Llama.Servers[0]
	if s.URL != "http://127.0.0.1:9292" {
		t.Fatalf("env fallback URL = %q", s.URL)
	}
	if !s.ProbeLoadedProps {
		t.Fatalf("probe_loaded_props should default true")
	}
	if s.FirstByteTimeout != DefaultLlamaSwapLoadTimeout {
		t.Fatalf("default FirstByteTimeout = %v, want %v", s.FirstByteTimeout, DefaultLlamaSwapLoadTimeout)
	}

	// Smaller timeout clamps the implicit default load_timeout.
	cfg2, err := loadTOMLString(t, `
[server]
auth_mode = "none"

[providers.llama_swap]
base_url = "http://127.0.0.1:8080"
timeout = 45
`)
	if err != nil {
		t.Fatalf("Load with small timeout: %v", err)
	}
	if got := cfg2.Llama.Servers[0].FirstByteTimeout; got != 45 {
		t.Fatalf("clamped default load_timeout = %v, want 45", got)
	}

	// Explicit load_timeout = 0 disables first-byte timeout.
	cfg3, err := loadTOMLString(t, `
[server]
auth_mode = "none"

[providers.llama_swap]
base_url = "http://127.0.0.1:8080"
load_timeout = 0
`)
	if err != nil {
		t.Fatalf("Load with load_timeout=0: %v", err)
	}
	if got := cfg3.Llama.Servers[0].FirstByteTimeout; got != 0 {
		t.Fatalf("load_timeout=0 FirstByteTimeout = %v, want 0", got)
	}

	// Explicit first_byte_timeout overrides default when load_timeout omitted.
	cfg4, err := loadTOMLString(t, `
[server]
auth_mode = "none"

[providers.llama_swap]
base_url = "http://127.0.0.1:8080"
first_byte_timeout = 25
`)
	if err != nil {
		t.Fatalf("Load with first_byte_timeout: %v", err)
	}
	if got := cfg4.Llama.Servers[0].FirstByteTimeout; got != 25 {
		t.Fatalf("explicit first_byte_timeout = %v, want 25", got)
	}
}

func TestLlamaSwapConfigValidationErrors(t *testing.T) {
	cases := []struct {
		name string
		toml string
		want string
	}{
		{
			name: "top-level llama_swap rejected with hint",
			toml: `
[server]
auth_mode = "none"
[llama_swap]
base_url = "http://127.0.0.1:8080"
`,
			want: "move [llama_swap] to [providers.llama_swap]",
		},
		{
			name: "unknown key on llama_swap",
			toml: `
[server]
auth_mode = "none"
[providers.llama_swap]
base_url = "http://127.0.0.1:8080"
bogus_key = true
`,
			want: "bogus_key",
		},
		{
			name: "load_timeout rejected on llama_cpp",
			toml: `
[server]
auth_mode = "none"
[providers.llama_cpp]
base_url = "http://127.0.0.1:9931"
load_timeout = 180
`,
			want: "load_timeout",
		},
		{
			name: "probe_loaded_props rejected on strata",
			toml: `
[server]
auth_mode = "none"
[providers.strata]
base_url = "http://127.0.0.1:9931"
probe_loaded_props = true
`,
			want: "probe_loaded_props",
		},
		{
			name: "load_timeout combined with first_byte_timeout on fleet",
			toml: `
[server]
auth_mode = "none"
[providers.llama_swap]
base_url = "http://127.0.0.1:8080"
load_timeout = 120
first_byte_timeout = 30
`,
			want: "'load_timeout' cannot be combined with 'first_byte_timeout'",
		},
		{
			name: "load_timeout combined with first_byte_timeout on server entry",
			toml: `
[server]
auth_mode = "none"
[providers.llama_swap]
servers = [{ url = "http://127.0.0.1:8080", load_timeout = 120, first_byte_timeout = 30 }]
`,
			want: "'load_timeout' cannot be combined with 'first_byte_timeout'",
		},
		{
			name: "load_timeout exceeds timeout",
			toml: `
[server]
auth_mode = "none"
[providers.llama_swap]
base_url = "http://127.0.0.1:8080"
timeout = 60
load_timeout = 90
`,
			want: "'load_timeout' must not exceed 'timeout'",
		},
		{
			name: "negative load_timeout rejected",
			toml: `
[server]
auth_mode = "none"
[providers.llama_swap]
base_url = "http://127.0.0.1:8080"
load_timeout = -5
`,
			want: "load_timeout",
		},
		{
			name: "non-boolean probe_loaded_props rejected",
			toml: `
[server]
auth_mode = "none"
[providers.llama_swap]
base_url = "http://127.0.0.1:8080"
probe_loaded_props = "yes"
`,
			want: "'probe_loaded_props' must be boolean",
		},
		{
			name: "non-boolean telemetry_slots rejected",
			toml: `
[server]
auth_mode = "none"
[providers.llama_swap]
base_url = "http://127.0.0.1:8080"
telemetry_slots = "yes"
`,
			want: "'telemetry_slots' must be boolean",
		},
		{
			name: "telemetry_slots rejected on llama_cpp",
			toml: `
[server]
auth_mode = "none"
[providers.llama_cpp]
base_url = "http://127.0.0.1:9931"
telemetry_slots = true
`,
			want: "telemetry_slots",
		},
		{
			name: "reserved server name llama_swap rejected",
			toml: `
[server]
auth_mode = "none"
[providers.llama_swap]
servers = [{ url = "http://127.0.0.1:8080", name = "llama_swap" }]
`,
			want: "reserved",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadTOMLString(t, tc.toml)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.want)
			}
		})
	}
}

func TestLlamaSwapCoexistsWithOtherLocalFleets(t *testing.T) {
	cfg, err := loadTOMLString(t, `
[server]
auth_mode = "none"

[providers.llama_cpp]
base_url = "http://127.0.0.1:9931"

[providers.llama_swap]
servers = [
  { url = "http://127.0.0.1:8080", name = "swap-main", load_timeout = 200, probe_loaded_props = true, telemetry_slots = true },
  { url = "http://127.0.0.1:8081", name = "swap-aux", load_timeout = 0, probe_loaded_props = false },
]
`)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.Llama.Servers) != 3 {
		t.Fatalf("expected 3 servers across fleets, got %d", len(cfg.Llama.Servers))
	}
	byName := map[string]LlamaServer{}
	for _, s := range cfg.Llama.Servers {
		byName[s.Name] = s
	}
	if byName["swap-main"].FirstByteTimeout != 200 || !byName["swap-main"].ProbeLoadedProps || !byName["swap-main"].TelemetrySlots {
		t.Fatalf("swap-main wrong: %+v", byName["swap-main"])
	}
	if byName["swap-aux"].FirstByteTimeout != 0 || byName["swap-aux"].ProbeLoadedProps || byName["swap-aux"].TelemetrySlots {
		t.Fatalf("swap-aux wrong: %+v", byName["swap-aux"])
	}
}

func TestLlamaSwapAcceptsPromptCacheHints(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.toml")
	body := "[providers.llama_swap]\nprompt_cache_hints = true\n\n" +
		"[[providers.llama_swap.servers]]\nurl = \"http://127.0.0.1:10\"\nprompt_cache_hints = false\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err != nil {
		t.Fatalf("llama_swap prompt_cache_hints must be accepted: %v", err)
	}
}
