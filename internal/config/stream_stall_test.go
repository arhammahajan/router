package config

import (
	"strings"
	"testing"
)

func TestProviderStreamStallTimeoutsDefaultsAndValid(t *testing.T) {
	body := `
[server]
auth_mode = "none"

[providers.custom]
dialect = "openai-chat"
base_url = "http://127.0.0.1:9999/v1"
timeout = 120
stream_idle_timeout = 30
first_byte_timeout = 15

[providers.custom_defaults]
dialect = "anthropic"
base_url = "https://api.anthropic.com"

[providers.cliproxyapi]
timeout = 90
stream_idle_timeout = 45
first_byte_timeout = 20

[providers.llama_cpp]
timeout = 60
stream_idle_timeout = 25
first_byte_timeout = 10
servers = [
  "http://127.0.0.1:9931",
  { url = "http://127.0.0.1:9932", name = "llama-fast", timeout = 15, stream_idle_timeout = 5, first_byte_timeout = 4 },
]

[providers.strata]
base_url = "http://127.0.0.1:9933"
timeout = 40
stream_idle_timeout = 40
first_byte_timeout = 40

[providers.basalt]
base_url = "http://127.0.0.1:9934"
timeout = 50
stream_idle_timeout = 12.5
first_byte_timeout = 7.5
`
	cfg, err := Load(writeCfg(t, body))
	if err != nil {
		t.Fatalf("Load valid stall timeouts: %v", err)
	}

	custom := cfg.Providers["custom"]
	if custom == nil || custom.StreamIdleTimeout != 30 || custom.FirstByteTimeout != 15 {
		t.Fatalf("custom provider stall timeouts wrong: %+v", custom)
	}
	def := cfg.Providers["custom_defaults"]
	if def == nil || def.StreamIdleTimeout != 0 || def.FirstByteTimeout != 0 {
		t.Fatalf("default stall timeouts must be 0: %+v", def)
	}
	cli := cfg.Providers[CLIProxyAPIProviderName]
	if cli == nil || cli.StreamIdleTimeout != 45 || cli.FirstByteTimeout != 20 {
		t.Fatalf("cliproxyapi stall timeouts wrong: %+v", cli)
	}

	local := cfg.LlamaProviders()
	if got := local["llama-fast"]; got == nil || got.Timeout != 15 || got.StreamIdleTimeout != 5 || got.FirstByteTimeout != 4 {
		t.Fatalf("llama-fast per-server override wrong: %+v", got)
	}
	var sawLlamaInherited, sawStrata, sawBasalt bool
	for name, p := range local {
		switch {
		case strings.HasPrefix(name, "llama-") && name != "llama-fast":
			sawLlamaInherited = true
			if p.StreamIdleTimeout != 25 || p.FirstByteTimeout != 10 {
				t.Fatalf("llama inherited timeouts wrong: %+v", p)
			}
		case strings.HasPrefix(name, "strata-"):
			sawStrata = true
			if p.StreamIdleTimeout != 40 || p.FirstByteTimeout != 40 {
				t.Fatalf("strata equal-to-timeout values wrong: %+v", p)
			}
		case strings.HasPrefix(name, "basalt-"):
			sawBasalt = true
			if p.StreamIdleTimeout != 12.5 || p.FirstByteTimeout != 7.5 {
				t.Fatalf("basalt float timeouts wrong: %+v", p)
			}
		}
	}
	if !sawLlamaInherited || !sawStrata || !sawBasalt {
		t.Fatalf("missing local providers: llama=%v strata=%v basalt=%v", sawLlamaInherited, sawStrata, sawBasalt)
	}
}

func TestBifrostStreamStallTimeouts(t *testing.T) {
	body := `
[server]
auth_mode = "none"

[providers.bifrost]
timeout = 100
stream_idle_timeout = 20
first_byte_timeout = 10
`
	cfg, err := Load(writeCfg(t, body))
	if err != nil {
		t.Fatalf("Load bifrost stall timeouts: %v", err)
	}
	bf := cfg.Providers[BifrostProviderName]
	if bf == nil || bf.StreamIdleTimeout != 20 || bf.FirstByteTimeout != 10 {
		t.Fatalf("bifrost stall timeouts wrong: %+v", bf)
	}
}

