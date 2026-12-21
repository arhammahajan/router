package requestparams

import (
	"bytes"
	"encoding/json"

	"github.com/arhammahajan/router/internal/capability"
	"github.com/arhammahajan/router/internal/protocol"
)

// ApplyNative minimally mutates a same-dialect native request body for the
// effective provider/route parameter config, preserving every untouched
// json.RawMessage subvalue and exact large integer.
//
// Invariant: when cfg is zero or nothing applies (for example, only defaults
// are configured and the client already supplied every defaulted field), the
// original body slice is returned unchanged (byte-identical).
//
// Capability contract enforcement mirrors translated routes: unsupported
// parameters are never sent upstream; instead they produce protocol.Loss
// records enforced via protocol.EnforcePolicy(losses, lossy). In strict mode,
// an unsupported default or forced parameter returns HTTP 400 translation_loss
// before upstream I/O; in lossy mode, it is dropped and returned in kept so
// the caller can emit X-Model-Router-Loss.
func ApplyNative(
	dialect string,
	body []byte,
	cfg Config,
	contract capability.Contract,
	scope protocol.RouteScope,
	lossy bool,
) ([]byte, []protocol.Loss, ApplyReport, *protocol.RouterError) {
	if cfg.IsZero() {
		return body, nil, ApplyReport{}, nil
	}

	var top map[string]json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(&top); err != nil || top == nil {
		return nil, nil, ApplyReport{}, &protocol.RouterError{
			Status: 400,
			Code:   protocol.CodeInvalidRequest,
			Msg:    "'body' must be a JSON object",
		}
	}

	var (
		mutated bool
		losses  []protocol.Loss
		report  ApplyReport
		rerr    *protocol.RouterError
	)

	switch dialect {
	case DialectOpenAIChat:
		mutated, losses, report, rerr = applyNativeChat(top, cfg, contract, scope)
	case DialectOpenAIResponses:
		mutated, losses, report, rerr = applyNativeResponses(top, cfg, contract, scope)
	case DialectAnthropic:
		mutated, losses, report, rerr = applyNativeAnthropic(top, cfg, contract)
	case DialectGemini:
		mutated, losses, report, rerr = applyNativeGemini(top, cfg, contract)
	default:
		return body, nil, ApplyReport{}, nil
	}
	if rerr != nil {
		return nil, nil, ApplyReport{}, rerr
	}

	kept, perr := protocol.EnforcePolicy(losses, lossy)
	if perr != nil {
		return nil, nil, ApplyReport{}, perr
	}
	if !mutated {
		return body, kept, report, nil
	}

	out, err := json.Marshal(top)
	if err != nil {
		return nil, nil, ApplyReport{}, &protocol.RouterError{
			Status: 500,
			Code:   "encoding_error",
			Msg:    "failed to encode upstream request",
		}
	}
	return out, kept, report, nil
}

// --- Native OpenAI Chat ---

