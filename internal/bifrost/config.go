package bifrost

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/maximhq/bifrost/core/schemas"
)

var envPlaceholderRE = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// fileConfig mirrors Bifrost's standard config.json providers layout.
type fileConfig struct {
	Providers          map[string]providerFileConfig `json:"providers"`
	InitialPoolSize    int                           `json:"initial_pool_size,omitempty"`
	DropExcessRequests bool                          `json:"drop_excess_requests,omitempty"`
}

type providerFileConfig struct {
	Keys                     []schemas.Key                     `json:"keys"`
	NetworkConfig            *schemas.NetworkConfig            `json:"network_config,omitempty"`
	ConcurrencyAndBufferSize *schemas.ConcurrencyAndBufferSize `json:"concurrency_and_buffer_size,omitempty"`
	ProxyConfig              *schemas.ProxyConfig              `json:"proxy_config,omitempty"`
	SendBackRawRequest       bool                              `json:"send_back_raw_request,omitempty"`
	SendBackRawResponse      bool                              `json:"send_back_raw_response,omitempty"`
	StoreRawRequestResponse  bool                              `json:"store_raw_request_response,omitempty"`
	CustomProviderConfig     *schemas.CustomProviderConfig     `json:"custom_provider_config,omitempty"`
	OpenAIConfig             *schemas.OpenAIConfig             `json:"openai_config,omitempty"`
}

// fileAccount implements schemas.Account from a parsed Bifrost JSON file.
type fileAccount struct {
	providerOrder      []schemas.ModelProvider
	keys               map[schemas.ModelProvider][]schemas.Key
	configs            map[schemas.ModelProvider]*schemas.ProviderConfig
	initialPoolSize    int
	dropExcessRequests bool
}

var _ schemas.Account = (*fileAccount)(nil)

// loadAccount reads, resolves, validates, and normalizes a Bifrost JSON
// configuration file into an immutable schemas.Account implementation.
func loadAccount(configPath string) (*fileAccount, error) {
	raw, err := os.ReadFile(configPath)
	if err != nil {
		return nil, fmt.Errorf("bifrost: could not load embedded configuration: %w", err)
	}
	var fc fileConfig
	if err := json.Unmarshal(raw, &fc); err != nil {
		return nil, fmt.Errorf("bifrost: could not load embedded configuration: %w", err)
	}
	if fc.InitialPoolSize < 0 {
		return nil, fmt.Errorf("bifrost: initial_pool_size must not be negative")
	}

	names := make([]string, 0, len(fc.Providers))
	for name := range fc.Providers {
		names = append(names, name)
	}
	sort.Strings(names)

	acc := &fileAccount{
		providerOrder:      make([]schemas.ModelProvider, 0, len(names)),
		keys:               make(map[schemas.ModelProvider][]schemas.Key, len(names)),
		configs:            make(map[schemas.ModelProvider]*schemas.ProviderConfig, len(names)),
		initialPoolSize:    fc.InitialPoolSize,
		dropExcessRequests: fc.DropExcessRequests,
	}

	for _, rawName := range names {
		name := strings.TrimSpace(rawName)
		if name == "" {
			return nil, fmt.Errorf("bifrost: provider name must not be empty")
		}
		if name != rawName {
			return nil, fmt.Errorf("bifrost: provider name %q must not have leading or trailing whitespace", rawName)
		}
		pKey := schemas.ModelProvider(name)
		pCfg := fc.Providers[rawName]

		provCfg, err := normalizeProviderConfig(name, pCfg)
		if err != nil {
			return nil, err
		}
		keys, err := normalizeProviderKeys(pKey, pCfg.Keys)
		if err != nil {
			return nil, err
		}

		acc.providerOrder = append(acc.providerOrder, pKey)
		acc.configs[pKey] = provCfg
		acc.keys[pKey] = keys
	}

	return acc, nil
}

