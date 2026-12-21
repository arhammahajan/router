package router

import (
	"fmt"
	"sort"

	"github.com/arhammahajan/router/internal/capability"
	"github.com/arhammahajan/router/internal/config"
)

// ExplainAlias describes whether [aliases] matched during Explain.
type ExplainAlias struct {
	Matched bool   `json:"matched"`
	Name    string `json:"name,omitempty"`
	Target  string `json:"target,omitempty"`
	Scope   string `json:"scope,omitempty"`
}

// ExplainOverride summarizes one operator capability override applied to the
// resolved canonical model, naming its path and provenance source.
type ExplainOverride struct {
	Path   string `json:"path"`
	Source string `json:"source"`
	Kind   string `json:"kind"`
}

// ExplainResult is the complete metadata-only routing and capability
// explanation produced by Snapshot.Explain (RTR-1). It uses the exact same
// rule evaluation, route resolution, dialect dispatch, and capability contract
// functions as request handling, and never carries credentials or raw request
// data.
type ExplainResult struct {
	RequestedModel      string               `json:"requested_model"`
	Ingress             string               `json:"ingress"`
	Resolved            bool                 `json:"resolved"`
	ErrorCode           string               `json:"error_code,omitempty"`
	ErrorReason         string               `json:"error_reason,omitempty"`
	CanonicalModel      string               `json:"canonical_model,omitempty"`
	UpstreamModel       string               `json:"upstream_model,omitempty"`
	RouteSource         string               `json:"route_source,omitempty"` // "static" | "llama" | "catalog" | "dynamic"
	Provider            string               `json:"provider,omitempty"`
	ProviderDialect     string               `json:"provider_dialect,omitempty"`
	UpstreamDialect     string               `json:"upstream_dialect,omitempty"`
	Mode                string               `json:"mode,omitempty"` // "native" | "translated"
	Alias               ExplainAlias         `json:"alias"`
	Routing             *RuleDecision        `json:"routing,omitempty"`
	Capabilities        *capability.Contract `json:"capabilities,omitempty"`
	CapabilityOverrides []ExplainOverride    `json:"capability_overrides,omitempty"`
}

// Explain evaluates how this pinned snapshot would route req (including any
// configured routing rules, [aliases], route resolution, native vs translated
// mode, and effective capabilities with their sources) using one pinned clock
// sample. No network or filesystem I/O occurs.
func (s *Snapshot) Explain(req RouteRequest, catInterval, llamaInterval float64, sample Sample) ExplainResult {
	req.AllowRefuse = true
	res := ExplainResult{
		RequestedModel: req.Model,
		Ingress:        req.Ingress,
	}

	var (
		model *config.Model
		prov  *config.Provider
		fault ResolveFault
		alias AliasHit
	)

	if s.RoutingRuleCount() > 0 {
		dec := s.EvaluateRulesTrace(req)
		res.Routing = &dec
		if dec.Refused {
			res.ErrorCode = "context_length_exceeded"
			res.ErrorReason = fmt.Sprintf("Routing rule %q refused the request because estimated input tokens exceed target %q context window (%d)",
				dec.RuleName, dec.Target, dec.TargetContextWindow)
			return res
		}
		if dec.Matched {
			model, prov, fault = s.Resolve(dec.Target)
			if fault != Found {
				res.ErrorCode, res.ErrorReason = explainFault(fault, req.Model, dec.RuleName, dec.Target, AliasHit{})
				return res
			}
		} else {
			model, prov, fault, alias = s.ResolveFor(req.Ingress, req.Model)
		}
	} else {
		model, prov, fault, alias = s.ResolveFor(req.Ingress, req.Model)
	}

	if alias.Matched {
		res.Alias = ExplainAlias{
			Matched: true,
			Name:    alias.Name,
			Target:  alias.Target,
			Scope:   alias.Scope,
		}
	}

	if fault != Found || model == nil || prov == nil {
		res.ErrorCode, res.ErrorReason = explainFault(fault, req.Model, "", "", alias)
		return res
	}

	dest := prov.ResolveDialect(req.Ingress, model.Dialect)
	mode := "translated"
	if dest == req.Ingress {
		mode = "native"
	}

	routeSource := s.routeSourceOf(model.Name)
	eff := model.EffectiveDialect(prov)
	base := s.CanonicalBase(model.Name, eff)
	overrides := s.CapabilityOverrides(model.Name)
	var discovery capability.Discovery
	switch routeSource {
	case "llama":
		discovery = s.LlamaDiscovery(prov.Name, llamaInterval, sample.Mono)
	case "catalog":
		discovery = s.CatalogDiscovery(catInterval, sample.Mono)
	default:
		discovery = capability.StaticDiscovery()
	}
	rendered := capability.Render(base, overrides, discovery, float64(sample.Wall))

	res.Resolved = true
	res.CanonicalModel = model.Name
	res.UpstreamModel = model.Upstream
	res.RouteSource = routeSource
	res.Provider = prov.Name
	res.ProviderDialect = prov.DefaultDialect
	res.UpstreamDialect = dest
	res.Mode = mode
	res.Capabilities = &rendered

	if len(overrides) > 0 {
		paths := make([]string, 0, len(overrides))
		for p := range overrides {
			paths = append(paths, p)
		}
		sort.Strings(paths)
		outOv := make([]ExplainOverride, 0, len(paths))
		for _, p := range paths {
			outOv = append(outOv, ExplainOverride{
				Path:   p,
				Source: "override." + p,
				Kind:   capability.KindOverride,
			})
		}
		res.CapabilityOverrides = outOv
	}

	return res
}

func (s *Snapshot) routeSourceOf(canonicalName string) string {
	if _, ok := s.index[canonicalName]; ok {
		return "static"
	}
	if _, ok := s.llamaIndex[canonicalName]; ok {
		return "llama"
	}
	if _, ok := s.catalogIndex[canonicalName]; ok {
		return "catalog"
	}
	return "dynamic"
}

func explainFault(fault ResolveFault, requested, ruleName, ruleTarget string, alias AliasHit) (code, reason string) {
	switch fault {
	case UnmappedCatalog:
		subject := fmt.Sprintf("Model %q", requested)
		if ruleName != "" {
			subject = fmt.Sprintf("Model %q (routed by rule %q to %q)", requested, ruleName, ruleTarget)
		} else if alias.Matched {
			subject = fmt.Sprintf("Model %q (alias for %q)", requested, alias.Target)
		}
		return "model_endpoint_unknown", subject + " is listed by the catalog but its endpoint compatibility is unknown"
	case DisabledReserved:
		if ruleName != "" {
			return "disabled_reserved", fmt.Sprintf("Model %q routed by rule %q to %q, which is a disabled [[models]] route", requested, ruleName, ruleTarget)
		}
		if alias.Matched {
			return "disabled_reserved", fmt.Sprintf("Model %q is an alias for %q, which is a disabled [[models]] route", requested, alias.Target)
		}
		return "disabled_reserved", fmt.Sprintf("Model %q is configured with enabled = false and reserved", requested)
	default:
		if ruleName != "" {
			return "model_not_found", fmt.Sprintf("Model %q routed by rule %q to %q, which is not served by this router", requested, ruleName, ruleTarget)
		}
		if alias.Matched {
			return "model_not_found", fmt.Sprintf("Model %q is an alias for %q, which is not served by this router", requested, alias.Target)
		}
		return "model_not_found", fmt.Sprintf("Model %q is not served by this router", requested)
	}
}
