package telemetry

import (
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/litellm"
)

// PriceTier overrides base per-1M-token rates when a request's total input
// token count strictly exceeds AboveInputTokens.
type PriceTier struct {
	AboveInputTokens int64   `json:"above_input_tokens"`
	InputPerM        float64 `json:"input_per_m"`
	OutputPerM       float64 `json:"output_per_m"`
	CacheReadPerM    float64 `json:"cache_read_per_m,omitempty"`
	CacheWritePerM   float64 `json:"cache_write_per_m,omitempty"`
	CacheWrite1hPerM float64 `json:"cache_write_1h_per_m,omitempty"`
}

// PriceRate is the API list rate in USD per 1,000,000 tokens.
type PriceRate struct {
	InputPerM        float64     `json:"input_per_m"`
	OutputPerM       float64     `json:"output_per_m"`
	CacheReadPerM    float64     `json:"cache_read_per_m"`
	CacheWritePerM   float64     `json:"cache_write_per_m"`
	CacheWrite1hPerM float64     `json:"cache_write_1h_per_m,omitempty"`
	Tiers            []PriceTier `json:"tiers,omitempty"`
}

func (r PriceRate) clone() PriceRate {
	if len(r.Tiers) > 0 {
		r.Tiers = slices.Clone(r.Tiers)
	}
	return r
}

// EffectiveRates returns the per-1M-token rates applicable to a request with
// totalInputTokens. When Tiers are present, the tier with the highest
// AboveInputTokens strictly less than totalInputTokens wins; otherwise base
// rates apply.
func (r PriceRate) EffectiveRates(totalInputTokens int64) (inputPerM, outputPerM, cacheReadPerM, cacheWritePerM, cacheWrite1hPerM float64) {
	inputPerM = r.InputPerM
	outputPerM = r.OutputPerM
	cacheReadPerM = r.CacheReadPerM
	cacheWritePerM = r.CacheWritePerM
	cacheWrite1hPerM = r.CacheWrite1hPerM

	var bestThreshold int64 = -1
	var matched *PriceTier
	for i := range r.Tiers {
		t := &r.Tiers[i]
		if t.AboveInputTokens > 0 && totalInputTokens > t.AboveInputTokens && t.AboveInputTokens > bestThreshold {
			bestThreshold = t.AboveInputTokens
			matched = t
		}
	}
	if matched != nil {
		inputPerM = matched.InputPerM
		outputPerM = matched.OutputPerM
		cacheReadPerM = matched.CacheReadPerM
		cacheWritePerM = matched.CacheWritePerM
		cacheWrite1hPerM = matched.CacheWrite1hPerM
	}
	return inputPerM, outputPerM, cacheReadPerM, cacheWritePerM, cacheWrite1hPerM
}

// CostUSD computes the USD cost for a request's token counts.
// inputTokens includes cacheReadTokens (standard OpenAI/Gemini/normalized convention);
// uncached input is billed at InputPerM, cacheRead at CacheReadPerM, cacheWrite at
// CacheWritePerM, and output + reasoning at OutputPerM. When Tiers are present,
// the applicable long-context tier is chosen from inputTokens + cacheWriteTokens.
func (r PriceRate) CostUSD(inputTokens, cacheReadTokens, cacheWriteTokens, outputTokens, reasoningTokens int64) float64 {
	return r.CostUSDWith1h(inputTokens, cacheReadTokens, cacheWriteTokens, 0, outputTokens, reasoningTokens)
}

