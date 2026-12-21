// Package requestparams validates, layers, and applies operator-configured
// per-provider and per-route default and forced generation parameters.
//
// Parameters are strictly typed from a closed allowlist:
//   - reasoning_effort ("none" | "minimal" | "low" | "medium" | "high" | "xhigh" | "max")
//   - max_tokens (positive integer in [1, math.MaxInt32])
//   - temperature (finite number in [0, 2])
//   - top_p (finite number in [0, 1])
//
// Defaults apply only when the client omitted the parameter (or sent explicit
// null). Forced values replace any client value. Route-level settings override
// provider-level settings across both sets (a route default replaces a
// provider force for the same key, and vice versa).
package requestparams

import (
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
)

// Dialects mirrored here so internal/requestparams stays below internal/provider
// without introducing an import cycle.
const (
	DialectOpenAIChat      = "openai-chat"
	DialectOpenAIResponses = "openai-responses"
	DialectAnthropic       = "anthropic"
	DialectGemini          = "gemini"
)

// reasoningEffortLevels is the closed normalized reasoning effort vocabulary
// in ascending order.
var reasoningEffortLevels = []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}

// AllowedKeys lists the closed parameter allowlist for defaults and force tables.
var AllowedKeys = []string{"max_tokens", "reasoning_effort", "temperature", "top_p"}

// ReasoningEffortLevels returns a copy of the allowed effort level names.
func ReasoningEffortLevels() []string {
	return slices.Clone(reasoningEffortLevels)
}

// NormalizeReasoningEffort trims and lowercases effort and checks membership
// in the closed level vocabulary.
func NormalizeReasoningEffort(effort string) (string, bool) {
	norm := strings.ToLower(strings.TrimSpace(effort))
	if norm == "" || !slices.Contains(reasoningEffortLevels, norm) {
		return "", false
	}
	return norm, true
}

// Params holds a closed, typed set of generation parameter values.
// A nil pointer means the parameter is not configured.
type Params struct {
	ReasoningEffort *string  `json:"reasoning_effort,omitempty"`
	MaxTokens       *int     `json:"max_tokens,omitempty"`
	Temperature     *float64 `json:"temperature,omitempty"`
	TopP            *float64 `json:"top_p,omitempty"`
}

// IsZero reports whether no parameters are configured.
func (p Params) IsZero() bool {
	return p.ReasoningEffort == nil && p.MaxTokens == nil && p.Temperature == nil && p.TopP == nil
}

// Clone returns a deep copy of p so snapshots cannot be mutated through inputs.
func (p Params) Clone() Params {
	out := Params{}
	if p.ReasoningEffort != nil {
		v := *p.ReasoningEffort
		out.ReasoningEffort = &v
	}
	if p.MaxTokens != nil {
		v := *p.MaxTokens
		out.MaxTokens = &v
	}
	if p.Temperature != nil {
		v := *p.Temperature
		out.Temperature = &v
	}
	if p.TopP != nil {
		v := *p.TopP
		out.TopP = &v
	}
	return out
}

// Config holds the defaults (applied only when absent) and force (always
// applied, replacing client values) parameter sets for one provider or route.
type Config struct {
	Defaults Params `json:"defaults,omitempty"`
	Force    Params `json:"force,omitempty"`
}

// IsZero reports whether neither defaults nor force configure any parameter.
func (c Config) IsZero() bool {
	return c.Defaults.IsZero() && c.Force.IsZero()
}

// Clone returns a deep copy of c.
func (c Config) Clone() Config {
	return Config{
		Defaults: c.Defaults.Clone(),
		Force:    c.Force.Clone(),
	}
}

// Layer returns c with over applied on top (for example, route-level over
// provider-level). Precedence holds across both sets per parameter:
//   - a key forced in over becomes forced (clearing any base default/force);
//   - a key defaulted in over becomes a default (clearing any base force/default);
//   - a key unset in over keeps its base default or force unchanged.
func (c Config) Layer(over Config) Config {
	out := c.Clone()
	layerString(&out.Defaults.ReasoningEffort, &out.Force.ReasoningEffort, over.Defaults.ReasoningEffort, over.Force.ReasoningEffort)
	layerInt(&out.Defaults.MaxTokens, &out.Force.MaxTokens, over.Defaults.MaxTokens, over.Force.MaxTokens)
	layerFloat(&out.Defaults.Temperature, &out.Force.Temperature, over.Defaults.Temperature, over.Force.Temperature)
	layerFloat(&out.Defaults.TopP, &out.Force.TopP, over.Defaults.TopP, over.Force.TopP)
	return out
}

// Effective merges provider-level and route-level parameter configs with
// route-level winning on every configured key.
func Effective(providerCfg, routeCfg Config) Config {
	if providerCfg.IsZero() {
		return routeCfg.Clone()
	}
	if routeCfg.IsZero() {
		return providerCfg.Clone()
	}
	return providerCfg.Layer(routeCfg)
}

func layerString(def, force **string, overDef, overForce *string) {
	if overForce != nil {
		v := *overForce
		*force = &v
		*def = nil
		return
	}
	if overDef != nil {
		v := *overDef
		*def = &v
		*force = nil
	}
}

func layerInt(def, force **int, overDef, overForce *int) {
	if overForce != nil {
		v := *overForce
		*force = &v
		*def = nil
		return
	}
	if overDef != nil {
		v := *overDef
		*def = &v
		*force = nil
	}
}

