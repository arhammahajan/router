package discovery

import (
	"os"
	"testing"
)

func betaIdentityCfg(t *testing.T, dir, provExtra, llamaExtra string) string {
	t.Helper()
	path := dir + "/router.toml"
	body := `
[server]
[retry]
[providers.up]
dialect = "anthropic"
base_url = "http://127.0.0.1:9"
api_key = "secret-key-1"
` + provExtra + `
[[models]]
name = "a"
provider = "up"
[providers.llama_cpp]
servers = [{ url = "http://127.0.0.1:9931" }]
` + llamaExtra + `
[discovery_cache]
path = "` + dir + `/cache.json"
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestAnthropicBetaCacheIdentity(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("MODEL_ROUTER_API_KEYS", "")
	t.Setenv("MODEL_ROUTER_API_KEY", "")

	baseCfg := mustLoadCfg(t, betaIdentityCfg(t, dir, "", ""))
	baseline := cacheIdentity(baseCfg)

	// Explicit passthrough preserves baseline identity.
	passCfg := mustLoadCfg(t, betaIdentityCfg(t, t.TempDir(), "anthropic_beta = \"passthrough\"\n", "anthropic_beta = \"passthrough\"\n"))
	if got := cacheIdentity(passCfg); got != baseline {
		t.Fatal("explicit anthropic_beta = \"passthrough\" must preserve baseline identity")
	}

	// Non-default modes rotate identity on static and local providers.
	dropCfg := mustLoadCfg(t, betaIdentityCfg(t, t.TempDir(), "anthropic_beta = \"drop\"\n", ""))
	if got := cacheIdentity(dropCfg); got == baseline {
		t.Fatal("anthropic_beta = \"drop\" on static provider must rotate identity")
	}

	allowCfg1 := mustLoadCfg(t, betaIdentityCfg(t, t.TempDir(), "anthropic_beta = \"allowlist\"\nanthropic_beta_allow = [\"beta-a\"]\n", ""))
	allowCfg2 := mustLoadCfg(t, betaIdentityCfg(t, t.TempDir(), "anthropic_beta = \"allowlist\"\nanthropic_beta_allow = [\"beta-b\"]\n", ""))
	if cacheIdentity(allowCfg1) == baseline || cacheIdentity(allowCfg1) == cacheIdentity(allowCfg2) {
		t.Fatal("distinct anthropic_beta_allow lists must rotate identity")
	}

	llamaDropCfg := mustLoadCfg(t, betaIdentityCfg(t, t.TempDir(), "", "anthropic_beta = \"drop\"\n"))
	if got := cacheIdentity(llamaDropCfg); got == baseline {
		t.Fatal("anthropic_beta = \"drop\" on local fleet must rotate identity")
	}
}
