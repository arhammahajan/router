// Package provider defines the unified provider specification, plugin
// interface, and built-in provider implementations (generic, cliproxyapi,
// bifrost, llama_cpp, strata, basalt, llama_swap, and runtime-only unobserved).
//
// It sits below internal/config and may only import the standard library plus
// internal/capability, internal/catalog, internal/endpoint, and
// internal/protocol.
package provider

import (
	"strings"

	"github.com/arhammahajan/router/internal/capability"
	"github.com/arhammahajan/router/internal/protocol"
	"github.com/arhammahajan/router/internal/requestparams"
)

// Dialects spoken by upstreams and ingress endpoints.
const (
	DialectOpenAIChat      = "openai-chat"
	DialectOpenAIResponses = "openai-responses"
	DialectAnthropic       = "anthropic"
	DialectGemini          = "gemini"
)

// Dialects lists all supported wire dialects in canonical order.
var Dialects = []string{
	DialectOpenAIChat,
	DialectOpenAIResponses,
	DialectAnthropic,
	DialectGemini,
}

// Policies for filtering inbound anthropic-beta request headers per provider.
const (
	AnthropicBetaPassthrough = "passthrough"
	AnthropicBetaDrop        = "drop"
	AnthropicBetaAllowlist   = "allowlist"
)

// UnauthenticatedUpstreamKey is sent when a provider config has no key,
// using a placeholder to avoid sending an empty credential.
const UnauthenticatedUpstreamKey = "router-no-auth"

// Shared provider defaults and bounds.
const (
	DefaultProviderTimeout           = 600.0
	DefaultCLIProxyAPIBaseURL        = "http://127.0.0.1:8317/v1"
	CLIProxyAPIProviderName          = "cliproxyapi"
	DefaultCLIProxyAPIRefreshSeconds = 30.0
	DefaultCLIProxyAPIProbeTimeout   = 30.0
	DefaultBifrostBaseURL            = "http://127.0.0.1:8080/v1"
	BifrostProviderName              = "bifrost"
	DefaultBifrostRefreshSeconds     = 30.0
	DefaultBifrostProbeTimeout       = 30.0
	DefaultLlamaURL                  = "http://127.0.0.1:9931"
	DefaultBasaltURL                 = "http://127.0.0.1:8080"
	DefaultLlamaSwapURL              = "http://127.0.0.1:8080"
	DefaultLlamaSwapLoadTimeout      = 180.0
	DefaultLlamaProbeTimeout         = 2.0
	DefaultLlamaRefresh              = 30.0
	MaxLlamaServers                  = 16
	MaxLlamaConcurrentProbes         = 8
	MaxTimeoutSeconds                = 9223372036.0
)

// Provider kinds identify the plugin backing a runtime provider Spec.
const (
	KindGeneric     = "generic"
	KindLlamaCpp    = "llama_cpp"
	KindStrata      = "strata"
	KindBasalt      = "basalt"
	KindLlamaSwap   = "llama_swap"
	KindCLIProxyAPI = "cliproxyapi"
	KindBifrost     = "bifrost"
	KindUnobserved  = "unobserved"
)

// BuiltinProviders returns the canonical list of built-in provider plugin
// names exposed by the router substrate.
func BuiltinProviders() []string {
	return []string{KindCLIProxyAPI, KindBifrost, KindLlamaCpp, KindStrata, KindBasalt, KindLlamaSwap}
}

