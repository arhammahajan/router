// Package litellm embeds a trimmed, checked-in snapshot of LiteLLM's
// model_prices_and_context_window.json as an offline, lowest-priority fallback
// source for model limits, reasoning support, deprecation dates, and tiered
// token pricing.
//
// Security invariant: this package performs ZERO runtime network fetches. The
// snapshot is regenerated offline via cmd/litellm-snapshot from a reviewed
// local copy of LiteLLM's JSON and verified against embedded provenance hashes.
package litellm

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DefaultSourceURL is the upstream URL of LiteLLM's model catalog JSON.
const DefaultSourceURL = "https://raw.githubusercontent.com/BerriAI/litellm/main/model_prices_and_context_window.json"

// DefaultDeprecationSoonWindow is the lookahead horizon for warning on
// upcoming model deprecations.
const DefaultDeprecationSoonWindow = 30 * 24 * time.Hour

//go:embed snapshot.json.gz
var embeddedSnapshotGZ []byte

//go:embed provenance.json
var embeddedProvenanceJSON []byte

// Provenance records the exact origin and integrity hashes of the checked-in
// trimmed LiteLLM snapshot.
type Provenance struct {
	SchemaVersion    int    `json:"schema_version"`
	SourceURL        string `json:"source_url"`
	LiteLLMCommit    string `json:"litellm_commit"`
	RetrievedDate    string `json:"retrieved_date"`
	RetrievedAt      string `json:"retrieved_at"`
	TrimmedSHA256    string `json:"trimmed_sha256"`
	CompressedSHA256 string `json:"compressed_sha256"`
	EntryCount       int    `json:"entry_count"`
}

// RetrievedWall returns the Unix timestamp in seconds for RetrievedAt (or
// RetrievedDate UTC midnight as fallback).
func (p Provenance) RetrievedWall() (float64, bool) {
	if p.RetrievedAt != "" {
		if ts, err := time.Parse(time.RFC3339, p.RetrievedAt); err == nil {
			return float64(ts.UnixNano()) / 1e9, true
		}
	}
	if p.RetrievedDate != "" {
		if ts, err := time.Parse("2006-01-02", p.RetrievedDate); err == nil {
			return float64(ts.UTC().Unix()), true
		}
	}
	return 0, false
}

// Model holds the trimmed metadata and pricing facts retained for one chat or
// responses model entry from LiteLLM's catalog.
type Model struct {
	Provider              string   `json:"litellm_provider,omitempty"`
	MaxInputTokens        int      `json:"max_input_tokens,omitempty"`
	MaxOutputTokens       int      `json:"max_output_tokens,omitempty"`
	SupportsReasoning     *bool    `json:"supports_reasoning,omitempty"`
	SupportsPromptCaching *bool    `json:"supports_prompt_caching,omitempty"`
	PromptCacheMinTokens  int      `json:"prompt_cache_min_tokens,omitempty"`
	DeprecationDate       string   `json:"deprecation_date,omitempty"`
	Pricing               *Pricing `json:"pricing,omitempty"`
}

// Pricing holds per-token USD rates and optional long-context tiers sorted in
// strictly increasing order of AboveInputTokens.
type Pricing struct {
	Rates
	Tiers []Tier `json:"tiers,omitempty"`
}

// Rates holds per-token USD rates for one pricing tier.
// A nil cache rate means unspecified by LiteLLM; a non-nil zero means free.
type Rates struct {
	Input        float64  `json:"input_cost_per_token"`
	Output       float64  `json:"output_cost_per_token"`
	CacheRead    *float64 `json:"cache_read_input_token_cost,omitempty"`
	CacheWrite   *float64 `json:"cache_creation_input_token_cost,omitempty"`
	CacheWrite1h *float64 `json:"cache_creation_input_token_cost_above_1hr,omitempty"`
}

// Tier holds per-token USD rates for calls whose total input tokens strictly
// exceed AboveInputTokens.
type Tier struct {
	AboveInputTokens int `json:"above_input_tokens"`
	Rates
}

