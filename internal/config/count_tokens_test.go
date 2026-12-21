package config

import (
	"fmt"
	"strings"
	"testing"
)

func TestCountTokensSupportedDialects(t *testing.T) {
	for _, dialect := range []string{DialectAnthropic, DialectOpenAIResponses, DialectGemini} {
		for _, val := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/%v", dialect, val), func(t *testing.T) {
				body := fmt.Sprintf(`
[server]
auth_mode = "none"
[providers.up]
dialect = %q
base_url = "https://up.example/v1"
count_tokens = %v
[[models]]
name = "m"
provider = "up"
model = "x"
`, dialect, val)
				cfg, err := Load(writeCfg(t, body))
				if err != nil {
					t.Fatalf("dialect=%s count_tokens=%v must load: %v", dialect, val, err)
				}
				p := cfg.Providers["up"]
				if p.CountTokens == nil || *p.CountTokens != val {
					t.Fatalf("dialect=%s count_tokens=%v got %v", dialect, val, p.CountTokens)
				}
			})
		}
	}
}

func TestCountTokensChatStillRejectedWhenTrue(t *testing.T) {
	bodyTrue := `
[server]
auth_mode = "none"
[providers.up]
dialect = "openai-chat"
base_url = "https://up.example/v1"
count_tokens = true
[[models]]
name = "m"
provider = "up"
model = "x"
`
	if _, err := Load(writeCfg(t, bodyTrue)); err == nil {
		t.Fatal("openai-chat with count_tokens = true must fail startup")
	} else if !strings.Contains(err.Error(), "count_tokens") {
		t.Fatalf("error should mention count_tokens: %v", err)
	}

	// Explicit false on openai-chat remains accepted as a hard disable.
	bodyFalse := strings.Replace(bodyTrue, "count_tokens = true", "count_tokens = false", 1)
	cfg, err := Load(writeCfg(t, bodyFalse))
	if err != nil {
		t.Fatalf("openai-chat with count_tokens = false must load: %v", err)
	}
	if cfg.Providers["up"].CountTokens == nil || *cfg.Providers["up"].CountTokens {
		t.Fatalf("expected explicit false, got %v", cfg.Providers["up"].CountTokens)
	}
}

func TestCountTokensOmittedStaysNil(t *testing.T) {
	for _, dialect := range []string{DialectAnthropic, DialectOpenAIResponses, DialectGemini, DialectOpenAIChat} {
		body := fmt.Sprintf(`
[server]
auth_mode = "none"
[providers.up]
dialect = %q
base_url = "https://up.example/v1"
[[models]]
name = "m"
provider = "up"
model = "x"
`, dialect)
		cfg, err := Load(writeCfg(t, body))
		if err != nil {
			t.Fatalf("dialect=%s omitted count_tokens must load: %v", dialect, err)
		}
		if cfg.Providers["up"].CountTokens != nil {
			t.Fatalf("dialect=%s omitted count_tokens must be nil", dialect)
		}
	}
}
