package telemetry

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/arhammahajan/router/internal/config"
)

// ProviderInfo describes one currently configured provider from the router snapshot.
type ProviderInfo struct {
	Name          string
	Kind          string
	Reachable     bool
	ReachKnown    bool
	EnabledRoutes int
	Dialects      []string
}

// QuotaAdapter is an optional provider-invariant extension point. Any current
// or future provider (e.g., CLIProxyAPI OAuth pool, Bifrost, llama.cpp slots,
// or an external quota API) can implement QuotaAdapter to emit normalized
// TargetSnapshot entries without changing any telemetry storage or UI code.
type QuotaAdapter interface {
	Name() string
	Collect(ctx context.Context, now time.Time) ([]TargetSnapshot, error)
}

// TargetSummary is the normalized card view for the Credentials / Targets grid.
type TargetSummary struct {
	TargetID         string   `json:"target_id"`
	Provider         string   `json:"provider"`
	ProviderKind     string   `json:"provider_kind"`
	Label            string   `json:"label"`
	Tier             string   `json:"tier"`
	Status           string   `json:"status"` // healthy | degraded | warning | auth_required | unavailable | disabled | idle
	StatusDetail     string   `json:"status_detail"`
	WindowKind       string   `json:"window_kind"` // 5h | daily | weekly | monthly | budget | rpm | slots | ""
	RemainingPct     *float64 `json:"remaining_pct,omitempty"`
	SecondaryKind    string   `json:"secondary_kind,omitempty"`
	SecondaryPct     *float64 `json:"secondary_pct,omitempty"`
	ResetAt          *int64   `json:"reset_at,omitempty"`
	SecondaryResetAt *int64   `json:"secondary_reset_at,omitempty"`
	Priority         int      `json:"priority"`
	Disabled         bool     `json:"disabled"`
	AlertBelowPct    float64  `json:"alert_below_pct"`
	BudgetWindow     string   `json:"budget_window,omitempty"`
	BudgetLimitUSD   float64  `json:"budget_limit_usd,omitempty"`
	CycleRequests    int64    `json:"cycle_requests"`
	AllTimeRequests  int64    `json:"all_time_requests"`
	CycleTokens      int64    `json:"cycle_tokens"`
	CycleValueUSD    float64  `json:"cycle_value_usd"`
	CycleSuccessRate float64  `json:"cycle_success_rate"`
	CycleFailed      int64    `json:"cycle_failed"`
	EnabledRoutes    int      `json:"enabled_routes"`
	BurnPctPerHour   float64  `json:"burn_pct_per_hour,omitempty"`
	ETAHours         *float64 `json:"eta_hours,omitempty"`
	LastActiveTS     int64    `json:"last_active_ts,omitempty"`
}

// TargetDetailResponse drives the Credential / Target detail screen.
type TargetDetailResponse struct {
	Target         TargetSummary     `json:"target"`
	Burndown       []BurndownPoint   `json:"burndown"`
	SubWindows     []SubWindowBar    `json:"sub_windows"`
	CurrentWindow  CycleWindowStats  `json:"current_window"`
	PreviousWindow CycleWindowStats  `json:"previous_window"`
	Forecast       CycleForecast     `json:"forecast"`
	PerPercent     []PercentSlice    `json:"per_percent"`
	MedianPerPct   float64           `json:"median_value_per_pct"`
	Cycles         []CycleHistoryRow `json:"cycles"`
	RecentRequests []RequestItemView `json:"recent_requests"`
	RecentErrors   []FailureRow      `json:"recent_errors"`
}

type BurndownPoint struct {
	TS           int64   `json:"ts"`
	RemainingPct float64 `json:"remaining_pct"`
	Projected    bool    `json:"projected"`
}

type SubWindowBar struct {
	Label   string  `json:"label"`
	UsedPct float64 `json:"used_pct"`
	HitCap  bool    `json:"hit_cap"`
}

type CycleWindowStats struct {
	StartTS     int64   `json:"start_ts"`
	EndTS       int64   `json:"end_ts"`
	Requests    int64   `json:"requests"`
	Tokens      int64   `json:"tokens"`
	ValueUSD    float64 `json:"value_usd"`
	UsedPct     float64 `json:"used_pct"`
	UnusedPct   float64 `json:"unused_pct"`
	UnusedValue float64 `json:"unused_value_usd"`
}

type CycleForecast struct {
	Requests     int64    `json:"requests"`
	Tokens       int64    `json:"tokens"`
	ValueUSD     float64  `json:"value_usd"`
	RunsOutEarly bool     `json:"runs_out_early"`
	EarlyHours   *float64 `json:"early_hours,omitempty"`
}

type PercentSlice struct {
	PctPoint int     `json:"pct_point"` // 100 down to 1
	ValueUSD float64 `json:"value_usd"`
	Tokens   int64   `json:"tokens"`
	Requests int64   `json:"requests"`
}

type CycleHistoryRow struct {
	StartTS     int64   `json:"start_ts"`
	EndTS       int64   `json:"end_ts"`
	Status      string  `json:"status"` // IN PROGRESS | ENDED
	ValuePerPct float64 `json:"value_per_pct"`
	UsedUSD     float64 `json:"used_usd"`
	UsedTokens  int64   `json:"used_tokens"`
	FullEstUSD  float64 `json:"full_est_usd"`
	UnusedPct   float64 `json:"unused_pct"`
	UnusedUSD   float64 `json:"unused_usd"`
}