var rateNames = []string{
	"input_cost_per_token",
	"output_cost_per_token",
	"cache_read_input_token_cost",
	"cache_creation_input_token_cost",
	"cache_creation_input_token_cost_above_1hr",
}

// tierKey matches standard long-context input rate keys such as
// input_cost_per_token_above_200k_tokens (excluding service-tier suffixes like
// _batches, _flex, _priority).
var tierKey = regexp.MustCompile(`^input_cost_per_token_above_(\d+)k_tokens$`)

// MatchKind distinguishes how a model ID matched an entry in the LiteLLM
// snapshot so callers can enforce stricter rules for provider-specific facts
// such as deprecation_date.
type MatchKind uint8

const (
	MatchNone      MatchKind = iota
	MatchExact               // exact catalog key match (e.g. "gpt-4o", "gemini/gemini-2.5-pro")
	MatchNamespace           // mapped gateway/provider namespace match (e.g. "opencode-go/x" -> "opencode_go/x")
	MatchStripped            // prefix-stripped fallback match (e.g. "opencode-go/claude-sonnet-4-5" -> "claude-sonnet-4-5")
)

// Documented gateway-prefix to LiteLLM provider-namespace mapping table,
// seeded from namespaces that actually exist in the checked-in LiteLLM
// snapshot. Transparent router transports ("cliproxyapi", "bifrost") are
// intentionally omitted because they are transports, not LiteLLM catalogs.
var gatewayNamespaceMap = map[string][]string{
	"opencode-go":       {"opencode_go"},
	"openrouter":        {"openrouter"},
	"together-ai":       {"together_ai"},
	"fireworks-ai":      {"fireworks_ai"},
	"vertex-ai":         {"vertex_ai"},
	"azure-ai":          {"azure_ai"},
	"github-copilot":    {"github_copilot"},
	"nvidia-nim":        {"nvidia_nim"},
	"vercel-ai-gateway": {"vercel_ai_gateway"},
}

// Documented provider-prefix strip tables for conservative fallback lookup.
// Gateway/transport prefixes wrap a vendor/model or bare model ID (e.g.
// opencode-go/x -> x, bifrost/openai/gpt-4o -> openai/gpt-4o -> gpt-4o).
// Vendor prefixes wrap a bare model ID when LiteLLM indexes the model unprefixed
// (e.g. openai/gpt-4o -> gpt-4o, anthropic/claude-sonnet-4-5 -> claude-sonnet-4-5).
var (
	gatewayStripPrefixes = []string{
		"opencode-go",
		"cliproxyapi",
		"bifrost",
		"openrouter",
	}
	vendorStripPrefixes = []string{
		"openai",
		"anthropic",
		"google",
		"gemini",
		"deepseek",
		"xai",
		"mistral",
		"groq",
		"cohere",
		"perplexity",
		"together_ai",
		"fireworks_ai",
		"dashscope",
		"moonshot",
		"minimax",
		"zhipu",
		"zai",
	}
)

// DocumentedNamespaceMap returns a copy of the documented router gateway
// prefix to LiteLLM provider namespace mapping table.
func DocumentedNamespaceMap() map[string][]string {
	out := make(map[string][]string, len(gatewayNamespaceMap))
	for k, v := range gatewayNamespaceMap {
		out[k] = append([]string(nil), v...)
	}
	return out
}

// DocumentedStripPrefixes returns copies of the documented gateway and vendor
// prefixes accepted by conservative prefix-strip lookup.
func DocumentedStripPrefixes() (gateways, vendors []string) {
	return append([]string(nil), gatewayStripPrefixes...), append([]string(nil), vendorStripPrefixes...)
}

