package config

import (
	"reflect"
	"strings"
	"testing"

	"github.com/arhammahajan/router/internal/provider"
)

func bifrostMinimal(extra string) string {
	return `
[server]
auth_mode = "none"
allow_dynamic_routes = true
[retry]
max_attempts = 1
` + extra
}

func TestBifrostDefaults(t *testing.T) {
	cfg, err := Load(writeCfg(t, bifrostMinimal("[providers.bifrost]\n")))
	if err != nil {
		t.Fatalf("bare [providers.bifrost] must load with defaults: %v", err)
	}
	if cfg.Bifrost == nil {
		t.Fatal("Bifrost must be present")
	}
	if cfg.Bifrost.BaseURL != DefaultBifrostBaseURL {
		t.Fatalf("default base_url = %q, want %q", cfg.Bifrost.BaseURL, DefaultBifrostBaseURL)
	}
	p := cfg.BifrostProvider()
	if p == nil || p.Name != BifrostProviderName || p.Kind != provider.KindBifrost || p.DefaultDialect != DialectOpenAIChat {
		t.Fatalf("generated provider wrong: %+v", p)
	}
	if p.BaseURL != DefaultBifrostBaseURL || p.LitellmProvider != "openai" || p.AuthHeader != "" {
		t.Fatalf("generated provider endpoint/auth wrong: %+v", p)
	}
	if want := []string{DialectOpenAIChat}; !reflect.DeepEqual(p.SupportedDialects, want) {
		t.Fatalf("default SupportedDialects = %v, want %v", p.SupportedDialects, want)
	}
	if cfg.Catalog == nil || cfg.Catalog.RefreshSeconds != DefaultBifrostRefreshSeconds {
		t.Fatalf("default bifrost catalog refresh = %+v, want %v", cfg.Catalog, DefaultBifrostRefreshSeconds)
	}
	if cfg.Catalog.Timeout != DefaultBifrostProbeTimeout {
		t.Fatalf("default bifrost catalog timeout = %v, want %v", cfg.Catalog.Timeout, DefaultBifrostProbeTimeout)
	}
	if cfg.Catalog.URL != DefaultBifrostBaseURL+"/models" {
		t.Fatalf("default bifrost catalog url = %q, want %q", cfg.Catalog.URL, DefaultBifrostBaseURL+"/models")
	}
	if _, ok := cfg.Providers[BifrostProviderName]; !ok {
		t.Fatal("generated provider must be present in Providers")
	}
}

func TestBifrostPassthroughAndAuthHeader(t *testing.T) {
	body := bifrostMinimal("[providers.bifrost]\npassthrough = true\nprobe_timeout = 12\ntimeout = 120\n")
	cfg, err := Load(writeCfg(t, body))
	if err != nil {
		t.Fatalf("passthrough config must load: %v", err)
	}
	p := cfg.Providers[BifrostProviderName]
	want := []string{DialectOpenAIChat, DialectOpenAIResponses, DialectAnthropic}
	if !reflect.DeepEqual(p.SupportedDialects, want) {
		t.Fatalf("SupportedDialects = %v, want %v", p.SupportedDialects, want)
	}
	if p.AuthHeader != "" {
		t.Fatalf("AuthHeader must stay empty by default, got %q", p.AuthHeader)
	}
	if p.Timeout != 120 {
		t.Fatalf("Timeout = %v, want 120", p.Timeout)
	}
	if cfg.Catalog.Timeout != 12 {
		t.Fatalf("Catalog.Timeout = %v, want 12", cfg.Catalog.Timeout)
	}

	bodyBearer := bifrostMinimal("[providers.bifrost]\npassthrough = true\nauth_header = \"bearer\"\n")
	cfgBearer, err := Load(writeCfg(t, bodyBearer))
	if err != nil {
		t.Fatalf("explicit auth_header config must load: %v", err)
	}
	if cfgBearer.Providers[BifrostProviderName].AuthHeader != "bearer" {
		t.Fatalf("AuthHeader = %q, want bearer", cfgBearer.Providers[BifrostProviderName].AuthHeader)
	}
}