// CostUSDWith1h computes the USD cost with separate accounting for 1-hour
// ephemeral cache writes (cacheWrite1hTokens, a subset of cacheWriteTokens).
// When no tier data applies and cacheWrite1hTokens == 0, behavior is identical
// to flat CostUSD.
func (r PriceRate) CostUSDWith1h(inputTokens, cacheReadTokens, cacheWriteTokens, cacheWrite1hTokens, outputTokens, reasoningTokens int64) float64 {
	uncached := inputTokens - cacheReadTokens
	if uncached < 0 {
		uncached = 0
	}
	if cacheWrite1hTokens < 0 {
		cacheWrite1hTokens = 0
	}
	if cacheWrite1hTokens > cacheWriteTokens {
		cacheWrite1hTokens = cacheWriteTokens
	}
	cacheWrite5m := cacheWriteTokens - cacheWrite1hTokens

	// Total prompt input tokens for long-context tier selection: inputTokens
	// already includes cacheReadTokens; cacheWriteTokens is separate in
	// RequestRecord (Anthropic's input_tokens + cache_read + cache_creation).
	totalInput := inputTokens + cacheWriteTokens
	inRate, outRate, cacheReadRate, cacheWriteRate, cacheWrite1hRate := r.EffectiveRates(totalInput)
	if cacheReadRate == 0 && inRate > 0 {
		// Default cache read discount if unspecified: 10% of input price.
		cacheReadRate = inRate * 0.1
	}
	if cacheWriteRate == 0 && inRate > 0 {
		cacheWriteRate = inRate * 1.25
	}
	if cacheWrite1hRate == 0 {
		cacheWrite1hRate = cacheWriteRate
	}
	cost := float64(uncached)*inRate +
		float64(cacheReadTokens)*cacheReadRate +
		float64(cacheWrite5m)*cacheWriteRate +
		float64(cacheWrite1hTokens)*cacheWrite1hRate +
		float64(outputTokens+reasoningTokens)*outRate
	return cost / 1_000_000.0
}

// CurrencyInfo maps display currency codes to symbol and approximate FX rate from USD.
type CurrencyInfo struct {
	Code   string  `json:"code"`
	Symbol string  `json:"symbol"`
	Rate   float64 `json:"rate"`
}

var SupportedCurrencies = map[string]CurrencyInfo{
	"USD": {Code: "USD", Symbol: "$", Rate: 1.0},
	"EUR": {Code: "EUR", Symbol: "€", Rate: 0.92},
	"GBP": {Code: "GBP", Symbol: "£", Rate: 0.79},
	"INR": {Code: "INR", Symbol: "₹", Rate: 84.5},
	"JPY": {Code: "JPY", Symbol: "¥", Rate: 152.0},
	"CNY": {Code: "CNY", Symbol: "¥", Rate: 7.25},
	"CAD": {Code: "CAD", Symbol: "CA$", Rate: 1.39},
	"AUD": {Code: "AUD", Symbol: "A$", Rate: 1.54},
	"CHF": {Code: "CHF", Symbol: "CHF ", Rate: 0.88},
	"KRW": {Code: "KRW", Symbol: "₩", Rate: 1380.0},
	"SGD": {Code: "SGD", Symbol: "S$", Rate: 1.34},
}