// TargetManager synthesizes provider-invariant target cards, burn-downs, and
// periodic snapshots across every configured router provider and optional
// QuotaAdapter.
type TargetManager struct {
	store    *Store
	recorder *Recorder
	cfg      *config.TelemetryConfig
	lister   func() []ProviderInfo

	mu              sync.RWMutex
	adapters        []QuotaAdapter
	latestByAdapter map[string][]TargetSnapshot // adapter name -> latest snapshots
	latest          map[string]TargetSnapshot   // flattened target_id -> latest snapshot
	cachedSnapshots []TargetSnapshot            // last synthesized TargetSnapshots for lock-free quota routing

	stopCh chan struct{}
	once   sync.Once
}

var _ QuotaSnapshotSource = (*TargetManager)(nil)

// QuotaSnapshots returns already-collected, in-memory TargetSnapshots (with
// any in-memory post-snapshot budget deltas applied) without making any
// upstream network calls or SQLite queries. Safe for concurrent use.
func (tm *TargetManager) QuotaSnapshots() []TargetSnapshot {
	if tm == nil {
		return nil
	}
	tm.mu.RLock()
	var base []TargetSnapshot
	if len(tm.cachedSnapshots) > 0 {
		base = make([]TargetSnapshot, len(tm.cachedSnapshots))
		copy(base, tm.cachedSnapshots)
	} else if len(tm.latest) > 0 {
		base = make([]TargetSnapshot, 0, len(tm.latest))
		for _, s := range tm.latest {
			base = append(base, s)
		}
	}
	tm.mu.RUnlock()

	if tm.recorder == nil {
		return base
	}
	deltas := tm.recorder.BudgetDeltas()
	if len(deltas) == 0 {
		return base
	}
	seenProv := make(map[string]bool, len(base))
	for i := range base {
		if base[i].TargetID != "" && base[i].TargetID != base[i].Provider {
			continue
		}
		d, ok := deltas[base[i].Provider]
		if !ok {
			continue
		}
		seenProv[base[i].Provider] = true
		var meta snapMeta
		if base[i].MetaJSON != "" {
			_ = json.Unmarshal([]byte(base[i].MetaJSON), &meta)
		}
		meta.CycleRequests += d.Requests
		meta.CycleTokens += d.Tokens
		meta.CycleValue += d.CostUSD
		base[i].UsedValue += d.CostUSD
		if base[i].LimitValue > 0 && base[i].RemainingPct != nil {
			rem := (1.0 - base[i].UsedValue/base[i].LimitValue) * 100.0
			if rem < 0 {
				rem = 0
			}
			base[i].RemainingPct = &rem
		}
		if b, err := json.Marshal(meta); err == nil {
			base[i].MetaJSON = string(b)
		}
	}
	// Synthesize in-memory budget snapshots for configured budget providers
	// that accumulated live deltas before the first SnapshotOnce completed.
	if tm.cfg != nil {
		now := time.Now().UTC()
		for prov, d := range deltas {
			if seenProv[prov] {
				continue
			}
			cb, ok := tm.cfg.Budgets[prov]
			if !ok {
				continue
			}
			_, cycleEnd := currentCycleBounds(now, cb.Window)
			resetMS := cycleEnd.UnixMilli()
			meta, _ := json.Marshal(snapMeta{
				CycleRequests: d.Requests,
				CycleTokens:   d.Tokens,
				CycleValue:    d.CostUSD,
			})
			snap := TargetSnapshot{
				TS:         now.UnixMilli(),
				TargetID:   prov,
				Provider:   prov,
				Status:     "healthy",
				WindowKind: cb.Window,
				ResetAt:    &resetMS,
				UsedValue:  d.CostUSD,
				LimitValue: cb.LimitUSD,
				MetaJSON:   string(meta),
			}
			base = append(base, snap)
		}
	}
	return base
}

// NewTargetManager constructs a TargetManager. lister supplies current router
// providers from the active snapshot; it may be nil in isolated unit tests.
func NewTargetManager(store *Store, rec *Recorder, cfg *config.TelemetryConfig, lister func() []ProviderInfo) *TargetManager {
	return &TargetManager{
		store:           store,
		recorder:        rec,
		cfg:             cfg,
		lister:          lister,
		latestByAdapter: map[string][]TargetSnapshot{},
		latest:          map[string]TargetSnapshot{},
		stopCh:          make(chan struct{}),
	}
}

// RegisterAdapter adds an optional provider-specific QuotaAdapter.
func (tm *TargetManager) RegisterAdapter(a QuotaAdapter) {
	if tm == nil || a == nil {
		return
	}
	tm.mu.Lock()
	tm.adapters = append(tm.adapters, a)
	tm.mu.Unlock()
}

// Start runs the periodic snapshot & retention worker in the background.
func (tm *TargetManager) Start(ctx context.Context) {
	if tm == nil || tm.cfg == nil {
		return
	}
	interval := time.Duration(tm.cfg.SnapshotIntervalSeconds) * time.Second
	if interval <= 0 {
		return
	}
	go func() {
		// Take one initial snapshot shortly after startup.
		_ = tm.SnapshotOnce(ctx, time.Now().UTC())
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		pruneTicker := time.NewTicker(6 * time.Hour)
		defer pruneTicker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tm.stopCh:
				return
			case now := <-ticker.C:
				_ = tm.SnapshotOnce(ctx, now.UTC())
			case now := <-pruneTicker.C:
				if tm.cfg.RetentionDays > 0 && tm.store != nil {
					cutoff := now.UTC().AddDate(0, 0, -tm.cfg.RetentionDays).UnixMilli()
					_, _ = tm.store.PruneOlderThan(ctx, cutoff)
				}
			}
		}
	}()
}