func applyNativeChat(top map[string]json.RawMessage, cfg Config, contract capability.Contract, scope protocol.RouteScope) (bool, []protocol.Loss, ApplyReport, *protocol.RouterError) {
	var (
		mutated bool
		losses  []protocol.Loss
		report  ApplyReport
	)

	// temperature
	if val, forced, apply := pickFloat(cfg.Defaults.Temperature, cfg.Force.Temperature, hasNonNull(top, "temperature")); apply {
		if isCapabilityFalse(contract, "sampling.temperature.supported") {
			if forced && hasKey(top, "temperature") {
				delete(top, "temperature")
				mutated = true
			}
			losses = append(losses, protocol.Loss{Field: "temperature", Reason: "model capability is unsupported", Action: "dropped"})
		} else {
			raw, _ := json.Marshal(val)
			top["temperature"] = raw
			mutated = true
			report.note("temperature", forced)
		}
	}

	// top_p
	if val, forced, apply := pickFloat(cfg.Defaults.TopP, cfg.Force.TopP, hasNonNull(top, "top_p")); apply {
		if isCapabilityFalse(contract, "sampling.top_p.supported") {
			if forced && hasKey(top, "top_p") {
				delete(top, "top_p")
				mutated = true
			}
			losses = append(losses, protocol.Loss{Field: "top_p", Reason: "model capability is unsupported", Action: "dropped"})
		} else {
			raw, _ := json.Marshal(val)
			top["top_p"] = raw
			mutated = true
			report.note("top_p", forced)
		}
	}

	// max_tokens (respects max_completion_tokens as client presence; force strips it)
	clientHasMax := hasNonNull(top, "max_tokens") || hasNonNull(top, "max_completion_tokens")
	if val, forced, apply := pickInt(cfg.Defaults.MaxTokens, cfg.Force.MaxTokens, clientHasMax); apply {
		raw, _ := json.Marshal(val)
		top["max_tokens"] = raw
		if forced {
			delete(top, "max_completion_tokens")
		}
		mutated = true
		report.note("max_tokens", forced)
	}

	// reasoning_effort
	clientHasEffort := hasNonNull(top, "reasoning_effort")
	if !clientHasEffort && scope.Local && scope.Runtime == capability.RuntimeLlamaCpp {
		clientHasEffort = hasLlamaNativeThinking(top)
	}
	if val, forced, apply := pickString(cfg.Defaults.ReasoningEffort, cfg.Force.ReasoningEffort, clientHasEffort); apply {
		intent, _ := protocol.NewRouteEffort(val)
		caps := capability.ReasoningFor(contract)
		planned, planLosses := protocol.PlanEffort(intent, caps, scope)
		losses = append(losses, planLosses...)
		switch planned.Kind() {
		case protocol.EffortNamed:
			effort, _ := planned.Effort()
			raw, _ := json.Marshal(effort)
			top["reasoning_effort"] = raw
			mutated = true
			report.EffectiveEffort = val
			report.note("reasoning_effort", forced)
		case protocol.EffortOff:
			if forced {
				delete(top, "reasoning_effort")
				delete(top, "thinking_budget_tokens")
			}
			if setLlamaEnableThinkingFalse(top, forced) {
				mutated = true
			}
			report.EffectiveEffort = val
			report.note("reasoning_effort", forced)
		case protocol.EffortBudget:
			budget, _ := planned.Budget()
			if forced {
				delete(top, "reasoning_effort")
			}
			raw, _ := json.Marshal(budget)
			top["thinking_budget_tokens"] = raw
			mutated = true
			report.EffectiveEffort = val
			report.note("reasoning_effort", forced)
		case protocol.EffortAbsent:
			if forced && hasKey(top, "reasoning_effort") {
				delete(top, "reasoning_effort")
				mutated = true
			}
		}
	}

	return mutated, losses, report, nil
}

func hasLlamaNativeThinking(top map[string]json.RawMessage) bool {
	if hasKey(top, "thinking_budget_tokens") {
		return true
	}
	raw, ok := top["chat_template_kwargs"]
	if !ok || isNullRaw(raw) {
		return false
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return false
	}
	_, has := obj["enable_thinking"]
	return has
}

func setLlamaEnableThinkingFalse(top map[string]json.RawMessage, force bool) bool {
	raw, has := top["chat_template_kwargs"]
	if !has || isNullRaw(raw) {
		top["chat_template_kwargs"] = json.RawMessage(`{"enable_thinking":false}`)
		return true
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return false
	}
	if _, exists := obj["enable_thinking"]; exists && !force {
		return false
	}
	obj["enable_thinking"] = json.RawMessage(`false`)
	merged, err := json.Marshal(obj)
	if err != nil {
		return false
	}
	top["chat_template_kwargs"] = merged
	return true
}

// --- Native OpenAI Responses ---