// builtinPricing provides sensible API list-price defaults (USD per 1M tokens)
// matched longest-prefix-first after stripping provider prefixes like
// "opencode-go/", "openai/", "anthropic/", "google/".
var builtinPricing = map[string]PriceRate{
	// Anthropic Claude family
	"claude-opus-4":     {InputPerM: 15.0, OutputPerM: 75.0, CacheReadPerM: 1.5, CacheWritePerM: 18.75},
	"claude-opus-5":     {InputPerM: 15.0, OutputPerM: 75.0, CacheReadPerM: 1.5, CacheWritePerM: 18.75},
	"claude-3-opus":     {InputPerM: 15.0, OutputPerM: 75.0, CacheReadPerM: 1.5, CacheWritePerM: 18.75},
	"claude-sonnet-4":   {InputPerM: 3.0, OutputPerM: 15.0, CacheReadPerM: 0.3, CacheWritePerM: 3.75},
	"claude-sonnet-5":   {InputPerM: 3.0, OutputPerM: 15.0, CacheReadPerM: 0.3, CacheWritePerM: 3.75},
	"claude-3-7-sonnet": {InputPerM: 3.0, OutputPerM: 15.0, CacheReadPerM: 0.3, CacheWritePerM: 3.75},
	"claude-3-5-sonnet": {InputPerM: 3.0, OutputPerM: 15.0, CacheReadPerM: 0.3, CacheWritePerM: 3.75},
	"claude-haiku-4":    {InputPerM: 0.8, OutputPerM: 4.0, CacheReadPerM: 0.08, CacheWritePerM: 1.0},
	"claude-3-5-haiku":  {InputPerM: 0.8, OutputPerM: 4.0, CacheReadPerM: 0.08, CacheWritePerM: 1.0},
	"claude-3-haiku":    {InputPerM: 0.25, OutputPerM: 1.25, CacheReadPerM: 0.03, CacheWritePerM: 0.3},

	// OpenAI GPT / Codex / o-series
	"gpt-5-nano":   {InputPerM: 0.05, OutputPerM: 0.40, CacheReadPerM: 0.005},
	"gpt-5-mini":   {InputPerM: 0.25, OutputPerM: 2.00, CacheReadPerM: 0.025},
	"gpt-5":        {InputPerM: 1.25, OutputPerM: 10.0, CacheReadPerM: 0.125},
	"gpt-4.1-nano": {InputPerM: 0.10, OutputPerM: 0.40, CacheReadPerM: 0.025},
	"gpt-4.1-mini": {InputPerM: 0.40, OutputPerM: 1.60, CacheReadPerM: 0.10},
	"gpt-4.1":      {InputPerM: 2.00, OutputPerM: 8.00, CacheReadPerM: 0.50},
	"gpt-4o-mini":  {InputPerM: 0.15, OutputPerM: 0.60, CacheReadPerM: 0.075},
	"gpt-4o":       {InputPerM: 2.50, OutputPerM: 10.0, CacheReadPerM: 1.25},
	"o4-mini":      {InputPerM: 1.10, OutputPerM: 4.40, CacheReadPerM: 0.275},
	"o3-mini":      {InputPerM: 1.10, OutputPerM: 4.40, CacheReadPerM: 0.275},
	"o3-pro":       {InputPerM: 20.0, OutputPerM: 80.0, CacheReadPerM: 5.0},
	"o3":           {InputPerM: 2.00, OutputPerM: 8.00, CacheReadPerM: 0.50},
	"o1-mini":      {InputPerM: 1.10, OutputPerM: 4.40, CacheReadPerM: 0.55},
	"o1":           {InputPerM: 15.0, OutputPerM: 60.0, CacheReadPerM: 7.5},
	"codex-mini":   {InputPerM: 1.50, OutputPerM: 6.00, CacheReadPerM: 0.375},
	"codex":        {InputPerM: 1.50, OutputPerM: 6.00, CacheReadPerM: 0.375},

	// Google Gemini
	"gemini-2.5-pro":        {InputPerM: 1.25, OutputPerM: 10.0, CacheReadPerM: 0.3125},
	"gemini-2.5-flash-lite": {InputPerM: 0.10, OutputPerM: 0.40, CacheReadPerM: 0.025},
	"gemini-2.5-flash":      {InputPerM: 0.30, OutputPerM: 2.50, CacheReadPerM: 0.075},
	"gemini-2.0-flash":      {InputPerM: 0.10, OutputPerM: 0.40, CacheReadPerM: 0.025},
	"gemini-3-pro":          {InputPerM: 2.00, OutputPerM: 12.0, CacheReadPerM: 0.50},
	"gemini-3-flash":        {InputPerM: 0.50, OutputPerM: 3.00, CacheReadPerM: 0.125},
	"gemini-3.5-pro":        {InputPerM: 2.00, OutputPerM: 12.0, CacheReadPerM: 0.50},
	"gemini-3.5-flash":      {InputPerM: 0.50, OutputPerM: 3.00, CacheReadPerM: 0.125},

	// DeepSeek
	"deepseek-reasoner": {InputPerM: 0.55, OutputPerM: 2.19, CacheReadPerM: 0.14},
	"deepseek-r1":       {InputPerM: 0.55, OutputPerM: 2.19, CacheReadPerM: 0.14},
	"deepseek-chat":     {InputPerM: 0.27, OutputPerM: 1.10, CacheReadPerM: 0.07},
	"deepseek-v3":       {InputPerM: 0.27, OutputPerM: 1.10, CacheReadPerM: 0.07},

	// xAI Grok
	"grok-4":      {InputPerM: 3.00, OutputPerM: 15.0, CacheReadPerM: 0.75},
	"grok-3-mini": {InputPerM: 0.30, OutputPerM: 0.50, CacheReadPerM: 0.075},
	"grok-3":      {InputPerM: 3.00, OutputPerM: 15.0, CacheReadPerM: 0.75},

	// Moonshot / Kimi & Qwen
	"kimi-k2":  {InputPerM: 0.60, OutputPerM: 2.50, CacheReadPerM: 0.15},
	"qwen3":    {InputPerM: 0.30, OutputPerM: 1.20, CacheReadPerM: 0.075},
	"qwen-2.5": {InputPerM: 0.30, OutputPerM: 1.20, CacheReadPerM: 0.075},
}

