package telemetry

import (
	"sort"
	"strings"
	"sync"

	"github.com/arhammahajan/router/internal/config"
)

// PriceRate is the API list rate in USD per 1,000,000 tokens.
type PriceRate struct {
	InputPerM      float64 `json:"input_per_m"`
	OutputPerM     float64 `json:"output_per_m"`
	CacheReadPerM  float64 `json:"cache_read_per_m"`
	CacheWritePerM float64 `json:"cache_write_per_m"`
}

// CostUSD computes the USD cost for a request's token counts.
// inputTokens includes cacheReadTokens (standard OpenAI/Gemini/normalized convention);
// uncached input is billed at InputPerM, cacheRead at CacheReadPerM, cacheWrite at
// CacheWritePerM, and output + reasoning at OutputPerM.
func (r PriceRate) CostUSD(inputTokens, cacheReadTokens, cacheWriteTokens, outputTokens, reasoningTokens int64) float64 {
	uncached := inputTokens - cacheReadTokens
	if uncached < 0 {
		uncached = 0
	}
	cacheReadRate := r.CacheReadPerM
	if cacheReadRate == 0 && r.InputPerM > 0 {
		// Default cache read discount if unspecified: 10% of input price.
		cacheReadRate = r.InputPerM * 0.1
	}
	cacheWriteRate := r.CacheWritePerM
	if cacheWriteRate == 0 && r.InputPerM > 0 {
		cacheWriteRate = r.InputPerM * 1.25
	}
	cost := float64(uncached)*r.InputPerM +
		float64(cacheReadTokens)*cacheReadRate +
		float64(cacheWriteTokens)*cacheWriteRate +
		float64(outputTokens+reasoningTokens)*r.OutputPerM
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

// Pricer resolves per-model API list prices, merging built-in defaults,
// synced catalog rates, config overrides, and runtime DB overrides in
// strictly layered precedence order (dbOverrides > configOverrides >
// syncedRates > builtinPricing). Local providers (llama_cpp, strata, basalt)
// default to $0 unless explicitly overridden.
type Pricer struct {
	mu              sync.RWMutex
	builtin         map[string]PriceRate
	syncedRates     map[string]PriceRate
	configOverrides map[string]PriceRate
	dbOverrides     map[string]PriceRate
	merged          map[string]PriceRate // normalized lowercase key -> effective rate
	sources         map[string]string    // normalized lowercase key -> winning source
	prefixes        []string             // sorted longest-first
}

// NewPricer builds a Pricer seeded with built-in rates and optional config overrides.
func NewPricer(cfgOverrides map[string]config.ModelPriceOverride) *Pricer {
	p := &Pricer{
		builtin:         make(map[string]PriceRate, len(builtinPricing)),
		syncedRates:     map[string]PriceRate{},
		configOverrides: make(map[string]PriceRate, len(cfgOverrides)),
		dbOverrides:     map[string]PriceRate{},
	}
	for k, v := range builtinPricing {
		p.builtin[strings.ToLower(k)] = v
	}
	for k, v := range cfgOverrides {
		key := strings.ToLower(strings.TrimSpace(k))
		if key == "" {
			continue
		}
		p.configOverrides[key] = PriceRate{
			InputPerM:      v.InputPerM,
			OutputPerM:     v.OutputPerM,
			CacheReadPerM:  v.CacheReadPerM,
			CacheWritePerM: v.CacheWritePerM,
		}
	}
	p.rebuildLocked()
	return p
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
		next[key] = v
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
	p.dbOverrides[key] = rate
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
		next[key] = v
	}
	p.mu.Lock()
	p.dbOverrides = next
	p.rebuildLocked()
	p.mu.Unlock()
}

// DeleteOverride removes a runtime DB override for pattern, falling back to
// lower-precedence layers (config, synced, builtin) if present. Returns true
// if an override was removed.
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

// List returns a copy of all known effective rates.
func (p *Pricer) List() map[string]PriceRate {
	if p == nil {
		return map[string]PriceRate{}
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make(map[string]PriceRate, len(p.merged))
	for k, v := range p.merged {
		out[k] = v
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
			Rate:         v,
			Source:       p.sources[k],
		})
	}
	p.mu.RUnlock()
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].ModelPattern < entries[j].ModelPattern
	})
	return entries
}

func (p *Pricer) rebuildLocked() {
	merged := make(map[string]PriceRate, len(p.builtin)+len(p.syncedRates)+len(p.configOverrides)+len(p.dbOverrides))
	sources := make(map[string]string, len(merged))

	for k, v := range p.builtin {
		merged[k] = v
		sources[k] = "builtin"
	}
	for k, v := range p.syncedRates {
		merged[k] = v
		sources[k] = "synced"
	}
	for k, v := range p.configOverrides {
		merged[k] = v
		sources[k] = "config"
	}
	for k, v := range p.dbOverrides {
		merged[k] = v
		sources[k] = "override"
	}

	keys := make([]string, 0, len(merged))
	for k := range merged {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if len(keys[i]) != len(keys[j]) {
			return len(keys[i]) > len(keys[j])
		}
		return keys[i] < keys[j]
	})
	p.merged = merged
	p.sources = sources
	p.prefixes = keys
}

// Lookup finds the best matching PriceRate for a model and providerKind.
// Local inference engines (llama_cpp, strata, basalt) cost $0 unless an exact
// model override was configured.
func (p *Pricer) Lookup(model, providerKind string) (PriceRate, bool) {
	if p == nil {
		return PriceRate{}, false
	}
	normFull := strings.ToLower(strings.TrimSpace(model))
	stripped := stripModelNamespace(normFull)

	p.mu.RLock()
	defer p.mu.RUnlock()

	// Exact match on full model ID always wins (even for local providers).
	if r, ok := p.merged[normFull]; ok {
		return r, true
	}
	if isLocalKind(providerKind) {
		return PriceRate{}, false
	}
	// Exact match on stripped model ID.
	if r, ok := p.merged[stripped]; ok {
		return r, true
	}
	// Longest prefix match against full or stripped name (also handles
	// dot/hyphen normalization like claude-sonnet-4-5 vs claude-sonnet-4.5).
	alt := strings.ReplaceAll(stripped, ".", "-")
	for _, pref := range p.prefixes {
		if strings.HasPrefix(normFull, pref) || strings.HasPrefix(stripped, pref) || strings.HasPrefix(alt, pref) {
			return p.merged[pref], true
		}
	}
	return PriceRate{}, false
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
	return rate.CostUSD(rec.InputTokens, rec.CacheReadTokens, rec.CacheWriteTokens, rec.OutputTokens, rec.ReasoningTokens)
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
	case "llama_cpp", "strata", "basalt":
		return true
	default:
		return false
	}
}