type rawListEntry struct {
	Mode                  string          `json:"mode"`
	Provider              string          `json:"litellm_provider"`
	MaxInputTokens        int             `json:"max_input_tokens"`
	MaxOutputTokens       int             `json:"max_output_tokens"`
	Reasoning             *bool           `json:"supports_reasoning"`
	SupportsPromptCaching *bool           `json:"supports_prompt_caching"`
	PromptCacheMinTokens  json.RawMessage `json:"prompt_cache_min_tokens"`
	DeprecationDate       string          `json:"deprecation_date"`
	Input                 *float64        `json:"input_cost_per_token"`
	Output                *float64        `json:"output_cost_per_token"`
	Tiered                []rawListTier   `json:"tiered_pricing"`
}

type rawListTier struct {
	Range        []float64 `json:"range"`
	Input        *float64  `json:"input_cost_per_token"`
	Output       *float64  `json:"output_cost_per_token"`
	CacheRead    *float64  `json:"cache_read_input_token_cost"`
	CacheWrite   *float64  `json:"cache_creation_input_token_cost"`
	CacheWrite1h *float64  `json:"cache_creation_input_token_cost_above_1hr"`
}

// ParseRaw parses LiteLLM's full model_prices_and_context_window.json format,
// keeping only mode "chat" and "responses" entries and only the fields used by
// the router. Parsing follows voocel/litellm's tier-aware model.
func ParseRaw(reader io.Reader) (map[string]Model, error) {
	var raw map[string]json.RawMessage
	if err := json.NewDecoder(reader).Decode(&raw); err != nil {
		return nil, fmt.Errorf("litellm: decode raw catalog: %w", err)
	}
	models := make(map[string]Model, len(raw)/2)
	for name, data := range raw {
		if name == "sample_spec" {
			continue
		}
		var kind struct {
			Mode string `json:"mode"`
		}
		if json.Unmarshal(data, &kind) != nil || (kind.Mode != "chat" && kind.Mode != "responses") {
			continue
		}
		var entry rawListEntry
		if err := json.Unmarshal(data, &entry); err != nil {
			return nil, fmt.Errorf("litellm: decode model %q: %w", name, err)
		}
		depDate := strings.TrimSpace(entry.DeprecationDate)
		if depDate != "" {
			if _, err := time.Parse("2006-01-02", depDate); err != nil {
				return nil, fmt.Errorf("litellm: model %q: invalid deprecation_date %q", name, depDate)
			}
		}
		cacheMinTokens, err := parseNonNegWholeInt(entry.PromptCacheMinTokens)
		if err != nil {
			return nil, fmt.Errorf("litellm: model %q: invalid prompt_cache_min_tokens: %w", name, err)
		}
		model := Model{
			Provider:              strings.TrimSpace(entry.Provider),
			MaxInputTokens:        entry.MaxInputTokens,
			MaxOutputTokens:       entry.MaxOutputTokens,
			SupportsReasoning:     entry.Reasoning,
			SupportsPromptCaching: entry.SupportsPromptCaching,
			PromptCacheMinTokens:  cacheMinTokens,
			DeprecationDate:       depDate,
		}
		if len(entry.Tiered) > 0 {
			model.Pricing = entry.tieredPricing()
		} else if entry.Input != nil && entry.Output != nil {
			model.Pricing, err = parseFlatPricing(data)
		}
		if err != nil {
			return nil, fmt.Errorf("litellm: decode pricing for %q: %w", name, err)
		}
		if err := model.Validate(name); err != nil {
			return nil, err
		}
		models[name] = model
	}
	return models, nil
}

