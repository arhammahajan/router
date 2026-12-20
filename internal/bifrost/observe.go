package bifrost

import (
	"strings"

	"github.com/maximhq/bifrost/core/schemas"
)

// ProviderSnapshot is a secret-free metadata summary of one upstream provider
// configured in embedded Bifrost. It never contains API keys, raw base URLs,
// custom headers, or credentials.
type ProviderSnapshot struct {
	Name          string `json:"name"`
	TotalKeys     int    `json:"total_keys"`
	ActiveKeys    int    `json:"active_keys"`
	ModelCount    int    `json:"model_count"`
	Concurrency   int    `json:"concurrency"`
	BufferSize    int    `json:"buffer_size"`
	CustomBaseURL bool   `json:"custom_base_url"`
	Running       bool   `json:"running"`
}

// providerSnapshotSource is an optional read-only interface implemented by
// *embeddedService so Manager can expose provider metadata without breaking
// fake-builder tests.
type providerSnapshotSource interface {
	ProviderSnapshots() []ProviderSnapshot
}

var _ providerSnapshotSource = (*embeddedService)(nil)

// ProviderSnapshots returns a secret-free snapshot of every upstream provider
// configured in the embedded Bifrost account.
func (s *embeddedService) ProviderSnapshots() []ProviderSnapshot {
	if s == nil || s.account == nil {
		return nil
	}
	return s.account.providerSnapshots(s.isRunning())
}

func (a *fileAccount) providerSnapshots(running bool) []ProviderSnapshot {
	if a == nil || len(a.providerOrder) == 0 {
		return nil
	}
	out := make([]ProviderSnapshot, 0, len(a.providerOrder))
	for _, pKey := range a.providerOrder {
		keys := a.keys[pKey]
		cfg := a.configs[pKey]

		active := 0
		for _, k := range keys {
			if isKeyActive(k) {
				active++
			}
		}

		snap := ProviderSnapshot{
			Name:       string(pKey),
			TotalKeys:  len(keys),
			ActiveKeys: active,
			ModelCount: countDistinctModels(keys),
			Running:    running,
		}
		if cfg != nil {
			snap.Concurrency = cfg.ConcurrencyAndBufferSize.Concurrency
			snap.BufferSize = cfg.ConcurrencyAndBufferSize.BufferSize
			snap.CustomBaseURL = strings.TrimSpace(cfg.NetworkConfig.BaseURL) != ""
		}
		out = append(out, snap)
	}
	return out
}

func isKeyActive(k schemas.Key) bool {
	if k.Enabled != nil && !*k.Enabled {
		return false
	}
	if k.Weight < 0 {
		return false
	}
	return keyHasCredentialsOrConfig(k)
}

func keyHasCredentialsOrConfig(k schemas.Key) bool {
	if k.Value.IsFromSecret() {
		if k.Value.IsSet() {
			return true
		}
	} else if strings.TrimSpace(k.Value.Val) != "" {
		return true
	}
	return k.AzureKeyConfig != nil ||
		k.VertexKeyConfig != nil ||
		k.BedrockKeyConfig != nil ||
		k.BedrockMantleKeyConfig != nil ||
		k.SageMakerKeyConfig != nil ||
		k.VLLMKeyConfig != nil ||
		k.ReplicateKeyConfig != nil ||
		k.OllamaKeyConfig != nil ||
		k.SGLKeyConfig != nil ||
		k.DatabricksKeyConfig != nil ||
		k.CloudflareKeyConfig != nil ||
		k.AnthropicKeyConfig != nil ||
		k.OAuthKeyConfig != nil
}

func countDistinctModels(keys []schemas.Key) int {
	if len(keys) == 0 {
		return 0
	}
	models := make(map[string]struct{})
	for _, k := range keys {
		if k.Models.IsUnrestricted() {
			return 0
		}
		for _, m := range k.Models {
			m = strings.TrimSpace(m)
			if m == "" {
				continue
			}
			if m == "*" {
				return 0
			}
			models[m] = struct{}{}
		}
	}
	return len(models)
}
