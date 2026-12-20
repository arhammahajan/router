package config

import (
	"strings"
	"testing"
)

const aliasBase = `
[server]
auth_mode = "none"
allow_dynamic_routes = false

[retry]
max_attempts = 1

[providers.up]
dialect = "anthropic"
base_url = "https://api.anthropic.com"
api_key = "k"

[[models]]
name = "claude-haiku"
provider = "up"
model = "claude-haiku-4-5"
aliases = ["haiku"]
`

func TestAliasesParseAndLookup(t *testing.T) {
	cfg, err := Load(writeCfg(t, aliasBase+`
[aliases.global]
sonnet = "opencode-go/claude-sonnet-4-5"
fast = "claude-haiku"

[aliases.anthropic]
"claude-sonnet-4-5" = "  opencode-go/claude-sonnet-4-5  "
fast = "opencode-go/glm-4.6"

[aliases.openai-responses]
"gpt-5-codex" = "opencode-go/gpt-5-codex"

[aliases.gemini]
`))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	a := cfg.Aliases
	if a.Len() != 5 {
		t.Fatalf("want 5 aliases, got %d: %+v", a.Len(), a.Scopes)
	}
	if _, ok := a.Scopes[DialectGemini]; ok {
		t.Fatal("empty scope must not be retained")
	}
	if got := a.ScopeNames(); strings.Join(got, ",") != "global,openai-responses,anthropic" {
		t.Fatalf("scope order: %v", got)
	}
	cases := []struct {
		ingress, name, target, scope string
		ok                           bool
	}{
		{DialectOpenAIChat, "sonnet", "opencode-go/claude-sonnet-4-5", AliasScopeGlobal, true},
		{DialectAnthropic, "sonnet", "opencode-go/claude-sonnet-4-5", AliasScopeGlobal, true},
		// Ingress scope overrides global for the same name.
		{DialectAnthropic, "fast", "opencode-go/glm-4.6", DialectAnthropic, true},
		{DialectOpenAIChat, "fast", "claude-haiku", AliasScopeGlobal, true},
		// Targets are trimmed.
		{DialectAnthropic, "claude-sonnet-4-5", "opencode-go/claude-sonnet-4-5", DialectAnthropic, true},
		// Scoped aliases never leak to other ingresses.
		{DialectOpenAIChat, "claude-sonnet-4-5", "", "", false},
		{DialectAnthropic, "gpt-5-codex", "", "", false},
		{DialectOpenAIResponses, "gpt-5-codex", "opencode-go/gpt-5-codex", DialectOpenAIResponses, true},
		// Explicit [[models]] names are not aliases.
		{DialectOpenAIChat, "claude-haiku", "", "", false},
	}
	for _, c := range cases {
		target, scope, ok := a.Lookup(c.ingress, c.name)
		if ok != c.ok || target != c.target || scope != c.scope {
			t.Errorf("Lookup(%s, %s) = %q %q %v; want %q %q %v",
				c.ingress, c.name, target, scope, ok, c.target, c.scope, c.ok)
		}
	}
}

func TestAliasesAbsentOrEmptyIsNil(t *testing.T) {
	for _, body := range []string{aliasBase, aliasBase + "\n[aliases]\n", aliasBase + "\n[aliases.global]\n"} {
		cfg, err := Load(writeCfg(t, body))
		if err != nil {
			t.Fatalf("load: %v", err)
		}
		if cfg.Aliases != nil || cfg.Aliases.Len() != 0 {
			t.Fatalf("absent/empty [aliases] must be nil, got %+v", cfg.Aliases)
		}
		if _, _, ok := cfg.Aliases.Lookup(DialectOpenAIChat, "x"); ok {
			t.Fatal("nil aliases must never match")
		}
	}
}

func TestAliasesRejections(t *testing.T) {
	cases := []struct {
		name, body, want string
	}{
		{"unknown scope", "[aliases.openai]\nx = \"y\"", "aliases.openai: unknown scope"},
		{"bare alias at top", "[aliases]\nx = \"y\"", "use [aliases.global]"},
		{"scope not a table", "[aliases]\nglobal = [\"y\"]", "aliases.global: must be a table"},
		{"non-string target", "[aliases.global]\nx = 3", "target must be a non-empty string"},
		{"empty target", "[aliases.global]\nx = \"  \"", "target must be a non-empty string"},
		{"padded name", "[aliases.global]\n\" x\" = \"y\"", "without whitespace padding"},
		{"empty name", "[aliases.global]\n\"\" = \"y\"", "without whitespace padding"},
		{"self target", "[aliases.anthropic]\nx = \"x\"", "must not target itself"},
		{"collides with model name", "[aliases.global]\nclaude-haiku = \"y\"", "collides with an explicit [[models]]"},
		{"collides with model alias", "[aliases.gemini]\nhaiku = \"y\"", "collides with an explicit [[models]]"},
		{"chain in scope", "[aliases.global]\na = \"b\"\nb = \"claude-haiku\"", "is itself an alias"},
		{"chain across scopes", "[aliases.global]\na = \"claude-haiku\"\n[aliases.anthropic]\nb = \"a\"", "is itself an alias"},
		{"global targets scoped name", "[aliases.global]\na = \"b\"\n[aliases.anthropic]\nb = \"claude-haiku\"", "is itself an alias"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := Load(writeCfg(t, aliasBase+"\n"+c.body+"\n"))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("want error containing %q, got %v", c.want, err)
			}
		})
	}
}

func TestAliasesCloneIsDeep(t *testing.T) {
	a := &Aliases{Scopes: map[string]map[string]string{AliasScopeGlobal: {"x": "y"}}}
	cp := a.Clone()
	a.Scopes[AliasScopeGlobal]["x"] = "mutated"
	a.Scopes[DialectAnthropic] = map[string]string{"z": "w"}
	if cp.Scopes[AliasScopeGlobal]["x"] != "y" || cp.Len() != 1 {
		t.Fatalf("clone must not observe source mutation: %+v", cp.Scopes)
	}
	var nilA *Aliases
	if nilA.Clone() != nil {
		t.Fatal("nil clone must be nil")
	}
}
