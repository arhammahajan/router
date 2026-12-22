package requestparams

import (
	"github.com/arhammahajan/router/internal/capability"
	"github.com/arhammahajan/router/internal/protocol"
)

// ApplyGeneration applies effective provider/route defaults and forced
// parameters onto a decoded typed protocol.Generation before reasoning
// planning and policy enforcement.
//
// Parameters that the route's capability contract explicitly marks unsupported
// (such as sampling.temperature.supported = false or sampling.top_p.supported
// = false) or that exceed the destination dialect range (such as temperature > 1
// on Anthropic) are never placed on gen; instead they are appended to *losses
// as dropped losses so strict mode refuses pre-I/O and lossy mode drops and
// reports them identically to client-supplied unsupported values.
//
// Reasoning effort defaults/forces set gen.Reasoning via
// protocol.NewRouteEffort so the destination's existing protocol.PlanEffort
// planner handles capability gating and wire mapping for every destination.
func ApplyGeneration(gen *protocol.Generation, losses *[]protocol.Loss, cfg Config, contract capability.Contract, destDialect string) ApplyReport {
	if gen == nil {
		return ApplyReport{}
	}
	dropUnsupported(gen, losses, contract)
	if cfg.IsZero() {
		return ApplyReport{}
	}
	var currentLosses []protocol.Loss
	if losses != nil {
		currentLosses = *losses
	}

	clientHasTemp := gen.Temperature != nil || hasLossField(currentLosses, "temperature", "generationConfig.temperature")
	clientHasTopP := gen.TopP != nil
	clientHasMaxTokens := gen.MaxTokens != nil
	clientHasReasoning := gen.Reasoning.IsPresent() || hasLossField(currentLosses,
		"reasoning_effort",
		"reasoning.effort",
		"thinking",
		"thinking.display",
		"output_config.effort",
		"generationConfig.thinkingConfig.thinkingBudget",
		"generationConfig.thinkingConfig.thinkingLevel",
	)

	var report ApplyReport

	// Temperature
	if val, forced, apply := pickFloat(cfg.Defaults.Temperature, cfg.Force.Temperature, clientHasTemp); apply {
		if forced && losses != nil {
			*losses = removeLossFields(*losses, "temperature", "generationConfig.temperature")
		}
		switch {
		case isCapabilityFalse(contract, "sampling.temperature.supported"):
			if forced {
				gen.Temperature = nil
			}
			appendLoss(losses, protocol.Loss{
				Field:  "temperature",
				Reason: "model capability is unsupported",
				Action: "dropped",
			})
		case destDialect == DialectAnthropic && val > 1.0:
			if forced {
				gen.Temperature = nil
			}
			appendLoss(losses, protocol.Loss{
				Field:  "temperature",
				Reason: "temperature above 1 has no Anthropic representation",
				Action: "dropped",
			})
		default:
			v := val
			gen.Temperature = &v
			report.note("temperature", forced)
		}
	}

	// TopP
	if val, forced, apply := pickFloat(cfg.Defaults.TopP, cfg.Force.TopP, clientHasTopP); apply {
		if isCapabilityFalse(contract, "sampling.top_p.supported") {
			if forced {
				gen.TopP = nil
			}
			appendLoss(losses, protocol.Loss{
				Field:  "top_p",
				Reason: "model capability is unsupported",
				Action: "dropped",
			})
		} else {
			v := val
			gen.TopP = &v
			report.note("top_p", forced)
		}
	}

	// MaxTokens
	if val, forced, apply := pickInt(cfg.Defaults.MaxTokens, cfg.Force.MaxTokens, clientHasMaxTokens); apply {
		v := val
		gen.MaxTokens = &v
		report.note("max_tokens", forced)
	}

	// ReasoningEffort: land the typed intent on gen.Reasoning so the
	// destination's PlanEffort planner enforces capabilities and renders the
	// wire format.
	if val, forced, apply := pickString(cfg.Defaults.ReasoningEffort, cfg.Force.ReasoningEffort, clientHasReasoning); apply {
		if forced && losses != nil {
			*losses = removeLossFields(*losses,
				"reasoning_effort",
				"reasoning.effort",
				"thinking",
				"thinking.display",
				"output_config.effort",
				"generationConfig.thinkingConfig.thinkingBudget",
				"generationConfig.thinkingConfig.thinkingLevel",
			)
		}
		if intent, ok := protocol.NewRouteEffort(val); ok {
			gen.Reasoning = intent
			report.EffectiveEffort = val
			report.note("reasoning_effort", forced)
		}
	}

	return report
}