// PricingEntry describes one effective pricing rule along with its winning source layer.
type PricingEntry struct {
	ModelPattern string    `json:"model_pattern"`
	Rate         PriceRate `json:"rate"`
	Source       string    `json:"source"` // "override" | "config" | "synced" | "builtin"
}

// Pricer resolves per-model API list prices in strictly layered precedence:
// dbOverrides ("override") > configOverrides ("config") > syncedRates ("synced")
// > bundled LiteLLM snapshot ("litellm", exact or documented prefix-strip,
// including long-context tiers and 1h cache-write rates) > built-in prefix
// defaults ("builtin"). Local providers (llama_cpp, strata, basalt) default to
// $0 unless explicitly overridden.
type Pricer struct {
	mu               sync.RWMutex
	builtin          map[string]PriceRate
	syncedRates      map[string]PriceRate
	configOverrides  map[string]PriceRate
	dbOverrides      map[string]PriceRate
	litellm          *litellm.Snapshot
	explicitMerged   map[string]PriceRate // synced < config < dbOverrides
	explicitSources  map[string]string
	explicitPrefixes []string             // sorted longest-first
	builtinPrefixes  []string             // sorted longest-first
	merged           map[string]PriceRate // builtin < synced < config < dbOverrides (for List/ListDetailed)
	sources          map[string]string
}

// NewPricer builds a Pricer seeded with built-in rates, the embedded LiteLLM
// snapshot fallback, and optional config overrides.
func NewPricer(cfgOverrides map[string]config.ModelPriceOverride) *Pricer {
	return NewPricerWithLiteLLM(cfgOverrides, litellm.Embedded())
}

// NewPricerWithLiteLLM builds a Pricer using an explicit LiteLLM snapshot
// (pass nil to disable LiteLLM fallback).
func NewPricerWithLiteLLM(cfgOverrides map[string]config.ModelPriceOverride, snap *litellm.Snapshot) *Pricer {
	p := &Pricer{
		builtin:         make(map[string]PriceRate, len(builtinPricing)),
		syncedRates:     map[string]PriceRate{},
		configOverrides: make(map[string]PriceRate, len(cfgOverrides)),
		dbOverrides:     map[string]PriceRate{},
		litellm:         snap,
	}
	for k, v := range builtinPricing {
		p.builtin[strings.ToLower(k)] = v.clone()
	}
	for k, v := range cfgOverrides {
		key := strings.ToLower(strings.TrimSpace(k))
		if key == "" {
			continue
		}
		p.configOverrides[key] = PriceRate{
			InputPerM:        v.InputPerM,
			OutputPerM:       v.OutputPerM,
			CacheReadPerM:    v.CacheReadPerM,
			CacheWritePerM:   v.CacheWritePerM,
			CacheWrite1hPerM: v.CacheWrite1hPerM,
		}
	}
	p.rebuildLocked()
	return p
}

// LiteLLMProvenance returns a copy of the bundled LiteLLM snapshot's provenance
// metadata, or nil when LiteLLM fallback is disabled.
func (p *Pricer) LiteLLMProvenance() *litellm.Provenance {
	if p == nil {
		return nil
	}
	p.mu.RLock()
	snap := p.litellm
	p.mu.RUnlock()
	if snap == nil {
		return nil
	}
	prov := snap.Provenance()
	return &prov
}

// SetSyncedRates replaces the synced catalog layer (e.g. from OpenRouter)
// without affecting config or runtime DB overrides.
func (p *Pricer) SetSyncedRates(rates map[string]PriceRate) {
	if p == nil {
		return
	}
	next := make(map[string]PriceRate, len(rates))
	for k, v := range rates {
		key := strings.ToLower(strings.TrimSpace(k))
		if key == "" {
			continue
		}
		next[key] = v.clone()
	}
	p.mu.Lock()
	p.syncedRates = next
	p.rebuildLocked()
	p.mu.Unlock()
}

// SetOverride inserts or updates a runtime pricing override (e.g. from DB or UI).
func (p *Pricer) SetOverride(pattern string, rate PriceRate) {
	if p == nil {
		return
	}
	key := strings.ToLower(strings.TrimSpace(pattern))
	if key == "" {
		return
	}
	p.mu.Lock()
	p.dbOverrides[key] = rate.clone()
	p.rebuildLocked()
	p.mu.Unlock()
}