func normalizeProviderConfig(name string, in providerFileConfig) (*schemas.ProviderConfig, error) {
	netCfg := schemas.DefaultNetworkConfig
	if in.NetworkConfig != nil {
		netCfg = *in.NetworkConfig
		if in.NetworkConfig.ExtraHeaders != nil {
			netCfg.ExtraHeaders = make(map[string]string, len(in.NetworkConfig.ExtraHeaders))
			maps.Copy(netCfg.ExtraHeaders, in.NetworkConfig.ExtraHeaders)
		}
		if in.NetworkConfig.BetaHeaderOverrides != nil {
			netCfg.BetaHeaderOverrides = make(map[string]bool, len(in.NetworkConfig.BetaHeaderOverrides))
			maps.Copy(netCfg.BetaHeaderOverrides, in.NetworkConfig.BetaHeaderOverrides)
		}
	}

	if netCfg.BaseURL != "" {
		resolved, err := expandEnvString(netCfg.BaseURL, fmt.Sprintf("providers.%s.network_config.base_url", name))
		if err != nil {
			return nil, err
		}
		netCfg.BaseURL = resolved
	}
	for k, v := range netCfg.ExtraHeaders {
		resolved, err := expandEnvString(v, fmt.Sprintf("providers.%s.network_config.extra_headers.%s", name, k))
		if err != nil {
			return nil, err
		}
		netCfg.ExtraHeaders[k] = resolved
	}
	if err := resolveSecretVar(netCfg.CACertPEM, fmt.Sprintf("providers.%s.network_config.ca_cert_pem", name)); err != nil {
		return nil, err
	}

	concCfg := schemas.DefaultConcurrencyAndBufferSize
	if in.ConcurrencyAndBufferSize != nil {
		if in.ConcurrencyAndBufferSize.Concurrency < 0 || in.ConcurrencyAndBufferSize.BufferSize < 0 {
			return nil, fmt.Errorf("bifrost: providers.%s.concurrency_and_buffer_size values must not be negative", name)
		}
		concCfg = *in.ConcurrencyAndBufferSize
	}

	var proxyCfg *schemas.ProxyConfig
	if in.ProxyConfig != nil {
		pc := *in.ProxyConfig
		if err := resolveSecretVar(pc.URL, fmt.Sprintf("providers.%s.proxy_config.url", name)); err != nil {
			return nil, err
		}
		if err := resolveSecretVar(pc.Username, fmt.Sprintf("providers.%s.proxy_config.username", name)); err != nil {
			return nil, err
		}
		if err := resolveSecretVar(pc.Password, fmt.Sprintf("providers.%s.proxy_config.password", name)); err != nil {
			return nil, err
		}
		if err := resolveSecretVar(pc.CACertPEM, fmt.Sprintf("providers.%s.proxy_config.ca_cert_pem", name)); err != nil {
			return nil, err
		}
		proxyCfg = &pc
	}

	var customCfg *schemas.CustomProviderConfig
	if in.CustomProviderConfig != nil {
		cc := *in.CustomProviderConfig
		if strings.TrimSpace(string(cc.BaseProviderType)) == "" {
			return nil, fmt.Errorf("bifrost: providers.%s.custom_provider_config.base_provider_type is required", name)
		}
		cc.CustomProviderKey = name
		if in.CustomProviderConfig.AllowedRequests != nil {
			ar := *in.CustomProviderConfig.AllowedRequests
			cc.AllowedRequests = &ar
		}
		if in.CustomProviderConfig.RequestPathOverrides != nil {
			cc.RequestPathOverrides = make(map[schemas.RequestType]string, len(in.CustomProviderConfig.RequestPathOverrides))
			maps.Copy(cc.RequestPathOverrides, in.CustomProviderConfig.RequestPathOverrides)
		}
		customCfg = &cc
	}

	var openAICfg *schemas.OpenAIConfig
	if in.OpenAIConfig != nil {
		oc := *in.OpenAIConfig
		openAICfg = &oc
	}

	cfg := &schemas.ProviderConfig{
		NetworkConfig:            netCfg,
		ConcurrencyAndBufferSize: concCfg,
		ProxyConfig:              proxyCfg,
		SendBackRawRequest:       in.SendBackRawRequest,
		SendBackRawResponse:      in.SendBackRawResponse,
		StoreRawRequestResponse:  in.StoreRawRequestResponse,
		CustomProviderConfig:     customCfg,
		OpenAIConfig:             openAICfg,
	}
	cfg.CheckAndSetDefaults()
	return cfg, nil
}

func normalizeProviderKeys(providerKey schemas.ModelProvider, in []schemas.Key) ([]schemas.Key, error) {
	keys := make([]schemas.Key, len(in))
	for i, k := range in {
		if strings.TrimSpace(k.ID) == "" {
			k.ID = fmt.Sprintf("%s-key-%d", providerKey, i+1)
		}
		if strings.TrimSpace(k.Name) == "" {
			k.Name = k.ID
		}
		if k.Weight < 0 {
			return nil, fmt.Errorf("bifrost: providers.%s.keys[%d].weight must not be negative", providerKey, i)
		}
		if k.Weight == 0 {
			k.Weight = 1.0
		}
		if k.Models == nil {
			k.Models = schemas.WhiteList{"*"}
		}
		if err := k.Models.Validate(); err != nil {
			return nil, fmt.Errorf("bifrost: providers.%s.keys[%d].models: %w", providerKey, i, err)
		}
		if err := k.BlacklistedModels.Validate(); err != nil {
			return nil, fmt.Errorf("bifrost: providers.%s.keys[%d].blacklisted_models: %w", providerKey, i, err)
		}
		if err := k.Aliases.Validate(providerKey); err != nil {
			return nil, fmt.Errorf("bifrost: providers.%s.keys[%d].aliases: %w", providerKey, i, err)
		}

		prefix := fmt.Sprintf("providers.%s.keys[%d]", providerKey, i)
		if err := resolveKeySecrets(&k, prefix); err != nil {
			return nil, err
		}

		keys[i] = k
	}
	return keys, nil
}

