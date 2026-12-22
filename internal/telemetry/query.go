package telemetry

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

// QueryFilter scopes telemetry read queries across Overview, Requests, and Analytics.
type QueryFilter struct {
	StartMS      int64
	EndMS        int64
	Provider     string
	Model        string
	AccountID    string
	APIKeyID     string
	SessionKey   string
	StatusFilter string // "" | "all" | "success" | "errors"
	Search       string
	MinLatencyMS int64
	Limit        int
	Offset       int
}

// ParseRange resolves a UI period ("24h", "7d", "30d", "90d") and optional end
// timestamp into current and previous [start, end) windows in unix milliseconds.
func ParseRange(rangeStr string, endMS int64, now time.Time) (startMS, resolvedEndMS, prevStartMS, prevEndMS int64, days int, normRange string) {
	if endMS <= 0 {
		resolvedEndMS = now.UTC().UnixMilli()
	} else {
		resolvedEndMS = endMS
	}
	switch strings.ToLower(strings.TrimSpace(rangeStr)) {
	case "24h", "1d":
		days = 1
		normRange = "24h"
	case "30d":
		days = 30
		normRange = "30d"
	case "90d":
		days = 90
		normRange = "90d"
	default:
		days = 7
		normRange = "7d"
	}
	durMS := int64(days) * 24 * int64(time.Hour/time.Millisecond)
	startMS = resolvedEndMS - durMS
	prevEndMS = startMS
	prevStartMS = startMS - durMS
	return startMS, resolvedEndMS, prevStartMS, prevEndMS, days, normRange
}

// queryEndMS returns the exclusive upper timestamp bound for a parsed window.
// Live windows (rawEndMS <= 0) use resolvedEndMS+1 so rows written in the same
// millisecond as now are included; explicit caller bounds remain exact [start, end).
func queryEndMS(rawEndMS, resolvedEndMS int64) int64 {
	if rawEndMS <= 0 {
		return resolvedEndMS + 1
	}
	return resolvedEndMS
}

// --- Overview response types ---

type OverviewResponse struct {
	Period         PeriodInfo         `json:"period"`
	Summary        OverviewSummary    `json:"summary"`
	DailyStrip     []DayBucket        `json:"daily_strip"`
	PrevDailyStrip []DayBucket        `json:"prev_daily_strip"`
	UsageSeries    UsageSeriesData    `json:"usage_series"`
	HealthMatrix   HealthMatrixData   `json:"health_matrix"`
	TokenMix       TokenMixData       `json:"token_mix"`
	TopModels      []ModelRankRow     `json:"top_models"`
	ProvidersShare []ProviderShareRow `json:"providers_share"`
	RecentFailures []FailureRow       `json:"recent_failures"`
	Alerts         []AlertItem        `json:"alerts"`
}

type PeriodInfo struct {
	Range       string `json:"range"`
	Days        int    `json:"days"`
	StartMS     int64  `json:"start_ms"`
	EndMS       int64  `json:"end_ms"`
	PrevStartMS int64  `json:"prev_start_ms"`
	PrevEndMS   int64  `json:"prev_end_ms"`
}

type OverviewSummary struct {
	Requests      int64   `json:"requests"`
	PrevRequests  int64   `json:"prev_requests"`
	RequestsDelta float64 `json:"requests_delta_pct"`
	SuccessRate   float64 `json:"success_rate"`
	Failed        int64   `json:"failed"`
	Tokens        int64   `json:"tokens"`
	PrevTokens    int64   `json:"prev_tokens"`
	TokensDelta   float64 `json:"tokens_delta_pct"`
	TokensPerDay  float64 `json:"tokens_per_day"`
	CostUSD       float64 `json:"cost_usd"`
	PrevCostUSD   float64 `json:"prev_cost_usd"`
	CostDelta     float64 `json:"cost_delta_pct"`
	CostPerDay    float64 `json:"cost_per_day"`
	CacheHitRate  float64 `json:"cache_hit_rate"`
	PrevCacheRate float64 `json:"prev_cache_hit_rate"`
	CacheDeltaPt  float64 `json:"cache_delta_pt"`
	CachedTokens  int64   `json:"cached_tokens"`
	LatencyP95MS  int64   `json:"latency_p95_ms"`
	TTFTP95MS     int64   `json:"ttft_p95_ms"`
	LiveRPM       float64 `json:"live_rpm"`
	LiveTPM       float64 `json:"live_tpm"`
}

type DayBucket struct {
	TS       int64   `json:"ts"`
	Label    string  `json:"label"`
	Requests int64   `json:"requests"`
	Errors   int64   `json:"errors"`
	Tokens   int64   `json:"tokens"`
	CostUSD  float64 `json:"cost_usd"`
}

type UsageSeriesData struct {
	BucketSeconds int                 `json:"bucket_seconds"`
	TotalTokens   int64               `json:"total_tokens"`
	TotalRequests int64               `json:"total_requests"`
	TotalCostUSD  float64             `json:"total_cost_usd"`
	PeakTokens    int64               `json:"peak_tokens"`
	PeakRequests  int64               `json:"peak_requests"`
	PeakCostUSD   float64             `json:"peak_cost_usd"`
	Series        []UsageSeriesLegend `json:"series"`
	Buckets       []UsageSeriesBucket `json:"buckets"`
}

type UsageSeriesLegend struct {
	Key      string  `json:"key"`
	Tokens   int64   `json:"tokens"`
	Requests int64   `json:"requests"`
	CostUSD  float64 `json:"cost_usd"`
}

type UsageSeriesBucket struct {
	TS       int64              `json:"ts"`
	Tokens   map[string]int64   `json:"tokens"`
	Requests map[string]int64   `json:"requests"`
	CostUSD  map[string]float64 `json:"cost_usd"`
}

type HealthMatrixData struct {
	OverallRate float64        `json:"overall_rate"`
	Days        int            `json:"days"`
	WindowMins  int            `json:"window_mins"`
	Rows        []HealthDayRow `json:"rows"`
}

type HealthDayRow struct {
	Label string       `json:"label"`
	DayTS int64        `json:"day_ts"`
	Cells []HealthCell `json:"cells"`
}

type HealthCell struct {
	TS          int64   `json:"ts"`
	Requests    int64   `json:"requests"`
	Errors      int64   `json:"errors"`
	SuccessRate float64 `json:"success_rate"`
	State       string  `json:"state"` // idle | ok | warn | bad
}

type TokenMixData struct {
	Total      int64 `json:"total"`
	CacheRead  int64 `json:"cache_read"`
	Uncached   int64 `json:"uncached"`
	Output     int64 `json:"output"`
	Reasoning  int64 `json:"reasoning"`
	CacheWrite int64 `json:"cache_write"`
}