// LoadOverrides replaces the runtime DB override layer with the given map.
func (p *Pricer) LoadOverrides(overrides map[string]PriceRate) {
	if p == nil {
		return
	}
	next := make(map[string]PriceRate, len(overrides))
	for k, v := range overrides {
		key := strings.ToLower(strings.TrimSpace(k))
		if key == "" {
			continue
		}
		next[key] = v.clone()
	}
	p.mu.Lock()
	p.dbOverrides = next
	p.rebuildLocked()
	p.mu.Unlock()
}

// DeleteOverride removes a runtime DB override for pattern, falling back to
// lower-precedence layers (config, synced, litellm, builtin) if present.
// Returns true if an override was removed.
func (p *Pricer) DeleteOverride(pattern string) bool {
	if p == nil {
		return false
	}
	key := strings.ToLower(strings.TrimSpace(pattern))
	if key == "" {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.dbOverrides[key]; !ok {
		return false
	}
	delete(p.dbOverrides, key)
	p.rebuildLocked()
	return true
}

// List returns a copy of all known effective explicit/synced/builtin rates.
func (p *Pricer) List() map[string]PriceRate {
	if p == nil {
		return map[string]PriceRate{}
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make(map[string]PriceRate, len(p.merged))
	for k, v := range p.merged {
		out[k] = v.clone()
	}
	return out
}

// ListDetailed returns all effective pricing entries sorted by model pattern,
// including the winning source layer ("override", "config", "synced", or "builtin").
func (p *Pricer) ListDetailed() []PricingEntry {
	if p == nil {
		return nil
	}
	p.mu.RLock()
	entries := make([]PricingEntry, 0, len(p.merged))
	for k, v := range p.merged {
		entries = append(entries, PricingEntry{
			ModelPattern: k,
			Rate:         v.clone(),
			Source:       p.sources[k],
		})
	}
	p.mu.RUnlock()
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].ModelPattern < entries[j].ModelPattern
	})
	return entries
}

func sortPrefixesDesc(m map[string]PriceRate) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if len(keys[i]) != len(keys[j]) {
			return len(keys[i]) > len(keys[j])
		}
		return keys[i] < keys[j]
	})
	return keys
}

func (p *Pricer) rebuildLocked() {
	explicit := make(map[string]PriceRate, len(p.syncedRates)+len(p.configOverrides)+len(p.dbOverrides))
	explicitSrc := make(map[string]string, len(explicit))
	for k, v := range p.syncedRates {
		explicit[k] = v.clone()
		explicitSrc[k] = "synced"
	}
	for k, v := range p.configOverrides {
		explicit[k] = v.clone()
		explicitSrc[k] = "config"
	}
	for k, v := range p.dbOverrides {
		explicit[k] = v.clone()
		explicitSrc[k] = "override"
	}

	merged := make(map[string]PriceRate, len(p.builtin)+len(explicit))
	sources := make(map[string]string, len(merged))
	for k, v := range p.builtin {
		merged[k] = v.clone()
		sources[k] = "builtin"
	}
	for k, v := range explicit {
		merged[k] = v.clone()
		sources[k] = explicitSrc[k]
	}

	p.explicitMerged = explicit
	p.explicitSources = explicitSrc
	p.explicitPrefixes = sortPrefixesDesc(explicit)
	p.builtinPrefixes = sortPrefixesDesc(p.builtin)
	p.merged = merged
	p.sources = sources
}

// Lookup finds the best matching PriceRate for a model and providerKind.
// Local inference engines (llama_cpp, strata, basalt) cost $0 unless an exact
// model override was configured.
func (p *Pricer) Lookup(model, providerKind string) (PriceRate, bool) {
	r, _, ok := p.LookupWithSource(model, providerKind)
	return r, ok
}