func parseFlatPricing(data json.RawMessage) (*Pricing, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return nil, err
	}
	var pricing Pricing
	if err := json.Unmarshal(data, &pricing.Rates); err != nil {
		return nil, err
	}
	for key := range fields {
		m := tierKey.FindStringSubmatch(key)
		if m == nil {
			continue
		}
		thousands, err := strconv.Atoi(m[1])
		if err != nil {
			return nil, err
		}
		suffix := strings.TrimPrefix(key, rateNames[0])
		rates := make(map[string]json.RawMessage)
		for _, rn := range rateNames {
			if rawVal, ok := fields[rn+suffix]; ok {
				rates[rn] = rawVal
			}
		}
		tier := Tier{
			AboveInputTokens: thousands * 1000,
			Rates:            pricing.Rates.clone(),
		}
		sub, err := json.Marshal(rates)
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(sub, &tier.Rates); err != nil {
			return nil, err
		}
		pricing.Tiers = append(pricing.Tiers, tier)
	}
	slices.SortFunc(pricing.Tiers, func(a, b Tier) int {
		return cmp.Compare(a.AboveInputTokens, b.AboveInputTokens)
	})
	return &pricing, nil
}

func (e rawListEntry) tieredPricing() *Pricing {
	tiers := slices.Clone(e.Tiered)
	for _, t := range tiers {
		if len(t.Range) != 2 || t.Input == nil || cmp.Or(t.Output, e.Output) == nil {
			return nil
		}
	}
	slices.SortFunc(tiers, func(a, b rawListTier) int {
		return cmp.Compare(a.Range[0], b.Range[0])
	})
	var pricing Pricing
	for i, t := range tiers {
		output := cmp.Or(t.Output, e.Output)
		rates := Rates{
			Input:        *t.Input,
			Output:       *output,
			CacheRead:    t.CacheRead,
			CacheWrite:   t.CacheWrite,
			CacheWrite1h: t.CacheWrite1h,
		}
		if i == 0 {
			pricing.Rates = rates
		} else {
			pricing.Tiers = append(pricing.Tiers, Tier{
				AboveInputTokens: int(t.Range[0]),
				Rates:            rates,
			})
		}
	}
	return &pricing
}

// parseNonNegWholeInt parses a JSON integer or exact whole-number float (such
// as 2048 or 2048.0, both of which appear in LiteLLM's catalog JSON) into a
// non-negative int. Empty or null returns (0, nil).
func parseNonNegWholeInt(raw json.RawMessage) (int, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return 0, nil
	}
	var f float64
	if err := json.Unmarshal(trimmed, &f); err != nil {
		return 0, err
	}
	if math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || math.Trunc(f) != f || f > math.MaxInt32 {
		return 0, fmt.Errorf("must be a non-negative integer")
	}
	return int(f), nil
}

// Validate checks that limits are non-negative, deprecation_date (when set)
// is YYYY-MM-DD, and pricing rates/tiers are valid and strictly increasing.
func (m Model) Validate(name string) error {
	if strings.TrimSpace(name) == "" {
		return fmt.Errorf("litellm: model name is required")
	}
	if m.MaxInputTokens < 0 || m.MaxOutputTokens < 0 || m.PromptCacheMinTokens < 0 {
		return fmt.Errorf("litellm: model %q: token limits must be non-negative", name)
	}
	if m.DeprecationDate != "" {
		if _, err := time.Parse("2006-01-02", m.DeprecationDate); err != nil {
			return fmt.Errorf("litellm: model %q: invalid deprecation_date", name)
		}
	}
	if m.Pricing != nil {
		if err := m.Pricing.Validate(); err != nil {
			return fmt.Errorf("litellm: model %q: %w", name, err)
		}
	}
	return nil
}

// Validate checks that all rates are finite and non-negative and that tiers
// have positive, strictly increasing AboveInputTokens thresholds.
func (p Pricing) Validate() error {
	if err := p.Rates.validate(); err != nil {
		return err
	}
	for i, tier := range p.Tiers {
		if tier.AboveInputTokens <= 0 || (i > 0 && tier.AboveInputTokens <= p.Tiers[i-1].AboveInputTokens) {
			return fmt.Errorf("tiers must have positive, strictly increasing above_input_tokens")
		}
		if err := tier.Rates.validate(); err != nil {
			return fmt.Errorf("tier above %d input tokens: %w", tier.AboveInputTokens, err)
		}
	}
	return nil
}