// Spec is the runtime provider configuration shared across config, router,
// discovery, and transport layers.
type Spec struct {
	Name              string
	Kind              string
	DefaultDialect    string
	SupportedDialects []string
	BaseURL           string
	APIKey            string // resolved, stripped at use; "" means unauthenticated
	AuthHeader        string
	CountTokens       *bool
	// AccountAPIs opens account-level resources of this provider (files,
	// batches, stored responses, ...) to router clients. Default false: those
	// calls are not tied to one model and can read what other clients stored.
	AccountAPIs bool
	// NativeResponses is set on local servers whose own /v1/responses is used.
	NativeResponses bool
	Headers         map[string]string
	// TranslatedHeaders is the merged legacy litellm_kwargs.headers <
	// extra_headers subset, applied to translated traffic only. Nil when
	// unconfigured.
	TranslatedHeaders map[string]string
	Timeout           float64
	// StreamIdleTimeout bounds silence between stream reads once the first
	// byte has been received (seconds; 0 = disabled).
	StreamIdleTimeout float64
	// FirstByteTimeout bounds the wait from dispatch until the first byte of
	// a stream body including response headers (seconds; 0 = disabled).
	FirstByteTimeout float64
	// AnthropicBeta controls filtering of inbound anthropic-beta request
	// headers: ""/"passthrough" (default), "drop", or "allowlist".
	AnthropicBeta string
	// AnthropicBetaAllow lists permitted beta tokens when AnthropicBeta is
	// "allowlist". Nil otherwise.
	AnthropicBetaAllow []string
	Lossy              bool // compatibility = "lossy" (or legacy drop_params = true)
	SessionHeader      string
	// Session affinity routing: SessionHeader plus an ordered subset of the
	// reviewed native source headers, an optional prompt_cache_key fallback,
	// optional translated-body prompt_cache_key emission, and omit|reject
	// missing policy. Nil SessionSourceHeaders with a header set means the
	// baseline default order; explicit [] disables native selection.
	SessionSourceHeaders      []string
	SessionPromptCacheKey     bool
	SessionBodyPromptCacheKey bool
	SessionMissing            string
	// PromptCacheHints opts this provider into automatic prompt-cache hints on
	// translated routes (Anthropic cache_control breakpoints or OpenAI
	// deterministic prefix-hash prompt_cache_key). Default false. Native
	// passthrough routes are never modified.
	PromptCacheHints bool
	// StripClaudeBillingHeader controls whether translated non-Anthropic
	// routes strip Claude Code's leading system[0] x-anthropic-billing-header:
	// text block (nil defaults to true). Native Anthropic passthrough is never
	// modified regardless of this setting.
	StripClaudeBillingHeader *bool
	CompatibilityRaw         string
	LitellmProvider          string
	// RequestParams holds optional provider-level default and forced
	// generation parameters applied to every route of this provider (with
	// route-level [[models]] settings winning).
	RequestParams requestparams.Config
}

// EffectiveKey returns the stripped API key or the unauthenticated placeholder.
func (p *Spec) EffectiveKey() string {
	if p == nil {
		return ""
	}
	if strings.TrimSpace(p.APIKey) == "" {
		return UnauthenticatedUpstreamKey
	}
	return strings.TrimSpace(p.APIKey)
}

// IsLossy reports whether the provider opts into diagnosed approximation.
func (p *Spec) IsLossy() bool {
	return p != nil && p.Lossy
}

// EffectiveAnthropicBeta returns the provider's anthropic-beta filtering
// policy, defaulting empty values to AnthropicBetaPassthrough.
func (p *Spec) EffectiveAnthropicBeta() string {
	if p == nil || p.AnthropicBeta == "" {
		return AnthropicBetaPassthrough
	}
	return p.AnthropicBeta
}

// EffectiveStripClaudeBillingHeader reports whether translated non-Anthropic
// routes strip Claude Code's leading x-anthropic-billing-header: system block
// (defaults to true when omitted).
func (p *Spec) EffectiveStripClaudeBillingHeader() bool {
	if p != nil && p.StripClaudeBillingHeader != nil {
		return *p.StripClaudeBillingHeader
	}
	return true
}

// SupportsDialect reports whether the provider natively accepts dialect.
// When SupportedDialects is empty, only DefaultDialect is supported.
func (p *Spec) SupportsDialect(dialect string) bool {
	if p == nil || dialect == "" {
		return false
	}
	if len(p.SupportedDialects) == 0 {
		return dialect == p.DefaultDialect
	}
	for _, d := range p.SupportedDialects {
		if d == dialect {
			return true
		}
	}
	return false
}

// ResolveDialect selects the egress dialect for a request: an explicit model
// override always wins; otherwise if ingress is natively supported it passes
// through; otherwise DefaultDialect is used.
func (p *Spec) ResolveDialect(ingress, modelOverride string) string {
	if modelOverride != "" {
		return modelOverride
	}
	if p == nil {
		return ""
	}
	if ingress != "" && p.SupportsDialect(ingress) {
		return ingress
	}
	return p.DefaultDialect
}

// CommonConfig holds fields parsed once from every [providers.<name>] table
// before dispatching to the provider plugin.
type CommonConfig struct {
	Name                     string
	BaseURL                  string
	HasBaseURL               bool
	APIKey                   string
	HasAPIKey                bool
	AuthHeader               string
	Headers                  map[string]string
	CompatibilityRaw         string
	Lossy                    *bool
	Timeout                  float64
	HasTimeout               bool
	StreamIdleTimeout        float64
	HasStreamIdleTimeout     bool
	FirstByteTimeout         float64
	HasFirstByteTimeout      bool
	AnthropicBeta            string
	AnthropicBetaAllow       []string
	HasAnthropicBeta         bool
	PromptCacheHints         bool
	StripClaudeBillingHeader *bool
	RequestParams            requestparams.Config
}