// LookupWithSource resolves the winning PriceRate and source name
// ("override", "config", "synced", "litellm", or "builtin") for model.
func (p *Pricer) LookupWithSource(model, providerKind string) (PriceRate, string, bool) {
	if p == nil {
		return PriceRate{}, "", false
	}
	trimmed := strings.TrimSpace(model)
	normFull := strings.ToLower(trimmed)
	stripped := stripModelNamespace(normFull)

	p.mu.RLock()
	defer p.mu.RUnlock()

	// Exact match on explicit/synced rules always wins (even for local providers
	// when explicitly configured or overridden).
	if r, ok := p.explicitMerged[normFull]; ok {
		return r.clone(), p.explicitSources[normFull], true
	}
	if isLocalKind(providerKind) {
		return PriceRate{}, "", false
	}
	// Exact match on stripped model ID in explicit/synced layers.
	if r, ok := p.explicitMerged[stripped]; ok {
		return r.clone(), p.explicitSources[stripped], true
	}
	// Longest prefix match in explicit/synced layers (override > config > synced).
	alt := strings.ReplaceAll(stripped, ".", "-")
	for _, pref := range p.explicitPrefixes {
		if strings.HasPrefix(normFull, pref) || strings.HasPrefix(stripped, pref) || strings.HasPrefix(alt, pref) {
			return p.explicitMerged[pref].clone(), p.explicitSources[pref], true
		}
	}
	// Fallback 1: bundled LiteLLM snapshot (conservative exact or documented
	// provider-prefix-strip match, preserving long-context tiers and 1h cache writes).
	if p.litellm != nil {
		if _, m, ok := p.litellm.Lookup(trimmed); ok && m.Pricing != nil {
			return priceRateFromLiteLLM(m.Pricing), "litellm", true
		}
	}
	// Fallback 2: built-in defaults (exact full, exact stripped, longest prefix).
	if r, ok := p.builtin[normFull]; ok {
		return r.clone(), "builtin", true
	}
	if r, ok := p.builtin[stripped]; ok {
		return r.clone(), "builtin", true
	}
	for _, pref := range p.builtinPrefixes {
		if strings.HasPrefix(normFull, pref) || strings.HasPrefix(stripped, pref) || strings.HasPrefix(alt, pref) {
			return p.builtin[pref].clone(), "builtin", true
		}
	}
	return PriceRate{}, "", false
}

func priceRateFromLiteLLM(lp *litellm.Pricing) PriceRate {
	if lp == nil {
		return PriceRate{}
	}
	const perM = 1_000_000.0
	pr := PriceRate{
		InputPerM:  lp.Input * perM,
		OutputPerM: lp.Output * perM,
	}
	if lp.CacheRead != nil {
		pr.CacheReadPerM = *lp.CacheRead * perM
	}
	if lp.CacheWrite != nil {
		pr.CacheWritePerM = *lp.CacheWrite * perM
	}
	if lp.CacheWrite1h != nil {
		pr.CacheWrite1hPerM = *lp.CacheWrite1h * perM
	}
	if len(lp.Tiers) > 0 {
		pr.Tiers = make([]PriceTier, 0, len(lp.Tiers))
		for _, t := range lp.Tiers {
			pt := PriceTier{
				AboveInputTokens: int64(t.AboveInputTokens),
				InputPerM:        t.Input * perM,
				OutputPerM:       t.Output * perM,
			}
			if t.CacheRead != nil {
				pt.CacheReadPerM = *t.CacheRead * perM
			}
			if t.CacheWrite != nil {
				pt.CacheWritePerM = *t.CacheWrite * perM
			}
			if t.CacheWrite1h != nil {
				pt.CacheWrite1hPerM = *t.CacheWrite1h * perM
			}
			pr.Tiers = append(pr.Tiers, pt)
		}
	}
	return pr
}

// Resolve is an alias for Lookup for callers resolving model pricing.
func (p *Pricer) Resolve(model, providerKind string) (PriceRate, bool) {
	return p.Lookup(model, providerKind)
}

// ComputeCost returns the estimated USD API list cost for one request.
func (p *Pricer) ComputeCost(rec RequestRecord) float64 {
	rate, ok := p.Lookup(rec.Model, rec.ProviderKind)
	if !ok {
		return 0
	}
	return rate.CostUSDWith1h(
		rec.InputTokens,
		rec.CacheReadTokens,
		rec.CacheWriteTokens,
		rec.CacheWrite1hTokens,
		rec.OutputTokens,
		rec.ReasoningTokens,
	)
}

func stripModelNamespace(m string) string {
	if idx := strings.LastIndex(m, "/"); idx >= 0 && idx+1 < len(m) {
		m = m[idx+1:]
	}
	if idx := strings.LastIndex(m, ":"); idx >= 0 && idx+1 < len(m) {
		// Strip trailing suffixes like ":free" or ":thinking" only when checking base model.
		base := m[:idx]
		if base != "" {
			return base
		}
	}
	return m
}

func isLocalKind(kind string) bool {
	switch kind {
	case "llama_cpp", "strata", "basalt", "llama_swap":
		return true
	default:
		return false
	}
}
