package router

import (
	"net/http"
	"sort"
	"strings"

	"github.com/arhammahajan/router/internal/config"
)

// RouteRequest holds the request inputs consulted by routing rule evaluation.
// Body bytes are read-only and never mutated.
type RouteRequest struct {
	Ingress     string
	Model       string
	Headers     http.Header
	Body        []byte
	ClientName  string // optional precomputed telemetry.SanitizeClientName
	Stream      *bool  // non-nil when stream mode is URL-owned (Gemini) or fixed (count_tokens)
	AllowRefuse bool   // true on generation endpoints; false on count_tokens
}

// SkippedRule records a rule that matched all its request conditions but was
// skipped by context_window_check = "skip".
type SkippedRule struct {
	RuleName            string `json:"rule_name"`
	Reason              string `json:"reason"`
	Target              string `json:"target"`
	TargetContextWindow int64  `json:"target_context_window"`
}

// EvaluatedRule records the per-rule evaluation outcome for /diagnostics/explain.
// Strictly metadata-only: never carries header values, prompt text, or secrets.
type EvaluatedRule struct {
	RuleName            string   `json:"rule_name"`
	Outcome             string   `json:"outcome"` // "matched" | "no_match" | "disabled" | "out_of_scope" | "skipped_context_window" | "refused_context_window"
	MatchedConditions   []string `json:"matched_conditions,omitempty"`
	FailedConditions    []string `json:"failed_conditions,omitempty"`
	Target              string   `json:"target"`
	TargetContextWindow int64    `json:"target_context_window,omitempty"`
}

// RuleDecision is the output of routing rule evaluation. It returns ONLY a
// target route name plus an explanation (never a target list or retry loop),
// honoring the composition contract: rules run BEFORE Snapshot.Resolve.
type RuleDecision struct {
	RulesConfigured     int                `json:"rules_configured"`
	Matched             bool               `json:"matched"`
	Refused             bool               `json:"refused,omitempty"`
	RuleName            string             `json:"rule_name,omitempty"`
	Target              string             `json:"target,omitempty"`
	TargetContextWindow int64              `json:"target_context_window,omitempty"`
	MatchedConditions   []string           `json:"matched_conditions,omitempty"`
	SkippedRules        []SkippedRule      `json:"skipped_rules,omitempty"`
	Evaluated           []EvaluatedRule    `json:"evaluated,omitempty"`
	RequestProperties   *RequestProperties `json:"request_properties,omitempty"`
}

// HasRoutingRules reports whether this pinned snapshot has at least one
// enabled routing rule. When false, handlers skip rule evaluation completely
// with zero extra body parsing.
func (s *Snapshot) HasRoutingRules() bool {
	return s != nil && s.routing.HasEnabledRules()
}

// RoutingRuleCount returns the total number of configured routing rules
// (including disabled rules).
func (s *Snapshot) RoutingRuleCount() int {
	if s == nil || s.routing == nil {
		return 0
	}
	return len(s.routing.Rules)
}

// EvaluateRules runs ordered routing rule evaluation for request handling.
// It avoids body extraction entirely when no enabled rule's model scope
// matches req.Model.
func (s *Snapshot) EvaluateRules(req RouteRequest) RuleDecision {
	return s.evaluateRules(req, false)
}

// EvaluateRulesTrace runs the exact same ordered routing rule evaluation as
// EvaluateRules, additionally collecting per-rule outcomes and extracted
// metadata-only request properties for /diagnostics/explain.
func (s *Snapshot) EvaluateRulesTrace(req RouteRequest) RuleDecision {
	return s.evaluateRules(req, true)
}