func applyNativeResponses(top map[string]json.RawMessage, cfg Config, contract capability.Contract, scope protocol.RouteScope) (bool, []protocol.Loss, ApplyReport, *protocol.RouterError) {
	var (
		mutated bool
		losses  []protocol.Loss
		report  ApplyReport
	)

	// temperature
	if val, forced, apply := pickFloat(cfg.Defaults.Temperature, cfg.Force.Temperature, hasNonNull(top, "temperature")); apply {
		if isCapabilityFalse(contract, "sampling.temperature.supported") {
			if forced && hasKey(top, "temperature") {
				delete(top, "temperature")
				mutated = true
			}
			losses = append(losses, protocol.Loss{Field: "temperature", Reason: "model capability is unsupported", Action: "dropped"})
		} else {
			raw, _ := json.Marshal(val)
			top["temperature"] = raw
			mutated = true
			report.note("temperature", forced)
		}
	}

	// top_p
	if val, forced, apply := pickFloat(cfg.Defaults.TopP, cfg.Force.TopP, hasNonNull(top, "top_p")); apply {
		if isCapabilityFalse(contract, "sampling.top_p.supported") {
			if forced && hasKey(top, "top_p") {
				delete(top, "top_p")
				mutated = true
			}
			losses = append(losses, protocol.Loss{Field: "top_p", Reason: "model capability is unsupported", Action: "dropped"})
		} else {
			raw, _ := json.Marshal(val)
			top["top_p"] = raw
			mutated = true
			report.note("top_p", forced)
		}
	}

	// max_tokens -> max_output_tokens
	if val, forced, apply := pickInt(cfg.Defaults.MaxTokens, cfg.Force.MaxTokens, hasNonNull(top, "max_output_tokens")); apply {
		raw, _ := json.Marshal(val)
		top["max_output_tokens"] = raw
		mutated = true
		report.note("max_tokens", forced)
	}

	// reasoning_effort -> reasoning.effort
	if cfg.Defaults.ReasoningEffort != nil || cfg.Force.ReasoningEffort != nil {
		var reasonObj map[string]json.RawMessage
		if raw, ok := top["reasoning"]; ok && !isNullRaw(raw) {
			if err := json.Unmarshal(raw, &reasonObj); err != nil || reasonObj == nil {
				return false, nil, ApplyReport{}, &protocol.RouterError{
					Status: 400,
					Code:   protocol.CodeInvalidRequest,
					Msg:    "'reasoning' must be an object or null",
				}
			}
		}
		clientHasEffort := reasonObj != nil && hasNonNull(reasonObj, "effort")
		if val, forced, apply := pickString(cfg.Defaults.ReasoningEffort, cfg.Force.ReasoningEffort, clientHasEffort); apply {
			intent, _ := protocol.NewRouteEffort(val)
			caps := capability.ReasoningFor(contract)
			respScope := scope
			respScope.Target = protocol.TargetResponses
			planned, planLosses := protocol.PlanEffort(intent, caps, respScope)
			losses = append(losses, planLosses...)
			switch planned.Kind() {
			case protocol.EffortNamed:
				effort, _ := planned.Effort()
				if reasonObj == nil {
					reasonObj = map[string]json.RawMessage{}
				}
				rawEff, _ := json.Marshal(effort)
				reasonObj["effort"] = rawEff
				encoded, err := json.Marshal(reasonObj)
				if err != nil {
					return false, nil, ApplyReport{}, &protocol.RouterError{
						Status: 500, Code: "encoding_error", Msg: "failed to encode upstream request",
					}
				}
				top["reasoning"] = encoded
				mutated = true
				report.EffectiveEffort = val
				report.note("reasoning_effort", forced)
			case protocol.EffortAbsent:
				if forced && reasonObj != nil && hasKey(reasonObj, "effort") {
					delete(reasonObj, "effort")
					if len(reasonObj) == 0 {
						delete(top, "reasoning")
					} else if encoded, err := json.Marshal(reasonObj); err == nil {
						top["reasoning"] = encoded
					}
					mutated = true
				}
			}
		}
	}

	return mutated, losses, report, nil
}

// --- Native Anthropic Messages ---