func resolveKeySecrets(k *schemas.Key, prefix string) error {
	if err := resolveSecretVar(&k.Value, prefix+".value"); err != nil {
		return err
	}
	for aliasName, ac := range k.Aliases {
		aPrefix := fmt.Sprintf("%s.aliases.%s", prefix, aliasName)
		if err := resolveSecretVar(ac.Region, aPrefix+".region"); err != nil {
			return err
		}
		if err := resolveSecretVar(ac.ProjectID, aPrefix+".project_id"); err != nil {
			return err
		}
		if ac.AzureAliasCfg != nil {
			if err := resolveSecretVar(ac.AzureAliasCfg.Endpoint, aPrefix+".endpoint"); err != nil {
				return err
			}
		}
		if ac.VertexAliasCfg != nil {
			if err := resolveSecretVar(ac.VertexAliasCfg.ProjectID, aPrefix+".project_id"); err != nil {
				return err
			}
			if err := resolveSecretVar(ac.VertexAliasCfg.ProjectNumber, aPrefix+".project_number"); err != nil {
				return err
			}
		}
		if ac.BedrockAliasCfg != nil {
			if err := resolveSecretVar(ac.BedrockAliasCfg.InferenceProfileARN, aPrefix+".inference_profile_arn"); err != nil {
				return err
			}
		}
		k.Aliases[aliasName] = ac
	}
	if k.AzureKeyConfig != nil {
		p := prefix + ".azure_key_config"
		if err := resolveSecretVar(&k.AzureKeyConfig.Endpoint, p+".endpoint"); err != nil {
			return err
		}
		if err := resolveSecretVar(k.AzureKeyConfig.ClientID, p+".client_id"); err != nil {
			return err
		}
		if err := resolveSecretVar(k.AzureKeyConfig.ClientSecret, p+".client_secret"); err != nil {
			return err
		}
		if err := resolveSecretVar(k.AzureKeyConfig.TenantID, p+".tenant_id"); err != nil {
			return err
		}
	}
	if k.VertexKeyConfig != nil {
		p := prefix + ".vertex_key_config"
		if err := resolveSecretVar(&k.VertexKeyConfig.ProjectID, p+".project_id"); err != nil {
			return err
		}
		if err := resolveSecretVar(&k.VertexKeyConfig.ProjectNumber, p+".project_number"); err != nil {
			return err
		}
		if err := resolveSecretVar(&k.VertexKeyConfig.Region, p+".region"); err != nil {
			return err
		}
		if err := resolveSecretVar(&k.VertexKeyConfig.AuthCredentials, p+".auth_credentials"); err != nil {
			return err
		}
	}
	if k.BedrockKeyConfig != nil {
		p := prefix + ".bedrock_key_config"
		if err := resolveSecretVar(&k.BedrockKeyConfig.AccessKey, p+".access_key"); err != nil {
			return err
		}
		if err := resolveSecretVar(&k.BedrockKeyConfig.SecretKey, p+".secret_key"); err != nil {
			return err
		}
		if err := resolveSecretVar(k.BedrockKeyConfig.SessionToken, p+".session_token"); err != nil {
			return err
		}
		if err := resolveSecretVar(k.BedrockKeyConfig.Region, p+".region"); err != nil {
			return err
		}
		if err := resolveSecretVar(k.BedrockKeyConfig.ARN, p+".arn"); err != nil {
			return err
		}
		if err := resolveSecretVar(k.BedrockKeyConfig.RoleARN, p+".role_arn"); err != nil {
			return err
		}
		if err := resolveSecretVar(k.BedrockKeyConfig.ExternalID, p+".external_id"); err != nil {
			return err
		}
		if err := resolveSecretVar(k.BedrockKeyConfig.RoleSessionName, p+".session_name"); err != nil {
			return err
		}
		if err := resolveSecretVar(k.BedrockKeyConfig.BatchRoleARN, p+".batch_role_arn"); err != nil {
			return err
		}
		if err := resolveSecretVar(k.BedrockKeyConfig.ProjectID, p+".project_id"); err != nil {
			return err
		}
	}
	if k.BedrockMantleKeyConfig != nil {
		p := prefix + ".bedrock_mantle_key_config"
		if err := resolveSecretVar(&k.BedrockMantleKeyConfig.AccessKey, p+".access_key"); err != nil {
			return err
		}
		if err := resolveSecretVar(&k.BedrockMantleKeyConfig.SecretKey, p+".secret_key"); err != nil {
			return err
		}
		if err := resolveSecretVar(k.BedrockMantleKeyConfig.SessionToken, p+".session_token"); err != nil {
			return err
		}
		if err := resolveSecretVar(k.BedrockMantleKeyConfig.Region, p+".region"); err != nil {
			return err
		}
		if err := resolveSecretVar(k.BedrockMantleKeyConfig.RoleARN, p+".role_arn"); err != nil {
			return err
		}
		if err := resolveSecretVar(k.BedrockMantleKeyConfig.ExternalID, p+".external_id"); err != nil {
			return err
		}
		if err := resolveSecretVar(k.BedrockMantleKeyConfig.RoleSessionName, p+".session_name"); err != nil {
			return err
		}
		if err := resolveSecretVar(k.BedrockMantleKeyConfig.ProjectID, p+".project_id"); err != nil {
			return err
		}
	}
	if k.VLLMKeyConfig != nil {
		if err := resolveSecretVar(&k.VLLMKeyConfig.URL, prefix+".vllm_key_config.url"); err != nil {
			return err
		}
	}
	if k.OllamaKeyConfig != nil {
		if err := resolveSecretVar(&k.OllamaKeyConfig.URL, prefix+".ollama_key_config.url"); err != nil {
			return err
		}
	}
	if k.SGLKeyConfig != nil {
		if err := resolveSecretVar(&k.SGLKeyConfig.URL, prefix+".sgl_key_config.url"); err != nil {
			return err
		}
	}
	return nil
}