func layerFloat(def, force **float64, overDef, overForce *float64) {
	if overForce != nil {
		v := *overForce
		*force = &v
		*def = nil
		return
	}
	if overDef != nil {
		v := *overDef
		*def = &v
		*force = nil
	}
}

// ApplyReport summarizes which defaults and forces were actually applied to a
// request. Strictly metadata-only: carries parameter names and the normalized
// effort enum (which telemetry already records), never numeric values or
// request content.
type ApplyReport struct {
	DefaultsApplied []string
	ForcesApplied   []string
	EffectiveEffort string
}

// AnyApplied reports whether at least one default or forced parameter took effect.
func (r ApplyReport) AnyApplied() bool {
	return len(r.DefaultsApplied) > 0 || len(r.ForcesApplied) > 0
}

// Summary formats a compact deterministic metadata token string for telemetry,
// such as "default:reasoning_effort,force:max_tokens". Empty when nothing applied.
func (r ApplyReport) Summary() string {
	if !r.AnyApplied() {
		return ""
	}
	parts := make([]string, 0, len(r.DefaultsApplied)+len(r.ForcesApplied))
	for _, k := range r.DefaultsApplied {
		parts = append(parts, "default:"+k)
	}
	for _, k := range r.ForcesApplied {
		parts = append(parts, "force:"+k)
	}
	sort.Strings(parts)
	return strings.Join(parts, ",")
}

func (r *ApplyReport) note(param string, forced bool) {
	if forced {
		r.ForcesApplied = append(r.ForcesApplied, param)
	} else {
		r.DefaultsApplied = append(r.DefaultsApplied, param)
	}
}

// ParseConfig parses optional "defaults" and "force" subtables from parent
// (a provider or [[models]] table) and rejects any parameter set in both.
func ParseConfig(parent map[string]any, where string) (Config, error) {
	var cfg Config
	if raw, ok := parent["defaults"]; ok {
		p, err := ParseTable(raw, where+".defaults")
		if err != nil {
			return Config{}, err
		}
		cfg.Defaults = p
	}
	if raw, ok := parent["force"]; ok {
		p, err := ParseTable(raw, where+".force")
		if err != nil {
			return Config{}, err
		}
		cfg.Force = p
	}
	if err := checkDisjoint(cfg.Defaults, cfg.Force, where); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// ParseTable strictly validates one TOML/JSON parameter table against the
// closed allowlist, types, and numeric/enum bounds. Error messages are
// value-free (naming only key paths and expected shapes/ranges).
func ParseTable(raw any, where string) (Params, error) {
	tab, ok := raw.(map[string]any)
	if !ok {
		return Params{}, fmt.Errorf("%s: must be a table", where)
	}
	keys := make([]string, 0, len(tab))
	for k := range tab {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var out Params
	for _, k := range keys {
		val := tab[k]
		switch k {
		case "reasoning_effort":
			s, ok := val.(string)
			if !ok {
				return Params{}, fmt.Errorf("%s.reasoning_effort: must be a string (one of: %s)", where, strings.Join(reasoningEffortLevels, ", "))
			}
			norm, ok := NormalizeReasoningEffort(s)
			if !ok {
				return Params{}, fmt.Errorf("%s.reasoning_effort: unsupported effort level (supported: %s)", where, strings.Join(reasoningEffortLevels, ", "))
			}
			out.ReasoningEffort = &norm
		case "max_tokens":
			n, ok := val.(int64)
			if !ok || n < 1 || n > math.MaxInt32 {
				return Params{}, fmt.Errorf("%s.max_tokens: must be an integer between 1 and %d", where, math.MaxInt32)
			}
			v := int(n)
			out.MaxTokens = &v
		case "temperature":
			f, ok := asFiniteNumber(val)
			if !ok || f < 0 || f > 2 {
				return Params{}, fmt.Errorf("%s.temperature: must be a finite number between 0 and 2", where)
			}
			out.Temperature = &f
		case "top_p":
			f, ok := asFiniteNumber(val)
			if !ok || f < 0 || f > 1 {
				return Params{}, fmt.Errorf("%s.top_p: must be a finite number between 0 and 1", where)
			}
			out.TopP = &f
		default:
			return Params{}, fmt.Errorf("%s.%s: unsupported parameter (supported: %s)", where, k, strings.Join(AllowedKeys, ", "))
		}
	}
	return out, nil
}

func checkDisjoint(defaults, force Params, where string) error {
	if defaults.MaxTokens != nil && force.MaxTokens != nil {
		return fmt.Errorf("%s: parameter %q cannot be set in both 'defaults' and 'force'", where, "max_tokens")
	}
	if defaults.ReasoningEffort != nil && force.ReasoningEffort != nil {
		return fmt.Errorf("%s: parameter %q cannot be set in both 'defaults' and 'force'", where, "reasoning_effort")
	}
	if defaults.Temperature != nil && force.Temperature != nil {
		return fmt.Errorf("%s: parameter %q cannot be set in both 'defaults' and 'force'", where, "temperature")
	}
	if defaults.TopP != nil && force.TopP != nil {
		return fmt.Errorf("%s: parameter %q cannot be set in both 'defaults' and 'force'", where, "top_p")
	}
	return nil
}

func asFiniteNumber(v any) (float64, bool) {
	switch n := v.(type) {
	case int64:
		return float64(n), true
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return 0, false
		}
		return n, true
	default:
		return 0, false
	}
}