type ModelRankRow struct {
	Model    string  `json:"model"`
	Provider string  `json:"provider"`
	Requests int64   `json:"requests"`
	Tokens   int64   `json:"tokens"`
	SharePct float64 `json:"share_pct"`
	CachePct float64 `json:"cache_pct"`
	SpeedTPS float64 `json:"speed_tps"`
	CostUSD  float64 `json:"cost_usd"`
	P50MS    int64   `json:"p50_ms"`
	Errors   int64   `json:"errors"`
}

type ProviderShareRow struct {
	Provider       string  `json:"provider"`
	ProviderKind   string  `json:"provider_kind"`
	Requests       int64   `json:"requests"`
	SuccessRate    float64 `json:"success_rate"`
	Status         string  `json:"status"`
	StatusDetail   string  `json:"status_detail"`
	TargetCount    int     `json:"target_count"`
	AttentionCount int     `json:"attention_count"`
}

type FailureRow struct {
	ID          string `json:"id"`
	TS          int64  `json:"ts"`
	Status      int    `json:"status"`
	Model       string `json:"model"`
	Provider    string `json:"provider"`
	AccountID   string `json:"account_id"`
	ErrorClass  string `json:"error_class"`
	ErrorDetail string `json:"error_detail"`
	DurationMS  int64  `json:"duration_ms"`
}

type AlertItem struct {
	Severity string `json:"severity"` // warn | critical
	Title    string `json:"title"`
	Detail   string `json:"detail"`
	TargetID string `json:"target_id,omitempty"`
	Action   string `json:"action,omitempty"`
}

// --- Requests response types ---

type RequestsResponse struct {
	Period       PeriodInfo        `json:"period"`
	Total        int64             `json:"total"`
	SuccessCount int64             `json:"success_count"`
	ErrorCount   int64             `json:"error_count"`
	Limit        int               `json:"limit"`
	Offset       int               `json:"offset"`
	Histogram    []HistBucket      `json:"histogram"`
	Items        []RequestItemView `json:"items"`
}

type HistBucket struct {
	TS      int64 `json:"ts"`
	Success int64 `json:"success"`
	Errors  int64 `json:"errors"`
}

type RequestItemView struct {
	RequestRecord
	TotalTokens    int64   `json:"total_tokens"`
	UncachedTokens int64   `json:"uncached_tokens"`
	GenerationMS   int64   `json:"generation_ms"`
	OutputTPS      float64 `json:"output_tps"`
	CachePct       float64 `json:"cache_pct"`
}

// --- Analytics response types ---

type AnalyticsResponse struct {
	Period         PeriodInfo         `json:"period"`
	GroupBy        string             `json:"group_by"`
	Breakdown      []BreakdownRow     `json:"breakdown"`
	Scatter        ScatterData        `json:"scatter"`
	SpeedByModel   []ModelSpeedRow    `json:"speed_by_model"`
	CacheSeries    CacheSeriesData    `json:"cache_series"`
	TrafficHeatmap TrafficHeatmapData `json:"traffic_heatmap"`
	ErrorsByCause  []ErrorCauseRow    `json:"errors_by_cause"`
}

type BreakdownRow struct {
	Key      string  `json:"key"`
	Sublabel string  `json:"sublabel"`
	Tokens   int64   `json:"tokens"`
	SharePct float64 `json:"share_pct"`
	Requests int64   `json:"requests"`
	CostUSD  float64 `json:"cost_usd"`
	CachePct float64 `json:"cache_pct"`
	P50MS    int64   `json:"p50_ms"`
	P95MS    int64   `json:"p95_ms"`
	SpeedTPS float64 `json:"speed_tps"`
	Errors   int64   `json:"errors"`
}

type ScatterPoint struct {
	Model      string `json:"model"`
	TTFTMS     int64  `json:"ttft_ms"`
	DurationMS int64  `json:"duration_ms"`
}

type ScatterData struct {
	P95TTFTMS     int64          `json:"p95_ttft_ms"`
	P95DurationMS int64          `json:"p95_duration_ms"`
	Models        []string       `json:"models"`
	Points        []ScatterPoint `json:"points"`
}

type ModelSpeedRow struct {
	Model         string  `json:"model"`
	MedianTPS     float64 `json:"median_tps"`
	PrevMedianTPS float64 `json:"prev_median_tps"`
	DeltaTPS      float64 `json:"delta_tps"`
}

type CachePoint struct {
	TS       int64   `json:"ts"`
	CachePct float64 `json:"cache_pct"`
	Requests int64   `json:"requests"`
}

type CacheSeriesData struct {
	AvgPct    float64      `json:"avg_pct"`
	LowTS     int64        `json:"low_ts"`
	LowPct    float64      `json:"low_pct"`
	BucketHrs int          `json:"bucket_hrs"`
	Points    []CachePoint `json:"points"`
}

type TrafficHeatmapData struct {
	PeakLabel string    `json:"peak_label"`
	MaxCount  int64     `json:"max_count"`
	Days      []string  `json:"days"`
	Grid      [][]int64 `json:"grid"` // 7 x 24
}

type ErrorCauseRow struct {
	Status     int     `json:"status"`
	ErrorClass string  `json:"error_class"`
	Detail     string  `json:"detail"`
	TopContext string  `json:"top_context"`
	Count      int64   `json:"count"`
	SharePct   float64 `json:"share_pct"`
}

// FilterOptions holds distinct filter values present in the DB.
type FilterOptions struct {
	Providers []string        `json:"providers"`
	Models    []string        `json:"models"`
	Accounts  []string        `json:"accounts"`
	APIKeys   []KeyOptionView `json:"api_keys"`
}

type KeyOptionView struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

// QueryFilterOptions returns distinct providers, models, accounts, and API keys.
func (s *Store) QueryFilterOptions(ctx context.Context) (FilterOptions, error) {
	out := FilterOptions{
		Providers: []string{},
		Models:    []string{},
		Accounts:  []string{},
		APIKeys:   []KeyOptionView{},
	}
	if s == nil {
		return out, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	readDistinct := func(q string) []string {
		var res []string
		rows, err := s.db.QueryContext(ctx, q)
		if err != nil {
			return res
		}
		defer rows.Close()
		for rows.Next() {
			var v string
			if rows.Scan(&v) == nil && v != "" {
				res = append(res, v)
			}
		}
		return res
	}
	out.Providers = readDistinct(`SELECT DISTINCT provider FROM requests WHERE provider != '' ORDER BY provider`)
	out.Models = readDistinct(`SELECT DISTINCT model FROM requests WHERE model != '' ORDER BY model`)
	out.Accounts = readDistinct(`SELECT DISTINCT account_id FROM requests WHERE account_id != '' ORDER BY account_id`)

	rows, err := s.db.QueryContext(ctx, `
		SELECT api_key_id, MAX(api_key_label) FROM requests
		WHERE api_key_id != '' GROUP BY api_key_id ORDER BY MAX(api_key_label)`)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var k KeyOptionView
			if rows.Scan(&k.ID, &k.Label) == nil {
				if k.Label == "" {
					k.Label = k.ID
				}
				out.APIKeys = append(out.APIKeys, k)
			}
		}
	}
	return out, nil
}

