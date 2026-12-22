package telemetry

import (
	"context"
	"sort"
	"strings"
	"time"
)

const (
	// DefaultCacheSessionsLimit is the default top-N cap for session cache-hit summaries.
	DefaultCacheSessionsLimit = 25
	// MaxCacheSessionsLimit bounds per-session query responses.
	MaxCacheSessionsLimit = 200
)

// CacheSummary aggregates prompt-cache hit metrics across the query window.
// Zero-token rows (for example errors or streaming Chat requests without
// stream_options.include_usage) are excluded from hit-rate denominators and
// counted separately in NoUsageRequests.
type CacheSummary struct {
	Requests                  int64   `json:"requests"`
	UsageRequests             int64   `json:"usage_requests"`
	NoUsageRequests           int64   `json:"no_usage_requests"`
	HitRequests               int64   `json:"hit_requests"`
	RequestHitPct             float64 `json:"request_hit_pct"`
	PromptTokens              int64   `json:"prompt_tokens"`
	CacheReadTokens           int64   `json:"cache_read_tokens"`
	CacheWriteTokens          int64   `json:"cache_write_tokens"`
	UncachedInputTokens       int64   `json:"uncached_input_tokens"`
	CacheHitRatio             float64 `json:"cache_hit_ratio"`
	CacheHitPct               float64 `json:"cache_hit_pct"`
	SessionRequests           int64   `json:"session_requests"`
	DistinctSessions          int     `json:"distinct_sessions"`
	MultiTurnSessions         int     `json:"multi_turn_sessions"`
	SessionsWithSubsequentHit int     `json:"sessions_with_subsequent_hit"`
}

// CacheRouteRow reports aggregated cache-hit metrics for one (model, provider) route.
type CacheRouteRow struct {
	Model               string  `json:"model"`
	Provider            string  `json:"provider"`
	Requests            int64   `json:"requests"`
	UsageRequests       int64   `json:"usage_requests"`
	NoUsageRequests     int64   `json:"no_usage_requests"`
	HitRequests         int64   `json:"hit_requests"`
	RequestHitPct       float64 `json:"request_hit_pct"`
	PromptTokens        int64   `json:"prompt_tokens"`
	CacheReadTokens     int64   `json:"cache_read_tokens"`
	CacheWriteTokens    int64   `json:"cache_write_tokens"`
	UncachedInputTokens int64   `json:"uncached_input_tokens"`
	CacheHitRatio       float64 `json:"cache_hit_ratio"`
	CacheHitPct         float64 `json:"cache_hit_pct"`
	DistinctSessions    int     `json:"distinct_sessions"`
}

// CacheProviderRow reports aggregated cache-hit metrics for one provider.
type CacheProviderRow struct {
	Provider            string  `json:"provider"`
	ProviderKind        string  `json:"provider_kind,omitempty"`
	Requests            int64   `json:"requests"`
	UsageRequests       int64   `json:"usage_requests"`
	NoUsageRequests     int64   `json:"no_usage_requests"`
	HitRequests         int64   `json:"hit_requests"`
	RequestHitPct       float64 `json:"request_hit_pct"`
	PromptTokens        int64   `json:"prompt_tokens"`
	CacheReadTokens     int64   `json:"cache_read_tokens"`
	CacheWriteTokens    int64   `json:"cache_write_tokens"`
	UncachedInputTokens int64   `json:"uncached_input_tokens"`
	CacheHitRatio       float64 `json:"cache_hit_ratio"`
	CacheHitPct         float64 `json:"cache_hit_pct"`
	DistinctSessions    int     `json:"distinct_sessions"`
}

// CacheSessionRow reports per-session prompt-cache metrics keyed by the
// non-reversible hashed session_key (never a raw client session ID).
type CacheSessionRow struct {
	SessionKey                string  `json:"session_key"`
	SessionSource             string  `json:"session_source"`
	Provider                  string  `json:"provider"`
	Model                     string  `json:"model"`
	FirstSeenMS               int64   `json:"first_seen_ms"`
	LastSeenMS                int64   `json:"last_seen_ms"`
	Requests                  int64   `json:"requests"`
	UsageRequests             int64   `json:"usage_requests"`
	NoUsageRequests           int64   `json:"no_usage_requests"`
	HitRequests               int64   `json:"hit_requests"`
	PromptTokens              int64   `json:"prompt_tokens"`
	CacheReadTokens           int64   `json:"cache_read_tokens"`
	CacheWriteTokens          int64   `json:"cache_write_tokens"`
	UncachedInputTokens       int64   `json:"uncached_input_tokens"`
	CacheHitRatio             float64 `json:"cache_hit_ratio"`
	CacheHitPct               float64 `json:"cache_hit_pct"`
	SubsequentTurns           int64   `json:"subsequent_turns"`
	SubsequentUsageTurns      int64   `json:"subsequent_usage_turns"`
	SubsequentHitTurns        int64   `json:"subsequent_hit_turns"`
	SubsequentPromptTokens    int64   `json:"subsequent_prompt_tokens"`
	SubsequentCacheReadTokens int64   `json:"subsequent_cache_read_tokens"`
	SubsequentHitRatio        float64 `json:"subsequent_hit_ratio"`
	SubsequentHitPct          float64 `json:"subsequent_hit_pct"`
	SubsequentTurnsHitCache   bool    `json:"subsequent_turns_hit_cache"`
	PromptCacheHint           string  `json:"prompt_cache_hint,omitempty"`
	StickyUsed                bool    `json:"sticky_used"`
	FallbackRequests          int64   `json:"fallback_requests"`
}

