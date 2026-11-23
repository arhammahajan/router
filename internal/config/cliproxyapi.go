// Package config cliproxyapi support: the optional [cliproxyapi] table that
// wraps an upstream CLIProxyAPI OpenAI-compatible endpoint.
//
// Contract (agreed across workers):
//
//	[cliproxyapi]
//	base_url = "http://127.0.0.1:8317/v1"
//	api_key = "${CLIPROXYAPI_API_KEY}"
//	config_path = "" (optional path to the embedded SDK YAML config owned by
//	the SDK-lifecycle worker)
//
// Design: one generated trusted provider named "cliproxyapi" using the
// OpenAI Chat dialect. Proxy /v1/models IDs are routed as opaque IDs
// (including slash-prefixed IDs such as opencode-go/...): no upstream
// dialect is guessed, and no OpenCode-native routing is hardcoded. Explicit
// [[models]] dialect overrides keep selecting the protocol-translation
// bridges, and [llama_cpp] local behavior is untouched.
//
// Reuse note: proxy discovery reuses the catalog route layer
// ([]router.CatalogEntry staged via Registry.CommitCatalog) instead of a
// separate router backend. The proxy /v1/models row shape matches the
// catalog row shape (string or {"id","metadata"}), the single trusted
// provider supplies the dialect, and precedence (explicit > llama >
// catalog/proxy) is unchanged. A separate backend would duplicate the
// immutable-snapshot merge for no new semantics.
package config

import (
	"fmt"
	"strings"
)

// CLIProxyAPIProviderName is the single generated provider name. It is
// reserved: an explicit [providers.cliproxyapi] is a startup error.
const CLIProxyAPIProviderName = "cliproxyapi"

// DefaultCLIProxyAPIBaseURL is the conventional local CLIProxyAPI endpoint.
// It keeps a bare [cliproxyapi] table (or one with only credentials)
// usable without repeating the loopback address.
const DefaultCLIProxyAPIBaseURL = "http://127.0.0.1:8317/v1"

// CLIProxyAPIConfig is the validated [cliproxyapi] table. BaseURL is the
// normalized OpenAI-compatible base (no trailing slash, no userinfo/query
// /fragment). APIKey is resolved but raw (stripped at use; "" means
// unauthenticated). ConfigPath is the optional embedded SDK YAML config
// path owned by the SDK-lifecycle worker; model-router never reads it here.
type CLIProxyAPIConfig struct {
	BaseURL    string
	APIKey     string
	ConfigPath string
}

// Provider builds the trusted generated provider from config only: no I/O,
// no payload input. The dialect is always OpenAI Chat; translation to other
// wire protocols happens only through explicit [[models]] dialect overrides,
// never by guessing from discovered IDs.
func (c *CLIProxyAPIConfig) Provider() *Provider {
	if c == nil {
		return nil
	}
	return &Provider{
		Name:             CLIProxyAPIProviderName,
		Dialect:          DialectOpenAIChat,
		BaseURL:          c.BaseURL,
		APIKey:           c.APIKey,
		Headers:          map[string]string{},
		Timeout:          DefaultProviderTimeout,
		LitellmProvider:  "openai",
		CompatibilityRaw: "",
	}
}

// CLIProxyProvider returns the generated trusted provider, or nil when
// [cliproxyapi] is absent.
func (c *Config) CLIProxyProvider() *Provider {
	if c == nil || c.CLIProxyAPI == nil {
		return nil
	}
	return c.CLIProxyAPI.Provider()
}

var cliproxyAPIKeys = map[string]bool{
	"base_url": true, "api_key": true, "api_key_env": true,
	"api_key_file": true, "config_path": true,
}

func fillCLIProxyAPI(tab map[string]any) (*CLIProxyAPIConfig, error) {
	const where = "cliproxyapi"
	if err := rejectUnknown(tab, cliproxyAPIKeys, where,
		" (supported: base_url, api_key/api_key_env/api_key_file, config_path)"); err != nil {
		return nil, err
	}
	base := DefaultCLIProxyAPIBaseURL
	if v, ok := tab["base_url"]; ok {
		s, ok := asString(v)
		if !ok || strings.TrimSpace(s) == "" {
			return nil, fmt.Errorf("%s: 'base_url' must be a non-empty string", where)
		}
		normalized, err := normalizeBaseURL(strings.TrimSpace(s))
		if err != nil {
			return nil, fmt.Errorf("%s: %v", where, err)
		}
		base = normalized
	}
	key, err := resolveCredential(where, tab)
	if err != nil {
		return nil, err
	}
	configPath := ""
	if v, ok := tab["config_path"]; ok {
		s, ok := asString(v)
		if !ok {
			return nil, fmt.Errorf("%s: 'config_path' must be a string", where)
		}
		configPath = strings.TrimSpace(s)
	}
	return &CLIProxyAPIConfig{BaseURL: base, APIKey: key, ConfigPath: configPath}, nil
}