func TestBifrostContract(t *testing.T) {
	t.Setenv("BIFROST_API_KEY", "bifrost-secret")
	body := bifrostMinimal("[providers.bifrost]\nbase_url = \"http://127.0.0.1:8080/v1\"\napi_key = \"${BIFROST_API_KEY}\"\n")
	cfg, err := Load(writeCfg(t, body))
	if err != nil {
		t.Fatalf("contract load: %v", err)
	}
	if cfg.Bifrost.BaseURL != "http://127.0.0.1:8080/v1" {
		t.Fatalf("base_url = %q", cfg.Bifrost.BaseURL)
	}
	if cfg.Bifrost.APIKey != "bifrost-secret" {
		t.Fatalf("api_key not resolved: %q", cfg.Bifrost.APIKey)
	}
	if cfg.BifrostProvider().EffectiveKey() != "bifrost-secret" {
		t.Fatalf("effective key wrong: %q", cfg.BifrostProvider().EffectiveKey())
	}
	if cfg.Catalog.Headers["Authorization"] != "Bearer bifrost-secret" {
		t.Fatalf("catalog Authorization header = %q, want Bearer bifrost-secret", cfg.Catalog.Headers["Authorization"])
	}
}

func TestBifrostExplicitRouteKeepsDialectOverride(t *testing.T) {
	body := bifrostMinimal(`
[providers.bifrost]
base_url = "http://127.0.0.1:8080/v1"
[[models]]
name = "claude-route"
provider = "bifrost"
model = "anthropic/claude-sonnet-4-20250514"
dialect = "anthropic"
[[models]]
name = "gemini-route"
provider = "bifrost"
model = "gemini/gemini-2.5-pro"
dialect = "gemini"
`)
	cfg, err := Load(writeCfg(t, body))
	if err != nil {
		t.Fatalf("explicit route on generated provider must load: %v", err)
	}
	m, p, ok := cfg.LookupModel("claude-route")
	if !ok {
		t.Fatal("explicit claude-route missing")
	}
	if m.Upstream != "anthropic/claude-sonnet-4-20250514" {
		t.Fatalf("opaque upstream lost: %+v", m)
	}
	if got := m.EffectiveDialect(p); got != DialectAnthropic {
		t.Fatalf("translation override lost: %q", got)
	}
	if p.DefaultDialect != DialectOpenAIChat {
		t.Fatalf("provider dialect must stay openai-chat, got %q", p.DefaultDialect)
	}

	mg, pg, ok := cfg.LookupModel("gemini-route")
	if !ok {
		t.Fatal("explicit gemini-route missing")
	}
	if got := mg.EffectiveDialect(pg); got != DialectGemini {
		t.Fatalf("gemini dialect override lost: %q", got)
	}
}

func TestBifrostRejectsTopLevelTable(t *testing.T) {
	body := bifrostMinimal("[bifrost]\n")
	_, err := Load(writeCfg(t, body))
	if err == nil {
		t.Fatal("top-level [bifrost] must be rejected")
	}
	if !strings.Contains(err.Error(), "providers.bifrost") {
		t.Fatalf("expected migration hint to [providers.bifrost], got: %v", err)
	}
}

