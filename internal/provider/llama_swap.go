package provider

import (
	"github.com/arhammahajan/router/internal/capability"
	"github.com/arhammahajan/router/internal/endpoint"
	"github.com/arhammahajan/router/internal/protocol"
)

// LlamaSwapPlugin handles [providers.llama_swap] and llama-swap runtime behavior.
// llama-swap proxies OpenAI Chat Completions (/v1/chat/completions) and Anthropic
// Messages (/v1/messages) natively to its managed backend processes. Gemini
// ingress translates through OpenAI Chat, and so does Responses unless
// native_responses = true.
type LlamaSwapPlugin struct{}

func (*LlamaSwapPlugin) Kind() string { return KindLlamaSwap }

func (*LlamaSwapPlugin) ParseConfig(common CommonConfig, raw map[string]any, _ string, env func(string) (string, bool)) (*ParseResult, error) {
	return parseLocalFleet(localFleetOpts{
		kind:          KindLlamaSwap,
		namePrefix:    "llama-swap",
		defaultPrefix: "",
		envFallback:   "LLAMA_SWAP_URL",
		defaultURL:    DefaultLlamaSwapURL,
		isLlamaSwap:   true,
	}, common, raw, env)
}

func (*LlamaSwapPlugin) AuthHeaders(p *Spec, destDialect string) map[string]string {
	return DefaultAuthHeaders(p, destDialect)
}

func (*LlamaSwapPlugin) GenerationEndpoint(baseURL, destDialect string) (string, error) {
	return endpoint.GenerationEndpoint(baseURL, destDialect)
}

func (*LlamaSwapPlugin) PrepareNativeBody(destDialect string, body []byte) ([]byte, bool) {
	if destDialect != DialectOpenAIChat {
		return body, false
	}
	return protocol.ApplyLlamaNative(body)
}

func (*LlamaSwapPlugin) EffortScope(destDialect string) protocol.RouteScope {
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

func (*LlamaSwapPlugin) RefusesUnobservedReasoning() bool { return false }

func (*LlamaSwapPlugin) ApplyCapabilities(c *capability.Contract, wall float64) {
	capability.ApplyLlamaSwapMapper(c, wall)
}