func (s *Snapshot) evaluateRules(req RouteRequest, trace bool) RuleDecision {
	if s == nil || s.routing == nil || len(s.routing.Rules) == 0 {
		return RuleDecision{}
	}
	dec := RuleDecision{
		RulesConfigured: len(s.routing.Rules),
	}
	var (
		props          RequestProperties
		propsExtracted bool
	)
	ensureProps := func() RequestProperties {
		if !propsExtracted {
			props = extractRequestProperties(req)
			propsExtracted = true
		}
		return props
	}
	if trace {
		p := ensureProps()
		dec.RequestProperties = &p
	}

	for i := range s.routing.Rules {
		rule := &s.routing.Rules[i]
		if rule.Disabled {
			if trace {
				dec.Evaluated = append(dec.Evaluated, EvaluatedRule{
					RuleName: rule.Name,
					Outcome:  "disabled",
					Target:   rule.Target,
				})
			}
			continue
		}
		if !matchesAnyModelPattern(rule.Models, req.Model) {
			if trace {
				dec.Evaluated = append(dec.Evaluated, EvaluatedRule{
					RuleName:         rule.Name,
					Outcome:          "out_of_scope",
					FailedConditions: []string{"model_scope"},
					Target:           rule.Target,
				})
			}
			continue
		}

		// Model is in scope. Evaluate cheap non-body conditions first on the
		// hot path; in trace mode, evaluate all conditions so every reason is
		// reported clearly.
		matchedConds := []string{"model_scope"}
		var failedConds []string
		allOK := true

		// Ingress check (no body needed)
		if len(rule.Match.Ingress) > 0 {
			if containsString(rule.Match.Ingress, req.Ingress) {
				matchedConds = append(matchedConds, "ingress")
			} else {
				allOK = false
				failedConds = append(failedConds, "ingress")
			}
		}

		// Client check (no body needed)
		if (allOK || trace) && len(rule.Match.Client) > 0 {
			client := strings.TrimSpace(req.ClientName)
			if client == "" && req.Headers != nil {
				client = sanitizeClientName(req.Headers.Get("User-Agent"))
			}
			if matchesClientPattern(rule.Match.Client, client) {
				matchedConds = append(matchedConds, "client")
			} else {
				allOK = false
				failedConds = append(failedConds, "client")
			}
		}

		// Header presence checks (allowlisted header names only, no body needed)
		if (allOK || trace) && len(rule.Match.HeaderPresent) > 0 {
			for _, hdr := range rule.Match.HeaderPresent {
				label := "header_present:" + hdr
				if req.Headers != nil && strings.TrimSpace(req.Headers.Get(hdr)) != "" {
					matchedConds = append(matchedConds, label)
				} else {
					allOK = false
					failedConds = append(failedConds, label)
				}
			}
		}

		// Exact header equality checks (allowlisted header names only; never record values)
		if (allOK || trace) && len(rule.Match.Header) > 0 {
			hdrNames := make([]string, 0, len(rule.Match.Header))
			for k := range rule.Match.Header {
				hdrNames = append(hdrNames, k)
			}
			sort.Strings(hdrNames)
			for _, hdr := range hdrNames {
				label := "header:" + hdr
				expected := rule.Match.Header[hdr]
				if req.Headers != nil && req.Headers.Get(hdr) == expected {
					matchedConds = append(matchedConds, label)
				} else {
					allOK = false
					failedConds = append(failedConds, label)
				}
			}
		}

		// Body byte size bounds (no JSON parsing needed)
		bodyLen := int64(len(req.Body))
		if (allOK || trace) && rule.Match.MinBodyBytes != nil {
			if bodyLen >= *rule.Match.MinBodyBytes {
				matchedConds = append(matchedConds, "min_body_bytes")
			} else {
				allOK = false
				failedConds = append(failedConds, "min_body_bytes")
			}
		}
		if (allOK || trace) && rule.Match.MaxBodyBytes != nil {
			if bodyLen <= *rule.Match.MaxBodyBytes {
				matchedConds = append(matchedConds, "max_body_bytes")
			} else {
				allOK = false
				failedConds = append(failedConds, "max_body_bytes")
			}
		}

		// Conditions that require body extraction
		needBody := rule.Match.MinEstimatedTokens != nil ||
			rule.Match.MaxEstimatedTokens != nil ||
			rule.Match.HasTools != nil ||
			rule.Match.HasImages != nil ||
			rule.Match.HasThinking != nil ||
			rule.Match.Stream != nil ||
			rule.Match.ClaudeCodeSubagent != nil ||
			rule.Match.SystemContains != ""

		if (allOK || trace) && needBody {
			p := ensureProps()
			if rule.Match.MinEstimatedTokens != nil {
				if p.EstimatedTokens >= *rule.Match.MinEstimatedTokens {
					matchedConds = append(matchedConds, "min_estimated_tokens")
				} else {
					allOK = false
					failedConds = append(failedConds, "min_estimated_tokens")
				}
			}
			if rule.Match.MaxEstimatedTokens != nil {
				if p.EstimatedTokens <= *rule.Match.MaxEstimatedTokens {
					matchedConds = append(matchedConds, "max_estimated_tokens")
				} else {
					allOK = false
					failedConds = append(failedConds, "max_estimated_tokens")
				}
			}
			if rule.Match.HasTools != nil {
				if p.HasTools == *rule.Match.HasTools {
					matchedConds = append(matchedConds, "has_tools")
				} else {
					allOK = false
					failedConds = append(failedConds, "has_tools")
				}
			}
			if rule.Match.HasImages != nil {
				if p.HasImages == *rule.Match.HasImages {
					matchedConds = append(matchedConds, "has_images")
				} else {
					allOK = false
					failedConds = append(failedConds, "has_images")
				}
			}
			if rule.Match.HasThinking != nil {
				if p.HasThinking == *rule.Match.HasThinking {
					matchedConds = append(matchedConds, "has_thinking")
				} else {
					allOK = false
					failedConds = append(failedConds, "has_thinking")
				}
			}
			if rule.Match.Stream != nil {
				if p.Stream == *rule.Match.Stream {
					matchedConds = append(matchedConds, "stream")
				} else {
					allOK = false
					failedConds = append(failedConds, "stream")
				}
			}
			if rule.Match.ClaudeCodeSubagent != nil {
				if p.ClaudeCodeSubagent == *rule.Match.ClaudeCodeSubagent {
					matchedConds = append(matchedConds, "claude_code_subagent")
				} else {
					allOK = false
					failedConds = append(failedConds, "claude_code_subagent")
				}
			}
			if rule.Match.SystemContains != "" {
				if systemTextsContain(p.systemTexts, rule.Match.SystemContains) {
					matchedConds = append(matchedConds, "system_contains")
				} else {
					allOK = false
					failedConds = append(failedConds, "system_contains")
				}
			}
		}

		if !allOK {
			if trace {
				dec.Evaluated = append(dec.Evaluated, EvaluatedRule{
					RuleName:          rule.Name,
					Outcome:           "no_match",
					MatchedConditions: matchedConds,
					FailedConditions:  failedConds,
					Target:            rule.Target,
				})
			}
			continue
		}

		// All rule conditions matched. Run optional pre-call context-window check
		// against the target's known capability contract limits.context_window.
		cwMode := s.routing.EffectiveContextWindowCheck(rule)
		if cwMode == config.ContextWindowCheckSkip || cwMode == config.ContextWindowCheckRefuse {
			if targetCW, known := s.targetContextWindow(rule.Target); known {
				p := ensureProps()
				if p.EstimatedTokens > targetCW {
					if cwMode == config.ContextWindowCheckSkip {
						dec.SkippedRules = append(dec.SkippedRules, SkippedRule{
							RuleName:            rule.Name,
							Reason:              "context_window_exceeded",
							Target:              rule.Target,
							TargetContextWindow: targetCW,
						})
						if trace {
							dec.Evaluated = append(dec.Evaluated, EvaluatedRule{
								RuleName:            rule.Name,
								Outcome:             "skipped_context_window",
								MatchedConditions:   matchedConds,
								Target:              rule.Target,
								TargetContextWindow: targetCW,
							})
						}
						continue
					}
					// ContextWindowCheckRefuse: refuse on generation requests,
					// while allowing count_tokens to resolve the target so it
					// can perform exact counting without heuristic refusal.
					if req.AllowRefuse {
						dec.Refused = true
						dec.RuleName = rule.Name
						dec.Target = rule.Target
						dec.TargetContextWindow = targetCW
						dec.MatchedConditions = matchedConds
						if trace {
							dec.Evaluated = append(dec.Evaluated, EvaluatedRule{
								RuleName:            rule.Name,
								Outcome:             "refused_context_window",
								MatchedConditions:   matchedConds,
								Target:              rule.Target,
								TargetContextWindow: targetCW,
							})
						}
						return dec
					}
				}
			}
		}

		// First matching rule wins.
		dec.Matched = true
		dec.RuleName = rule.Name
		dec.Target = rule.Target
		dec.MatchedConditions = matchedConds
		if trace {
			dec.Evaluated = append(dec.Evaluated, EvaluatedRule{
				RuleName:          rule.Name,
				Outcome:           "matched",
				MatchedConditions: matchedConds,
				Target:            rule.Target,
			})
		}
		return dec
	}

	return dec
}