func applyNativeAnthropic(top map[string]json.RawMessage, cfg Config, contract capability.Contract) (bool, []protocol.Loss, ApplyReport, *protocol.RouterError) {
	var (
		mutated bool
		losses  []protocol.Loss
		report  ApplyReport
	)

	// temperature (Anthropic range is [0, 1])
	if val, forced, apply := pickFloat(cfg.Defaults.Temperature, cfg.Force.Temperature, hasNonNull(top, "temperature")); apply {
		switch {
		case isCapabilityFalse(contract, "sampling.temperature.supported"):
			if forced && hasKey(top, "temperature") {
				delete(top, "temperature")
				mutated = true
			}
			losses = append(losses, protocol.Loss{Field: "temperature", Reason: "model capability is unsupported", Action: "dropped"})
		case val > 1.0:
			if forced && hasKey(top, "temperature") {
				delete(top, "temperature")
				mutated = true
			}
			losses = append(losses, protocol.Loss{Field: "temperature", Reason: "temperature above 1 has no Anthropic representation", Action: "dropped"})
		default:
			raw, _ := json.Marshal(val)
			top["temperature"] = raw
			mutated = true
			report.note("temperature", forced)
		}
	}

	// top_p
	if val, forced, apply := pickFloat(cfg.Defaults.TopP, cfg.Force.TopP, hasNonNull(top, "top_p")); apply {
		if isCapabilityFalse(contract, "sampling.top_p.supported") {
			if forced && hasKey(top, "top_p") {
				delete(top, "top_p")
				mutated = true
			}
			losses = append(losses, protocol.Loss{Field: "top_p", Reason: "model capability is unsupported", Action: "dropped"})
		} else {
			raw, _ := json.Marshal(val)
			top["top_p"] = raw
			mutated = true
			report.note("top_p", forced)
		}
	}

	// max_tokens
	if val, forced, apply := pickInt(cfg.Defaults.MaxTokens, cfg.Force.MaxTokens, hasNonNull(top, "max_tokens")); apply {
		raw, _ := json.Marshal(val)
		top["max_tokens"] = raw
		mutated = true
		report.note("max_tokens", forced)
	}

	// reasoning_effort -> Anthropic thinking / output_config per capability contract
	if cfg.Defaults.ReasoningEffort != nil || cfg.Force.ReasoningEffort != nil {
		var outCfg map[string]json.RawMessage
		if raw, ok := top["output_config"]; ok && !isNullRaw(raw) {
			if err := json.Unmarshal(raw, &outCfg); err != nil || outCfg == nil {
				return false, nil, ApplyReport{}, &protocol.RouterError{
					Status: 400,
					Code:   protocol.CodeInvalidRequest,
					Msg:    "'output_config' must be an object",
				}
			}
		}
		clientHasReasoning := hasNonNull(top, "thinking") || (outCfg != nil && hasNonNull(outCfg, "effort"))
		if val, forced, apply := pickString(cfg.Defaults.ReasoningEffort, cfg.Force.ReasoningEffort, clientHasReasoning); apply {
			m, effLosses, applied, rerr := applyNativeAnthropicEffort(top, outCfg, val, forced, capability.ReasoningFor(contract))
			if rerr != nil {
				return false, nil, ApplyReport{}, rerr
			}
			if m {
				mutated = true
			}
			losses = append(losses, effLosses...)
			if applied {
				report.EffectiveEffort = val
				report.note("reasoning_effort", forced)
			}
		}
	}

	return mutated, losses, report, nil
}