// Stop halts the background snapshotter.
func (tm *TargetManager) Stop() {
	if tm == nil {
		return
	}
	tm.once.Do(func() { close(tm.stopCh) })
}

// SnapshotOnce collects current adapter + universal target snapshots and persists them to SQLite.
func (tm *TargetManager) SnapshotOnce(ctx context.Context, now time.Time) error {
	if tm == nil || tm.store == nil {
		return nil
	}
	tm.mu.RLock()
	adapters := append([]QuotaAdapter(nil), tm.adapters...)
	tm.mu.RUnlock()

	for _, a := range adapters {
		snaps, err := a.Collect(ctx, now)
		if err != nil {
			continue
		}
		adapterKey := a.Name()
		if adapterKey == "" {
			adapterKey = fmt.Sprintf("%T", a)
		}
		normalized := make([]TargetSnapshot, 0, len(snaps))
		for _, s := range snaps {
			if s.TargetID == "" {
				continue
			}
			if s.TS == 0 {
				s.TS = now.UnixMilli()
			}
			normalized = append(normalized, s)
		}
		tm.mu.Lock()
		tm.latestByAdapter[adapterKey] = normalized
		rebuilt := make(map[string]TargetSnapshot)
		for _, list := range tm.latestByAdapter {
			for _, s := range list {
				rebuilt[s.TargetID] = s
			}
		}
		tm.latest = rebuilt
		tm.mu.Unlock()
	}

	if tm.recorder != nil {
		_ = tm.recorder.Flush(ctx)
		tm.recorder.ResetBudgetDeltas()
	}

	targets, err := tm.ListTargets(ctx, now)
	if err != nil {
		return err
	}
	snaps := make([]TargetSnapshot, 0, len(targets))
	for _, t := range targets {
		meta, _ := json.Marshal(map[string]any{
			"enabled_routes": t.EnabledRoutes,
			"priority":       t.Priority,
			"cycle_requests": t.CycleRequests,
			"cycle_tokens":   t.CycleTokens,
			"cycle_value":    t.CycleValueUSD,
		})
		snaps = append(snaps, TargetSnapshot{
			TS:               now.UnixMilli(),
			TargetID:         t.TargetID,
			Provider:         t.Provider,
			ProviderKind:     t.ProviderKind,
			Label:            t.Label,
			Tier:             t.Tier,
			Status:           t.Status,
			StatusDetail:     t.StatusDetail,
			WindowKind:       t.WindowKind,
			RemainingPct:     t.RemainingPct,
			SecondaryKind:    t.SecondaryKind,
			SecondaryPct:     t.SecondaryPct,
			ResetAt:          t.ResetAt,
			SecondaryResetAt: t.SecondaryResetAt,
			UsedValue:        t.CycleValueUSD,
			LimitValue:       t.BudgetLimitUSD,
			MetaJSON:         string(meta),
		})
	}
	tm.mu.Lock()
	tm.cachedSnapshots = append([]TargetSnapshot(nil), snaps...)
	tm.mu.Unlock()
	return tm.store.InsertTargetSnapshots(ctx, snaps)
}

