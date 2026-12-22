package provider

import (
	"fmt"
	"strings"

	"github.com/arhammahajan/router/internal/capability"
	"github.com/arhammahajan/router/internal/endpoint"
	"github.com/arhammahajan/router/internal/protocol"
)

// BifrostPlugin handles [providers.bifrost].
type BifrostPlugin struct{}

var bifrostAllowedKeys = map[string]bool{
	"base_url": true, "api_key": true, "api_key_env": true, "api_key_file": true,
	"auth_header": true, "headers": true, "timeout": true,
	"stream_idle_timeout": true, "first_byte_timeout": true,
	"anthropic_beta": true, "anthropic_beta_allow": true,
	"compatibility": true, "config_path": true, "passthrough": true,
	"refresh_seconds": true, "probe_timeout": true,
	"prompt_cache_hints": true, "strip_claude_billing_header": true,
	"count_tokens": true, "account_apis": true,
	"defaults": true, "force": true,
}

func (*BifrostPlugin) Kind() string { return KindBifrost }

func (*BifrostPlugin) ParseConfig(common CommonConfig, raw map[string]any, _ string, _ func(string) (string, bool)) (*ParseResult, error) {
	where := "providers." + common.Name
	if err := RejectUnknown(raw, bifrostAllowedKeys, where,
		" (supported: base_url, api_key/api_key_env/api_key_file, auth_header, headers, timeout, stream_idle_timeout, first_byte_timeout, anthropic_beta, anthropic_beta_allow, compatibility, config_path, passthrough, refresh_seconds, probe_timeout, prompt_cache_hints, strip_claude_billing_header, count_tokens, account_apis, defaults, force)"); err != nil {
		return nil, err
	}
	base := DefaultBifrostBaseURL
	if common.HasBaseURL {
		base = common.BaseURL
	}
	configPath := ""
	if v, ok := raw["config_path"]; ok {
		s, ok := AsString(v)
		if !ok {
			return nil, fmt.Errorf("%s: 'config_path' must be a string", where)
		}
		configPath = strings.TrimSpace(s)
	}
	passthrough := false
	if v, ok := raw["passthrough"]; ok {
		b, ok := AsBool(v)
		if !ok {
			return nil, fmt.Errorf("%s: 'passthrough' must be boolean", where)
		}
		passthrough = b
	}
	refreshSeconds := DefaultBifrostRefreshSeconds
	if v, ok := raw["refresh_seconds"]; ok {
		n, err := FiniteNonNegative(v, where, "refresh_seconds")
		if err != nil {
			return nil, err
		}
		refreshSeconds = n
	}
	probeTimeout := DefaultBifrostProbeTimeout
	if v, ok := raw["probe_timeout"]; ok {
		n, err := FinitePositive(v, where, "probe_timeout")
		if err != nil {
			return nil, err
		}
		probeTimeout = n
	}

	countTokens, accountAPIs, err := parseEndpointPolicy(raw, where)
	if err != nil {
		return nil, err
	}
	lossy := common.Lossy != nil && *common.Lossy
	timeout := common.Timeout
	if timeout <= 0 {
		timeout = DefaultProviderTimeout
	}

	bf := &BifrostSpec{
		BaseURL:                  base,
		APIKey:                   common.APIKey,
		ConfigPath:               configPath,
		Lossy:                    lossy,
		Passthrough:              passthrough,
		CompatibilityRaw:         common.CompatibilityRaw,
		RefreshSeconds:           refreshSeconds,
		ProbeTimeout:             probeTimeout,
		AuthHeader:               common.AuthHeader,
		Headers:                  CopyHeaders(common.Headers),
		Timeout:                  timeout,
		StreamIdleTimeout:        common.StreamIdleTimeout,
		FirstByteTimeout:         common.FirstByteTimeout,
		AnthropicBeta:            common.AnthropicBeta,
		AnthropicBetaAllow:       CopyStrings(common.AnthropicBetaAllow),
		PromptCacheHints:         common.PromptCacheHints,
		CountTokens:              countTokens,
		AccountAPIs:              accountAPIs,
		StripClaudeBillingHeader: CopyBoolPtr(common.StripClaudeBillingHeader),
		RequestParams:            common.RequestParams.Clone(),
	}
	return &ParseResult{
		Provider: bf.Provider(),
		Bifrost:  bf,
	}, nil
}

func (*BifrostPlugin) AuthHeaders(p *Spec, destDialect string) map[string]string {
	return DefaultAuthHeaders(p, destDialect)
}

func (*BifrostPlugin) GenerationEndpoint(baseURL, destDialect string) (string, error) {
	switch destDialect {
	case DialectOpenAIChat, DialectOpenAIResponses:
		return endpoint.GenerationEndpoint(baseURL, destDialect)
	case DialectAnthropic:
		base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
		if strings.HasSuffix(base, "/v1/messages") {
			return base, nil
		}
		if strings.HasSuffix(base, "/anthropic/v1") {
			return base + "/messages", nil
		}
		if strings.HasSuffix(base, "/anthropic") {
			return base + "/v1/messages", nil
		}
		if strings.HasSuffix(base, "/v1") {
			return strings.TrimSuffix(base, "/v1") + "/anthropic/v1/messages", nil
		}
		return base + "/anthropic/v1/messages", nil
	case DialectGemini:
		base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
		if strings.HasSuffix(base, "/v1beta") || strings.HasSuffix(base, "/genai/v1") {
			return base, nil
		}
		if strings.HasSuffix(base, "/genai") {
			return base + "/v1beta", nil
		}
		if strings.HasSuffix(base, "/v1") {
			return strings.TrimSuffix(base, "/v1") + "/genai/v1beta", nil
		}
		return base + "/genai/v1beta", nil
	default:
		return endpoint.GenerationEndpoint(baseURL, destDialect)
	}
}

func (*BifrostPlugin) PrepareNativeBody(_ string, body []byte) ([]byte, bool) {
	return body, false
}

func (*BifrostPlugin) EffortScope(destDialect string) protocol.RouteScope {
	switch destDialect {
	case DialectOpenAIResponses:
		return protocol.OrdinaryResponsesRoute()
	case DialectGemini:
		return protocol.OrdinaryGeminiRoute()
	case DialectAnthropic:
		return protocol.OrdinaryAnthropicRoute(nil, false)
	default:
		return protocol.OrdinaryRoute()
	}
}

func (*BifrostPlugin) RefusesUnobservedReasoning() bool { return false }

func (*BifrostPlugin) ApplyCapabilities(_ *capability.Contract, _ float64) {}