func applyNativeAnthropicEffort(
	top map[string]json.RawMessage,
	outCfg map[string]json.RawMessage,
	level string,
	forced bool,
	caps capability.ReasoningCapabilities,
) (mutated bool, losses []protocol.Loss, applied bool, rerr *protocol.RouterError) {
	stripExisting := func() {
		if !forced {
			return
		}
		if hasKey(top, "thinking") {
			delete(top, "thinking")
			mutated = true
		}
		if outCfg != nil && hasKey(outCfg, "effort") {
			delete(outCfg, "effort")
			if len(outCfg) == 0 {
				delete(top, "output_config")
			} else if enc, err := json.Marshal(outCfg); err == nil {
				top["output_config"] = enc
			}
			mutated = true
		}
	}
	drop := func(reason string) (bool, []protocol.Loss, bool, *protocol.RouterError) {
		stripExisting()
		return mutated, []protocol.Loss{{Field: "reasoning_effort", Reason: reason, Action: "dropped"}}, false, nil
	}

	if caps.Supported != nil && !*caps.Supported {
		if level == "none" {
			stripExisting()
			return mutated, nil, false, nil
		}
		return drop("model capability is unsupported")
	}

	// Disable thinking: thinking = {"type":"disabled"}
	if level == "none" {
		if caps.ToggleSupported != nil && !*caps.ToggleSupported {
			return drop("model cannot disable thinking")
		}
		if caps.ToggleNative != nil && (caps.ToggleNative.Protocol() != DialectAnthropic || caps.ToggleNative.Path() != "thinking") {
			return drop("model toggle control is unsupported")
		}
		top["thinking"] = json.RawMessage(`{"type":"disabled"}`)
		mutated = true
		if forced && outCfg != nil && hasKey(outCfg, "effort") {
			delete(outCfg, "effort")
			if len(outCfg) == 0 {
				delete(top, "output_config")
			} else if enc, err := json.Marshal(outCfg); err == nil {
				top["output_config"] = enc
			}
		}
		return mutated, nil, true, nil
	}

	// Named effort level
	if caps.EffortSupported != nil && !*caps.EffortSupported {
		return drop("model capability is unsupported")
	}
	if caps.EffortValues.Set && !containsString(caps.EffortValues.List, level) {
		return drop("effort is outside the model's known values")
	}

	if caps.EffortNative != nil {
		if caps.EffortNative.Protocol() != DialectAnthropic {
			return drop("model effort control is unsupported")
		}
		switch caps.EffortNative.Path() {
		case "output_config.effort":
			wire := level
			if vals := caps.EffortNative.Values(); vals != nil {
				if mapped, ok := vals[level]; ok {
					s, ok := mapped.String()
					if !ok || !isAnthropicOutputConfigEffort(s) {
						return drop("no reviewed Anthropic wire mapping for this effort level")
					}
					wire = s
				}
			}
			if !isAnthropicOutputConfigEffort(wire) {
				return drop("no reviewed Anthropic wire mapping for this effort level")
			}
			if err := setAnthropicAdaptiveEffort(top, outCfg, wire); err != nil {
				return false, nil, false, err
			}
			return true, nil, true, nil
		case "thinking.budget_tokens":
			if caps.BudgetSupported != nil && !*caps.BudgetSupported {
				return drop("model budget control is unsupported")
			}
			vals := caps.EffortNative.Values()
			mapped, ok := vals[level]
			if !ok {
				return drop("no reviewed Anthropic wire mapping for this effort level")
			}
			budget, ok := mapped.Int()
			if !ok || budget < 1 {
				return drop("no reviewed Anthropic wire mapping for this effort level")
			}
			if (caps.BudgetMin != nil && budget < *caps.BudgetMin) || (caps.BudgetMax != nil && budget > *caps.BudgetMax) {
				return drop("budget is outside the model's known bounds")
			}
			thinkRaw, err := json.Marshal(map[string]any{"type": "enabled", "budget_tokens": budget})
			if err != nil {
				return false, nil, false, &protocol.RouterError{Status: 500, Code: "encoding_error", Msg: "failed to encode upstream request"}
			}
			top["thinking"] = thinkRaw
			if forced && outCfg != nil && hasKey(outCfg, "effort") {
				delete(outCfg, "effort")
				if len(outCfg) == 0 {
					delete(top, "output_config")
				} else if enc, err := json.Marshal(outCfg); err == nil {
					top["output_config"] = enc
				}
			}
			return true, nil, true, nil
		default:
			return drop("model effort control is unsupported")
		}
	}

	// No explicit EffortNative descriptor: admit output_config.effort +
	// adaptive thinking only when the capability contract explicitly declares
	// reasoning.effort.supported = true and the level is a reviewed Anthropic
	// output_config.effort literal.
	if caps.EffortSupported != nil && *caps.EffortSupported && isAnthropicOutputConfigEffort(level) {
		if err := setAnthropicAdaptiveEffort(top, outCfg, level); err != nil {
			return false, nil, false, err
		}
		return true, nil, true, nil
	}

	// No declared adaptive/native control: share the translated Anthropic
	// planner's reviewed budget table (thinking: {type: "enabled",
	// budget_tokens: N}, fitted below the request's max_tokens). Native
	// passthrough returns thinking blocks verbatim to an Anthropic client,
	// so the translated strict-mode refusal does not apply here.
	intent, ok := protocol.NewChatEffort(level)
	if !ok {
		return drop("no reviewed Anthropic wire mapping for this effort level")
	}
	var maxTokens *int
	if raw, ok := top["max_tokens"]; ok && !isNullRaw(raw) {
		var n int
		if err := json.Unmarshal(raw, &n); err == nil && n > 0 {
			maxTokens = &n
		}
	}
	planned, planLosses := protocol.PlanEffort(intent, caps, protocol.OrdinaryAnthropicRoute(maxTokens, true))
	budget, ok := planned.Budget()
	if !ok {
		stripExisting()
		if len(planLosses) == 0 {
			planLosses = []protocol.Loss{{Field: "reasoning_effort", Reason: "no reviewed Anthropic wire mapping for this effort level", Action: "dropped"}}
		}
		return mutated, planLosses, false, nil
	}
	thinkRaw, err := json.Marshal(map[string]any{"type": "enabled", "budget_tokens": budget})
	if err != nil {
		return false, nil, false, &protocol.RouterError{Status: 500, Code: "encoding_error", Msg: "failed to encode upstream request"}
	}
	top["thinking"] = thinkRaw
	if outCfg != nil && hasKey(outCfg, "effort") {
		delete(outCfg, "effort")
		if len(outCfg) == 0 {
			delete(top, "output_config")
		} else if enc, err := json.Marshal(outCfg); err == nil {
			top["output_config"] = enc
		}
	}
	return true, planLosses, true, nil
}