// ListTargets returns normalized cards for EVERY configured provider, any
// provider seen in recent telemetry, and any sub-target reported by adapters.
func (tm *TargetManager) ListTargets(ctx context.Context, now time.Time) ([]TargetSummary, error) {
	if tm == nil || tm.store == nil {
		return []TargetSummary{}, nil
	}
	settingsMap, _ := tm.store.ListTargetSettings(ctx)
	rateLimits := map[string]RateLimitObservation{}
	if tm.recorder != nil {
		rateLimits = tm.recorder.RateLimits()
	}

	// Build candidate map starting from live router providers.
	provInfo := map[string]ProviderInfo{}
	if tm.lister != nil {
		for _, p := range tm.lister() {
			provInfo[p.Name] = p
		}
	}

	// Also discover any providers present in SQLite history (so historical providers stay visible).
	opts, _ := tm.store.QueryFilterOptions(ctx)
	for _, p := range opts.Providers {
		if _, ok := provInfo[p]; !ok {
			provInfo[p] = ProviderInfo{Name: p, Kind: "generic"}
		}
	}

	// Merge adapter snapshots (keyed by target_id).
	// A snapshot with TargetID == Provider directly enriches that provider's card
	// (e.g. a local llama_cpp server). Sub-targets with TargetID != Provider
	// (e.g. individual CLIProxyAPI OAuth accounts or Bifrost upstream pools)
	// appear alongside the parent provider card so aggregate traffic and
	// provider-level budgets remain visible.
	tm.mu.RLock()
	adapterSnaps := make(map[string]TargetSnapshot, len(tm.latest))
	directAdapterTargets := map[string]bool{}
	for k, v := range tm.latest {
		adapterSnaps[k] = v
		if v.TargetID == v.Provider {
			directAdapterTargets[v.Provider] = true
		}
	}
	tm.mu.RUnlock()

	// Collect all target IDs: adapter targets + one universal target per provider
	// not directly replaced by an adapter snapshot.
	type seed struct {
		targetID string
		prov     ProviderInfo
		adapter  *TargetSnapshot
	}
	var seeds []seed
	for _, snap := range adapterSnaps {
		s := snap
		pi := provInfo[s.Provider]
		if pi.Name == "" {
			pi = ProviderInfo{Name: s.Provider, Kind: s.ProviderKind}
		}
		seeds = append(seeds, seed{targetID: s.TargetID, prov: pi, adapter: &s})
	}
	for name, pi := range provInfo {
		if directAdapterTargets[name] {
			continue
		}
		seeds = append(seeds, seed{targetID: name, prov: pi})
	}

	// Preload last 30d + all-time counts by provider/account in one pass.
	allTimeByTarget := tm.queryAllTimeCounts(ctx)
	recentAuthErrs := tm.queryRecentAuthErrors(ctx, now.Add(-1*time.Hour).UnixMilli())

	out := make([]TargetSummary, 0, len(seeds))
	for _, sd := range seeds {
		st := settingsMap[sd.targetID]
		if st.Priority <= 0 {
			st.Priority = 1
		}
		if st.AlertBelowPct <= 0 {
			st.AlertBelowPct = 20
		}

		// Determine budget config (UI settings override TOML config).
		budgetWin := st.BudgetWindow
		budgetLimit := st.BudgetLimitUSD
		if budgetLimit <= 0 && tm.cfg != nil {
			if cb, ok := tm.cfg.Budgets[sd.prov.Name]; ok {
				budgetWin = cb.Window
				budgetLimit = cb.LimitUSD
				if st.Priority == 1 && cb.Priority > 0 {
					st.Priority = cb.Priority
				}
			}
		}
		if budgetWin == "" {
			budgetWin = "weekly"
		}

		isSubAccount := sd.targetID != sd.prov.Name
		cycleStart, cycleEnd := currentCycleBounds(now, budgetWin)
		recs, _ := tm.loadTargetRecords(ctx, sd.targetID, sd.prov.Name, isSubAccount, cycleStart.UnixMilli(), cycleEnd.UnixMilli())
		agg := aggregateBasic(recs)
		var lastTS int64
		if len(recs) > 0 {
			lastTS = recs[0].TS
		}

		label := sd.prov.Name
		tier := strings.ToUpper(sd.prov.Kind)
		if tier == "" || tier == "GENERIC" {
			tier = "API"
		}
		if sd.adapter != nil && sd.adapter.Label != "" {
			label = sd.adapter.Label
		}
		if sd.adapter != nil && sd.adapter.Tier != "" {
			tier = sd.adapter.Tier
		}
		if st.CustomLabel != "" {
			label = st.CustomLabel
		}

		ts := TargetSummary{
			TargetID:         sd.targetID,
			Provider:         sd.prov.Name,
			ProviderKind:     sd.prov.Kind,
			Label:            label,
			Tier:             tier,
			Status:           "healthy",
			Priority:         st.Priority,
			Disabled:         st.Disabled,
			AlertBelowPct:    st.AlertBelowPct,
			BudgetWindow:     budgetWin,
			BudgetLimitUSD:   budgetLimit,
			CycleRequests:    agg.requests,
			AllTimeRequests:  allTimeByTarget[sd.targetID],
			CycleTokens:      agg.totalTokens,
			CycleValueUSD:    agg.costUSD,
			CycleSuccessRate: agg.successRate(),
			CycleFailed:      agg.failed,
			EnabledRoutes:    sd.prov.EnabledRoutes,
			LastActiveTS:     lastTS,
		}
		if ts.AllTimeRequests < ts.CycleRequests {
			ts.AllTimeRequests = ts.CycleRequests
		}

		// Populate quota/capacity window: Adapter > Budget > Passive Rate-Limit Headers > Unmetered
		if sd.adapter != nil {
			ts.WindowKind = sd.adapter.WindowKind
			ts.RemainingPct = sd.adapter.RemainingPct
			ts.SecondaryKind = sd.adapter.SecondaryKind
			ts.SecondaryPct = sd.adapter.SecondaryPct
			ts.ResetAt = sd.adapter.ResetAt
			ts.SecondaryResetAt = sd.adapter.SecondaryResetAt
			ts.Status = sd.adapter.Status
			ts.StatusDetail = sd.adapter.StatusDetail
		} else if budgetLimit > 0 {
			rem := (1.0 - agg.costUSD/budgetLimit) * 100.0
			if rem < 0 {
				rem = 0
			}
			ts.WindowKind = budgetWin
			ts.RemainingPct = &rem
			resetMS := cycleEnd.UnixMilli()
			ts.ResetAt = &resetMS
			elapsedHrs := now.Sub(cycleStart).Hours()
			if elapsedHrs > 0.25 && agg.costUSD > 0 {
				usedPct := 100.0 - rem
				ts.BurnPctPerHour = usedPct / elapsedHrs
				if ts.BurnPctPerHour > 0 && rem > 0 {
					eta := rem / ts.BurnPctPerHour
					ts.ETAHours = &eta
				}
			}
		} else if rl, ok := rateLimits[sd.prov.Name]; ok && now.Sub(rl.ObservedAt) < 15*time.Minute {
			if rl.LimitRequests > 0 {
				rem := float64(rl.RemainingRequests) / float64(rl.LimitRequests) * 100.0
				ts.WindowKind = "rpm"
				ts.RemainingPct = &rem
				if !rl.ResetRequestsAt.IsZero() {
					ms := rl.ResetRequestsAt.UnixMilli()
					ts.ResetAt = &ms
				}
			}
			if rl.LimitTokens > 0 {
				remT := float64(rl.RemainingTokens) / float64(rl.LimitTokens) * 100.0
				if ts.RemainingPct == nil {
					ts.WindowKind = "tpm"
					ts.RemainingPct = &remT
					if !rl.ResetTokensAt.IsZero() {
						ms := rl.ResetTokensAt.UnixMilli()
						ts.ResetAt = &ms
					}
				} else {
					ts.SecondaryKind = "tpm"
					ts.SecondaryPct = &remT
				}
			}
		}

		// Derive universal status while respecting explicit adapter health/quota states.
		adapterHasExplicitState := sd.adapter != nil && sd.adapter.Status != ""
		hasRecentAuthErr := recentAuthErrs[sd.targetID] > 0 || (!isSubAccount && recentAuthErrs[sd.prov.Name] > 0)
		if st.Disabled {
			ts.Status = "disabled"
			ts.StatusDetail = "Disabled in telemetry settings"
		} else if adapterHasExplicitState && (sd.adapter.Status == "disabled" || sd.adapter.Status == "auth_required" || sd.adapter.Status == "unavailable") {
			// Preserve explicit terminal/attention states reported by the adapter.
			ts.Status = sd.adapter.Status
			if ts.StatusDetail == "" {
				ts.StatusDetail = strings.ToUpper(sd.adapter.Status)
			}
		} else if hasRecentAuthErr {
			ts.Status = "auth_required"
			ts.StatusDetail = "Recent HTTP 401/403 authentication failure"
		} else if sd.prov.ReachKnown && !sd.prov.Reachable {
			ts.Status = "unavailable"
			ts.StatusDetail = "Upstream probe failed"
		} else if ts.RemainingPct != nil && *ts.RemainingPct <= ts.AlertBelowPct {
			ts.Status = "warning"
			if ts.StatusDetail == "" {
				if ts.ETAHours != nil {
					ts.StatusDetail = fmt.Sprintf("Burning ~%.1f%%/hr · runs out in ~%.0fh", ts.BurnPctPerHour, *ts.ETAHours)
				} else {
					ts.StatusDetail = fmt.Sprintf("%.0f%% remaining in %s window", *ts.RemainingPct, ts.WindowKind)
				}
			}
		} else if adapterHasExplicitState && (sd.adapter.Status == "warning" || sd.adapter.Status == "degraded") {
			ts.Status = sd.adapter.Status
		} else if adapterHasExplicitState && sd.adapter.Status == "healthy" {
			ts.Status = "healthy"
			if agg.requests > 0 && agg.successRate() < 95.0 {
				ts.Status = "degraded"
				ts.StatusDetail = fmt.Sprintf("%.1f%% success (%d failed)", agg.successRate(), agg.failed)
			} else if ts.StatusDetail == "" {
				if sd.prov.EnabledRoutes > 0 {
					ts.StatusDetail = fmt.Sprintf("HEALTHY · %d routes", sd.prov.EnabledRoutes)
				} else {
					ts.StatusDetail = "HEALTHY"
				}
			}
		} else if agg.requests == 0 {
			ts.Status = "idle"
			if sd.prov.EnabledRoutes > 0 {
				ts.StatusDetail = fmt.Sprintf("IDLE · %d routes ready", sd.prov.EnabledRoutes)
			} else {
				ts.StatusDetail = "IDLE"
			}
		} else if agg.successRate() < 95.0 {
			ts.Status = "degraded"
			ts.StatusDetail = fmt.Sprintf("%.1f%% success (%d failed)", agg.successRate(), agg.failed)
		} else if ts.StatusDetail == "" {
			if sd.prov.EnabledRoutes > 0 {
				ts.StatusDetail = fmt.Sprintf("HEALTHY · %d routes", sd.prov.EnabledRoutes)
			} else {
				ts.StatusDetail = "HEALTHY"
			}
		}

		out = append(out, ts)
	}

	sort.Slice(out, func(i, j int) bool {
		// Sort attention-needing targets first, then by traffic, then by name.
		si, sj := statusRank(out[i].Status), statusRank(out[j].Status)
		if si != sj {
			return si < sj
		}
		if out[i].CycleRequests != out[j].CycleRequests {
			return out[i].CycleRequests > out[j].CycleRequests
		}
		return out[i].TargetID < out[j].TargetID
	})
	return out, nil
}