func (r Rates) validate() error {
	for _, field := range []struct {
		name  string
		value *float64
	}{
		{"input", &r.Input},
		{"output", &r.Output},
		{"cache read", r.CacheRead},
		{"cache write", r.CacheWrite},
		{"1h cache write", r.CacheWrite1h},
	} {
		if field.value != nil && (*field.value < 0 || math.IsNaN(*field.value) || math.IsInf(*field.value, 0)) {
			return fmt.Errorf("%s cost per token must be finite and non-negative", field.name)
		}
	}
	return nil
}

// EffectiveRates returns the rates for a call with totalInputTokens: the last
// tier whose AboveInputTokens is strictly less than totalInputTokens, or base
// Rates if none matches.
func (p Pricing) EffectiveRates(totalInputTokens int64) Rates {
	r := p.Rates
	for _, tier := range p.Tiers {
		if totalInputTokens > int64(tier.AboveInputTokens) {
			r = tier.Rates
		}
	}
	return r.clone()
}

// DeprecationStatus evaluates m.DeprecationDate against now (UTC calendar date)
// and soonWindow. It returns:
//   - ("deprecated", daysUntil, true) when deprecation_date <= today (daysUntil <= 0)
//   - ("deprecating_soon", daysUntil, true) when 0 < daysUntil <= soonDays
//   - ("", daysUntil, false) otherwise (or when deprecation_date is empty/invalid)
func (m Model) DeprecationStatus(now time.Time, soonWindow time.Duration) (status string, daysUntil int, warn bool) {
	if m.DeprecationDate == "" {
		return "", 0, false
	}
	dep, err := time.Parse("2006-01-02", m.DeprecationDate)
	if err != nil {
		return "", 0, false
	}
	today := time.Date(now.UTC().Year(), now.UTC().Month(), now.UTC().Day(), 0, 0, 0, 0, time.UTC)
	days := int(dep.Sub(today) / (24 * time.Hour))
	if days <= 0 {
		return "deprecated", days, true
	}
	soonDays := int(soonWindow / (24 * time.Hour))
	if soonDays > 0 && days <= soonDays {
		return "deprecating_soon", days, true
	}
	return "", days, false
}

// Clone deep-copies a Model so callers cannot mutate snapshot internals.
func (m Model) Clone() Model {
	out := m
	if m.SupportsReasoning != nil {
		b := *m.SupportsReasoning
		out.SupportsReasoning = &b
	}
	if m.SupportsPromptCaching != nil {
		b := *m.SupportsPromptCaching
		out.SupportsPromptCaching = &b
	}
	if m.Pricing != nil {
		p := *m.Pricing
		p.Rates = p.Rates.clone()
		if len(p.Tiers) > 0 {
			p.Tiers = slices.Clone(p.Tiers)
			for i := range p.Tiers {
				p.Tiers[i].Rates = p.Tiers[i].Rates.clone()
			}
		}
		out.Pricing = &p
	}
	return out
}

func (r Rates) clone() Rates {
	r.CacheRead = copyFloatPtr(r.CacheRead)
	r.CacheWrite = copyFloatPtr(r.CacheWrite)
	r.CacheWrite1h = copyFloatPtr(r.CacheWrite1h)
	return r
}

func copyFloatPtr(v *float64) *float64 {
	if v == nil {
		return nil
	}
	cp := *v
	return &cp
}

// EncodeTrimmed serializes models to deterministic canonical JSON and a
// deterministic gzip archive (zero mtime, empty header name, best compression).
func EncodeTrimmed(models map[string]Model) (jsonBytes, gzBytes []byte, err error) {
	jsonBytes, err = json.Marshal(models)
	if err != nil {
		return nil, nil, fmt.Errorf("litellm: marshal trimmed catalog: %w", err)
	}
	var buf bytes.Buffer
	gw, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil {
		return nil, nil, err
	}
	gw.Header.ModTime = time.Time{}
	gw.Header.Name = ""
	gw.Header.OS = 255
	if _, err := gw.Write(jsonBytes); err != nil {
		_ = gw.Close()
		return nil, nil, err
	}
	if err := gw.Close(); err != nil {
		return nil, nil, err
	}
	return jsonBytes, buf.Bytes(), nil
}