func setAnthropicAdaptiveEffort(top map[string]json.RawMessage, outCfg map[string]json.RawMessage, wire string) *protocol.RouterError {
	if outCfg == nil {
		outCfg = map[string]json.RawMessage{}
	}
	rawWire, err := json.Marshal(wire)
	if err != nil {
		return &protocol.RouterError{Status: 500, Code: "encoding_error", Msg: "failed to encode upstream request"}
	}
	outCfg["effort"] = rawWire
	encOut, err := json.Marshal(outCfg)
	if err != nil {
		return &protocol.RouterError{Status: 500, Code: "encoding_error", Msg: "failed to encode upstream request"}
	}
	top["thinking"] = json.RawMessage(`{"type":"adaptive"}`)
	top["output_config"] = encOut
	return nil
}

func isAnthropicOutputConfigEffort(s string) bool {
	switch s {
	case "low", "medium", "high", "xhigh", "max":
		return true
	default:
		return false
	}
}

// --- Native Gemini generateContent ---

func applyNativeGemini(top map[string]json.RawMessage, cfg Config, contract capability.Contract) (bool, []protocol.Loss, ApplyReport, *protocol.RouterError) {
	genRaw, genKey, genPresent, genCollision := findAlias(top, "generationConfig", "generation_config")
	if genCollision {
		return false, nil, ApplyReport{}, &protocol.RouterError{
			Status: 400,
			Code:   protocol.CodeInvalidRequest,
			Msg:    "'generationConfig' sets generationConfig more than once (camelCase and snake_case)",
		}
	}
	containerKey := "generationConfig"
	if genPresent {
		containerKey = genKey
	}
	var genObj map[string]json.RawMessage
	if genPresent && !isNullRaw(genRaw) {
		if err := json.Unmarshal(genRaw, &genObj); err != nil || genObj == nil {
			return false, nil, ApplyReport{}, &protocol.RouterError{
				Status: 400,
				Code:   protocol.CodeInvalidGeneration,
				Msg:    "'generationConfig' must be an object",
			}
		}
	}

	var (
		genMutated bool
		losses     []protocol.Loss
		report     ApplyReport
	)
	ensureGenObj := func() {
		if genObj == nil {
			genObj = map[string]json.RawMessage{}
		}
	}

	// temperature
	clientHasTemp := genObj != nil && hasNonNull(genObj, "temperature")
	if val, forced, apply := pickFloat(cfg.Defaults.Temperature, cfg.Force.Temperature, clientHasTemp); apply {
		if isCapabilityFalse(contract, "sampling.temperature.supported") {
			if forced && genObj != nil && hasKey(genObj, "temperature") {
				delete(genObj, "temperature")
				genMutated = true
			}
			losses = append(losses, protocol.Loss{Field: "temperature", Reason: "model capability is unsupported", Action: "dropped"})
		} else {
			ensureGenObj()
			raw, _ := json.Marshal(val)
			genObj["temperature"] = raw
			genMutated = true
			report.note("temperature", forced)
		}
	}

	// top_p -> topP / top_p
	if cfg.Defaults.TopP != nil || cfg.Force.TopP != nil {
		var topPPresent bool
		if genObj != nil {
			raw, _, present, collision := findAlias(genObj, "topP", "top_p")
			if collision {
				return false, nil, ApplyReport{}, &protocol.RouterError{
					Status: 400,
					Code:   protocol.CodeInvalidRequest,
					Msg:    "'generationConfig' sets topP more than once (camelCase and snake_case)",
				}
			}
			topPPresent = present && !isNullRaw(raw)
		}
		if val, forced, apply := pickFloat(cfg.Defaults.TopP, cfg.Force.TopP, topPPresent); apply {
			if isCapabilityFalse(contract, "sampling.top_p.supported") {
				if forced && genObj != nil {
					if hasKey(genObj, "topP") || hasKey(genObj, "top_p") {
						delete(genObj, "topP")
						delete(genObj, "top_p")
						genMutated = true
					}
				}
				losses = append(losses, protocol.Loss{Field: "top_p", Reason: "model capability is unsupported", Action: "dropped"})
			} else {
				ensureGenObj()
				delete(genObj, "top_p")
				raw, _ := json.Marshal(val)
				genObj["topP"] = raw
				genMutated = true
				report.note("top_p", forced)
			}
		}
	}

	// max_tokens -> maxOutputTokens / max_output_tokens
	if cfg.Defaults.MaxTokens != nil || cfg.Force.MaxTokens != nil {
		var maxPresent bool
		if genObj != nil {
			raw, _, present, collision := findAlias(genObj, "maxOutputTokens", "max_output_tokens")
			if collision {
				return false, nil, ApplyReport{}, &protocol.RouterError{
					Status: 400,
					Code:   protocol.CodeInvalidRequest,
					Msg:    "'generationConfig' sets maxOutputTokens more than once (camelCase and snake_case)",
				}
			}
			maxPresent = present && !isNullRaw(raw)
		}
		if val, forced, apply := pickInt(cfg.Defaults.MaxTokens, cfg.Force.MaxTokens, maxPresent); apply {
			ensureGenObj()
			delete(genObj, "max_output_tokens")
			raw, _ := json.Marshal(val)
			genObj["maxOutputTokens"] = raw
			genMutated = true
			report.note("max_tokens", forced)
		}
	}

	// reasoning_effort -> generationConfig.thinkingConfig
	if cfg.Defaults.ReasoningEffort != nil || cfg.Force.ReasoningEffort != nil {
		thinkKey := "thinkingConfig"
		var thinkObj map[string]json.RawMessage
		if genObj != nil {
			tRaw, tKey, tPresent, tCollision := findAlias(genObj, "thinkingConfig", "thinking_config")
			if tCollision {
				return false, nil, ApplyReport{}, &protocol.RouterError{
					Status: 400,
					Code:   protocol.CodeInvalidRequest,
					Msg:    "'thinkingConfig' sets thinkingConfig more than once (camelCase and snake_case)",
				}
			}
			if tPresent {
				thinkKey = tKey
				if !isNullRaw(tRaw) {
					if err := json.Unmarshal(tRaw, &thinkObj); err != nil || thinkObj == nil {
						return false, nil, ApplyReport{}, &protocol.RouterError{
							Status: 400,
							Code:   protocol.CodeInvalidGeneration,
							Msg:    "'thinkingConfig' must be an object",
						}
					}
				}
			}
		}
		clientHasThinking := hasGeminiThinkingControl(thinkObj)
		if val, forced, apply := pickString(cfg.Defaults.ReasoningEffort, cfg.Force.ReasoningEffort, clientHasThinking); apply {
			m, effLosses, applied, rerr := applyNativeGeminiEffort(&genObj, &thinkObj, thinkKey, val, forced, capability.ReasoningFor(contract))
			if rerr != nil {
				return false, nil, ApplyReport{}, rerr
			}
			if m {
				genMutated = true
			}
			losses = append(losses, effLosses...)
			if applied {
				report.EffectiveEffort = val
				report.note("reasoning_effort", forced)
			}
		}
	}

	if !genMutated {
		return false, losses, report, nil
	}

	if len(genObj) == 0 {
		delete(top, containerKey)
	} else {
		enc, err := json.Marshal(genObj)
		if err != nil {
			return false, nil, ApplyReport{}, &protocol.RouterError{
				Status: 500, Code: "encoding_error", Msg: "failed to encode upstream request",
			}
		}
		top[containerKey] = enc
	}
	return true, losses, report, nil
}