// resolveSecretVar validates env.* references and expands ${ENV_VAR}
// placeholders without ever including secret values in error messages.
func resolveSecretVar(sv *schemas.SecretVar, field string) error {
	if sv == nil {
		return nil
	}
	if sv.IsFromEnv() {
		envName := strings.TrimSpace(sv.EnvKey())
		if envName == "" {
			return fmt.Errorf("bifrost: %s references an empty environment variable name", field)
		}
		val, ok := os.LookupEnv(envName)
		if !ok || strings.TrimSpace(val) == "" {
			return fmt.Errorf("bifrost: %s requires environment variable %s to be set and non-empty", field, envName)
		}
		sv.Val = val
		return nil
	}
	if sv.IsFromSecret() {
		return nil
	}
	if strings.Contains(sv.Val, "${") {
		expanded, err := expandEnvString(sv.Val, field)
		if err != nil {
			return err
		}
		sv.Val = expanded
	}
	return nil
}

// expandEnvString resolves ${ENV_VAR} placeholders, failing cleanly when any
// referenced variable is unset or empty without leaking resolved values.
func expandEnvString(input, field string) (string, error) {
	if !strings.Contains(input, "${") {
		return input, nil
	}
	var missingErr error
	out := envPlaceholderRE.ReplaceAllStringFunc(input, func(match string) string {
		if missingErr != nil {
			return ""
		}
		name := match[2 : len(match)-1]
		val, ok := os.LookupEnv(name)
		if !ok || strings.TrimSpace(val) == "" {
			missingErr = fmt.Errorf("bifrost: %s requires environment variable %s to be set and non-empty", field, name)
			return ""
		}
		return val
	})
	if missingErr != nil {
		return "", missingErr
	}
	return out, nil
}

func (a *fileAccount) GetConfiguredProviders() ([]schemas.ModelProvider, error) {
	if a == nil {
		return nil, nil
	}
	return slices.Clone(a.providerOrder), nil
}

func (a *fileAccount) GetKeysForProvider(_ context.Context, providerKey schemas.ModelProvider) ([]schemas.Key, error) {
	if a == nil {
		return nil, fmt.Errorf("bifrost: account is nil")
	}
	keys, ok := a.keys[providerKey]
	if !ok {
		return nil, fmt.Errorf("bifrost: provider %q is not configured", providerKey)
	}
	out := make([]schemas.Key, len(keys))
	copy(out, keys)
	return out, nil
}

func (a *fileAccount) GetConfigForProvider(providerKey schemas.ModelProvider) (*schemas.ProviderConfig, error) {
	if a == nil {
		return nil, fmt.Errorf("bifrost: account is nil")
	}
	cfg, ok := a.configs[providerKey]
	if !ok {
		return nil, fmt.Errorf("bifrost: provider %q is not configured", providerKey)
	}
	cp := *cfg
	return &cp, nil
}