// targetContextWindow looks up the known limits.context_window for a rule's
// target route from this pinned snapshot's capability contract. Unknown or
// non-positive values return (0, false) and stay neutral.
func (s *Snapshot) targetContextWindow(target string) (int64, bool) {
	m, p, fault := s.Resolve(target)
	if fault != Found || m == nil || p == nil {
		return 0, false
	}
	contract := s.RequestCapability(m, p)
	val, ok := contract.Get("limits.context_window")
	if !ok {
		return 0, false
	}
	n, ok := val.Int()
	if !ok || n <= 0 {
		return 0, false
	}
	return n, true
}

func matchesAnyModelPattern(patterns []string, model string) bool {
	for _, pat := range patterns {
		if matchGlob(pat, model) {
			return true
		}
	}
	return false
}

func matchesClientPattern(patterns []string, sanitizedClient string) bool {
	if sanitizedClient == "" {
		return false
	}
	lowerFull := strings.ToLower(sanitizedClient)
	lowerProduct := lowerFull
	if idx := strings.IndexByte(lowerFull, ' '); idx > 0 {
		lowerProduct = lowerFull[:idx]
	}
	for _, pat := range patterns {
		if matchGlob(pat, lowerProduct) || matchGlob(pat, lowerFull) {
			return true
		}
	}
	return false
}

func containsString(list []string, target string) bool {
	for _, s := range list {
		if s == target {
			return true
		}
	}
	return false
}

func systemTextsContain(texts []string, needle string) bool {
	for _, t := range texts {
		if strings.Contains(t, needle) {
			return true
		}
	}
	return false
}

// matchGlob matches value against pattern supporting '*' (any sequence of
// runes, including '/') and '?' (any single rune). Linear-space, non-recursive.
func matchGlob(pattern, value string) bool {
	p := []rune(pattern)
	v := []rune(value)
	pi, vi := 0, 0
	starIdx, matchIdx := -1, 0
	for vi < len(v) {
		if pi < len(p) && (p[pi] == '?' || p[pi] == v[vi]) {
			pi++
			vi++
		} else if pi < len(p) && p[pi] == '*' {
			starIdx = pi
			matchIdx = vi
			pi++
		} else if starIdx != -1 {
			pi = starIdx + 1
			matchIdx++
			vi = matchIdx
		} else {
			return false
		}
	}
	for pi < len(p) && p[pi] == '*' {
		pi++
	}
	return pi == len(p)
}