// CacheBucketRow reports cache-hit metrics grouped by a closed metadata bucket
// such as prompt_cache_hint, session_source, or routing mode.
type CacheBucketRow struct {
	Key                 string  `json:"key"`
	Requests            int64   `json:"requests"`
	UsageRequests       int64   `json:"usage_requests"`
	NoUsageRequests     int64   `json:"no_usage_requests"`
	HitRequests         int64   `json:"hit_requests"`
	RequestHitPct       float64 `json:"request_hit_pct"`
	PromptTokens        int64   `json:"prompt_tokens"`
	CacheReadTokens     int64   `json:"cache_read_tokens"`
	CacheWriteTokens    int64   `json:"cache_write_tokens"`
	UncachedInputTokens int64   `json:"uncached_input_tokens"`
	CacheHitRatio       float64 `json:"cache_hit_ratio"`
	CacheHitPct         float64 `json:"cache_hit_pct"`
}

// CacheMetricsResponse is returned by GET /api/cache.
type CacheMetricsResponse struct {
	Period          PeriodInfo         `json:"period"`
	Limit           int                `json:"limit"`
	TotalSessions   int                `json:"total_sessions"`
	Summary         CacheSummary       `json:"summary"`
	ByRoute         []CacheRouteRow    `json:"by_route"`
	ByProvider      []CacheProviderRow `json:"by_provider"`
	BySession       []CacheSessionRow  `json:"by_session"`
	ByHint          []CacheBucketRow   `json:"by_hint"`
	BySessionSource []CacheBucketRow   `json:"by_session_source"`
	ByRoutingMode   []CacheBucketRow   `json:"by_routing_mode"`
}

// CacheRoutesResponse is returned by GET /api/cache/routes.
type CacheRoutesResponse struct {
	Period     PeriodInfo         `json:"period"`
	Summary    CacheSummary       `json:"summary"`
	ByRoute    []CacheRouteRow    `json:"by_route"`
	ByProvider []CacheProviderRow `json:"by_provider"`
}

// CacheSessionsResponse is returned by GET /api/cache/sessions.
type CacheSessionsResponse struct {
	Period        PeriodInfo        `json:"period"`
	Limit         int               `json:"limit"`
	TotalSessions int               `json:"total_sessions"`
	Summary       CacheSummary      `json:"summary"`
	Sessions      []CacheSessionRow `json:"sessions"`
}

type cacheAgg struct {
	requests        int64
	usageRequests   int64
	noUsageRequests int64
	hitRequests     int64
	promptTokens    int64
	cacheRead       int64
	cacheWrite      int64
	uncachedInput   int64
}

func (a *cacheAgg) add(r RequestRecord) {
	a.requests++
	prompt := r.PromptTokens()
	if prompt <= 0 {
		a.noUsageRequests++
		return
	}
	a.usageRequests++
	a.promptTokens += prompt
	cr := r.CacheReadTokens
	if cr < 0 {
		cr = 0
	}
	if cr > prompt {
		cr = prompt
	}
	a.cacheRead += cr
	if r.CacheWriteTokens > 0 {
		a.cacheWrite += r.CacheWriteTokens
	}
	a.uncachedInput += r.UncachedInputTokens()
	if cr > 0 {
		a.hitRequests++
	}
}

func (a cacheAgg) ratio() float64 {
	if a.promptTokens <= 0 {
		return 0
	}
	return float64(a.cacheRead) / float64(a.promptTokens)
}

func (a cacheAgg) pct() float64 {
	return a.ratio() * 100
}

func (a cacheAgg) requestHitPct() float64 {
	if a.usageRequests <= 0 {
		return 0
	}
	return float64(a.hitRequests) / float64(a.usageRequests) * 100
}