func applyNativeGeminiEffort(
	genObjPtr *map[string]json.RawMessage,
	thinkObjPtr *map[string]json.RawMessage,
	thinkKey string,
	level string,
	forced bool,
	caps capability.ReasoningCapabilities,
) (mutated bool, losses []protocol.Loss, applied bool, rerr *protocol.RouterError) {
	writeThink := func(tObj map[string]json.RawMessage) *protocol.RouterError {
		if *genObjPtr == nil {
			*genObjPtr = map[string]json.RawMessage{}
		}
		if len(tObj) == 0 {
			delete(*genObjPtr, thinkKey)
			return nil
		}
		enc, err := json.Marshal(tObj)
		if err != nil {
			return &protocol.RouterError{Status: 500, Code: "encoding_error", Msg: "failed to encode upstream request"}
		}
		(*genObjPtr)[thinkKey] = enc
		return nil
	}
	stripExisting := func() *protocol.RouterError {
		if !forced || *thinkObjPtr == nil {
			return nil
		}
		tObj := *thinkObjPtr
		changed := false
		for _, k := range []string{"thinkingLevel", "thinking_level", "thinkingBudget", "thinking_budget"} {
			if hasKey(tObj, k) {
				delete(tObj, k)
				changed = true
			}
		}
		if !changed {
			return nil
		}
		mutated = true
		return writeThink(tObj)
	}
	drop := func(reason string) (bool, []protocol.Loss, bool, *protocol.RouterError) {
		if err := stripExisting(); err != nil {
			return false, nil, false, err
		}
		return mutated, []protocol.Loss{{Field: "reasoning_effort", Reason: reason, Action: "dropped"}}, false, nil
	}

	if caps.Supported != nil && !*caps.Supported {
		if level == "none" {
			if err := stripExisting(); err != nil {
				return false, nil, false, err
			}
			return mutated, nil, false, nil
		}
		return drop("model capability is unsupported")
	}

	if level == "none" {
		if caps.ToggleSupported != nil && !*caps.ToggleSupported {
			return drop("model cannot disable thinking")
		}
		if caps.BudgetSupported != nil && !*caps.BudgetSupported {
			return drop("model budget control is unsupported")
		}
		tObj := *thinkObjPtr
		if tObj == nil {
			tObj = map[string]json.RawMessage{}
			*thinkObjPtr = tObj
		}
		delete(tObj, "thinkingLevel")
		delete(tObj, "thinking_level")
		delete(tObj, "thinking_budget")
		tObj["thinkingBudget"] = json.RawMessage(`0`)
		if err := writeThink(tObj); err != nil {
			return false, nil, false, err
		}
		return true, nil, true, nil
	}

	if caps.EffortSupported != nil && !*caps.EffortSupported {
		return drop("model capability is unsupported")
	}
	if caps.EffortValues.Set && !containsString(caps.EffortValues.List, level) {
		return drop("effort is outside the model's known values")
	}
	if caps.EffortNative != nil &&
		(caps.EffortNative.Protocol() != DialectGemini || caps.EffortNative.Path() != "generationConfig.thinkingConfig.thinkingLevel") {
		return drop("model effort control is unsupported")
	}
	wire, ok := protocol.GeminiThinkingLevelWire(level)
	if !ok {
		return drop("no reviewed Gemini thinking mapping for this control")
	}
	tObj := *thinkObjPtr
	if tObj == nil {
		tObj = map[string]json.RawMessage{}
		*thinkObjPtr = tObj
	}
	delete(tObj, "thinkingBudget")
	delete(tObj, "thinking_budget")
	delete(tObj, "thinking_level")
	rawWire, _ := json.Marshal(wire)
	tObj["thinkingLevel"] = rawWire
	if err := writeThink(tObj); err != nil {
		return false, nil, false, err
	}
	return true, nil, true, nil
}

// --- small helpers ---

func hasKey(m map[string]json.RawMessage, key string) bool {
	if m == nil {
		return false
	}
	_, ok := m[key]
	return ok
}

func hasNonNull(m map[string]json.RawMessage, key string) bool {
	if m == nil {
		return false
	}
	raw, ok := m[key]
	return ok && !isNullRaw(raw)
}

func isNullRaw(raw json.RawMessage) bool {
	return string(bytes.TrimSpace(raw)) == "null"
}

func findAlias(obj map[string]json.RawMessage, camel, snake string) (raw json.RawMessage, key string, present bool, collision bool) {
	cRaw, cOk := obj[camel]
	sRaw, sOk := obj[snake]
	if cOk && sOk {
		return nil, "", true, true
	}
	if cOk {
		return cRaw, camel, true, false
	}
	if sOk {
		return sRaw, snake, true, false
	}
	return nil, "", false, false
}

func hasGeminiThinkingControl(thinkObj map[string]json.RawMessage) bool {
	if thinkObj == nil {
		return false
	}
	for _, k := range []string{"thinkingLevel", "thinking_level", "thinkingBudget", "thinking_budget"} {
		if hasNonNull(thinkObj, k) {
			return true
		}
	}
	return false
}

func containsString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}