// loadWindowRecords fetches all metadata rows matching f (bounded by time window).
func (s *Store) loadWindowRecords(ctx context.Context, f QueryFilter) ([]RequestRecord, error) {
	if s == nil {
		return nil, nil
	}
	where, args := buildWhere(f, true)
	q := `
		SELECT id, ts, model, requested_model, provider, provider_kind, account_id,
		       ingress, upstream, endpoint, transport, stream, status,
		       error_class, error_detail, retries, retried_on, attempt_count, fallback_from, fallback_chain,
		       api_key_id, api_key_label, client_name, effort, service_tier, params_applied, matched_rule, prompt_cache_hint,
		       session_key, session_source,
		       routing_ms, connect_ms, ttft_ms, duration_ms,
		       input_tokens, cache_read_tokens, cache_write_tokens, cache_write_1h_tokens, output_tokens, reasoning_tokens, cost_usd
		FROM requests ` + where + ` ORDER BY ts DESC, rowid DESC`

	s.mu.RLock()
	defer s.mu.RUnlock()
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanRequestRows(rows)
}

func scanRequestRows(rows *sql.Rows) ([]RequestRecord, error) {
	var out []RequestRecord
	for rows.Next() {
		var r RequestRecord
		var streamInt int
		if err := rows.Scan(
			&r.ID, &r.TS, &r.Model, &r.RequestedModel, &r.Provider, &r.ProviderKind, &r.AccountID,
			&r.Ingress, &r.Upstream, &r.Endpoint, &r.Transport, &streamInt, &r.Status,
			&r.ErrorClass, &r.ErrorDetail, &r.Retries, &r.RetriedOn, &r.AttemptCount, &r.FallbackFrom, &r.FallbackChain,
			&r.APIKeyID, &r.APIKeyLabel, &r.ClientName, &r.Effort, &r.ServiceTier, &r.ParamsApplied, &r.MatchedRule, &r.PromptCacheHint,
			&r.SessionKey, &r.SessionSource,
			&r.RoutingMS, &r.ConnectMS, &r.TTFTMS, &r.DurationMS,
			&r.InputTokens, &r.CacheReadTokens, &r.CacheWriteTokens, &r.CacheWrite1hTokens, &r.OutputTokens, &r.ReasoningTokens, &r.CostUSD,
		); err != nil {
			return nil, err
		}
		r.Stream = streamInt != 0
		out = append(out, r)
	}
	return out, rows.Err()
}

func buildWhere(f QueryFilter, includeStatus bool) (string, []any) {
	var conds []string
	var args []any
	if f.StartMS > 0 {
		conds = append(conds, "ts >= ?")
		args = append(args, f.StartMS)
	}
	if f.EndMS > 0 {
		conds = append(conds, "ts < ?")
		args = append(args, f.EndMS)
	}
	if f.Provider != "" {
		conds = append(conds, "provider = ?")
		args = append(args, f.Provider)
	}
	if f.Model != "" {
		conds = append(conds, "model = ?")
		args = append(args, f.Model)
	}
	if f.AccountID != "" {
		conds = append(conds, "account_id = ?")
		args = append(args, f.AccountID)
	}
	if f.APIKeyID != "" {
		conds = append(conds, "api_key_id = ?")
		args = append(args, f.APIKeyID)
	}
	if f.SessionKey != "" {
		conds = append(conds, "session_key = ?")
		args = append(args, f.SessionKey)
	}
	if f.MinLatencyMS > 0 {
		conds = append(conds, "duration_ms >= ?")
		args = append(args, f.MinLatencyMS)
	}
	if includeStatus {
		switch strings.ToLower(f.StatusFilter) {
		case "success":
			conds = append(conds, "status >= 200 AND status < 400")
		case "errors", "error":
			conds = append(conds, "status >= 400")
		}
	}
	if q := strings.TrimSpace(f.Search); q != "" {
		like := "%" + strings.ToLower(q) + "%"
		conds = append(conds, "(LOWER(id) LIKE ? OR LOWER(model) LIKE ? OR LOWER(requested_model) LIKE ? OR LOWER(provider) LIKE ? OR LOWER(error_class) LIKE ? OR LOWER(error_detail) LIKE ? OR LOWER(client_name) LIKE ?)")
		args = append(args, like, like, like, like, like, like, like)
	}
	if len(conds) == 0 {
		return "", args
	}
	return "WHERE " + strings.Join(conds, " AND "), args
}