// TargetDetail builds the full Credential / Target detail screen payload.
func (tm *TargetManager) TargetDetail(ctx context.Context, targetID string, now time.Time) (TargetDetailResponse, bool, error) {
	targets, err := tm.ListTargets(ctx, now)
	if err != nil {
		return TargetDetailResponse{}, false, err
	}
	var target *TargetSummary
	for i := range targets {
		if targets[i].TargetID == targetID {
			t := targets[i]
			target = &t
			break
		}
	}
	if target == nil {
		return TargetDetailResponse{}, false, nil
	}

	windowKind := target.BudgetWindow
	switch strings.ToLower(target.WindowKind) {
	case "5h", "daily", "weekly", "monthly":
		windowKind = strings.ToLower(target.WindowKind)
	}
	if windowKind == "" {
		windowKind = "weekly"
	}
	curStart, curEnd := currentCycleBoundsWithReset(now, windowKind, target.ResetAt)
	cycleDur := curEnd.Sub(curStart)
	prevStart := curStart.Add(-cycleDur)
	prevEnd := curStart

	isSubAccount := target.TargetID != target.Provider
	curRecs, _ := tm.loadTargetRecords(ctx, target.TargetID, target.Provider, isSubAccount, curStart.UnixMilli(), curEnd.UnixMilli())
	prevRecs, _ := tm.loadTargetRecords(ctx, target.TargetID, target.Provider, isSubAccount, prevStart.UnixMilli(), prevEnd.UnixMilli())

	curAgg := aggregateBasic(curRecs)
	prevAgg := aggregateBasic(prevRecs)

	usedPct := 0.0
	if target.RemainingPct != nil {
		usedPct = math.Max(0, 100.0-*target.RemainingPct)
	}
	prevUsedPct := 0.0
	if target.BudgetLimitUSD > 0 {
		prevUsedPct = math.Min(100.0, prevAgg.costUSD/target.BudgetLimitUSD*100.0)
	}

	curWin := CycleWindowStats{
		StartTS:     curStart.UnixMilli(),
		EndTS:       curEnd.UnixMilli(),
		Requests:    curAgg.requests,
		Tokens:      curAgg.totalTokens,
		ValueUSD:    curAgg.costUSD,
		UsedPct:     usedPct,
		UnusedPct:   math.Max(0, 100-usedPct),
		UnusedValue: math.Max(0, target.BudgetLimitUSD-curAgg.costUSD),
	}
	prevWin := CycleWindowStats{
		StartTS:     prevStart.UnixMilli(),
		EndTS:       prevEnd.UnixMilli(),
		Requests:    prevAgg.requests,
		Tokens:      prevAgg.totalTokens,
		ValueUSD:    prevAgg.costUSD,
		UsedPct:     prevUsedPct,
		UnusedPct:   math.Max(0, 100-prevUsedPct),
		UnusedValue: math.Max(0, target.BudgetLimitUSD-prevAgg.costUSD),
	}

	// Forecast to reset
	elapsedFrac := now.Sub(curStart).Seconds() / cycleDur.Seconds()
	if elapsedFrac < 0.01 {
		elapsedFrac = 0.01
	}
	var forecast CycleForecast
	forecast.Requests = int64(float64(curAgg.requests) / elapsedFrac)
	forecast.Tokens = int64(float64(curAgg.totalTokens) / elapsedFrac)
	forecast.ValueUSD = curAgg.costUSD / elapsedFrac
	if target.ETAHours != nil {
		remHrs := curEnd.Sub(now).Hours()
		if *target.ETAHours < remHrs {
			early := remHrs - *target.ETAHours
			forecast.RunsOutEarly = true
			forecast.EarlyHours = &early
		}
	}

	// Burn-down curve: prefer recorded snapshots, synthesize from request spend if budget-based
	burndown := tm.buildBurndown(ctx, target, curRecs, curStart, curEnd, now)
	// Sub-windows (last 6 5-hour or 4-hour blocks of activity)
	subWins := buildSubWindows(curRecs, now, target.BudgetLimitUSD)
	// What each 1% bought (value/tokens/requests per percentage step)
	perPct, medianPerPct := buildPerPercent(curRecs, target.BudgetLimitUSD)
	// Past 4 cycles history
	cycles := tm.buildCycleHistory(ctx, target, isSubAccount, curStart, cycleDur, curWin)

	// Recent requests & errors for tabs
	recentReqs := make([]RequestItemView, 0, minInt(len(curRecs), 50))
	recentErrs := make([]FailureRow, 0, 25)
	for _, r := range curRecs {
		if len(recentReqs) < 50 {
			recentReqs = append(recentReqs, toRequestItemView(r))
		}
		if r.Status >= 400 && len(recentErrs) < 25 {
			recentErrs = append(recentErrs, FailureRow{
				ID:          r.ID,
				TS:          r.TS,
				Status:      r.Status,
				Model:       r.Model,
				Provider:    r.Provider,
				AccountID:   r.AccountID,
				ErrorClass:  r.ErrorClass,
				ErrorDetail: r.ErrorDetail,
				DurationMS:  r.DurationMS,
			})
		}
	}

	return TargetDetailResponse{
		Target:         *target,
		Burndown:       burndown,
		SubWindows:     subWins,
		CurrentWindow:  curWin,
		PreviousWindow: prevWin,
		Forecast:       forecast,
		PerPercent:     perPct,
		MedianPerPct:   medianPerPct,
		Cycles:         cycles,
		RecentRequests: recentReqs,
		RecentErrors:   recentErrs,
	}, true, nil
}

