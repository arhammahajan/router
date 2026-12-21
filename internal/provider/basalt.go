package provider

import (
	"github.com/arhammahajan/router/internal/capability"
	"github.com/arhammahajan/router/internal/endpoint"
	"github.com/arhammahajan/router/internal/protocol"
)

// BasaltPlugin handles [providers.basalt] and Basalt runtime behavior.
type BasaltPlugin struct{}

func (*BasaltPlugin) Kind() string { return KindBasalt }

func (*BasaltPlugin) ParseConfig(common CommonConfig, raw map[string]any, _ string, env func(string) (string, bool)) (*ParseResult, error) {
	return parseLocalFleet(localFleetOpts{
		kind:          KindBasalt,
		namePrefix:    "basalt",
		defaultPrefix: "",
		envFallback:   "BASALT_SERVER_URL",
		defaultURL:    DefaultBasaltURL,
	}, common, raw, env)
}

func (*BasaltPlugin) AuthHeaders(p *Spec, destDialect string) map[string]string {
	return DefaultAuthHeaders(p, destDialect)
}

func (*BasaltPlugin) GenerationEndpoint(baseURL, destDialect string) (string, error) {
	return endpoint.GenerationEndpoint(baseURL, destDialect)
}

func (*BasaltPlugin) PrepareNativeBody(_ string, body []byte) ([]byte, bool) {
	return body, false
}

func (*BasaltPlugin) EffortScope(destDialect string) protocol.RouteScope {
	switch destDialect {
	case DialectOpenAIResponses:
		return protocol.LocalResponsesRoute(capability.RuntimeBasalt)
	case DialectAnthropic:
		return protocol.OrdinaryAnthropicRoute(nil, false)
	case DialectGemini:
		return protocol.OrdinaryGeminiRoute()
	default:
		return protocol.LocalRoute(capability.RuntimeBasalt)
	}
}

func (*BasaltPlugin) RefusesUnobservedReasoning() bool { return false }

func (*BasaltPlugin) ApplyCapabilities(c *capability.Contract, wall float64) {
	capability.ApplyLlamaMapper(c, capability.RuntimeBasalt, wall)
}