// QueryOverview builds the full Overview screen payload from SQLite.
func (s *Store) QueryOverview(ctx context.Context, rangeStr string, endMS int64, provider, apiKeyID string, live LiveStats, targets []TargetSummary, now time.Time) (OverviewResponse, error) {
	startMS, resolvedEndMS, prevStartMS, prevEndMS, days, normRange := ParseRange(rangeStr, endMS, now)
	curFilter := QueryFilter{StartMS: startMS, EndMS: queryEndMS(endMS, resolvedEndMS), Provider: provider, APIKeyID: apiKeyID}
	prevFilter := QueryFilter{StartMS: prevStartMS, EndMS: prevEndMS, Provider: provider, APIKeyID: apiKeyID}

	curRecs, err := s.loadWindowRecords(ctx, curFilter)
	if err != nil {
		return OverviewResponse{}, err
	}
	prevRecs, err := s.loadWindowRecords(ctx, prevFilter)
	if err != nil {
		return OverviewResponse{}, err
	}

	resp := OverviewResponse{
		Period: PeriodInfo{
			Range: normRange, Days: days,
			StartMS: startMS, EndMS: resolvedEndMS,
			PrevStartMS: prevStartMS, PrevEndMS: prevEndMS,
		},
		DailyStrip:     buildDayBuckets(curRecs, startMS, resolvedEndMS, days),
		PrevDailyStrip: buildDayBuckets(prevRecs, prevStartMS, prevEndMS, days),
		TopModels:      []ModelRankRow{},
		ProvidersShare: []ProviderShareRow{},
		RecentFailures: []FailureRow{},
		Alerts:         []AlertItem{},
	}

	// Summary stats
	curAgg := aggregateBasic(curRecs)
	prevAgg := aggregateBasic(prevRecs)
	var durs, ttfts []int64
	for _, r := range curRecs {
		if r.DurationMS > 0 {
			durs = append(durs, r.DurationMS)
		}
		if r.TTFTMS > 0 {
			ttfts = append(ttfts, r.TTFTMS)
		}
	}
	fDays := float64(days)
	if fDays < 1 {
		fDays = 1
	}
	latP95 := percentileInt64(durs, 0.95)
	ttftP95 := percentileInt64(ttfts, 0.95)
	if latP95 > 0 && ttftP95 > latP95 {
		ttftP95 = latP95
	}
	resp.Summary = OverviewSummary{
		Requests:      curAgg.requests,
		PrevRequests:  prevAgg.requests,
		RequestsDelta: pctDelta(float64(curAgg.requests), float64(prevAgg.requests)),
		SuccessRate:   curAgg.successRate(),
		Failed:        curAgg.failed,
		Tokens:        curAgg.totalTokens,
		PrevTokens:    prevAgg.totalTokens,
		TokensDelta:   pctDelta(float64(curAgg.totalTokens), float64(prevAgg.totalTokens)),
		TokensPerDay:  float64(curAgg.totalTokens) / fDays,
		CostUSD:       curAgg.costUSD,
		PrevCostUSD:   prevAgg.costUSD,
		CostDelta:     pctDelta(curAgg.costUSD, prevAgg.costUSD),
		CostPerDay:    curAgg.costUSD / fDays,
		CacheHitRate:  curAgg.cacheHitRate(),
		PrevCacheRate: prevAgg.cacheHitRate(),
		CacheDeltaPt:  curAgg.cacheHitRate() - prevAgg.cacheHitRate(),
		CachedTokens:  curAgg.cacheRead,
		LatencyP95MS:  latP95,
		TTFTP95MS:     ttftP95,
		LiveRPM:       live.RPM,
		LiveTPM:       live.TPM,
	}

	resp.TokenMix = TokenMixData{
		Total:      curAgg.totalTokens,
		CacheRead:  curAgg.cacheRead,
		Uncached:   curAgg.uncached,
		Output:     curAgg.output,
		Reasoning:  curAgg.reasoning,
		CacheWrite: curAgg.cacheWrite,
	}

	// Usage by model time series
	resp.UsageSeries = buildUsageSeries(curRecs, startMS, resolvedEndMS, days)
	// Health matrix (up to 7 days x 30m windows)
	resp.HealthMatrix = buildHealthMatrix(curRecs, resolvedEndMS, minInt(days, 7))
	// Models ranked by tokens
	resp.TopModels = buildModelRankings(curRecs, 10)
	// Providers share (merged with known targets so idle providers also appear)
	resp.ProvidersShare = buildProviderShare(curRecs, targets)

	// Recent failures
	for _, r := range curRecs {
		if r.Status >= 400 {
			model := r.Model
			if model == "" {
				model = r.RequestedModel // router-local overload rows never resolve a route
			}
			resp.RecentFailures = append(resp.RecentFailures, FailureRow{
				ID:          r.ID,
				TS:          r.TS,
				Status:      r.Status,
				Model:       model,
				Provider:    r.Provider,
				AccountID:   r.AccountID,
				ErrorClass:  r.ErrorClass,
				ErrorDetail: r.ErrorDetail,
				DurationMS:  r.DurationMS,
			})
			if len(resp.RecentFailures) >= 12 {
				break
			}
		}
	}

	// Alerts from targets
	for _, t := range targets {
		if t.Status == "auth_required" {
			resp.Alerts = append(resp.Alerts, AlertItem{
				Severity: "critical",
				Title:    fmt.Sprintf("%s needs authentication", t.Label),
				Detail:   t.StatusDetail,
				TargetID: t.TargetID,
				Action:   "INSPECT TARGET",
			})
		} else if t.Status == "unavailable" {
			resp.Alerts = append(resp.Alerts, AlertItem{
				Severity: "critical",
				Title:    fmt.Sprintf("%s is unreachable", t.Label),
				Detail:   t.StatusDetail,
				TargetID: t.TargetID,
				Action:   "VIEW TARGET",
			})
		} else if t.RemainingPct != nil && *t.RemainingPct <= t.AlertBelowPct && !t.Disabled {
			resp.Alerts = append(resp.Alerts, AlertItem{
				Severity: "warn",
				Title:    fmt.Sprintf("%s is at %.0f%% remaining", t.Label, *t.RemainingPct),
				Detail:   t.StatusDetail,
				TargetID: t.TargetID,
				Action:   "VIEW QUOTA",
			})
		}
	}
	return resp, nil
}

// QueryRequests returns paginated filtered metadata request logs + histogram.
func (s *Store) QueryRequests(ctx context.Context, rangeStr string, endMS int64, f QueryFilter, now time.Time) (RequestsResponse, error) {
	startMS, resolvedEndMS, prevStartMS, prevEndMS, days, normRange := ParseRange(rangeStr, endMS, now)
	f.StartMS = startMS
	f.EndMS = queryEndMS(endMS, resolvedEndMS)
	if f.Limit <= 0 || f.Limit > 200 {
		f.Limit = 50
	}
	if f.Offset < 0 {
		f.Offset = 0
	}

	// Load matching records ignoring status filter first so ALL / SUCCESS / ERRORS pill counts stay accurate.
	baseFilter := f
	baseFilter.StatusFilter = ""
	allRecs, err := s.loadWindowRecords(ctx, baseFilter)
	if err != nil {
		return RequestsResponse{}, err
	}
	var successCount, errorCount int64
	var filtered []RequestRecord
	wantStatus := strings.ToLower(f.StatusFilter)
	for _, r := range allRecs {
		isErr := r.Status >= 400
		if isErr {
			errorCount++
		} else {
			successCount++
		}
		if wantStatus == "success" && isErr {
			continue
		}
		if (wantStatus == "errors" || wantStatus == "error") && !isErr {
			continue
		}
		filtered = append(filtered, r)
	}

	// Histogram (72 buckets across window, e.g. 2h buckets for 7d)
	numBuckets := 84
	if days == 1 {
		numBuckets = 48
	} else if days >= 30 {
		numBuckets = days
	}
	spanMS := resolvedEndMS - startMS
	if spanMS <= 0 {
		spanMS = 1
	}
	bucketMS := spanMS / int64(numBuckets)
	if bucketMS < 1 {
		bucketMS = 1
	}
	hist := make([]HistBucket, numBuckets)
	for i := 0; i < numBuckets; i++ {
		hist[i].TS = startMS + int64(i)*bucketMS
	}
	for _, r := range filtered {
		idx := int((r.TS - startMS) / bucketMS)
		if idx < 0 {
			idx = 0
		}
		if idx >= numBuckets {
			idx = numBuckets - 1
		}
		if r.Status >= 400 {
			hist[idx].Errors++
		} else {
			hist[idx].Success++
		}
	}

	// Slice page
	total := int64(len(filtered))
	start := f.Offset
	if start > len(filtered) {
		start = len(filtered)
	}
	end := start + f.Limit
	if end > len(filtered) {
		end = len(filtered)
	}
	items := make([]RequestItemView, 0, end-start)
	for _, r := range filtered[start:end] {
		items = append(items, toRequestItemView(r))
	}

	return RequestsResponse{
		Period: PeriodInfo{
			Range: normRange, Days: days,
			StartMS: startMS, EndMS: resolvedEndMS,
			PrevStartMS: prevStartMS, PrevEndMS: prevEndMS,
		},
		Total:        total,
		SuccessCount: successCount,
		ErrorCount:   errorCount,
		Limit:        f.Limit,
		Offset:       f.Offset,
		Histogram:    hist,
		Items:        items,
	}, nil
}

