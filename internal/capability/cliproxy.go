// Boundary sketch (embedded CLIProxyAPI capability vertical): owns the
// closed CLIProxyModelObs (private, cloned), its validating constructor
// from the plain CLIProxyModelInfo input, and the pure applier onto a
// catalog Contract. Inputs: one model's fields as the embedded proxy's
// model registry reports them, and the publication wall time. Outputs:
// reported leaves with cliproxy.registry.<field> sources plus the
// "cliproxy" provenance source. No SDK types, network, filesystem, clock,
// registry, lock or worker access here; the cliproxy package translates
// SDK values into CLIProxyModelInfo.
//
// Only facts the registry states are published: an absent field stays
// unknown, never false. A present modality list reports every closed
// modality (absent members false), matching the llama architecture rule.
package capability

import (
	"sort"
	"strings"
)

// CLIProxyModelInfo is the plain, untrusted input for one registry model.
// Zero values mean "not reported".
type CLIProxyModelInfo struct {
	ContextLength       int
	InputTokenLimit     int
	MaxCompletionTokens int
	InputModalities     []string
	OutputModalities    []string
	// Thinking is nil when the registry carries no thinking object.
	Thinking            *CLIProxyThinking
	SupportedParameters []string
}

// CLIProxyThinking mirrors the registry's thinking support object.
type CLIProxyThinking struct {
	Min         int
	Max         int
	ZeroAllowed bool
	Levels      []string
}

// CLIProxyModelObs is one validated registry observation. Nil means no
// observed evidence (for example a cache restore). Use Clone to copy.
type CLIProxyModelObs struct {
	contextWindow *int64
	maxInput      *int64
	maxOutput     *int64
	inPresent     bool
	in            []string
	outPresent    bool
	out           []string
	thinking      bool
	levels        []string
	budgetMin     *int64
	budgetMax     *int64
	toggle        bool
	tools         bool
}

// NewCLIProxyModelObs validates and normalizes one registry model. It
// never fails: invalid members are dropped and stay unknown.
func NewCLIProxyModelObs(in CLIProxyModelInfo) *CLIProxyModelObs {
	o := &CLIProxyModelObs{
		contextWindow: positive(in.ContextLength),
		maxInput:      positive(in.InputTokenLimit),
		maxOutput:     positive(in.MaxCompletionTokens),
	}
	o.in, o.inPresent = cliproxyModalities(in.InputModalities)
	o.out, o.outPresent = cliproxyModalities(in.OutputModalities)
	if t := in.Thinking; t != nil {
		o.thinking = true
		o.levels = cliproxyLevels(t.Levels)
		if t.Max > 0 {
			o.budgetMax = positive(t.Max)
			if t.Min >= 0 && t.Min <= t.Max {
				v := int64(t.Min)
				o.budgetMin = &v
			}
		}
		o.toggle = t.ZeroAllowed || containsString(o.levels, "none")
	}
	for _, p := range in.SupportedParameters {
		if strings.EqualFold(strings.TrimSpace(p), "tools") {
			o.tools = true
		}
	}
	return o
}

// Clone deep-copies the observation (nil stays nil).
func (o *CLIProxyModelObs) Clone() *CLIProxyModelObs {
	if o == nil {
		return nil
	}
	cp := *o
	cp.contextWindow = copyIntPtr(o.contextWindow)
	cp.maxInput = copyIntPtr(o.maxInput)
	cp.maxOutput = copyIntPtr(o.maxOutput)
	cp.budgetMin = copyIntPtr(o.budgetMin)
	cp.budgetMax = copyIntPtr(o.budgetMax)
	cp.in = append([]string(nil), o.in...)
	cp.out = append([]string(nil), o.out...)
	cp.levels = append([]string(nil), o.levels...)
	return &cp
}

// ApplyCLIProxyObs layers the observation onto c as reported facts and
// stamps the "cliproxy" provenance source at the publication wall time.
// A nil observation leaves c unchanged.
func (c *Contract) ApplyCLIProxyObs(o *CLIProxyModelObs, wall float64) {
	if o == nil {
		return
	}
	if c.sources == nil {
		c.sources = map[string]*Source{}
	}
	w := wall
	ver := "reported by the embedded CLIProxyAPI model registry"
	c.sources["cliproxy"] = &Source{retrievedAt: &w, verification: &ver}
	put := func(path string, v Value, field string) {
		s := "cliproxy.registry." + field
		c.put(path, v, &s, KindReported)
	}
	if o.contextWindow != nil {
		put("limits.context_window", IntValue(*o.contextWindow), "context_length")
	}
	if o.maxInput != nil {
		put("limits.max_input_tokens", IntValue(*o.maxInput), "input_token_limit")
	}
	if o.maxOutput != nil {
		put("limits.max_output_tokens", IntValue(*o.maxOutput), "max_completion_tokens")
	}
	if o.inPresent {
		for _, m := range modalities {
			put("modalities.input."+m, BoolValue(containsString(o.in, m)), "input_modalities")
		}
	}
	if o.outPresent {
		for _, m := range modalities {
			put("modalities.output."+m, BoolValue(containsString(o.out, m)), "output_modalities")
		}
	}
	if o.thinking {
		put("reasoning.supported", BoolValue(true), "thinking")
		if len(o.levels) > 0 {
			put("reasoning.effort.supported", BoolValue(true), "thinking.levels")
			if v, ok := StringListValue(o.levels); ok {
				put("reasoning.effort.values", v, "thinking.levels")
			}
		}
		if o.budgetMax != nil {
			put("reasoning.budget.supported", BoolValue(true), "thinking.max")
			put("reasoning.budget.max_tokens", IntValue(*o.budgetMax), "thinking.max")
			if o.budgetMin != nil {
				put("reasoning.budget.min_tokens", IntValue(*o.budgetMin), "thinking.min")
			}
		}
		if o.toggle {
			put("reasoning.toggle.supported", BoolValue(true), "thinking.zero_allowed")
		}
	}
	if o.tools {
		put("tools.supported", BoolValue(true), "supported_parameters")
	}
}

func positive(n int) *int64 {
	if n <= 0 {
		return nil
	}
	v := int64(n)
	return &v
}

// cliproxyModalities maps registry modality names (bare names such as
// "text"/"image" or MIME types such as "image/png", "application/pdf") onto
// the closed modality vocabulary. Unrecognized names are ignored; a list
// with no recognized member is treated as absent.
func cliproxyModalities(list []string) ([]string, bool) {
	set := map[string]bool{}
	for _, raw := range list {
		m := strings.ToLower(strings.TrimSpace(raw))
		switch {
		case m == "text" || strings.HasPrefix(m, "text/"):
			set["text"] = true
		case m == "image" || strings.HasPrefix(m, "image/"):
			set["image"] = true
		case m == "audio" || strings.HasPrefix(m, "audio/"):
			set["audio"] = true
		case m == "video" || strings.HasPrefix(m, "video/"):
			set["video"] = true
		case m == "pdf" || m == "application/pdf":
			set["pdf"] = true
		case m == "embedding" || m == "embeddings":
			set["embedding"] = true
		}
	}
	if len(set) == 0 {
		return nil, false
	}
	out := make([]string, 0, len(set))
	for m := range set {
		out = append(out, m)
	}
	sort.Strings(out)
	return out, true
}

// cliproxyLevels trims, lowercases and de-duplicates effort levels while
// keeping the registry's order.
func cliproxyLevels(levels []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, raw := range levels {
		l := strings.ToLower(strings.TrimSpace(raw))
		if l == "" || seen[l] {
			continue
		}
		seen[l] = true
		out = append(out, l)
	}
	return out
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
