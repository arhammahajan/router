// Package config bifrost support: the optional [providers.bifrost]
// table that wraps an upstream Bifrost gateway endpoint.
package config

import (
	"strings"

	"github.com/arhammahajan/router/internal/provider"
)

// Bifrost constants re-exported from internal/provider.
const (
	BifrostProviderName          = provider.BifrostProviderName
	DefaultBifrostBaseURL        = provider.DefaultBifrostBaseURL
	DefaultBifrostRefreshSeconds = provider.DefaultBifrostRefreshSeconds
	DefaultBifrostProbeTimeout   = provider.DefaultBifrostProbeTimeout
)

// BifrostConfig is an alias for provider.BifrostSpec.
type BifrostConfig = provider.BifrostSpec

// BifrostProvider returns the generated trusted provider, or nil when
// [providers.bifrost] is absent.
func (c *Config) BifrostProvider() *Provider {
	if c == nil || c.Bifrost == nil {
		return nil
	}
	return c.Bifrost.Provider()
}

// bifrostCatalog supplies trusted discovery settings for the existing catalog
// worker from a validated BifrostConfig.
func bifrostCatalog(bf *BifrostConfig, providers map[string]*Provider) (*Catalog, error) {
	headers := map[string]any{}
	for k, v := range bf.Headers {
		headers[k] = v
	}
	if key := strings.TrimSpace(bf.APIKey); key != "" {
		headers["Authorization"] = "Bearer " + key
	}
	timeout := bf.ProbeTimeout
	if timeout <= 0 {
		timeout = DefaultBifrostProbeTimeout
	}
	return fillCatalog(map[string]any{
		"url":             bf.BaseURL + "/models",
		"timeout":         timeout,
		"refresh_seconds": bf.RefreshSeconds,
		"headers":         headers,
		"rules":           []any{map[string]any{"match": "^", "provider": BifrostProviderName}},
	}, providers)
}