// QueryExportRecords returns all matching records for CSV export (capped at 100k rows).
func (s *Store) QueryExportRecords(ctx context.Context, rangeStr string, endMS int64, f QueryFilter, now time.Time) ([]RequestRecord, error) {
	startMS, resolvedEndMS, _, _, _, _ := ParseRange(rangeStr, endMS, now)
	f.StartMS = startMS
	f.EndMS = queryEndMS(endMS, resolvedEndMS)
	recs, err := s.loadWindowRecords(ctx, f)
	if err != nil {
		return nil, err
	}
	if len(recs) > 100000 {
		recs = recs[:100000]
	}
	return recs, nil
}

// QueryAnalytics builds the full Analytics screen payload.
func (s *Store) QueryAnalytics(ctx context.Context, rangeStr string, endMS int64, groupBy, provider, apiKeyID string, now time.Time) (AnalyticsResponse, error) {
	startMS, resolvedEndMS, prevStartMS, prevEndMS, days, normRange := ParseRange(rangeStr, endMS, now)
	switch strings.ToLower(strings.TrimSpace(groupBy)) {
	case "provider", "account", "api_key":
		groupBy = strings.ToLower(strings.TrimSpace(groupBy))
	default:
		groupBy = "model"
	}

	curRecs, err := s.loadWindowRecords(ctx, QueryFilter{StartMS: startMS, EndMS: queryEndMS(endMS, resolvedEndMS), Provider: provider, APIKeyID: apiKeyID})
	if err != nil {
		return AnalyticsResponse{}, err
	}
	prevRecs, err := s.loadWindowRecords(ctx, QueryFilter{StartMS: prevStartMS, EndMS: prevEndMS, Provider: provider, APIKeyID: apiKeyID})
	if err != nil {
		return AnalyticsResponse{}, err
	}

	return AnalyticsResponse{
		Period: PeriodInfo{
			Range: normRange, Days: days,
			StartMS: startMS, EndMS: resolvedEndMS,
			PrevStartMS: prevStartMS, PrevEndMS: prevEndMS,
		},
		GroupBy:        groupBy,
		Breakdown:      buildBreakdown(curRecs, groupBy),
		Scatter:        buildScatter(curRecs),
		SpeedByModel:   buildSpeedByModel(curRecs, prevRecs),
		CacheSeries:    buildCacheSeries(curRecs, startMS, resolvedEndMS, days),
		TrafficHeatmap: buildTrafficHeatmap(curRecs),
		ErrorsByCause:  buildErrorsByCause(curRecs),
	}, nil
}

// --- Aggregation helpers ---

type basicAgg struct {
	requests     int64
	failed       int64
	input        int64
	promptTokens int64
	cacheRead    int64
	uncached     int64
	cacheWrite   int64
	output       int64
	reasoning    int64
	totalTokens  int64
	costUSD      float64
}

func (a basicAgg) successRate() float64 {
	if a.requests == 0 {
		return 100
	}
	return float64(a.requests-a.failed) / float64(a.requests) * 100
}

func (a basicAgg) cacheHitRate() float64 {
	if a.promptTokens == 0 {
		return 0
	}
	return float64(a.cacheRead) / float64(a.promptTokens) * 100
}

func aggregateBasic(recs []RequestRecord) basicAgg {
	var a basicAgg
	for _, r := range recs {
		a.requests++
		if r.Status >= 400 {
			a.failed++
		}
		a.input += r.InputTokens
		if p := r.PromptTokens(); p > 0 {
			a.promptTokens += p
			a.cacheRead += r.CacheReadTokens
		}
		a.uncached += r.UncachedInputTokens()
		a.cacheWrite += r.CacheWriteTokens
		a.output += r.OutputTokens
		a.reasoning += r.ReasoningTokens
		a.totalTokens += r.TotalTokens()
		a.costUSD += r.CostUSD
	}
	return a
}

func toRequestItemView(r RequestRecord) RequestItemView {
	genMS := r.DurationMS
	if r.Stream && r.TTFTMS > 0 && r.DurationMS > r.TTFTMS {
		genMS = r.DurationMS - r.TTFTMS
	}
	var cachePct float64
	if ratio, ok := r.CacheHitRatio(); ok {
		cachePct = ratio * 100
	}
	return RequestItemView{
		RequestRecord:  r,
		TotalTokens:    r.TotalTokens(),
		UncachedTokens: r.UncachedInputTokens(),
		GenerationMS:   genMS,
		OutputTPS:      r.OutputTPS(),
		CachePct:       cachePct,
	}
}

func buildDayBuckets(recs []RequestRecord, startMS, endMS int64, days int) []DayBucket {
	n := days
	if n < 1 {
		n = 1
	}
	span := endMS - startMS
	step := span / int64(n)
	if step <= 0 {
		step = int64(24 * time.Hour / time.Millisecond)
	}
	out := make([]DayBucket, n)
	for i := 0; i < n; i++ {
		ts := startMS + int64(i)*step
		out[i] = DayBucket{
			TS:    ts,
			Label: time.UnixMilli(ts).UTC().Format("Mon 02"),
		}
	}
	for _, r := range recs {
		idx := int((r.TS - startMS) / step)
		if idx < 0 {
			idx = 0
		}
		if idx >= n {
			idx = n - 1
		}
		out[idx].Requests++
		if r.Status >= 400 {
			out[idx].Errors++
		}
		out[idx].Tokens += r.TotalTokens()
		out[idx].CostUSD += r.CostUSD
	}
	return out
}