// SHA256Hex returns the lowercase hex SHA-256 digest of data.
func SHA256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// Snapshot is an immutable, concurrency-safe LiteLLM model catalog snapshot.
type Snapshot struct {
	provenance Provenance
	models     map[string]Model
}

// NewSnapshot constructs an immutable Snapshot from validated models and
// provenance (defensively cloned).
func NewSnapshot(models map[string]Model, prov Provenance) (*Snapshot, error) {
	cp := make(map[string]Model, len(models))
	for k, m := range models {
		if err := m.Validate(k); err != nil {
			return nil, err
		}
		cp[k] = m.Clone()
	}
	if prov.EntryCount == 0 {
		prov.EntryCount = len(cp)
	}
	return &Snapshot{provenance: prov, models: cp}, nil
}

// LoadEmbedded decodes and integrity-checks the checked-in embedded snapshot
// and provenance files.
func LoadEmbedded() (*Snapshot, error) {
	return LoadTrimmedGZ(embeddedSnapshotGZ, embeddedProvenanceJSON)
}

// LoadTrimmedGZ decodes a gzipped trimmed snapshot and verifies its SHA-256
// digests against the companion provenance JSON.
func LoadTrimmedGZ(gzData, provJSON []byte) (*Snapshot, error) {
	var prov Provenance
	if err := json.Unmarshal(provJSON, &prov); err != nil {
		return nil, fmt.Errorf("litellm: decode provenance: %w", err)
	}
	if prov.SchemaVersion != 1 {
		return nil, fmt.Errorf("litellm: unsupported provenance schema_version %d", prov.SchemaVersion)
	}
	if prov.SourceURL == "" || prov.LiteLLMCommit == "" || prov.RetrievedDate == "" || prov.TrimmedSHA256 == "" {
		return nil, fmt.Errorf("litellm: incomplete provenance metadata")
	}
	if prov.CompressedSHA256 != "" {
		if got := SHA256Hex(gzData); got != prov.CompressedSHA256 {
			return nil, fmt.Errorf("litellm: compressed snapshot sha256 mismatch: got %s want %s", got, prov.CompressedSHA256)
		}
	}
	gr, err := gzip.NewReader(bytes.NewReader(gzData))
	if err != nil {
		return nil, fmt.Errorf("litellm: open gzipped snapshot: %w", err)
	}
	defer gr.Close()
	jsonBytes, err := io.ReadAll(gr)
	if err != nil {
		return nil, fmt.Errorf("litellm: read gzipped snapshot: %w", err)
	}
	if got := SHA256Hex(jsonBytes); got != prov.TrimmedSHA256 {
		return nil, fmt.Errorf("litellm: trimmed snapshot sha256 mismatch: got %s want %s", got, prov.TrimmedSHA256)
	}
	var models map[string]Model
	if err := json.Unmarshal(jsonBytes, &models); err != nil {
		return nil, fmt.Errorf("litellm: decode trimmed snapshot: %w", err)
	}
	if prov.EntryCount > 0 && len(models) != prov.EntryCount {
		return nil, fmt.Errorf("litellm: entry count mismatch: got %d want %d", len(models), prov.EntryCount)
	}
	return NewSnapshot(models, prov)
}

var (
	embeddedOnce sync.Once
	embeddedSnap *Snapshot
	embeddedErr  error
)

// Embedded returns the process-wide immutable embedded LiteLLM snapshot,
// decoded and verified once. Returns nil only if the embedded asset is
// malformed (which unit tests guard against).
func Embedded() *Snapshot {
	embeddedOnce.Do(func() {
		embeddedSnap, embeddedErr = LoadEmbedded()
	})
	if embeddedErr != nil {
		return nil
	}
	return embeddedSnap
}