func (tm *TargetManager) buildBurndown(ctx context.Context, target *TargetSummary, curRecs []RequestRecord, start, end, now time.Time) []BurndownPoint {
	// First check persisted target_snapshots in this cycle.
	tm.store.mu.RLock()
	rows, err := tm.store.db.QueryContext(ctx, `
		SELECT ts, remaining_pct FROM target_snapshots
		WHERE target_id = ? AND ts >= ? AND ts <= ? AND remaining_pct IS NOT NULL
		ORDER BY ts ASC`, target.TargetID, start.UnixMilli(), end.UnixMilli())
	var pts []BurndownPoint
	if err == nil {
		for rows.Next() {
			var ts int64
			var pct float64
			if rows.Scan(&ts, &pct) == nil {
				pts = append(pts, BurndownPoint{TS: ts, RemainingPct: pct})
			}
		}
		rows.Close()
	}
	tm.store.mu.RUnlock()

	// If few snapshots exist yet and a budget is configured, compute exact hourly burn-down from request costs.
	if len(pts) < 3 && target.BudgetLimitUSD > 0 {
		pts = pts[:0]
		const steps = 42
		stepDur := end.Sub(start) / steps
		// Sort records ascending for cumulative sum
		asc := append([]RequestRecord(nil), curRecs...)
		sort.Slice(asc, func(i, j int) bool { return asc[i].TS < asc[j].TS })
		var cumCost float64
		ri := 0
		for i := 0; i <= steps; i++ {
			t := start.Add(time.Duration(i) * stepDur)
			if t.After(now) {
				break
			}
			tMS := t.UnixMilli()
			for ri < len(asc) && asc[ri].TS <= tMS {
				cumCost += asc[ri].CostUSD
				ri++
			}
			rem := math.Max(0, (1.0-cumCost/target.BudgetLimitUSD)*100.0)
			pts = append(pts, BurndownPoint{TS: tMS, RemainingPct: rem})
		}
	}

	// Append projection tail to reset if burning.
	if len(pts) > 0 && target.BurnPctPerHour > 0 && now.Before(end) {
		last := pts[len(pts)-1]
		remDur := end.Sub(now)
		const projSteps = 6
		for i := 1; i <= projSteps; i++ {
			dt := remDur * time.Duration(i) / projSteps
			projPct := math.Max(0, last.RemainingPct-target.BurnPctPerHour*dt.Hours())
			pts = append(pts, BurndownPoint{
				TS:           now.Add(dt).UnixMilli(),
				RemainingPct: projPct,
				Projected:    true,
			})
		}
	}
	if pts == nil {
		pts = []BurndownPoint{}
	}
	return pts
}