func buildUsageSeries(recs []RequestRecord, startMS, endMS int64, days int) UsageSeriesData {
	bucketSec := 3600
	if days == 1 {
		bucketSec = 1800
	} else if days >= 30 {
		bucketSec = 86400
	}
	bucketMS := int64(bucketSec) * 1000
	numBuckets := int((endMS - startMS) / bucketMS)
	if numBuckets < 1 {
		numBuckets = 1
	}
	if numBuckets > 168 {
		// Keep chart density readable around 168 columns max
		bucketMS = (endMS - startMS) / 168
		bucketSec = int(bucketMS / 1000)
		numBuckets = 168
	}

	// Determine top 4 models by tokens
	type mStat struct {
		tokens int64
		reqs   int64
		cost   float64
	}
	byModel := map[string]*mStat{}
	var otherTok, otherReq int64
	var otherCost float64
	for _, r := range recs {
		if r.Model == "" {
			otherTok += r.TotalTokens()
			otherReq++
			otherCost += r.CostUSD
			continue
		}
		st, ok := byModel[r.Model]
		if !ok {
			st = &mStat{}
			byModel[r.Model] = st
		}
		st.tokens += r.TotalTokens()
		st.reqs++
		st.cost += r.CostUSD
	}
	ranked := make([]string, 0, len(byModel))
	for m := range byModel {
		ranked = append(ranked, m)
	}
	sort.Slice(ranked, func(i, j int) bool {
		if byModel[ranked[i]].tokens != byModel[ranked[j]].tokens {
			return byModel[ranked[i]].tokens > byModel[ranked[j]].tokens
		}
		return ranked[i] < ranked[j]
	})
	topSet := map[string]bool{}
	var legend []UsageSeriesLegend
	for i, m := range ranked {
		if i < 4 {
			topSet[m] = true
			st := byModel[m]
			legend = append(legend, UsageSeriesLegend{Key: m, Tokens: st.tokens, Requests: st.reqs, CostUSD: st.cost})
		}
	}
	for i := 4; i < len(ranked); i++ {
		st := byModel[ranked[i]]
		otherTok += st.tokens
		otherReq += st.reqs
		otherCost += st.cost
	}
	if otherReq > 0 {
		legend = append(legend, UsageSeriesLegend{Key: "other", Tokens: otherTok, Requests: otherReq, CostUSD: otherCost})
	}

	buckets := make([]UsageSeriesBucket, numBuckets)
	for i := 0; i < numBuckets; i++ {
		buckets[i] = UsageSeriesBucket{
			TS:       startMS + int64(i)*bucketMS,
			Tokens:   map[string]int64{},
			Requests: map[string]int64{},
			CostUSD:  map[string]float64{},
		}
	}
	var totalTok, totalReq int64
	var totalCost float64
	for _, r := range recs {
		idx := int((r.TS - startMS) / bucketMS)
		if idx < 0 {
			idx = 0
		}
		if idx >= numBuckets {
			idx = numBuckets - 1
		}
		key := r.Model
		if !topSet[key] {
			key = "other"
		}
		tok := r.TotalTokens()
		buckets[idx].Tokens[key] += tok
		buckets[idx].Requests[key]++
		buckets[idx].CostUSD[key] += r.CostUSD
		totalTok += tok
		totalReq++
		totalCost += r.CostUSD
	}
	var peakTok, peakReq int64
	var peakCost float64
	for _, b := range buckets {
		var bt, br int64
		var bc float64
		for _, v := range b.Tokens {
			bt += v
		}
		for _, v := range b.Requests {
			br += v
		}
		for _, v := range b.CostUSD {
			bc += v
		}
		if bt > peakTok {
			peakTok = bt
		}
		if br > peakReq {
			peakReq = br
		}
		if bc > peakCost {
			peakCost = bc
		}
	}
	if legend == nil {
		legend = []UsageSeriesLegend{}
	}
	return UsageSeriesData{
		BucketSeconds: bucketSec,
		TotalTokens:   totalTok,
		TotalRequests: totalReq,
		TotalCostUSD:  totalCost,
		PeakTokens:    peakTok,
		PeakRequests:  peakReq,
		PeakCostUSD:   peakCost,
		Series:        legend,
		Buckets:       buckets,
	}
}

func buildHealthMatrix(recs []RequestRecord, endMS int64, days int) HealthMatrixData {
	if days < 1 {
		days = 1
	}
	const slotsPerDay = 48 // 30-min windows
	const slotMS = int64(30 * time.Minute / time.Millisecond)

	endDay := time.UnixMilli(endMS).UTC().Truncate(24 * time.Hour)
	firstDay := endDay.AddDate(0, 0, -(days - 1))
	rows := make([]HealthDayRow, days)
	for d := 0; d < days; d++ {
		dayStart := firstDay.AddDate(0, 0, d)
		cells := make([]HealthCell, slotsPerDay)
		for s := 0; s < slotsPerDay; s++ {
			cells[s] = HealthCell{
				TS:    dayStart.UnixMilli() + int64(s)*slotMS,
				State: "idle",
			}
		}
		rows[d] = HealthDayRow{
			Label: dayStart.Format("Mon 02"),
			DayTS: dayStart.UnixMilli(),
			Cells: cells,
		}
	}

	firstMS := firstDay.UnixMilli()
	var totalReq, totalErr int64
	for _, r := range recs {
		if r.TS < firstMS {
			continue
		}
		dayIdx := int((r.TS - firstMS) / int64(24*time.Hour/time.Millisecond))
		if dayIdx < 0 || dayIdx >= days {
			continue
		}
		slotIdx := int(((r.TS - firstMS) % int64(24*time.Hour/time.Millisecond)) / slotMS)
		if slotIdx < 0 || slotIdx >= slotsPerDay {
			continue
		}
		c := &rows[dayIdx].Cells[slotIdx]
		c.Requests++
		totalReq++
		if r.Status >= 400 {
			c.Errors++
			totalErr++
		}
	}
	for d := range rows {
		for s := range rows[d].Cells {
			c := &rows[d].Cells[s]
			if c.Requests == 0 {
				c.State = "idle"
				c.SuccessRate = 100
				continue
			}
			c.SuccessRate = float64(c.Requests-c.Errors) / float64(c.Requests) * 100
			switch {
			case c.SuccessRate >= 99.0:
				c.State = "ok"
			case c.SuccessRate >= 95.0:
				c.State = "warn"
			default:
				c.State = "bad"
			}
		}
	}
	overall := 100.0
	if totalReq > 0 {
		overall = float64(totalReq-totalErr) / float64(totalReq) * 100
	}
	return HealthMatrixData{
		OverallRate: overall,
		Days:        days,
		WindowMins:  30,
		Rows:        rows,
	}
}

func buildModelRankings(recs []RequestRecord, limit int) []ModelRankRow {
	rows := buildBreakdown(recs, "model")
	if len(rows) > limit && limit > 0 {
		rows = rows[:limit]
	}
	out := make([]ModelRankRow, 0, len(rows))
	for _, b := range rows {
		out = append(out, ModelRankRow{
			Model:    b.Key,
			Provider: b.Sublabel,
			Requests: b.Requests,
			Tokens:   b.Tokens,
			SharePct: b.SharePct,
			CachePct: b.CachePct,
			SpeedTPS: b.SpeedTPS,
			CostUSD:  b.CostUSD,
			P50MS:    b.P50MS,
			Errors:   b.Errors,
		})
	}
	return out
}

