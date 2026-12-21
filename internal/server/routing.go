package server

import (
	"context"
	"fmt"
	"net/http"

	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/protocol"
	"github.com/arhammahajan/router/internal/router"
	"github.com/arhammahajan/router/internal/telemetry"
)

// RouteRuleHeader is the response header emitted when a configured routing
// rule matches a request. Omitted when no rule matches or no rules are
// configured, matching X-Model-Router-Loss semantics.
const RouteRuleHeader = "X-Model-Router-Route"

// resolveRequestRoute is the central request-time route resolution seam shared
// by all four generation ingress paths (Chat, Responses, Anthropic, Gemini)
// and Anthropic count_tokens.
//
// When no enabled routing rules are configured on snap, it falls straight
// through to resolveSnapshotModel with zero extra parsing or allocations.
// Otherwise it evaluates routing rules BEFORE route resolution; a matching
// rule selects a target route name resolved via snap.Resolve.
func resolveRequestRoute(snap *router.Snapshot, req router.RouteRequest) (*config.Model, *config.Provider, router.RuleDecision, *protocol.RouterError) {
	if !snap.HasRoutingRules() {
		m, p, rerr := resolveSnapshotModel(snap, req.Ingress, req.Model)
		return m, p, router.RuleDecision{}, rerr
	}
	if req.ClientName == "" && req.Headers != nil {
		req.ClientName = telemetry.SanitizeClientName(req.Headers.Get("User-Agent"))
	}
	dec := snap.EvaluateRules(req)
	if dec.Refused {
		// Never return the heuristic token estimate as a token count; emit
		// the fixed generic context-overflow error in the ingress's native
		// envelope (PromptTokens=0, MaxTokens=0).
		return nil, nil, dec, &protocol.RouterError{
			Status: 400,
			Code:   protocol.CodeContextLengthExceeded,
			Msg:    protocol.OpenAIOverflowMessage,
		}
	}
	if !dec.Matched {
		m, p, rerr := resolveSnapshotModel(snap, req.Ingress, req.Model)
		return m, p, dec, rerr
	}
	m, p, fault := snap.Resolve(dec.Target)
	switch fault {
	case router.Found:
		return m, p, dec, nil
	case router.UnmappedCatalog:
		return nil, nil, dec, &protocol.RouterError{
			Status: 404,
			Code:   "model_endpoint_unknown",
			Msg: fmt.Sprintf("Model %q (routed by rule %q to %q) is listed by the catalog "+
				"but its endpoint compatibility is unknown. Configure catalog.model_providers "+
				"or an explicit [[models]] route after reviewing the provider endpoint.",
				req.Model, dec.RuleName, dec.Target),
		}
	default: // router.DisabledReserved | router.NotFound
		return nil, nil, dec, &protocol.RouterError{
			Status: 404,
			Code:   "model_not_found",
			Msg: fmt.Sprintf("Model %q routed by rule %q to %q, which is not served by this router",
				req.Model, dec.RuleName, dec.Target),
		}
	}
}

// applyRouteHeader sets X-Model-Router-Route when a routing rule matched.
func applyRouteHeader(w http.ResponseWriter, dec router.RuleDecision) {
	if dec.Matched && dec.RuleName != "" {
		w.Header().Set(RouteRuleHeader, dec.RuleName)
	}
}

// observeMatchedRule attaches the matched routing rule name (metadata-only) to
// the active telemetry probe when telemetry is enabled.
func observeMatchedRule(ctx context.Context, ruleName string) {
	if ruleName == "" {
		return
	}
	if probe := telemetry.ProbeFromContext(ctx); probe != nil {
		probe.SetMatchedRule(ruleName)
	}
}