// LocalServer is one validated local discovery server from [providers.llama_cpp],
// [providers.strata], [providers.basalt], or [providers.llama_swap].
type LocalServer struct {
	Name                     string
	ExplicitName             bool
	URL                      string // probe URL, trailing slash and /v1 stripped
	BaseURL                  string // generation URL, with /v1 suffix
	APIKey                   string
	AuthHeader               string
	Headers                  map[string]string
	Timeout                  float64 // generation timeout (default 600.0)
	StreamIdleTimeout        float64 // per-read idle timeout after first byte (0 = disabled)
	FirstByteTimeout         float64 // dispatch-to-first-byte timeout (0 = disabled)
	AnthropicBeta            string
	AnthropicBetaAllow       []string
	ProbeTimeout             float64 // discovery probe timeout (default 2.0)
	RefreshSeconds           float64 // discovery refresh cadence (default 30.0)
	Kind                     string  // KindLlamaCpp, KindStrata, KindBasalt, or KindLlamaSwap
	NativeResponses          bool    // send Responses requests to the server's own /v1/responses
	Prefix                   string
	ExposeAliases            bool
	ProbeLoadedProps         bool // llama_swap: enrich loaded models once per load from /upstream/<model>/props
	TelemetrySlots           bool // llama_swap: opt-in telemetry polling of /upstream/<model>/slots (resets llama-swap TTL)
	Lossy                    bool
	CompatibilityRaw         string
	ContextFallback          *int64
	LimitOverrides           map[string]map[string]*int64
	PromptCacheHints         bool
	StripClaudeBillingHeader *bool
	RequestParams            requestparams.Config
}

// CLIProxySpec is the validated [providers.cliproxyapi] configuration.
type CLIProxySpec struct {
	BaseURL                  string
	APIKey                   string
	ConfigPath               string
	Lossy                    bool
	Passthrough              bool
	CompatibilityRaw         string
	RefreshSeconds           float64
	ProbeTimeout             float64
	AuthHeader               string
	Headers                  map[string]string
	Timeout                  float64
	StreamIdleTimeout        float64
	FirstByteTimeout         float64
	AnthropicBeta            string
	AnthropicBetaAllow       []string
	CountTokens              *bool
	AccountAPIs              bool
	PromptCacheHints         bool
	StripClaudeBillingHeader *bool
	RequestParams            requestparams.Config
}

// Provider builds the runtime Spec for this CLIProxyAPI configuration.
func (c *CLIProxySpec) Provider() *Spec {
	if c == nil {
		return nil
	}
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = DefaultProviderTimeout
	}
	supported := []string{DialectOpenAIChat}
	if c.Passthrough {
		supported = []string{DialectOpenAIChat, DialectOpenAIResponses, DialectAnthropic}
	}
	return &Spec{
		Name:                     CLIProxyAPIProviderName,
		Kind:                     KindCLIProxyAPI,
		DefaultDialect:           DialectOpenAIChat,
		SupportedDialects:        supported,
		BaseURL:                  c.BaseURL,
		APIKey:                   c.APIKey,
		AuthHeader:               c.AuthHeader,
		Headers:                  CopyHeaders(c.Headers),
		Timeout:                  timeout,
		StreamIdleTimeout:        c.StreamIdleTimeout,
		FirstByteTimeout:         c.FirstByteTimeout,
		AnthropicBeta:            c.AnthropicBeta,
		AnthropicBetaAllow:       CopyStrings(c.AnthropicBetaAllow),
		Lossy:                    c.Lossy,
		PromptCacheHints:         c.PromptCacheHints,
		CountTokens:              CopyBoolPtr(c.CountTokens),
		AccountAPIs:              c.AccountAPIs,
		StripClaudeBillingHeader: CopyBoolPtr(c.StripClaudeBillingHeader),
		LitellmProvider:          "openai",
		CompatibilityRaw:         c.CompatibilityRaw,
		RequestParams:            c.RequestParams.Clone(),
	}
}

// BifrostSpec is the validated [providers.bifrost] configuration.
type BifrostSpec struct {
	BaseURL                  string
	APIKey                   string
	ConfigPath               string
	Lossy                    bool
	Passthrough              bool
	CompatibilityRaw         string
	RefreshSeconds           float64
	ProbeTimeout             float64
	AuthHeader               string
	Headers                  map[string]string
	Timeout                  float64
	StreamIdleTimeout        float64
	FirstByteTimeout         float64
	AnthropicBeta            string
	AnthropicBetaAllow       []string
	CountTokens              *bool
	AccountAPIs              bool
	PromptCacheHints         bool
	StripClaudeBillingHeader *bool
	RequestParams            requestparams.Config
}

