package capability

import (
	"strings"

	"github.com/arhammahajan/router/internal/litellm"
)

// ApplyLiteLLMFallback layers lowest-priority fallback metadata from the
// checked-in LiteLLM snapshot onto c.
//
// Precedence rules:
//   - Only fills leaves whose current value in c is null (unknown). Never
//     overrides explicit config, operator overrides, reviewed assets, or live
//     probes.
//   - Fills limits.context_window (from max_input_tokens),
//     limits.max_output_tokens (from max_output_tokens), and
//     reasoning.supported (from supports_reasoning) only when the LiteLLM
//     snapshot actually provides them. Never invents effort values, defaults,
//     budgets, toggles, modalities, or tool support.
//   - Matches conservatively via snap.Lookup (exact upstream ID or documented
//     provider-prefix strip; never fuzzy).
//
// Returns true when at least one leaf was populated. When populated, stamps
// the "litellm" provenance source on c.
func (c *Contract) ApplyLiteLLMFallback(upstreamModelID string, snap *litellm.Snapshot) bool {
	if c == nil || snap == nil {
		return false
	}
	matchedKey, model, kind := snap.LookupMatch(upstreamModelID)
	if kind == litellm.MatchNone {
		return false
	}
	applied := false
	fillIfUnknown := func(path string, v Value, field string) {
		if cur, exists := c.Get(path); exists && !cur.IsNull() {
			return
		}
		src := "litellm." + field
		c.put(path, v, &src, KindFallback)
		applied = true
	}
	if model.MaxInputTokens > 0 {
		fillIfUnknown("limits.context_window", IntValue(int64(model.MaxInputTokens)), "max_input_tokens")
	}
	if model.MaxOutputTokens > 0 {
		fillIfUnknown("limits.max_output_tokens", IntValue(int64(model.MaxOutputTokens)), "max_output_tokens")
	}
	if model.SupportsReasoning != nil {
		// Never write reasoning.supported=false if a higher-priority source
		// already asserted a dependent reasoning.* positive (which Normalize
		// would then suppress).
		if *model.SupportsReasoning || !c.hasReasoningPositive() {
			fillIfUnknown("reasoning.supported", BoolValue(*model.SupportsReasoning), "supports_reasoning")
		}
	}
	if !applied {
		return false
	}
	if c.sources == nil {
		c.sources = map[string]*Source{}
	}
	prov := snap.Provenance()
	ver := "bundled LiteLLM model catalog snapshot; fallback metadata only"
	ms := matchedKey
	src := &Source{
		verification: &ver,
		modelSource:  &ms,
	}
	if wall, ok := prov.RetrievedWall(); ok {
		src.retrievedAt = &wall
	}
	if prov.SourceURL != "" {
		u := prov.SourceURL
		src.reviewSource = &u
	}
	if prov.RetrievedDate != "" {
		d := prov.RetrievedDate
		src.reviewedOn = &d
	}
	if prov.LiteLLMCommit != "" {
		r := prov.LiteLLMCommit
		src.repoRevision = &r
	}
	if prov.TrimmedSHA256 != "" {
		h := prov.TrimmedSHA256
		src.snapshotSHA = &h
	}
	if model.Provider != "" {
		p := model.Provider
		src.litellmProvider = &p
	}
	if model.DeprecationDate != "" && kind != litellm.MatchStripped {
		dd := model.DeprecationDate
		src.deprecationDate = &dd
	}
	c.sources["litellm"] = src
	return true
}

func (c *Contract) hasReasoningPositive() bool {
	for path, f := range c.facts {
		if !strings.HasPrefix(path, "reasoning.") || path == "reasoning.supported" {
			continue
		}
		if f.value.IsNull() || f.value.IsFalse() {
			continue
		}
		return true
	}
	return false
}

// PromptCacheCapabilities holds prompt-caching support and minimum prefix
// length resolved from the checked-in LiteLLM fallback snapshot.
type PromptCacheCapabilities struct {
	// Supported is nil when unknown, true when supported, or false when the
	// model is known not to support prompt caching.
	Supported *bool
	// MinTokens is the minimum cacheable prefix length in tokens (0 when
	// unspecified/unknown; callers apply their documented default).
	MinTokens int
}

// KnownUnsupported reports whether prompt caching is explicitly known to be
// unsupported for this model.
func (p PromptCacheCapabilities) KnownUnsupported() bool {
	return p.Supported != nil && !*p.Supported
}

// PromptCacheFor resolves prompt-caching metadata for upstreamModelID from
// snap using conservative LookupMatch (exact, namespace, or documented
// prefix-strip; never fuzzy). Returns zero values when snap is nil or no
// entry matches.
func PromptCacheFor(upstreamModelID string, snap *litellm.Snapshot) PromptCacheCapabilities {
	if snap == nil || strings.TrimSpace(upstreamModelID) == "" {
		return PromptCacheCapabilities{}
	}
	_, model, kind := snap.LookupMatch(upstreamModelID)
	if kind == litellm.MatchNone {
		return PromptCacheCapabilities{}
	}
	out := PromptCacheCapabilities{
		MinTokens: model.PromptCacheMinTokens,
	}
	if model.SupportsPromptCaching != nil {
		b := *model.SupportsPromptCaching
		out.Supported = &b
	}
	return out
}