func TestProviderStreamStallTimeoutsRejected(t *testing.T) {
	cases := []struct {
		name string
		toml string
	}{
		{
			name: "zero stream_idle_timeout",
			toml: `
[server]
auth_mode = "none"
[providers.up]
dialect = "openai-chat"
base_url = "http://127.0.0.1:9"
stream_idle_timeout = 0
`,
		},
		{
			name: "negative stream_idle_timeout",
			toml: `
[server]
auth_mode = "none"
[providers.up]
dialect = "openai-chat"
base_url = "http://127.0.0.1:9"
stream_idle_timeout = -5
`,
		},
		{
			name: "non-numeric stream_idle_timeout",
			toml: `
[server]
auth_mode = "none"
[providers.up]
dialect = "openai-chat"
base_url = "http://127.0.0.1:9"
stream_idle_timeout = "30"
`,
		},
		{
			name: "bool stream_idle_timeout",
			toml: `
[server]
auth_mode = "none"
[providers.up]
dialect = "openai-chat"
base_url = "http://127.0.0.1:9"
stream_idle_timeout = true
`,
		},
		{
			name: "inf stream_idle_timeout",
			toml: `
[server]
auth_mode = "none"
[providers.up]
dialect = "openai-chat"
base_url = "http://127.0.0.1:9"
stream_idle_timeout = inf
`,
		},
		{
			name: "nan stream_idle_timeout",
			toml: `
[server]
auth_mode = "none"
[providers.up]
dialect = "openai-chat"
base_url = "http://127.0.0.1:9"
stream_idle_timeout = nan
`,
		},
		{
			name: "stream_idle_timeout exceeds custom timeout",
			toml: `
[server]
auth_mode = "none"
[providers.up]
dialect = "openai-chat"
base_url = "http://127.0.0.1:9"
timeout = 10
stream_idle_timeout = 10.5
`,
		},
		{
			name: "stream_idle_timeout exceeds default timeout",
			toml: `
[server]
auth_mode = "none"
[providers.up]
dialect = "openai-chat"
base_url = "http://127.0.0.1:9"
stream_idle_timeout = 601
`,
		},
		{
			name: "zero first_byte_timeout",
			toml: `
[server]
auth_mode = "none"
[providers.up]
dialect = "openai-chat"
base_url = "http://127.0.0.1:9"
first_byte_timeout = 0
`,
		},
		{
			name: "negative first_byte_timeout",
			toml: `
[server]
auth_mode = "none"
[providers.up]
dialect = "openai-chat"
base_url = "http://127.0.0.1:9"
first_byte_timeout = -1
`,
		},
		{
			name: "nan first_byte_timeout",
			toml: `
[server]
auth_mode = "none"
[providers.up]
dialect = "openai-chat"
base_url = "http://127.0.0.1:9"
first_byte_timeout = nan
`,
		},
		{
			name: "first_byte_timeout exceeds timeout",
			toml: `
[server]
auth_mode = "none"
[providers.up]
dialect = "openai-chat"
base_url = "http://127.0.0.1:9"
timeout = 10
first_byte_timeout = 11
`,
		},
		{
			name: "cliproxyapi stream_idle_timeout exceeds timeout",
			toml: `
[server]
auth_mode = "none"
[providers.cliproxyapi]
timeout = 20
stream_idle_timeout = 21
`,
		},
		{
			name: "bifrost first_byte_timeout exceeds timeout",
			toml: `
[server]
auth_mode = "none"
[providers.bifrost]
timeout = 20
first_byte_timeout = 21
`,
		},
		{
			name: "llama server inherits stream_idle_timeout larger than server timeout",
			toml: `
[server]
auth_mode = "none"
[providers.llama_cpp]
timeout = 60
stream_idle_timeout = 30
servers = [{ url = "http://127.0.0.1:9931", timeout = 10 }]
`,
		},
		{
			name: "llama server inherits first_byte_timeout larger than server timeout",
			toml: `
[server]
auth_mode = "none"
[providers.llama_cpp]
timeout = 60
first_byte_timeout = 30
servers = [{ url = "http://127.0.0.1:9931", timeout = 10 }]
`,
		},
		{
			name: "llama server stream_idle_timeout exceeds server timeout",
			toml: `
[server]
auth_mode = "none"
[providers.llama_cpp]
servers = [{ url = "http://127.0.0.1:9931", timeout = 10, stream_idle_timeout = 15 }]
`,
		},
		{
			name: "unknown key still rejected with stream_idle_timeout",
			toml: `
[server]
auth_mode = "none"
[providers.up]
dialect = "openai-chat"
base_url = "http://127.0.0.1:9"
stream_idle_timeout = 10
bogus_key = 5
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