func TestBifrostRejectsCatalogCombination(t *testing.T) {
	body := bifrostMinimal("[providers.bifrost]\n[catalog]\nurl = \"http://127.0.0.1:9\"\nmodel_providers = { m = \"bifrost\" }\n")
	_, err := Load(writeCfg(t, body))
	if err == nil {
		t.Fatal("[catalog] with [providers.bifrost] must fail (shared layer)")
	}
	if !strings.Contains(err.Error(), "providers.bifrost and [catalog] cannot be combined") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestBifrostRejectsCLIProxyAPICombination(t *testing.T) {
	body := bifrostMinimal("[providers.cliproxyapi]\n[providers.bifrost]\n")
	_, err := Load(writeCfg(t, body))
	if err == nil {
		t.Fatal("[providers.cliproxyapi] with [providers.bifrost] must fail (shared layer)")
	}
	if !strings.Contains(err.Error(), "providers.cliproxyapi and providers.bifrost cannot be combined") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestBifrostRejectsBadBaseURL(t *testing.T) {
	for _, u := range []string{"ftp://x/v1", "http://user:pass@h/v1", "http://h/v1?x=1", ""} {
		body := bifrostMinimal("[providers.bifrost]\nbase_url = \"" + u + "\"\n")
		if _, err := Load(writeCfg(t, body)); err == nil {
			t.Fatalf("bad base_url %q must fail", u)
		} else if strings.Contains(err.Error(), "pass") {
			t.Fatalf("error echoes secret: %v", err)
		}
	}
}

func TestBifrostConfigPathOptional(t *testing.T) {
	cfg, err := Load(writeCfg(t, bifrostMinimal("[providers.bifrost]\nconfig_path = \"/tmp/bifrost.json\"\n")))
	if err != nil {
		t.Fatalf("config_path must be accepted: %v", err)
	}
	if cfg.Bifrost.ConfigPath != "/tmp/bifrost.json" {
		t.Fatalf("config_path lost: %q", cfg.Bifrost.ConfigPath)
	}
	cfg, err = Load(writeCfg(t, bifrostMinimal("[providers.bifrost]\n")))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Bifrost.ConfigPath != "" {
		t.Fatalf("omitted config_path must stay empty: %q", cfg.Bifrost.ConfigPath)
	}
}

func TestBifrostCompatibility(t *testing.T) {
	cfg, err := Load(writeCfg(t, bifrostMinimal("[providers.bifrost]\ncompatibility = \"lossy\"\n")))
	if err != nil {
		t.Fatalf("compatibility=lossy must be accepted: %v", err)
	}
	p := cfg.BifrostProvider()
	if !p.Lossy || p.CompatibilityRaw != "lossy" {
		t.Fatalf("provider lossy=%v raw=%q, want true/lossy", p.Lossy, p.CompatibilityRaw)
	}
	cfg, err = Load(writeCfg(t, bifrostMinimal("[providers.bifrost]\ncompatibility = \"strict\"\n")))
	if err != nil {
		t.Fatalf("compatibility=strict must be accepted: %v", err)
	}
	if cfg.BifrostProvider().Lossy || cfg.BifrostProvider().CompatibilityRaw != "strict" {
		t.Fatalf("strict must leave Lossy=false")
	}
	if _, err := Load(writeCfg(t, bifrostMinimal("[providers.bifrost]\ncompatibility = \"invalid\"\n"))); err == nil {
		t.Fatal("invalid compatibility must fail")
	}
}

func TestBifrostRefreshSeconds(t *testing.T) {
	cfg, err := Load(writeCfg(t, bifrostMinimal("[providers.bifrost]\nrefresh_seconds = 60\n")))
	if err != nil {
		t.Fatalf("refresh_seconds=60 must load: %v", err)
	}
	if cfg.Bifrost.RefreshSeconds != 60 || cfg.Catalog == nil || cfg.Catalog.RefreshSeconds != 60 {
		t.Fatalf("refresh_seconds = %v / catalog=%+v, want 60", cfg.Bifrost.RefreshSeconds, cfg.Catalog)
	}

	cfg, err = Load(writeCfg(t, bifrostMinimal("[providers.bifrost]\nrefresh_seconds = 0\n")))
	if err != nil {
		t.Fatalf("refresh_seconds=0 must load: %v", err)
	}
	if cfg.Bifrost.RefreshSeconds != 0 || cfg.Catalog == nil || cfg.Catalog.RefreshSeconds != 0 {
		t.Fatalf("refresh_seconds = %v / catalog=%+v, want 0", cfg.Bifrost.RefreshSeconds, cfg.Catalog)
	}

	if _, err := Load(writeCfg(t, bifrostMinimal("[providers.bifrost]\nrefresh_seconds = -1\n"))); err == nil {
		t.Fatal("negative refresh_seconds must fail")
	}
}

func TestBifrostConfigSecretsRedaction(t *testing.T) {
	cfg := &Config{
		Bifrost: &BifrostConfig{
			BaseURL: "http://u:url-pass@127.0.0.1:8080/v1?token=query-tok",
			APIKey:  "bf-api-secret",
			Headers: map[string]string{"X-Bifrost-Key": "Bearer bf-hdr-tok"},
		},
	}
	secrets := ConfigSecrets(cfg)
	has := func(want string) bool {
		for _, s := range secrets {
			if s == want {
				return true
			}
		}
		return false
	}
	for _, want := range []string{"bf-api-secret", "url-pass", "query-tok", "Bearer bf-hdr-tok", "bf-hdr-tok"} {
		if !has(want) {
			t.Fatalf("ConfigSecrets missing %q: got %v", want, secrets)
		}
	}
}