func buildSubWindows(curRecs []RequestRecord, now time.Time, budgetLimit float64) []SubWindowBar {
	// Six recent 5-hour windows for short-term burst visibility.
	const winDur = 5 * time.Hour
	bars := make([]SubWindowBar, 6)
	var maxVal float64
	vals := make([]float64, 6)
	for i := 0; i < 6; i++ {
		wEnd := now.Add(-time.Duration(i) * winDur)
		wStart := wEnd.Add(-winDur)
		sMS, eMS := wStart.UnixMilli(), wEnd.UnixMilli()
		var cost float64
		var reqs int64
		for _, r := range curRecs {
			if r.TS >= sMS && r.TS < eMS {
				cost += r.CostUSD
				reqs++
			}
		}
		v := cost
		if v == 0 {
			v = float64(reqs)
		}
		vals[i] = v
		if v > maxVal {
			maxVal = v
		}
		bars[i].Label = wStart.UTC().Format("Jan 02")
	}
	capRef := maxVal
	if budgetLimit > 0 {
		capRef = budgetLimit / 6.0
	}
	if capRef <= 0 {
		capRef = 1
	}
	for i := range bars {
		pct := math.Min(100, vals[i]/capRef*100)
		bars[i].UsedPct = pct
		bars[i].HitCap = pct >= 99.5
	}
	return bars
}

func buildPerPercent(curRecs []RequestRecord, budgetLimit float64) ([]PercentSlice, float64) {
	if len(curRecs) == 0 {
		return []PercentSlice{}, 0
	}
	asc := append([]RequestRecord(nil), curRecs...)
	sort.Slice(asc, func(i, j int) bool { return asc[i].TS < asc[j].TS })

	totalCost := 0.0
	for _, r := range asc {
		totalCost += r.CostUSD
	}
	denom := budgetLimit
	if denom <= 0 {
		denom = totalCost
	}
	if denom <= 0 {
		// Fall back to request-count buckets if $0 (e.g. local llama.cpp)
		nBuckets := minInt(len(asc), 40)
		slices := make([]PercentSlice, nBuckets)
		perBucket := float64(len(asc)) / float64(nBuckets)
		for i := 0; i < nBuckets; i++ {
			lo := int(float64(i) * perBucket)
			hi := int(float64(i+1) * perBucket)
			if hi > len(asc) {
				hi = len(asc)
			}
			var tok, reqs int64
			for _, r := range asc[lo:hi] {
				tok += r.TotalTokens()
				reqs++
			}
			slices[i] = PercentSlice{PctPoint: 100 - i, Tokens: tok, Requests: reqs}
		}
		return slices, 0
	}

	stepUSD := denom / 100.0
	bySlice := map[int]*PercentSlice{}
	var cum float64
	for _, r := range asc {
		cum += r.CostUSD
		usedIdx := int(cum / stepUSD)
		if usedIdx > 99 {
			usedIdx = 99
		}
		pctPt := 100 - usedIdx
		sl, ok := bySlice[pctPt]
		if !ok {
			sl = &PercentSlice{PctPoint: pctPt}
			bySlice[pctPt] = sl
		}
		sl.ValueUSD += r.CostUSD
		sl.Tokens += r.TotalTokens()
		sl.Requests++
	}
	out := make([]PercentSlice, 0, len(bySlice))
	vals := make([]float64, 0, len(bySlice))
	for _, sl := range bySlice {
		out = append(out, *sl)
		vals = append(vals, sl.ValueUSD)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PctPoint > out[j].PctPoint })
	return out, percentileFloat64(vals, 0.50)
}

