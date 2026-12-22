package provider

import (
	"fmt"
	"os"
	"strings"

	"github.com/arhammahajan/router/internal/capability"
	"github.com/arhammahajan/router/internal/catalog"
	"github.com/arhammahajan/router/internal/endpoint"
	"github.com/arhammahajan/router/internal/protocol"
	"github.com/arhammahajan/router/internal/requestparams"
)

// LlamaCppPlugin handles [providers.llama_cpp] and llama.cpp runtime behavior.
type LlamaCppPlugin struct{}

var localFleetAllowedKeys = map[string]bool{
	"base_url": true, "api_key": true, "api_key_env": true, "api_key_file": true,
	"auth_header": true, "headers": true, "timeout": true,
	"stream_idle_timeout": true, "first_byte_timeout": true,
	"anthropic_beta": true, "anthropic_beta_allow": true,
	"compatibility": true, "servers": true, "ports": true,
	"refresh_seconds": true, "probe_timeout": true, "prefix": true,
	"aliases": true, "context_fallback": true, "limit_overrides": true,
	"prompt_cache_hints": true, "strip_claude_billing_header": true, "native_responses": true, "defaults": true, "force": true,
}

var localServerEntryKeys = map[string]bool{
	"url": true, "name": true, "headers": true, "auth_header": true, "timeout": true,
	"stream_idle_timeout": true, "first_byte_timeout": true,
	"anthropic_beta": true, "anthropic_beta_allow": true,
	"api_key": true, "api_key_env": true, "api_key_file": true,
	"prompt_cache_hints": true, "strip_claude_billing_header": true, "defaults": true, "force": true,
}

var llamaSwapFleetAllowedKeys = map[string]bool{
	"base_url": true, "api_key": true, "api_key_env": true, "api_key_file": true,
	"auth_header": true, "headers": true, "timeout": true,
	"stream_idle_timeout": true, "first_byte_timeout": true,
	"load_timeout": true, "probe_loaded_props": true, "telemetry_slots": true,
	"anthropic_beta": true, "anthropic_beta_allow": true,
	"compatibility": true, "servers": true, "ports": true,
	"refresh_seconds": true, "probe_timeout": true, "prefix": true,
	"aliases": true, "context_fallback": true, "limit_overrides": true,
	"prompt_cache_hints": true, "strip_claude_billing_header": true, "native_responses": true, "defaults": true, "force": true,
}

var llamaSwapServerEntryKeys = map[string]bool{
	"url": true, "name": true, "headers": true, "auth_header": true, "timeout": true,
	"stream_idle_timeout": true, "first_byte_timeout": true,
	"load_timeout": true, "probe_loaded_props": true, "telemetry_slots": true,
	"anthropic_beta": true, "anthropic_beta_allow": true,
	"api_key": true, "api_key_env": true, "api_key_file": true,
	"prompt_cache_hints": true, "strip_claude_billing_header": true, "defaults": true, "force": true,
}

func (*LlamaCppPlugin) Kind() string { return KindLlamaCpp }

func (*LlamaCppPlugin) ParseConfig(common CommonConfig, raw map[string]any, _ string, env func(string) (string, bool)) (*ParseResult, error) {
	return parseLocalFleet(localFleetOpts{
		kind:          KindLlamaCpp,
		namePrefix:    "llama",
		defaultPrefix: "",
		envFallback:   "LLAMA_SERVER_URL",
	}, common, raw, env)
}

func (*LlamaCppPlugin) AuthHeaders(p *Spec, destDialect string) map[string]string {
	return DefaultAuthHeaders(p, destDialect)
}

func (*LlamaCppPlugin) GenerationEndpoint(baseURL, destDialect string) (string, error) {
	return endpoint.GenerationEndpoint(baseURL, destDialect)
}

func (*LlamaCppPlugin) PrepareNativeBody(destDialect string, body []byte) ([]byte, bool) {
	if destDialect != DialectOpenAIChat {
		return body, false
	}
	return protocol.ApplyLlamaNative(body)
}

