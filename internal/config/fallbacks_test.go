package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func loadTestTOML(t *testing.T, toml string) (*Config, error) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "router.toml")
	if err := os.WriteFile(p, []byte(toml), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return Load(p)
}

func TestModelFallbacksConfigValid(t *testing.T) {
	toml := `
[server]
auth_mode = "none"
allow_dynamic_routes = true

[providers.a]
dialect = "openai-chat"
base_url = "https://a.example.invalid/v1"
api_key = "k-a"

[providers.b]
dialect = "anthropic"
base_url = "https://b.example.invalid"
api_key = "k-b"

[[models]]
name = "route-a"
provider = "a"
model = "m-a"
fallbacks = ["route-b", "a/dynamic-model"]
context_window_fallbacks = ["route-long"]
fallback_strategy = "quota"
sticky_session = true
sticky_session_ttl = 600
fallback_on_first_byte_timeout = true

[[models]]
name = "route-b"
provider = "b"
model = "m-b"
fallback_strategy = "ordered"

[[models]]
name = "route-long"
provider = "b"
model = "m-long"
`
	cfg, err := loadTestTOML(t, toml)
	if err != nil {
		t.Fatalf("unexpected load error: %v", err)
	}
	m, _, ok := cfg.LookupModel("route-a")
	if !ok {
		t.Fatalf("route-a not found")
	}
	if len(m.Fallbacks) != 2 || m.Fallbacks[0] != "route-b" || m.Fallbacks[1] != "a/dynamic-model" {
		t.Fatalf("fallbacks = %v", m.Fallbacks)
	}
	if len(m.ContextWindowFallbacks) != 1 || m.ContextWindowFallbacks[0] != "route-long" {
		t.Fatalf("context_window_fallbacks = %v", m.ContextWindowFallbacks)
	}
	if m.EffectiveFallbackStrategy() != FallbackStrategyQuota {
		t.Fatalf("strategy = %q, want quota", m.EffectiveFallbackStrategy())
	}
	if !m.StickySession || m.EffectiveStickySessionTTL() != 600 {
		t.Fatalf("sticky = %v ttl=%v", m.StickySession, m.EffectiveStickySessionTTL())
	}
	if !m.FallbackOnFirstByteTimeout {
		t.Fatalf("expected fallback_on_first_byte_timeout=true")
	}
	mb, _, ok := cfg.LookupModel("route-b")
	if !ok {
		t.Fatalf("route-b not found")
	}
	if mb.FallbackStrategy != "" || mb.EffectiveFallbackStrategy() != FallbackStrategyOrdered {
		t.Fatalf("ordered should canonicalize to empty, got %q", mb.FallbackStrategy)
	}
}

func TestModelFallbacksConfigRejectsInvalid(t *testing.T) {
	base := `
[server]
auth_mode = "none"
allow_dynamic_routes = false

[providers.p1]
dialect = "openai-chat"
base_url = "https://p1.example.invalid/v1"
api_key = "k1"
`
	cases := []struct {
		name    string
		extra   string
		wantSub string
	}{
		{
			name: "self reference",
			extra: `
[[models]]
name = "a"
provider = "p1"
model = "m1"
fallbacks = ["a"]
`,
			wantSub: "cannot fall back to itself",
		},
		{
			name: "self reference via alias",
			extra: `
[[models]]
name = "a"
provider = "p1"
model = "m1"
aliases = ["a-alias"]
fallbacks = ["a-alias"]
`,
			wantSub: "own alias",
		},
		{
			name: "two-node cycle",
			extra: `
[[models]]
name = "a"
provider = "p1"
model = "m1"
fallbacks = ["b"]

[[models]]
name = "b"
provider = "p1"
model = "m2"
fallbacks = ["a"]
`,
			wantSub: "cycle",
		},
		{
			name: "three-node cycle across fallbacks and context_window_fallbacks",
			extra: `
[[models]]
name = "a"
provider = "p1"
model = "m1"
fallbacks = ["b"]

[[models]]
name = "b"
provider = "p1"
model = "m2"
context_window_fallbacks = ["c"]

[[models]]
name = "c"
provider = "p1"
model = "m3"
fallbacks = ["a"]
`,
			wantSub: "cycle",
		},
		{
			name: "unknown static target",
			extra: `
[[models]]
name = "a"
provider = "p1"
model = "m1"
fallbacks = ["missing-route"]
`,
			wantSub: "unknown fallback target",
		},
		{
			name: "disabled target",
			extra: `
[[models]]
name = "a"
provider = "p1"
model = "m1"
fallbacks = ["b"]

[[models]]
name = "b"
provider = "p1"
model = "m2"
enabled = false
`,
			wantSub: "disabled route",
		},
		{
			name: "alias target rejected",
			extra: `
[[models]]
name = "a"
provider = "p1"
model = "m1"
fallbacks = ["my-alias"]

[[models]]
name = "b"
provider = "p1"
model = "m2"

[aliases.global]
my-alias = "b"
`,
			wantSub: "[aliases]",
		},
		{
			name: "duplicate target",
			extra: `
[[models]]
name = "a"
provider = "p1"
model = "m1"
fallbacks = ["b", "b"]

[[models]]
name = "b"
provider = "p1"
model = "m2"
`,
			wantSub: "duplicate fallback target",
		},
		{
			name: "bad fallback_strategy",
			extra: `
[[models]]
name = "a"
provider = "p1"
model = "m1"
fallback_strategy = "random"
`,
			wantSub: "fallback_strategy",
		},
		{
			name: "sticky_session_ttl without sticky_session",
			extra: `
[[models]]
name = "a"
provider = "p1"
model = "m1"
sticky_session_ttl = 300
`,
			wantSub: "requires sticky_session = true",
		},
		{
			name: "non-positive sticky_session_ttl",
			extra: `
[[models]]
name = "a"
provider = "p1"
model = "m1"
sticky_session = true
sticky_session_ttl = 0
`,
			wantSub: "sticky_session_ttl",
		},
		{
			name: "unknown model key still rejected",
			extra: `
[[models]]
name = "a"
provider = "p1"
model = "m1"
unknown_fallback_knob = true
`,
			wantSub: "unsupported key",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadTestTOML(t, base+tc.extra)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantSub)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantSub)
			}
		})
	}
}

func TestModelFallbacksAllowUnknownWithDiscoverySource(t *testing.T) {
	toml := `
[server]
auth_mode = "none"
allow_dynamic_routes = false

[providers.cliproxyapi]
base_url = "http://127.0.0.1:8317/v1"
api_key = "proxy-key"

[providers.direct]
dialect = "openai-chat"
base_url = "https://direct.example.invalid/v1"
api_key = "k"

[[models]]
name = "primary"
provider = "direct"
model = "m1"
fallbacks = ["discovered-later"]
`
	if _, err := loadTestTOML(t, toml); err != nil {
		t.Fatalf("expected discovery-backed config to allow runtime-discovered fallback target, got: %v", err)
	}
}