// classifyRoutingMode groups a request into a closed fallback/sticky bucket
// using metadata already recorded on RequestRecord.
func classifyRoutingMode(r RequestRecord) string {
	hasSticky := strings.Contains(r.FallbackChain, ";sticky=1")
	hasFallback := r.FallbackFrom != "" || r.AttemptCount > 1
	switch {
	case hasSticky && r.AttemptCount > 1:
		return "sticky_fallback"
	case hasSticky:
		return "sticky_pin"
	case hasFallback:
		return "fallback"
	default:
		return "direct"
	}
}

func clampSessionLimit(limit int) int {
	if limit <= 0 {
		return DefaultCacheSessionsLimit
	}
	if limit > MaxCacheSessionsLimit {
		return MaxCacheSessionsLimit
	}
	return limit
}

// QueryCacheMetrics aggregates prompt-cache hit rates by route, provider,
// hashed session key, prompt_cache_hint, session_source, and fallback/sticky
// routing mode over the requested time window.
func (s *Store) QueryCacheMetrics(ctx context.Context, rangeStr string, endMS int64, f QueryFilter, limit int, now time.Time) (CacheMetricsResponse, error) {
	startMS, resolvedEndMS, prevStartMS, prevEndMS, days, normRange := ParseRange(rangeStr, endMS, now)
	f.StartMS = startMS
	f.EndMS = queryEndMS(endMS, resolvedEndMS)
	limit = clampSessionLimit(limit)

	recs, err := s.loadWindowRecords(ctx, f)
	if err != nil {
		return CacheMetricsResponse{}, err
	}

	resp := CacheMetricsResponse{
		Period: PeriodInfo{
			Range: normRange, Days: days,
			StartMS: startMS, EndMS: resolvedEndMS,
			PrevStartMS: prevStartMS, PrevEndMS: prevEndMS,
		},
		Limit:           limit,
		ByRoute:         []CacheRouteRow{},
		ByProvider:      []CacheProviderRow{},
		BySession:       []CacheSessionRow{},
		ByHint:          []CacheBucketRow{},
		BySessionSource: []CacheBucketRow{},
		ByRoutingMode:   []CacheBucketRow{},
	}

	type routeKey struct {
		model    string
		provider string
	}
	type routeAcc struct {
		agg      cacheAgg
		sessions map[string]struct{}
	}
	type provAcc struct {
		kind     string
		agg      cacheAgg
		sessions map[string]struct{}
	}

	var totalAgg cacheAgg
	var sessionReqs int64
	routes := map[routeKey]*routeAcc{}
	provs := map[string]*provAcc{}
	hints := map[string]*cacheAgg{}
	sources := map[string]*cacheAgg{}
	modes := map[string]*cacheAgg{}
	bySessionRecs := map[string][]RequestRecord{}

	bumpBucket := func(m map[string]*cacheAgg, k string, r RequestRecord) {
		a, ok := m[k]
		if !ok {
			a = &cacheAgg{}
			m[k] = a
		}
		a.add(r)
	}

	// Iterate oldest-to-newest (loadWindowRecords returns ts DESC, rowid DESC)
	// so same-millisecond turns preserve exact insertion order.
	for i := len(recs) - 1; i >= 0; i-- {
		r := recs[i]
		totalAgg.add(r)

		if r.Model != "" || r.Provider != "" {
			rk := routeKey{model: r.Model, provider: r.Provider}
			ra, ok := routes[rk]
			if !ok {
				ra = &routeAcc{sessions: map[string]struct{}{}}
				routes[rk] = ra
			}
			ra.agg.add(r)
			if r.SessionKey != "" {
				ra.sessions[r.SessionKey] = struct{}{}
			}
		}

		if r.Provider != "" {
			pa, ok := provs[r.Provider]
			if !ok {
				pa = &provAcc{kind: r.ProviderKind, sessions: map[string]struct{}{}}
				provs[r.Provider] = pa
			}
			if pa.kind == "" && r.ProviderKind != "" {
				pa.kind = r.ProviderKind
			}
			pa.agg.add(r)
			if r.SessionKey != "" {
				pa.sessions[r.SessionKey] = struct{}{}
			}
		}
		if r.SessionKey != "" {
			sessionReqs++
			bySessionRecs[r.SessionKey] = append(bySessionRecs[r.SessionKey], r)
		}

		hintKey := r.PromptCacheHint
		if hintKey == "" {
			hintKey = "none"
		}
		bumpBucket(hints, hintKey, r)

		srcKey := NormalizeSessionSource(r.SessionSource)
		if srcKey == "" {
			srcKey = "none"
		}
		bumpBucket(sources, srcKey, r)

		bumpBucket(modes, classifyRoutingMode(r), r)
	}

	// Build ByRoute
	for rk, ra := range routes {
		resp.ByRoute = append(resp.ByRoute, CacheRouteRow{
			Model:               rk.model,
			Provider:            rk.provider,
			Requests:            ra.agg.requests,
			UsageRequests:       ra.agg.usageRequests,
			NoUsageRequests:     ra.agg.noUsageRequests,
			HitRequests:         ra.agg.hitRequests,
			RequestHitPct:       ra.agg.requestHitPct(),
			PromptTokens:        ra.agg.promptTokens,
			CacheReadTokens:     ra.agg.cacheRead,
			CacheWriteTokens:    ra.agg.cacheWrite,
			UncachedInputTokens: ra.agg.uncachedInput,
			CacheHitRatio:       ra.agg.ratio(),
			CacheHitPct:         ra.agg.pct(),
			DistinctSessions:    len(ra.sessions),
		})
	}
	sort.Slice(resp.ByRoute, func(i, j int) bool {
		if resp.ByRoute[i].PromptTokens != resp.ByRoute[j].PromptTokens {
			return resp.ByRoute[i].PromptTokens > resp.ByRoute[j].PromptTokens
		}
		if resp.ByRoute[i].Requests != resp.ByRoute[j].Requests {
			return resp.ByRoute[i].Requests > resp.ByRoute[j].Requests
		}
		if resp.ByRoute[i].Model != resp.ByRoute[j].Model {
			return resp.ByRoute[i].Model < resp.ByRoute[j].Model
		}
		return resp.ByRoute[i].Provider < resp.ByRoute[j].Provider
	})

	// Build ByProvider
	for prov, pa := range provs {
		resp.ByProvider = append(resp.ByProvider, CacheProviderRow{
			Provider:            prov,
			ProviderKind:        pa.kind,
			Requests:            pa.agg.requests,
			UsageRequests:       pa.agg.usageRequests,
			NoUsageRequests:     pa.agg.noUsageRequests,
			HitRequests:         pa.agg.hitRequests,
			RequestHitPct:       pa.agg.requestHitPct(),
			PromptTokens:        pa.agg.promptTokens,
			CacheReadTokens:     pa.agg.cacheRead,
			CacheWriteTokens:    pa.agg.cacheWrite,
			UncachedInputTokens: pa.agg.uncachedInput,
			CacheHitRatio:       pa.agg.ratio(),
			CacheHitPct:         pa.agg.pct(),
			DistinctSessions:    len(pa.sessions),
		})
	}
	sort.Slice(resp.ByProvider, func(i, j int) bool {
		if resp.ByProvider[i].PromptTokens != resp.ByProvider[j].PromptTokens {
			return resp.ByProvider[i].PromptTokens > resp.ByProvider[j].PromptTokens
		}
		if resp.ByProvider[i].Requests != resp.ByProvider[j].Requests {
			return resp.ByProvider[i].Requests > resp.ByProvider[j].Requests
		}
		return resp.ByProvider[i].Provider < resp.ByProvider[j].Provider
	})

	// Build BySession (chronological turn analysis per hashed session key)
	allSessions := make([]CacheSessionRow, 0, len(bySessionRecs))
	multiTurn := 0
	subsequentHitSessions := 0
	for sessKey, list := range bySessionRecs {
		sort.SliceStable(list, func(i, j int) bool {
			return list[i].TS < list[j].TS
		})
		var agg cacheAgg
		var subAgg cacheAgg
		modelCounts := map[string]int{}
		hintCounts := map[string]int{}
		provider := ""
		source := ""
		stickyUsed := false
		var fallbackReqs int64
		for idx, r := range list {
			agg.add(r)
			if idx > 0 {
				subAgg.add(r)
			}
			if r.Provider != "" {
				provider = r.Provider
			}
			if ns := NormalizeSessionSource(r.SessionSource); ns != "" {
				source = ns
			}
			if r.Model != "" {
				modelCounts[r.Model]++
			}
			if r.PromptCacheHint != "" {
				hintCounts[r.PromptCacheHint]++
			}
			if strings.Contains(r.FallbackChain, ";sticky=1") {
				stickyUsed = true
			}
			// Match by_routing_mode["fallback"]: exclude sticky-pinned turns
			// even though they still record fallback_from for a non-primary target.
			if classifyRoutingMode(r) == "fallback" {
				fallbackReqs++
			}
		}
		if source == "" {
			source = "none"
		}
		row := CacheSessionRow{
			SessionKey:                sessKey,
			SessionSource:             source,
			Provider:                  provider,
			Model:                     mostFrequentKey(modelCounts),
			FirstSeenMS:               list[0].TS,
			LastSeenMS:                list[len(list)-1].TS,
			Requests:                  agg.requests,
			UsageRequests:             agg.usageRequests,
			NoUsageRequests:           agg.noUsageRequests,
			HitRequests:               agg.hitRequests,
			PromptTokens:              agg.promptTokens,
			CacheReadTokens:           agg.cacheRead,
			CacheWriteTokens:          agg.cacheWrite,
			UncachedInputTokens:       agg.uncachedInput,
			CacheHitRatio:             agg.ratio(),
			CacheHitPct:               agg.pct(),
			SubsequentTurns:           subAgg.requests,
			SubsequentUsageTurns:      subAgg.usageRequests,
			SubsequentHitTurns:        subAgg.hitRequests,
			SubsequentPromptTokens:    subAgg.promptTokens,
			SubsequentCacheReadTokens: subAgg.cacheRead,
			SubsequentHitRatio:        subAgg.ratio(),
			SubsequentHitPct:          subAgg.pct(),
			SubsequentTurnsHitCache:   subAgg.hitRequests > 0,
			PromptCacheHint:           mostFrequentKey(hintCounts),
			StickyUsed:                stickyUsed,
			FallbackRequests:          fallbackReqs,
		}
		if row.SubsequentTurns > 0 {
			multiTurn++
			if row.SubsequentTurnsHitCache {
				subsequentHitSessions++
			}
		}
		allSessions = append(allSessions, row)
	}
	sort.Slice(allSessions, func(i, j int) bool {
		if allSessions[i].Requests != allSessions[j].Requests {
			return allSessions[i].Requests > allSessions[j].Requests
		}
		if allSessions[i].PromptTokens != allSessions[j].PromptTokens {
			return allSessions[i].PromptTokens > allSessions[j].PromptTokens
		}
		if allSessions[i].LastSeenMS != allSessions[j].LastSeenMS {
			return allSessions[i].LastSeenMS > allSessions[j].LastSeenMS
		}
		return allSessions[i].SessionKey < allSessions[j].SessionKey
	})

	resp.TotalSessions = len(allSessions)
	if len(allSessions) > limit {
		resp.BySession = allSessions[:limit]
	} else {
		resp.BySession = allSessions
	}

	resp.ByHint = buildCacheBuckets(hints)
	resp.BySessionSource = buildCacheBuckets(sources)
	resp.ByRoutingMode = buildCacheBuckets(modes)

	resp.Summary = CacheSummary{
		Requests:                  totalAgg.requests,
		UsageRequests:             totalAgg.usageRequests,
		NoUsageRequests:           totalAgg.noUsageRequests,
		HitRequests:               totalAgg.hitRequests,
		RequestHitPct:             totalAgg.requestHitPct(),
		PromptTokens:              totalAgg.promptTokens,
		CacheReadTokens:           totalAgg.cacheRead,
		CacheWriteTokens:          totalAgg.cacheWrite,
		UncachedInputTokens:       totalAgg.uncachedInput,
		CacheHitRatio:             totalAgg.ratio(),
		CacheHitPct:               totalAgg.pct(),
		SessionRequests:           sessionReqs,
		DistinctSessions:          len(allSessions),
		MultiTurnSessions:         multiTurn,
		SessionsWithSubsequentHit: subsequentHitSessions,
	}
	return resp, nil
}

func buildCacheBuckets(m map[string]*cacheAgg) []CacheBucketRow {
	out := make([]CacheBucketRow, 0, len(m))
	for k, a := range m {
		out = append(out, CacheBucketRow{
			Key:                 k,
			Requests:            a.requests,
			UsageRequests:       a.usageRequests,
			NoUsageRequests:     a.noUsageRequests,
			HitRequests:         a.hitRequests,
			RequestHitPct:       a.requestHitPct(),
			PromptTokens:        a.promptTokens,
			CacheReadTokens:     a.cacheRead,
			CacheWriteTokens:    a.cacheWrite,
			UncachedInputTokens: a.uncachedInput,
			CacheHitRatio:       a.ratio(),
			CacheHitPct:         a.pct(),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Requests != out[j].Requests {
			return out[i].Requests > out[j].Requests
		}
		return out[i].Key < out[j].Key
	})
	return out
}

func mostFrequentKey(counts map[string]int) string {
	best := ""
	bestN := 0
	for k, n := range counts {
		if n > bestN || (n == bestN && (best == "" || k < best)) {
			best = k
			bestN = n
		}
	}
	return best
}