// Provider builds the runtime Spec for this Bifrost configuration.
func (b *BifrostSpec) Provider() *Spec {
	if b == nil {
		return nil
	}
	timeout := b.Timeout
	if timeout <= 0 {
		timeout = DefaultProviderTimeout
	}
	supported := []string{DialectOpenAIChat}
	if b.Passthrough {
		supported = []string{DialectOpenAIChat, DialectOpenAIResponses, DialectAnthropic}
	}
	return &Spec{
		Name:                     BifrostProviderName,
		Kind:                     KindBifrost,
		DefaultDialect:           DialectOpenAIChat,
		SupportedDialects:        supported,
		BaseURL:                  b.BaseURL,
		APIKey:                   b.APIKey,
		AuthHeader:               b.AuthHeader,
		Headers:                  CopyHeaders(b.Headers),
		Timeout:                  timeout,
		StreamIdleTimeout:        b.StreamIdleTimeout,
		FirstByteTimeout:         b.FirstByteTimeout,
		AnthropicBeta:            b.AnthropicBeta,
		AnthropicBetaAllow:       CopyStrings(b.AnthropicBetaAllow),
		Lossy:                    b.Lossy,
		PromptCacheHints:         b.PromptCacheHints,
		CountTokens:              CopyBoolPtr(b.CountTokens),
		AccountAPIs:              b.AccountAPIs,
		StripClaudeBillingHeader: CopyBoolPtr(b.StripClaudeBillingHeader),
		LitellmProvider:          "openai",
		CompatibilityRaw:         b.CompatibilityRaw,
		RequestParams:            b.RequestParams.Clone(),
	}
}

// ParseResult is returned by Plugin.ParseConfig.
type ParseResult struct {
	// Provider is set for single/static providers (generic, cliproxyapi, bifrost).
	Provider *Spec
	// CLIProxy is set for [providers.cliproxyapi].
	CLIProxy *CLIProxySpec
	// Bifrost is set for [providers.bifrost].
	Bifrost *BifrostSpec
	// LocalServers and fleet timing/metadata are set for [providers.llama_cpp],
	// [providers.strata], and [providers.basalt]. Parent keys "llama_cpp",
	// "strata", and "basalt" are never inserted into static Providers.
	LocalServers    []LocalServer
	Headers         map[string]string
	RefreshSeconds  float64
	ProbeTimeout    float64
	Prefix          string
	ExposeAliases   bool
	Compatibility   string
	ContextFallback *int64
	LimitOverrides  map[string]map[string]*int64
}

// Plugin defines config parsing and runtime behavior for one provider kind.
type Plugin interface {
	Kind() string
	ParseConfig(common CommonConfig, raw map[string]any, configDir string, env func(string) (string, bool)) (*ParseResult, error)
	AuthHeaders(p *Spec, destDialect string) map[string]string
	GenerationEndpoint(baseURL, destDialect string) (string, error)
	PrepareNativeBody(destDialect string, body []byte) ([]byte, bool)
	EffortScope(destDialect string) protocol.RouteScope
	RefusesUnobservedReasoning() bool
	ApplyCapabilities(c *capability.Contract, wall float64)
}

var (
	genericPlugin     = &GenericPlugin{}
	cliproxyapiPlugin = &CLIProxyAPIPlugin{}
	bifrostPlugin     = &BifrostPlugin{}
	llamaCppPlugin    = &LlamaCppPlugin{}
	strataPlugin      = &StrataPlugin{}
	basaltPlugin      = &BasaltPlugin{}
	llamaSwapPlugin   = &LlamaSwapPlugin{}
	unobservedPlugin  = &UnobservedPlugin{}
)

// ForKind returns the Plugin for a runtime Spec.Kind. Unknown or empty kinds
// fall back to the generic plugin.
func ForKind(kind string) Plugin {
	switch kind {
	case KindCLIProxyAPI:
		return cliproxyapiPlugin
	case KindBifrost:
		return bifrostPlugin
	case KindLlamaCpp:
		return llamaCppPlugin
	case KindStrata:
		return strataPlugin
	case KindBasalt:
		return basaltPlugin
	case KindLlamaSwap:
		return llamaSwapPlugin
	case KindUnobserved:
		return unobservedPlugin
	default:
		return genericPlugin
	}
}

// ForConfigName returns the Plugin for a [providers.<name>] table name.
func ForConfigName(name string) Plugin {
	switch name {
	case CLIProxyAPIProviderName:
		return cliproxyapiPlugin
	case BifrostProviderName:
		return bifrostPlugin
	case KindLlamaCpp:
		return llamaCppPlugin
	case KindStrata:
		return strataPlugin
	case KindBasalt:
		return basaltPlugin
	case KindLlamaSwap:
		return llamaSwapPlugin
	case KindUnobserved:
		return unobservedPlugin
	default:
		return genericPlugin
	}
}