func (*LlamaCppPlugin) EffortScope(destDialect string) protocol.RouteScope {
	switch destDialect {
	case DialectOpenAIResponses:
		return protocol.LocalResponsesRoute(capability.RuntimeLlamaCpp)
	case DialectAnthropic:
		return protocol.OrdinaryAnthropicRoute(nil, false)
	case DialectGemini:
		return protocol.OrdinaryGeminiRoute()
	default:
		return protocol.LocalRoute(capability.RuntimeLlamaCpp)
	}
}

func (*LlamaCppPlugin) RefusesUnobservedReasoning() bool { return false }

func (*LlamaCppPlugin) ApplyCapabilities(c *capability.Contract, wall float64) {
	capability.ApplyLlamaMapper(c, capability.RuntimeLlamaCpp, wall)
}

// --- shared local fleet config parser (used by llama_cpp, strata, basalt, and llama_swap) ---

type localFleetOpts struct {
	kind          string
	namePrefix    string
	defaultPrefix string
	envFallback   string
	defaultURL    string
	isLlamaSwap   bool
}

func parseLocalFleet(opts localFleetOpts, common CommonConfig, raw map[string]any, env func(string) (string, bool)) (*ParseResult, error) {
	if env == nil {
		env = os.LookupEnv
	}
	where := "providers." + common.Name
	allowedKeys := localFleetAllowedKeys
	allowedHint := " (supported: base_url, headers, auth_header, timeout, probe_timeout, refresh_seconds, " +
		"anthropic_beta, anthropic_beta_allow, prompt_cache_hints, strip_claude_billing_header, defaults, force, servers, ports, prefix, aliases, compatibility, context_fallback, limit_overrides, native_responses, credentials)"
	if opts.isLlamaSwap {
		allowedKeys = llamaSwapFleetAllowedKeys
		allowedHint = " (supported: base_url, headers, auth_header, timeout, load_timeout, probe_loaded_props, telemetry_slots, probe_timeout, refresh_seconds, " +
			"anthropic_beta, anthropic_beta_allow, prompt_cache_hints, strip_claude_billing_header, defaults, force, servers, ports, prefix, aliases, compatibility, context_fallback, limit_overrides, native_responses, credentials)"
	}
	if err := RejectUnknown(raw, allowedKeys, where, allowedHint); err != nil {
		return nil, err
	}

	compat := "strict"
	if common.CompatibilityRaw != "" {
		compat = common.CompatibilityRaw
	}
	lossy := compat == "lossy"

	headers := MergeLegacyHeaders(nil, common.Headers)
	if headers == nil {
		headers = map[string]string{}
	}

	genTimeout := common.Timeout
	if genTimeout <= 0 {
		genTimeout = DefaultProviderTimeout
	}

	fleetFirstByte := common.FirstByteTimeout
	fleetFirstByteExplicit := common.HasFirstByteTimeout
	fleetFirstByteField := "first_byte_timeout"
	probeLoadedProps := false
	telemetrySlots := false
	if opts.isLlamaSwap {
		probeLoadedProps = true
		if v, ok := raw["probe_loaded_props"]; ok {
			b, ok := AsBool(v)
			if !ok {
				return nil, fmt.Errorf("%s: 'probe_loaded_props' must be boolean", where)
			}
			probeLoadedProps = b
		}
		if v, ok := raw["telemetry_slots"]; ok {
			b, ok := AsBool(v)
			if !ok {
				return nil, fmt.Errorf("%s: 'telemetry_slots' must be boolean", where)
			}
			telemetrySlots = b
		}
		if v, ok := raw["load_timeout"]; ok {
			if common.HasFirstByteTimeout {
				return nil, fmt.Errorf("%s: 'load_timeout' cannot be combined with 'first_byte_timeout'", where)
			}
			n, err := FiniteNonNegative(v, where, "load_timeout")
			if err != nil {
				return nil, err
			}
			if n > genTimeout {
				return nil, fmt.Errorf("%s: 'load_timeout' must not exceed 'timeout'", where)
			}
			fleetFirstByte = n
			fleetFirstByteExplicit = true
			fleetFirstByteField = "load_timeout"
		} else if !common.HasFirstByteTimeout {
			fleetFirstByte = DefaultLlamaSwapLoadTimeout
			if fleetFirstByte > genTimeout {
				fleetFirstByte = genTimeout
			}
		}
	}

	probeTimeout := DefaultLlamaProbeTimeout
	if v, ok := raw["probe_timeout"]; ok {
		n, err := FinitePositive(v, where, "probe_timeout")
		if err != nil {
			return nil, err
		}
		probeTimeout = n
	}

	refresh := DefaultLlamaRefresh
	if v, ok := raw["refresh_seconds"]; ok {
		n, err := FiniteNonNegative(v, where, "refresh_seconds")
		if err != nil {
			return nil, err
		}
		refresh = n
	}

	fallback, overrides, err := ParseLocalLimits(raw, where)
	if err != nil {
		return nil, err
	}

	prefix := opts.defaultPrefix
	if v, ok := raw["prefix"]; ok {
		s, ok := AsString(v)
		if !ok {
			return nil, fmt.Errorf("%s: 'prefix' must be a string", where)
		}
		prefix = s
	}

	nativeResponses := opts.kind == KindBasalt
	if v, ok := raw["native_responses"]; ok {
		b, ok := AsBool(v)
		if !ok {
			return nil, fmt.Errorf("%s: 'native_responses' must be boolean", where)
		}
		nativeResponses = b
	}
	expose := true
	if v, ok := raw["aliases"]; ok {
		b, ok := AsBool(v)
		if !ok {
			return nil, fmt.Errorf("%s: 'aliases' must be boolean", where)
		}
		expose = b
	}

	_, hasServers := raw["servers"]
	_, hasPorts := raw["ports"]
	if common.HasBaseURL && (hasServers || hasPorts) {
		return nil, fmt.Errorf("%s: 'base_url' cannot be combined with 'servers' or 'ports'", where)
	}

	var raws []any
	if v, ok := raw["servers"]; ok {
		if isLocalScalar(v) {
			raws = append(raws, v)
		} else {
			arr, ok := AsArray(v)
			if !ok {
				return nil, fmt.Errorf("%s: 'servers' must be an array", where)
			}
			raws = append(raws, arr...)
		}
	}

	var ports []any
	if v, ok := raw["ports"]; ok {
		if n, ok := AsInt(v); ok {
			ports = append(ports, n)
		} else {
			arr, ok := AsArray(v)
			if !ok {
				return nil, fmt.Errorf("%s: 'ports' must be an array of integers", where)
			}
			ports = append(ports, arr...)
		}
	}

	type entry struct {
		probeURL                 string
		baseURL                  string
		name                     string
		key                      string
		authHeader               string
		timeout                  float64
		streamIdleTimeout        float64
		firstByteTimeout         float64
		probeLoadedProps         bool
		telemetrySlots           bool
		anthropicBeta            string
		anthropicBetaAllow       []string
		headers                  map[string]string
		promptCacheHints         bool
		stripClaudeBillingHeader *bool
		requestParams            requestparams.Config
	}
	var entries []entry

	if common.HasBaseURL {
		probeURL := StripV1Suffix(common.BaseURL)
		entries = append(entries, entry{
			probeURL:                 probeURL,
			baseURL:                  probeURL + "/v1",
			key:                      common.APIKey,
			authHeader:               common.AuthHeader,
			timeout:                  genTimeout,
			streamIdleTimeout:        common.StreamIdleTimeout,
			firstByteTimeout:         fleetFirstByte,
			probeLoadedProps:         probeLoadedProps,
			telemetrySlots:           telemetrySlots,
			anthropicBeta:            common.AnthropicBeta,
			anthropicBetaAllow:       CopyStrings(common.AnthropicBetaAllow),
			headers:                  CopyHeaders(headers),
			promptCacheHints:         common.PromptCacheHints,
			stripClaudeBillingHeader: CopyBoolPtr(common.StripClaudeBillingHeader),
			requestParams:            common.RequestParams.Clone(),
		})
	}

	for i, item := range raws {
		entryWhere := fmt.Sprintf("%s.servers[%d]", where, i)
		switch node := item.(type) {
		case string:
			u, err := normalizeLocalServerURL(node, entryWhere)
			if err != nil {
				return nil, err
			}
			probeURL := StripV1Suffix(u)
			entries = append(entries, entry{
				probeURL:                 probeURL,
				baseURL:                  probeURL + "/v1",
				key:                      common.APIKey,
				authHeader:               common.AuthHeader,
				timeout:                  genTimeout,
				streamIdleTimeout:        common.StreamIdleTimeout,
				firstByteTimeout:         fleetFirstByte,
				probeLoadedProps:         probeLoadedProps,
				telemetrySlots:           telemetrySlots,
				anthropicBeta:            common.AnthropicBeta,
				anthropicBetaAllow:       CopyStrings(common.AnthropicBetaAllow),
				headers:                  CopyHeaders(headers),
				promptCacheHints:         common.PromptCacheHints,
				stripClaudeBillingHeader: CopyBoolPtr(common.StripClaudeBillingHeader),
				requestParams:            common.RequestParams.Clone(),
			})
		case map[string]any:
			entryAllowed := localServerEntryKeys
			entryHint := " (supported: url, name, headers, auth_header, timeout, stream_idle_timeout, first_byte_timeout, anthropic_beta, anthropic_beta_allow, prompt_cache_hints, strip_claude_billing_header, defaults, force, credentials)"
			if opts.isLlamaSwap {
				entryAllowed = llamaSwapServerEntryKeys
				entryHint = " (supported: url, name, headers, auth_header, timeout, stream_idle_timeout, first_byte_timeout, load_timeout, probe_loaded_props, telemetry_slots, anthropic_beta, anthropic_beta_allow, prompt_cache_hints, strip_claude_billing_header, defaults, force, credentials)"
			}
			if err := RejectUnknown(node, entryAllowed, entryWhere, entryHint); err != nil {
				return nil, err
			}
			rawURL, ok := node["url"]
			if !ok {
				return nil, fmt.Errorf("%s: missing %q", entryWhere, "url")
			}
			urlStr, ok := AsString(rawURL)
			if !ok || catalog.StripModelID(urlStr) == "" {
				return nil, fmt.Errorf("%s: 'url' must be a non-empty string", entryWhere)
			}
			u, err := normalizeLocalServerURL(urlStr, entryWhere)
			if err != nil {
				return nil, err
			}
			probeURL := StripV1Suffix(u)
			name := ""
			if v, ok := node["name"]; ok {
				s, ok := AsString(v)
				if !ok {
					return nil, fmt.Errorf("%s: 'name' must be a string", entryWhere)
				}
				name = catalog.StripModelID(s)
			}
			merged := CopyHeaders(headers)
			if v, ok := node["headers"]; ok {
				hdrs, err := CheckHeaders(v, entryWhere+".headers", "")
				if err != nil {
					return nil, err
				}
				merged = MergeLegacyHeaders(headers, hdrs)
			}
			_, hasKey := node["api_key"]
			_, hasEnv := node["api_key_env"]
			_, hasFile := node["api_key_file"]
			key := common.APIKey
			if hasKey || hasEnv || hasFile {
				k, err := ResolveCredential(entryWhere, node, env)
				if err != nil {
					return nil, err
				}
				key = k
			}
			ah := common.AuthHeader
			if parsedAH, hasAH, err := ParseAuthHeader(node, entryWhere); err != nil {
				return nil, err
			} else if hasAH {
				ah = parsedAH
			}
			srvTimeout := genTimeout
			if v, ok := node["timeout"]; ok {
				n, err := FinitePositive(v, entryWhere, "timeout")
				if err != nil {
					return nil, err
				}
				srvTimeout = n
			}
			srvStreamIdle := common.StreamIdleTimeout
			if v, ok := node["stream_idle_timeout"]; ok {
				n, err := FinitePositive(v, entryWhere, "stream_idle_timeout")
				if err != nil {
					return nil, err
				}
				srvStreamIdle = n
			}
			if srvStreamIdle > srvTimeout {
				return nil, fmt.Errorf("%s: 'stream_idle_timeout' must not exceed 'timeout'", entryWhere)
			}
			srvFirstByte := fleetFirstByte
			srvFirstByteField := fleetFirstByteField
			_, hasSrvFB := node["first_byte_timeout"]
			_, hasSrvLoad := node["load_timeout"]
			if opts.isLlamaSwap && hasSrvLoad && hasSrvFB {
				return nil, fmt.Errorf("%s: 'load_timeout' cannot be combined with 'first_byte_timeout'", entryWhere)
			}
			if opts.isLlamaSwap && hasSrvLoad {
				n, err := FiniteNonNegative(node["load_timeout"], entryWhere, "load_timeout")
				if err != nil {
					return nil, err
				}
				srvFirstByte = n
				srvFirstByteField = "load_timeout"
			} else if hasSrvFB {
				n, err := FinitePositive(node["first_byte_timeout"], entryWhere, "first_byte_timeout")
				if err != nil {
					return nil, err
				}
				srvFirstByte = n
				srvFirstByteField = "first_byte_timeout"
			} else if opts.isLlamaSwap && !fleetFirstByteExplicit {
				srvFirstByte = DefaultLlamaSwapLoadTimeout
				if srvFirstByte > srvTimeout {
					srvFirstByte = srvTimeout
				}
			}
			if srvFirstByte > srvTimeout {
				return nil, fmt.Errorf("%s: '%s' must not exceed 'timeout'", entryWhere, srvFirstByteField)
			}
			srvProbeLoaded := probeLoadedProps
			srvTelemetrySlots := telemetrySlots
			if opts.isLlamaSwap {
				if v, ok := node["probe_loaded_props"]; ok {
					b, ok := AsBool(v)
					if !ok {
						return nil, fmt.Errorf("%s: 'probe_loaded_props' must be boolean", entryWhere)
					}
					srvProbeLoaded = b
				}
				if v, ok := node["telemetry_slots"]; ok {
					b, ok := AsBool(v)
					if !ok {
						return nil, fmt.Errorf("%s: 'telemetry_slots' must be boolean", entryWhere)
					}
					srvTelemetrySlots = b
				}
			}
			srvBeta := common.AnthropicBeta
			srvBetaAllow := CopyStrings(common.AnthropicBetaAllow)
			if mode, allow, present, err := ParseAnthropicBeta(node, entryWhere); err != nil {
				return nil, err
			} else if present {
				srvBeta = mode
				srvBetaAllow = allow
			}
			srvPromptCacheHints := common.PromptCacheHints
			if v, ok := node["prompt_cache_hints"]; ok {
				b, ok := AsBool(v)
				if !ok {
					return nil, fmt.Errorf("%s: 'prompt_cache_hints' must be boolean", entryWhere)
				}
				srvPromptCacheHints = b
			}
			srvStripBilling := CopyBoolPtr(common.StripClaudeBillingHeader)
			if v, ok := node["strip_claude_billing_header"]; ok {
				b, ok := AsBool(v)
				if !ok {
					return nil, fmt.Errorf("%s: 'strip_claude_billing_header' must be boolean", entryWhere)
				}
				srvStripBilling = &b
			}
			srvReqParams, err := requestparams.ParseConfig(node, entryWhere)
			if err != nil {
				return nil, err
			}
			entries = append(entries, entry{
				probeURL:                 probeURL,
				baseURL:                  probeURL + "/v1",
				name:                     name,
				key:                      key,
				authHeader:               ah,
				timeout:                  srvTimeout,
				streamIdleTimeout:        srvStreamIdle,
				firstByteTimeout:         srvFirstByte,
				probeLoadedProps:         srvProbeLoaded,
				telemetrySlots:           srvTelemetrySlots,
				anthropicBeta:            srvBeta,
				anthropicBetaAllow:       srvBetaAllow,
				headers:                  merged,
				promptCacheHints:         srvPromptCacheHints,
				stripClaudeBillingHeader: srvStripBilling,
				requestParams:            common.RequestParams.Layer(srvReqParams),
			})
		default:
			return nil, fmt.Errorf("%s: must be a URL string or a table with 'url'", entryWhere)
		}
	}

	for i, item := range ports {
		n, ok := AsInt(item)
		if !ok || n < 1 || n > 65535 {
			return nil, fmt.Errorf("%s.ports[%d]: port must be an integer between 1 and 65535", where, i)
		}
		probeURL := fmt.Sprintf("http://127.0.0.1:%d", n)
		entries = append(entries, entry{
			probeURL:                 probeURL,
			baseURL:                  probeURL + "/v1",
			key:                      common.APIKey,
			authHeader:               common.AuthHeader,
			timeout:                  genTimeout,
			streamIdleTimeout:        common.StreamIdleTimeout,
			firstByteTimeout:         fleetFirstByte,
			probeLoadedProps:         probeLoadedProps,
			telemetrySlots:           telemetrySlots,
			anthropicBeta:            common.AnthropicBeta,
			anthropicBetaAllow:       CopyStrings(common.AnthropicBetaAllow),
			headers:                  CopyHeaders(headers),
			promptCacheHints:         common.PromptCacheHints,
			stripClaudeBillingHeader: CopyBoolPtr(common.StripClaudeBillingHeader),
			requestParams:            common.RequestParams.Clone(),
		})
	}

	if len(entries) == 0 {
		if opts.envFallback != "" {
			if envVal, ok := env(opts.envFallback); ok {
				for _, u := range splitServerEnv(envVal) {
					entries = append(entries, entry{
						probeURL:                 u,
						key:                      common.APIKey,
						authHeader:               common.AuthHeader,
						timeout:                  genTimeout,
						streamIdleTimeout:        common.StreamIdleTimeout,
						firstByteTimeout:         fleetFirstByte,
						probeLoadedProps:         probeLoadedProps,
						telemetrySlots:           telemetrySlots,
						anthropicBeta:            common.AnthropicBeta,
						anthropicBetaAllow:       CopyStrings(common.AnthropicBetaAllow),
						headers:                  CopyHeaders(headers),
						promptCacheHints:         common.PromptCacheHints,
						stripClaudeBillingHeader: CopyBoolPtr(common.StripClaudeBillingHeader),
						requestParams:            common.RequestParams.Clone(),
					})
				}
			}
		}
		if len(entries) == 0 {
			defURL := opts.defaultURL
			if defURL == "" {
				defURL = DefaultLlamaURL
			}
			entries = append(entries, entry{
				probeURL:                 defURL,
				key:                      common.APIKey,
				authHeader:               common.AuthHeader,
				timeout:                  genTimeout,
				streamIdleTimeout:        common.StreamIdleTimeout,
				firstByteTimeout:         fleetFirstByte,
				probeLoadedProps:         probeLoadedProps,
				telemetrySlots:           telemetrySlots,
				anthropicBeta:            common.AnthropicBeta,
				anthropicBetaAllow:       CopyStrings(common.AnthropicBetaAllow),
				headers:                  CopyHeaders(headers),
				promptCacheHints:         common.PromptCacheHints,
				stripClaudeBillingHeader: CopyBoolPtr(common.StripClaudeBillingHeader),
				requestParams:            common.RequestParams.Clone(),
			})
		}
		for i, e := range entries {
			u, err := normalizeLocalServerURL(e.probeURL, fmt.Sprintf("%s.servers[%d]", where, i))
			if err != nil {
				return nil, err
			}
			probeURL := StripV1Suffix(u)
			entries[i].probeURL = probeURL
			entries[i].baseURL = probeURL + "/v1"
		}
	}

	// Validate every entry (including duplicates) before ordered URL dedup.
	taken := map[string]bool{
		KindLlamaCpp:  true,
		KindStrata:    true,
		KindBasalt:    true,
		KindLlamaSwap: true,
	}
	explicitIdx := map[string]int{}
	seenURL := map[string]bool{}
	var servers []LocalServer
	for i, e := range entries {
		entryWhere := fmt.Sprintf("%s.servers[%d]", where, i)
		name := e.name
		explicit := false
		if name != "" {
			if strings.Contains(name, "/") {
				return nil, fmt.Errorf("%s.name: explicit server names must not contain '/'", entryWhere)
			}
			if name == KindLlamaCpp || name == KindStrata || name == KindBasalt || name == KindLlamaSwap {
				return nil, fmt.Errorf("%s.name: provider name %q is reserved; choose a unique server name or omit it", entryWhere, name)
			}
			if prev, dup := explicitIdx[name]; dup {
				return nil, fmt.Errorf("%s.name: duplicate explicit provider name %q; "+
					"already used by %s.servers[%d]. Assign each server a unique name or omit names to generate them.",
					entryWhere, name, where, prev)
			}
			explicitIdx[name] = i
			taken[name] = true
			explicit = true
		}
		if seenURL[e.probeURL] {
			continue
		}
		seenURL[e.probeURL] = true
		servers = append(servers, LocalServer{
			Name:                     name,
			ExplicitName:             explicit,
			URL:                      e.probeURL,
			BaseURL:                  e.baseURL,
			APIKey:                   e.key,
			AuthHeader:               e.authHeader,
			Headers:                  e.headers,
			Timeout:                  e.timeout,
			StreamIdleTimeout:        e.streamIdleTimeout,
			FirstByteTimeout:         e.firstByteTimeout,
			AnthropicBeta:            e.anthropicBeta,
			AnthropicBetaAllow:       CopyStrings(e.anthropicBetaAllow),
			ProbeTimeout:             probeTimeout,
			RefreshSeconds:           refresh,
			Kind:                     opts.kind,
			NativeResponses:          nativeResponses,
			Prefix:                   prefix,
			ExposeAliases:            expose,
			ProbeLoadedProps:         e.probeLoadedProps,
			TelemetrySlots:           e.telemetrySlots,
			Lossy:                    lossy,
			CompatibilityRaw:         compat,
			ContextFallback:          CopyInt64Ptr(fallback),
			LimitOverrides:           CloneLimitOverrides(overrides),
			PromptCacheHints:         e.promptCacheHints,
			StripClaudeBillingHeader: CopyBoolPtr(e.stripClaudeBillingHeader),
			RequestParams:            e.requestParams.Clone(),
		})
	}

	// Assign generated names for unnamed servers.
	for i := range servers {
		if servers[i].Name == "" {
			servers[i].Name = LocalProviderName(opts.namePrefix, servers[i].URL, taken)
		}
		taken[servers[i].Name] = true
	}

	return &ParseResult{
		LocalServers:    servers,
		Headers:         headers,
		RefreshSeconds:  refresh,
		ProbeTimeout:    probeTimeout,
		Prefix:          prefix,
		ExposeAliases:   expose,
		Compatibility:   compat,
		ContextFallback: fallback,
		LimitOverrides:  overrides,
	}, nil
}

func isLocalScalar(v any) bool {
	if _, ok := AsString(v); ok {
		return true
	}
	_, ok := AsTable(v)
	return ok
}