func buildProviderShare(recs []RequestRecord, targets []TargetSummary) []ProviderShareRow {
	type pAcc struct {
		kind    string
		reqs    int64
		errs    int64
		status  string
		detail  string
		targets int
		attn    int
	}
	m := map[string]*pAcc{}
	get := func(name string) *pAcc {
		if a, ok := m[name]; ok {
			return a
		}
		a := &pAcc{status: "idle"}
		m[name] = a
		return a
	}
	for _, t := range targets {
		a := get(t.Provider)
		if t.ProviderKind != "" {
			a.kind = t.ProviderKind
		}
		a.targets++
		if t.Status == "auth_required" || t.Status == "unavailable" || t.Status == "warning" {
			a.attn++
			a.status = t.Status
			a.detail = t.StatusDetail
		} else if a.status == "idle" && t.Status != "" {
			a.status = t.Status
			a.detail = t.StatusDetail
		}
	}
	for _, r := range recs {
		if r.Provider == "" {
			continue
		}
		a := get(r.Provider)
		if a.kind == "" {
			a.kind = r.ProviderKind
		}
		a.reqs++
		if r.Status >= 400 {
			a.errs++
		}
		if a.status == "idle" {
			a.status = "healthy"
		}
	}
	out := make([]ProviderShareRow, 0, len(m))
	for name, a := range m {
		sr := 100.0
		if a.reqs > 0 {
			sr = float64(a.reqs-a.errs) / float64(a.reqs) * 100
		}
		detail := a.detail
		if detail == "" {
			if a.attn > 0 {
				detail = fmt.Sprintf("%d OF %d NEED ATTENTION", a.attn, maxInt(a.targets, 1))
			} else if a.reqs == 0 {
				detail = fmt.Sprintf("IDLE · %d", maxInt(a.targets, 1))
			} else {
				detail = fmt.Sprintf("HEALTHY · %d", maxInt(a.targets, 1))
			}
		}
		out = append(out, ProviderShareRow{
			Provider:       name,
			ProviderKind:   a.kind,
			Requests:       a.reqs,
			SuccessRate:    sr,
			Status:         a.status,
			StatusDetail:   detail,
			TargetCount:    maxInt(a.targets, 1),
			AttentionCount: a.attn,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Requests != out[j].Requests {
			return out[i].Requests > out[j].Requests
		}
		return out[i].Provider < out[j].Provider
	})
	return out
}

func buildBreakdown(recs []RequestRecord, groupBy string) []BreakdownRow {
	type acc struct {
		sublabel string
		tokens   int64
		input    int64
		cache    int64
		reqs     int64
		errs     int64
		cost     float64
		durs     []int64
		tps      []float64
	}
	groups := map[string]*acc{}
	var totalTokens int64
	for _, r := range recs {
		var key, sub string
		switch groupBy {
		case "provider":
			if r.Provider == "" {
				continue
			}
			key = r.Provider
			sub = strings.ToUpper(r.ProviderKind)
		case "account":
			key = r.AccountID
			if key == "" {
				key = r.Provider
			}
			if key == "" {
				continue
			}
			sub = strings.ToUpper(r.Provider)
		case "api_key":
			key = r.APIKeyLabel
			if key == "" {
				key = r.APIKeyID
			}
			if key == "" {
				key = "anonymous"
			}
			sub = r.APIKeyID
		default:
			if r.Model == "" {
				continue
			}
			key = r.Model
			sub = strings.ToUpper(r.Provider)
		}
		g, ok := groups[key]
		if !ok {
			g = &acc{sublabel: sub}
			groups[key] = g
		}
		tok := r.TotalTokens()
		totalTokens += tok
		g.tokens += tok
		if p := r.PromptTokens(); p > 0 {
			g.input += p
			g.cache += r.CacheReadTokens
		}
		g.reqs++
		if r.Status >= 400 {
			g.errs++
		}
		g.cost += r.CostUSD
		if r.DurationMS > 0 {
			g.durs = append(g.durs, r.DurationMS)
		}
		if tps := r.OutputTPS(); tps > 0 {
			g.tps = append(g.tps, tps)
		}
	}
	out := make([]BreakdownRow, 0, len(groups))
	for k, g := range groups {
		var share, cachePct float64
		if totalTokens > 0 {
			share = float64(g.tokens) / float64(totalTokens) * 100
		}
		if g.input > 0 {
			cachePct = float64(g.cache) / float64(g.input) * 100
		}
		out = append(out, BreakdownRow{
			Key:      k,
			Sublabel: g.sublabel,
			Tokens:   g.tokens,
			SharePct: share,
			Requests: g.reqs,
			CostUSD:  g.cost,
			CachePct: cachePct,
			P50MS:    percentileInt64(g.durs, 0.50),
			P95MS:    percentileInt64(g.durs, 0.95),
			SpeedTPS: percentileFloat64(g.tps, 0.50),
			Errors:   g.errs,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Tokens != out[j].Tokens {
			return out[i].Tokens > out[j].Tokens
		}
		if out[i].Requests != out[j].Requests {
			return out[i].Requests > out[j].Requests
		}
		return out[i].Key < out[j].Key
	})
	return out
}

func buildScatter(recs []RequestRecord) ScatterData {
	var durs, ttfts []int64
	var valid []RequestRecord
	modelCounts := map[string]int{}
	for _, r := range recs {
		if r.Status >= 400 || r.DurationMS <= 0 {
			continue
		}
		durs = append(durs, r.DurationMS)
		if r.TTFTMS > 0 {
			ttfts = append(ttfts, r.TTFTMS)
			valid = append(valid, r)
			modelCounts[r.Model]++
		}
	}
	models := make([]string, 0, len(modelCounts))
	for m := range modelCounts {
		models = append(models, m)
	}
	sort.Slice(models, func(i, j int) bool { return modelCounts[models[i]] > modelCounts[models[j]] })
	if len(models) > 5 {
		models = models[:5]
	}

	const maxPoints = 180
	points := make([]ScatterPoint, 0, minInt(len(valid), maxPoints))
	if len(valid) > 0 {
		step := float64(len(valid)) / float64(maxPoints)
		if step < 1 {
			step = 1
		}
		for f := 0.0; int(f) < len(valid) && len(points) < maxPoints; f += step {
			r := valid[int(f)]
			points = append(points, ScatterPoint{
				Model:      r.Model,
				TTFTMS:     r.TTFTMS,
				DurationMS: r.DurationMS,
			})
		}
	}
	return ScatterData{
		P95TTFTMS:     percentileInt64(ttfts, 0.95),
		P95DurationMS: percentileInt64(durs, 0.95),
		Models:        models,
		Points:        points,
	}
}

func buildSpeedByModel(curRecs, prevRecs []RequestRecord) []ModelSpeedRow {
	collect := func(recs []RequestRecord) map[string][]float64 {
		m := map[string][]float64{}
		for _, r := range recs {
			if r.Status >= 400 {
				continue
			}
			if tps := r.OutputTPS(); tps > 0 {
				m[r.Model] = append(m[r.Model], tps)
			}
		}
		return m
	}
	cur := collect(curRecs)
	prev := collect(prevRecs)
	out := make([]ModelSpeedRow, 0, len(cur))
	for model, vals := range cur {
		med := percentileFloat64(vals, 0.50)
		pmed := percentileFloat64(prev[model], 0.50)
		delta := 0.0
		if pmed > 0 {
			delta = med - pmed
		}
		out = append(out, ModelSpeedRow{
			Model:         model,
			MedianTPS:     med,
			PrevMedianTPS: pmed,
			DeltaTPS:      delta,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].MedianTPS > out[j].MedianTPS })
	if len(out) > 8 {
		out = out[:8]
	}
	return out
}

func buildCacheSeries(recs []RequestRecord, startMS, endMS int64, days int) CacheSeriesData {
	bucketHrs := 6
	if days == 1 {
		bucketHrs = 1
	} else if days >= 30 {
		bucketHrs = 24
	}
	bucketMS := int64(bucketHrs) * int64(time.Hour/time.Millisecond)
	n := int((endMS - startMS) / bucketMS)
	if n < 1 {
		n = 1
	}
	inArr := make([]int64, n)
	cacheArr := make([]int64, n)
	reqArr := make([]int64, n)
	var totIn, totCache int64
	for _, r := range recs {
		idx := int((r.TS - startMS) / bucketMS)
		if idx < 0 {
			idx = 0
		}
		if idx >= n {
			idx = n - 1
		}
		if p := r.PromptTokens(); p > 0 {
			inArr[idx] += p
			cacheArr[idx] += r.CacheReadTokens
			totIn += p
			totCache += r.CacheReadTokens
		}
		reqArr[idx]++
	}
	points := make([]CachePoint, n)
	var lowPct float64 = 101
	var lowTS int64
	for i := 0; i < n; i++ {
		ts := startMS + int64(i)*bucketMS
		pct := 0.0
		if inArr[i] > 0 {
			pct = float64(cacheArr[i]) / float64(inArr[i]) * 100
			if pct < lowPct {
				lowPct = pct
				lowTS = ts
			}
		}
		points[i] = CachePoint{TS: ts, CachePct: pct, Requests: reqArr[i]}
	}
	if lowPct > 100 {
		lowPct = 0
	}
	avgPct := 0.0
	if totIn > 0 {
		avgPct = float64(totCache) / float64(totIn) * 100
	}
	return CacheSeriesData{
		AvgPct:    avgPct,
		LowTS:     lowTS,
		LowPct:    lowPct,
		BucketHrs: bucketHrs,
		Points:    points,
	}
}

func buildTrafficHeatmap(recs []RequestRecord) TrafficHeatmapData {
	days := []string{"Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat"}
	grid := make([][]int64, 7)
	for i := range grid {
		grid[i] = make([]int64, 24)
	}
	var maxVal int64
	peakDay, peakHr := 0, 0
	for _, r := range recs {
		t := time.UnixMilli(r.TS).UTC()
		d := int(t.Weekday())
		h := t.Hour()
		grid[d][h]++
		if grid[d][h] > maxVal {
			maxVal = grid[d][h]
			peakDay, peakHr = d, h
		}
	}
	peakLabel := "No traffic yet"
	if maxVal > 0 {
		peakLabel = fmt.Sprintf("%s %02d:00 peak", days[peakDay], peakHr)
	}
	return TrafficHeatmapData{
		PeakLabel: peakLabel,
		MaxCount:  maxVal,
		Days:      days,
		Grid:      grid,
	}
}

func buildErrorsByCause(recs []RequestRecord) []ErrorCauseRow {
	type key struct {
		status int
		class  string
	}
	type acc struct {
		detail   string
		count    int64
		contexts map[string]int64
	}
	m := map[key]*acc{}
	var totalErrs int64
	for _, r := range recs {
		if r.Status < 400 {
			continue
		}
		totalErrs++
		cls := r.ErrorClass
		detail := r.ErrorDetail
		if cls == "" {
			cls, detail = ClassifyError(r.Status, false)
		}
		k := key{status: r.Status, class: cls}
		a, ok := m[k]
		if !ok {
			a = &acc{detail: detail, contexts: map[string]int64{}}
			m[k] = a
		}
		a.count++
		ctxLabel := r.Provider
		if r.Model != "" {
			if ctxLabel != "" {
				ctxLabel += " · " + r.Model
			} else {
				ctxLabel = r.Model
			}
		}
		if ctxLabel == "" {
			if r.RequestedModel != "" {
				ctxLabel = "router · " + r.RequestedModel
			} else if r.Ingress != "" {
				ctxLabel = "router · " + r.Ingress
			} else {
				ctxLabel = "router"
			}
		}
		a.contexts[ctxLabel]++
	}
	out := make([]ErrorCauseRow, 0, len(m))
	for k, a := range m {
		topCtx := ""
		var topN int64
		for c, n := range a.contexts {
			if n > topN {
				topN = n
				topCtx = c
			}
		}
		share := 0.0
		if totalErrs > 0 {
			share = float64(a.count) / float64(totalErrs) * 100
		}
		out = append(out, ErrorCauseRow{
			Status:     k.status,
			ErrorClass: k.class,
			Detail:     a.detail,
			TopContext: topCtx,
			Count:      a.count,
			SharePct:   share,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Status < out[j].Status
	})
	return out
}

func pctDelta(cur, prev float64) float64 {
	if prev == 0 {
		if cur == 0 {
			return 0
		}
		return 100
	}
	return (cur - prev) / prev * 100
}

func percentileInt64(vals []int64, p float64) int64 {
	if len(vals) == 0 {
		return 0
	}
	cp := append([]int64(nil), vals...)
	sort.Slice(cp, func(i, j int) bool { return cp[i] < cp[j] })
	idx := int(math.Ceil(float64(len(cp))*p)) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(cp) {
		idx = len(cp) - 1
	}
	return cp[idx]
}

func percentileFloat64(vals []float64, p float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	cp := append([]float64(nil), vals...)
	sort.Float64s(cp)
	idx := int(math.Ceil(float64(len(cp))*p)) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(cp) {
		idx = len(cp) - 1
	}
	return cp[idx]
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