// ReconcilePlannedEffort clears reasoning_effort from report when PlanEffort
// dropped or stripped the route-supplied effort so telemetry never records an
// effort that was not actually sent upstream.
func ReconcilePlannedEffort(report *ApplyReport, planned protocol.PlannedEffort, planLosses []protocol.Loss) {
	if report == nil || report.EffectiveEffort == "" {
		return
	}
	if !planned.IsPresent() {
		report.EffectiveEffort = ""
		if len(planLosses) > 0 {
			report.DefaultsApplied = removeString(report.DefaultsApplied, "reasoning_effort")
			report.ForcesApplied = removeString(report.ForcesApplied, "reasoning_effort")
		}
	}
}

func pickFloat(def, force *float64, clientPresent bool) (float64, bool, bool) {
	if force != nil {
		return *force, true, true
	}
	if def != nil && !clientPresent {
		return *def, false, true
	}
	return 0, false, false
}

func pickInt(def, force *int, clientPresent bool) (int, bool, bool) {
	if force != nil {
		return *force, true, true
	}
	if def != nil && !clientPresent {
		return *def, false, true
	}
	return 0, false, false
}

func pickString(def, force *string, clientPresent bool) (string, bool, bool) {
	if force != nil {
		return *force, true, true
	}
	if def != nil && !clientPresent {
		return *def, false, true
	}
	return "", false, false
}

// dropUnsupported removes translated settings the model is known not to
// accept, so the upstream does not reject the whole request over them.
func dropUnsupported(gen *protocol.Generation, losses *[]protocol.Loss, contract capability.Contract) {
	unsupported := func(field string, paths ...string) bool {
		for _, path := range paths {
			if isCapabilityFalse(contract, path) {
				appendLoss(losses, protocol.Loss{Field: field, Reason: "model capability is unsupported", Action: "dropped"})
				return true
			}
		}
		return false
	}
	if gen.Format != nil {
		kind := "structured_output.json_schema"
		if gen.Format.Schema == nil {
			kind = "structured_output.json_object"
		}
		if unsupported("response_format", "structured_output.supported", kind) {
			gen.Format = nil
		}
	}
	if gen.ExtraTopK != nil && unsupported("top_k", "sampling.top_k.supported") {
		gen.ExtraTopK = nil
	}
	if gen.Seed != nil && unsupported("seed", "sampling.seed.supported") {
		gen.Seed = nil
	}
	if gen.PresencePenalty != nil && unsupported("presence_penalty", "sampling.presence_penalty.supported") {
		gen.PresencePenalty = nil
	}
	if gen.FrequencyPenalty != nil && unsupported("frequency_penalty", "sampling.frequency_penalty.supported") {
		gen.FrequencyPenalty = nil
	}
}

func isCapabilityFalse(contract capability.Contract, path string) bool {
	v, ok := contract.Get(path)
	return ok && v.IsFalse()
}

func appendLoss(losses *[]protocol.Loss, l protocol.Loss) {
	if losses == nil {
		return
	}
	*losses = append(*losses, l)
}

func hasLossField(losses []protocol.Loss, fields ...string) bool {
	for _, l := range losses {
		for _, f := range fields {
			if l.Field == f {
				return true
			}
		}
	}
	return false
}

func removeLossFields(losses []protocol.Loss, fields ...string) []protocol.Loss {
	if len(losses) == 0 {
		return losses
	}
	out := make([]protocol.Loss, 0, len(losses))
	for _, l := range losses {
		drop := false
		for _, f := range fields {
			if l.Field == f {
				drop = true
				break
			}
		}
		if !drop {
			out = append(out, l)
		}
	}
	return out
}

func removeString(list []string, target string) []string {
	if len(list) == 0 {
		return list
	}
	out := make([]string, 0, len(list))
	for _, s := range list {
		if s != target {
			out = append(out, s)
		}
	}
	return out
}