func (tm *TargetManager) buildCycleHistory(ctx context.Context, target *TargetSummary, isSubAccount bool, curStart time.Time, cycleDur time.Duration, curWin CycleWindowStats) []CycleHistoryRow {
	rows := make([]CycleHistoryRow, 0, 4)
	for i := 0; i < 4; i++ {
		s := curStart.Add(-time.Duration(i) * cycleDur)
		e := s.Add(cycleDur)
		var win CycleWindowStats
		status := "ENDED"
		if i == 0 {
			win = curWin
			status = "IN PROGRESS"
		} else {
			recs, _ := tm.loadTargetRecords(ctx, target.TargetID, target.Provider, isSubAccount, s.UnixMilli(), e.UnixMilli())
			agg := aggregateBasic(recs)
			usedPct := 0.0
			if target.BudgetLimitUSD > 0 {
				usedPct = math.Min(100, agg.costUSD/target.BudgetLimitUSD*100)
			}
			win = CycleWindowStats{
				StartTS:     s.UnixMilli(),
				EndTS:       e.UnixMilli(),
				Requests:    agg.requests,
				Tokens:      agg.totalTokens,
				ValueUSD:    agg.costUSD,
				UsedPct:     usedPct,
				UnusedPct:   math.Max(0, 100-usedPct),
				UnusedValue: math.Max(0, target.BudgetLimitUSD-agg.costUSD),
			}
		}
		valPerPct := 0.0
		if win.UsedPct > 0 {
			valPerPct = win.ValueUSD / win.UsedPct
		}
		fullEst := target.BudgetLimitUSD
		if fullEst <= 0 {
			fullEst = win.ValueUSD
		}
		rows = append(rows, CycleHistoryRow{
			StartTS:     win.StartTS,
			EndTS:       win.EndTS,
			Status:      status,
			ValuePerPct: valPerPct,
			UsedUSD:     win.ValueUSD,
			UsedTokens:  win.Tokens,
			FullEstUSD:  fullEst,
			UnusedPct:   win.UnusedPct,
			UnusedUSD:   win.UnusedValue,
		})
	}
	return rows
}

func (tm *TargetManager) loadTargetRecords(ctx context.Context, targetID, provider string, isSubAccount bool, startMS, endMS int64) ([]RequestRecord, error) {
	f := QueryFilter{StartMS: startMS, EndMS: endMS, Provider: provider}
	if isSubAccount {
		f.AccountID = targetID
	}
	return tm.store.loadWindowRecords(ctx, f)
}

func (tm *TargetManager) queryAllTimeCounts(ctx context.Context) map[string]int64 {
	out := map[string]int64{}
	tm.store.mu.RLock()
	defer tm.store.mu.RUnlock()
	rows, err := tm.store.db.QueryContext(ctx, `SELECT provider, COUNT(*) FROM requests WHERE provider != '' GROUP BY provider`)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var p string
			var c int64
			if rows.Scan(&p, &c) == nil {
				out[p] = c
			}
		}
	}
	rows2, err := tm.store.db.QueryContext(ctx, `SELECT account_id, COUNT(*) FROM requests WHERE account_id != '' GROUP BY account_id`)
	if err == nil {
		defer rows2.Close()
		for rows2.Next() {
			var a string
			var c int64
			if rows2.Scan(&a, &c) == nil {
				out[a] = c
			}
		}
	}
	return out
}

func (tm *TargetManager) queryRecentAuthErrors(ctx context.Context, sinceMS int64) map[string]int64 {
	out := map[string]int64{}
	tm.store.mu.RLock()
	defer tm.store.mu.RUnlock()
	rows, err := tm.store.db.QueryContext(ctx, `
		SELECT provider, COUNT(*) FROM requests
		WHERE ts >= ? AND (status = 401 OR status = 403)
		GROUP BY provider`, sinceMS)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var p string
			var c int64
			if rows.Scan(&p, &c) == nil {
				out[p] = c
			}
		}
	}
	return out
}

func currentCycleBoundsWithReset(now time.Time, window string, resetAtMS *int64) (time.Time, time.Time) {
	if resetAtMS != nil && *resetAtMS > 0 {
		end := time.UnixMilli(*resetAtMS).UTC()
		var dur time.Duration
		switch strings.ToLower(window) {
		case "5h":
			dur = 5 * time.Hour
		case "daily":
			dur = 24 * time.Hour
		case "weekly":
			dur = 7 * 24 * time.Hour
		case "monthly":
			dur = 30 * 24 * time.Hour
		}
		if dur > 0 && end.After(now.Add(-dur)) {
			return end.Add(-dur), end
		}
	}
	return currentCycleBounds(now, window)
}

func currentCycleBounds(now time.Time, window string) (time.Time, time.Time) {
	utc := now.UTC()
	switch strings.ToLower(window) {
	case "5h":
		s := utc.Truncate(5 * time.Hour)
		return s, s.Add(5 * time.Hour)
	case "daily":
		s := time.Date(utc.Year(), utc.Month(), utc.Day(), 0, 0, 0, 0, time.UTC)
		return s, s.AddDate(0, 0, 1)
	case "monthly":
		s := time.Date(utc.Year(), utc.Month(), 1, 0, 0, 0, 0, time.UTC)
		return s, s.AddDate(0, 1, 0)
	default: // weekly (Monday UTC start)
		wd := int(utc.Weekday())
		if wd == 0 {
			wd = 7
		}
		s := time.Date(utc.Year(), utc.Month(), utc.Day()-(wd-1), 0, 0, 0, 0, time.UTC)
		return s, s.AddDate(0, 0, 7)
	}
}

func statusRank(st string) int {
	switch st {
	case "auth_required":
		return 0
	case "unavailable":
		return 1
	case "warning":
		return 2
	case "degraded":
		return 3
	case "healthy":
		return 4
	case "idle":
		return 5
	case "disabled":
		return 6
	default:
		return 7
	}
}