// Provenance returns a copy of the snapshot's provenance metadata.
func (s *Snapshot) Provenance() Provenance {
	if s == nil {
		return Provenance{}
	}
	return s.provenance
}

// Len returns the number of models in the snapshot.
func (s *Snapshot) Len() int {
	if s == nil {
		return 0
	}
	return len(s.models)
}

// Get returns a defensive copy of the exact catalog key without prefix
// stripping.
func (s *Snapshot) Get(key string) (Model, bool) {
	if s == nil || key == "" {
		return Model{}, false
	}
	m, ok := s.models[key]
	if !ok {
		return Model{}, false
	}
	return m.Clone(), true
}

// Lookup resolves modelID conservatively against the snapshot. See LookupMatch
// for the exact matching tiers and precedence order.
func (s *Snapshot) Lookup(modelID string) (matchedKey string, model Model, ok bool) {
	key, m, kind := s.LookupMatch(modelID)
	return key, m, kind != MatchNone
}

// LookupMatch resolves modelID conservatively against the snapshot and reports
// how it matched:
//  1. MatchExact: exact key match on trimmed modelID.
//  2. MatchNamespace: for `<gw>/<rest>` where `<gw>` is in the documented
//     gateway-to-namespace table, exact key match on `<ns>/<rest>` (for
//     example "opencode-go/hy4-flash" -> "opencode_go/hy4-flash").
//  3. MatchStripped: strip at most one documented gateway/transport prefix
//     (opencode-go/, cliproxyapi/, bifrost/, openrouter/) and/or one
//     documented vendor prefix (openai/, anthropic/, google/, gemini/, etc.)
//     and check exact match (checking mapped namespaces on the remainder after
//     stripping a transport prefix before bare-name fallback).
//
// No fuzzy, substring, regex, or version-suffix matching is ever performed.
func (s *Snapshot) LookupMatch(modelID string) (matchedKey string, model Model, kind MatchKind) {
	if s == nil {
		return "", Model{}, MatchNone
	}
	id := strings.TrimSpace(modelID)
	if id == "" {
		return "", Model{}, MatchNone
	}
	// 1. Exact ID match.
	if m, found := s.models[id]; found {
		return id, m.Clone(), MatchExact
	}
	// 2. Documented gateway prefix -> LiteLLM provider namespace match.
	if key, m, found := s.lookupNamespace(id); found {
		return key, m, MatchNamespace
	}
	// 3. Documented prefix-strip fallbacks.
	candidate := id
	if rest, stripped := stripDocumentedPrefix(candidate, gatewayStripPrefixes); stripped {
		if m, found := s.models[rest]; found {
			return rest, m.Clone(), MatchStripped
		}
		if key, m, found := s.lookupNamespace(rest); found {
			return key, m, MatchStripped
		}
		candidate = rest
	}
	if rest, stripped := stripDocumentedPrefix(candidate, vendorStripPrefixes); stripped {
		if m, found := s.models[rest]; found {
			return rest, m.Clone(), MatchStripped
		}
	}
	return "", Model{}, MatchNone
}

func (s *Snapshot) lookupNamespace(id string) (string, Model, bool) {
	head, rest, hasSlash := strings.Cut(id, "/")
	if !hasSlash || rest == "" {
		return "", Model{}, false
	}
	namespaces, ok := gatewayNamespaceMap[head]
	if !ok {
		return "", Model{}, false
	}
	for _, ns := range namespaces {
		if ns == head {
			continue // already checked by exact match
		}
		key := ns + "/" + rest
		if m, found := s.models[key]; found {
			return key, m.Clone(), true
		}
	}
	return "", Model{}, false
}

func stripDocumentedPrefix(id string, prefixes []string) (string, bool) {
	head, rest, hasSlash := strings.Cut(id, "/")
	if !hasSlash || rest == "" {
		return id, false
	}
	for _, p := range prefixes {
		if head == p {
			return rest, true
		}
	}
	return id, false
}
