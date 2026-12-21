package telemetry

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/arhammahajan/router/internal/config"
)

// QuotaSnapshotSource supplies already-collected, in-memory TargetSnapshot
// entries for request-time target selection. Implementations must never make
// upstream network calls or SQLite queries on the request path and must be
// safe for concurrent use.
type QuotaSnapshotSource interface {
	QuotaSnapshots() []TargetSnapshot
}

// StaticQuotaSource is a thread-safe in-memory QuotaSnapshotSource useful for
// tests and custom snapshot feeds.
type StaticQuotaSource struct {
	mu    sync.RWMutex
	snaps []TargetSnapshot
}

// NewStaticQuotaSource creates a StaticQuotaSource seeded with snaps.
func NewStaticQuotaSource(snaps ...TargetSnapshot) *StaticQuotaSource {
	s := &StaticQuotaSource{}
	s.Set(snaps...)
	return s
}

// Set replaces the stored snapshots atomically.
func (s *StaticQuotaSource) Set(snaps ...TargetSnapshot) {
	if s == nil {
		return
	}
	cp := make([]TargetSnapshot, len(snaps))
	copy(cp, snaps)
	s.mu.Lock()
	s.snaps = cp
	s.mu.Unlock()
}

// QuotaSnapshots returns a snapshot copy safe for concurrent readers.
func (s *StaticQuotaSource) QuotaSnapshots() []TargetSnapshot {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.snaps) == 0 {
		return nil
	}
	out := make([]TargetSnapshot, len(s.snaps))
	copy(out, s.snaps)
	return out
}

// QuotaCategory ranks target quota availability following Plexus's burn-down
// selector: expiring windows first (spend headroom before it resets), then
// non-resetting balances/slots, then targets without quota data.
type QuotaCategory int

const (
	QuotaCategoryExpiring QuotaCategory = 0
	QuotaCategoryBalance  QuotaCategory = 1
	QuotaCategoryUnknown  QuotaCategory = 2
)

// Quota skip reasons surfaced in X-Model-Router-Attempts and telemetry.
const (
	QuotaSkipNone         = ""
	QuotaSkipOverBudget   = "over_budget"
	QuotaSkipZeroHeadroom = "zero_headroom"
	QuotaSkipUnhealthy    = "unhealthy"
)

const (
	msPerHour          = float64(time.Hour / time.Millisecond)
	minHoursUntilReset = 1.0 / 60.0 // clamp imminent resets to 1 minute
	rateLimitFreshness = 15 * time.Minute
)

// ProviderQuotaEval is the computed burn-down score and eligibility for one
// provider at a point in time.
type ProviderQuotaEval struct {
	Category   QuotaCategory
	Score      float64
	SkipReason string
}

// ScoreLabel returns a compact metadata-only string describing the score for
// X-Model-Router-Attempts and telemetry fallback_chain.
func (e ProviderQuotaEval) ScoreLabel() string {
	if e.Category == QuotaCategoryUnknown {
		return "unknown"
	}
	return fmt.Sprintf("%.3f", e.Score)
}

// SkippedQuotaCandidate records a candidate index omitted by the quota
// selector because it was over budget, at zero headroom, or unhealthy.
type SkippedQuotaCandidate struct {
	Index  int
	Reason string
}

// ProviderUsageDelta holds in-memory usage accumulated since the last
// TargetManager snapshot so budget caps react immediately without SQLite I/O.
type ProviderUsageDelta struct {
	Requests int64
	Tokens   int64
	CostUSD  float64
}

type snapMeta struct {
	CycleRequests int64   `json:"cycle_requests"`
	CycleTokens   int64   `json:"cycle_tokens"`
	CycleValue    float64 `json:"cycle_value"`
}

// EvaluateProviderQuota scores a single provider from already-collected
// TargetSnapshots, passive RateLimitObservations, and configured
// [telemetry.budgets] without making any I/O calls.
//
// Formula (borrowed from Plexus quota.ts):
//   - For each active (unexpired) resetting window:
//     score = remaining_headroom / max(hours_until_reset, 1/60), where
//     remaining_headroom = clamp(remaining_pct, 0, 100) / 100.
//     When multiple windows exist on a snapshot, the tightest (minimum) score
//     governs. Expired windows (reset_at <= now) are ignored so freshly reset
//     quotas do not look exhausted.
//   - For non-resetting windows (e.g. local /slots capacity):
//     category = balance, score = remaining_headroom.
//   - Targets that are over budget, report <= 0% remaining headroom in an
//     active window, or have status disabled/unavailable/auth_required are
//     marked skipped with a closed SkipReason.
//   - For multi-account providers (e.g. CLIProxyAPI sub-accounts where
//     TargetID != Provider), the provider is eligible if at least one
//     sub-account is eligible (using the best sub-account's score), unless the
//     parent provider card itself is over budget or unhealthy.
func EvaluateProviderQuota(
	provider string,
	snaps []TargetSnapshot,
	rateLimits map[string]RateLimitObservation,
	budgets map[string]config.ProviderBudget,
	now time.Time,
) ProviderQuotaEval {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowMS := now.UTC().UnixMilli()

	var direct *TargetSnapshot
	var subSnaps []TargetSnapshot
	for i := range snaps {
		s := snaps[i]
		if s.Provider != provider {
			continue
		}
		if s.TargetID == "" || s.TargetID == provider {
			cp := s
			direct = &cp
		} else {
			subSnaps = append(subSnaps, s)
		}
	}

	budget, hasBudget := budgets[provider]

	var directEval *ProviderQuotaEval
	if direct != nil {
		e := evaluateSingleSnapshot(*direct, budget, hasBudget, now, nowMS)
		directEval = &e
		if e.SkipReason != QuotaSkipNone {
			// Direct provider-level over-budget or terminal health state
			// blocks the provider even if sub-accounts exist.
			return e
		}
	}

	if len(subSnaps) > 0 {
		var best *ProviderQuotaEval
		worstSkip := ""
		for _, sub := range subSnaps {
			e := evaluateSingleSnapshot(sub, config.ProviderBudget{}, false, now, nowMS)
			if e.SkipReason != QuotaSkipNone {
				if worstSkip == "" || skipPriority(e.SkipReason) > skipPriority(worstSkip) {
					worstSkip = e.SkipReason
				}
				continue
			}
			if best == nil || evalBetter(e, *best) {
				cp := e
				best = &cp
			}
		}
		if best == nil {
			if worstSkip == "" {
				worstSkip = QuotaSkipUnhealthy
			}
			return ProviderQuotaEval{Category: QuotaCategoryUnknown, SkipReason: worstSkip}
		}
		// If the parent provider also carries a tighter budget window, apply it.
		if directEval != nil && directEval.Category == QuotaCategoryExpiring {
			if best.Category != QuotaCategoryExpiring || directEval.Score < best.Score {
				best.Category = QuotaCategoryExpiring
				best.Score = directEval.Score
			}
		}
		return *best
	}

	if directEval != nil && directEval.Category != QuotaCategoryUnknown {
		return *directEval
	}

	// Fallback to passive rate-limit response headers when fresh.
	if rl, ok := rateLimits[provider]; ok && now.Sub(rl.ObservedAt) <= rateLimitFreshness {
		if e, ok := evaluateRateLimit(rl, now); ok {
			return e
		}
	}

	// If a budget is configured for this provider with no snapshot yet, it has
	// full headroom (1.0) until the end of the current budget window.
	if hasBudget && (budget.LimitUSD > 0 || budget.LimitRequests > 0 || budget.LimitTokens > 0) {
		_, cycleEnd := currentCycleBounds(now, budget.Window)
		hours := math.Max(cycleEnd.Sub(now).Hours(), minHoursUntilReset)
		return ProviderQuotaEval{
			Category: QuotaCategoryExpiring,
			Score:    1.0 / hours,
		}
	}

	return ProviderQuotaEval{Category: QuotaCategoryUnknown}
}

func evaluateSingleSnapshot(s TargetSnapshot, budget config.ProviderBudget, hasBudget bool, now time.Time, nowMS int64) ProviderQuotaEval {
	switch strings.ToLower(strings.TrimSpace(s.Status)) {
	case "disabled", "unavailable", "auth_required":
		return ProviderQuotaEval{Category: QuotaCategoryUnknown, SkipReason: QuotaSkipUnhealthy}
	}

	var deadlineScores []float64
	var balanceScores []float64

	// Check explicit snapshot budget fields (UsedValue / LimitValue) unless
	// the snapshot's reset timestamp has already passed.
	budgetExpired := s.ResetAt != nil && *s.ResetAt <= nowMS
	if s.LimitValue > 0 && !budgetExpired {
		if s.UsedValue >= s.LimitValue {
			return ProviderQuotaEval{Category: QuotaCategoryUnknown, SkipReason: QuotaSkipOverBudget}
		}
	}

	// Check configured [telemetry.budgets] across USD, request, and token caps
	// using snapshot metadata when present.
	if hasBudget && (budget.LimitUSD > 0 || budget.LimitRequests > 0 || budget.LimitTokens > 0) {
		var meta snapMeta
		if s.MetaJSON != "" {
			_ = json.Unmarshal([]byte(s.MetaJSON), &meta)
		}
		usedUSD := meta.CycleValue
		if s.UsedValue > usedUSD {
			usedUSD = s.UsedValue
		}
		_, cycleEnd := currentCycleBounds(now, budget.Window)
		cycleExpired := s.TS > 0 && cycleEnd.UnixMilli() <= s.TS
		if !cycleExpired {
			minRem := 1.0
			hasAny := false
			if budget.LimitUSD > 0 {
				hasAny = true
				if usedUSD >= budget.LimitUSD {
					return ProviderQuotaEval{Category: QuotaCategoryUnknown, SkipReason: QuotaSkipOverBudget}
				}
				rem := clamp01(1.0 - usedUSD/budget.LimitUSD)
				if rem < minRem {
					minRem = rem
				}
			}
			if budget.LimitRequests > 0 {
				hasAny = true
				if meta.CycleRequests >= budget.LimitRequests {
					return ProviderQuotaEval{Category: QuotaCategoryUnknown, SkipReason: QuotaSkipOverBudget}
				}
				rem := clamp01(1.0 - float64(meta.CycleRequests)/float64(budget.LimitRequests))
				if rem < minRem {
					minRem = rem
				}
			}
			if budget.LimitTokens > 0 {
				hasAny = true
				if meta.CycleTokens >= budget.LimitTokens {
					return ProviderQuotaEval{Category: QuotaCategoryUnknown, SkipReason: QuotaSkipOverBudget}
				}
				rem := clamp01(1.0 - float64(meta.CycleTokens)/float64(budget.LimitTokens))
				if rem < minRem {
					minRem = rem
				}
			}
			if hasAny {
				hours := math.Max(cycleEnd.Sub(now).Hours(), minHoursUntilReset)
				deadlineScores = append(deadlineScores, minRem/hours)
			}
		}
	}

	// Evaluate primary and secondary quota/capacity windows on the snapshot.
	windows := [2]struct {
		remPct  *float64
		resetAt *int64
		isBudg  bool
	}{
		{remPct: s.RemainingPct, resetAt: s.ResetAt, isBudg: s.LimitValue > 0 || strings.EqualFold(s.WindowKind, "budget")},
		{remPct: s.SecondaryPct, resetAt: s.SecondaryResetAt, isBudg: false},
	}
	for _, w := range windows {
		if w.remPct == nil || math.IsNaN(*w.remPct) || math.IsInf(*w.remPct, 0) {
			continue
		}
		remPct := *w.remPct
		if remPct < 0 {
			remPct = 0
		}
		if remPct > 100 {
			remPct = 100
		}
		if w.resetAt != nil {
			// Expired windows are not current quota pressure; ignore them.
			if *w.resetAt <= nowMS {
				continue
			}
			if remPct <= 0 {
				reason := QuotaSkipZeroHeadroom
				if w.isBudg {
					reason = QuotaSkipOverBudget
				}
				return ProviderQuotaEval{Category: QuotaCategoryUnknown, SkipReason: reason}
			}
			headroom := remPct / 100.0
			hours := math.Max(float64(*w.resetAt-nowMS)/msPerHour, minHoursUntilReset)
			deadlineScores = append(deadlineScores, headroom/hours)
		} else {
			if remPct <= 0 {
				reason := QuotaSkipZeroHeadroom
				if w.isBudg {
					reason = QuotaSkipOverBudget
				}
				return ProviderQuotaEval{Category: QuotaCategoryUnknown, SkipReason: reason}
			}
			balanceScores = append(balanceScores, remPct/100.0)
		}
	}

	if len(deadlineScores) > 0 {
		minScore := deadlineScores[0]
		for _, sc := range deadlineScores[1:] {
			if sc < minScore {
				minScore = sc
			}
		}
		return ProviderQuotaEval{Category: QuotaCategoryExpiring, Score: minScore}
	}
	if len(balanceScores) > 0 {
		minScore := balanceScores[0]
		for _, sc := range balanceScores[1:] {
			if sc < minScore {
				minScore = sc
			}
		}
		return ProviderQuotaEval{Category: QuotaCategoryBalance, Score: minScore}
	}
	return ProviderQuotaEval{Category: QuotaCategoryUnknown}
}

func evaluateRateLimit(rl RateLimitObservation, now time.Time) (ProviderQuotaEval, bool) {
	var deadlineScores []float64
	var balanceScores []float64
	seen := false

	evalDim := func(limit, rem int64, reset time.Time) (exhausted bool) {
		if limit <= 0 {
			return false
		}
		if !reset.IsZero() && !reset.After(now) {
			return false // expired rate-limit window
		}
		seen = true
		if rem <= 0 {
			return true
		}
		headroom := clamp01(float64(rem) / float64(limit))
		if !reset.IsZero() {
			hours := math.Max(reset.Sub(now).Hours(), minHoursUntilReset)
			deadlineScores = append(deadlineScores, headroom/hours)
		} else {
			balanceScores = append(balanceScores, headroom)
		}
		return false
	}

	if evalDim(rl.LimitRequests, rl.RemainingRequests, rl.ResetRequestsAt) ||
		evalDim(rl.LimitTokens, rl.RemainingTokens, rl.ResetTokensAt) {
		return ProviderQuotaEval{Category: QuotaCategoryUnknown, SkipReason: QuotaSkipZeroHeadroom}, true
	}
	if !seen {
		return ProviderQuotaEval{}, false
	}
	if len(deadlineScores) > 0 {
		minScore := deadlineScores[0]
		for _, sc := range deadlineScores[1:] {
			if sc < minScore {
				minScore = sc
			}
		}
		return ProviderQuotaEval{Category: QuotaCategoryExpiring, Score: minScore}, true
	}
	if len(balanceScores) > 0 {
		minScore := balanceScores[0]
		for _, sc := range balanceScores[1:] {
			if sc < minScore {
				minScore = sc
			}
		}
		return ProviderQuotaEval{Category: QuotaCategoryBalance, Score: minScore}, true
	}
	return ProviderQuotaEval{}, false
}

// OrderQuotaCandidates evaluates each candidate provider and returns:
//   - ordered: candidate indices in selected order;
//   - skipped: candidate indices skipped for being over budget, zero headroom,
//     or unhealthy (empty when all candidates were skipped and configured order
//     was restored as fallback);
//   - evals: per-candidate ProviderQuotaEval (aligned to input slice indices);
//   - allSkipped: true when every candidate was over budget/exhausted/unhealthy
//     and the selector fell back to original configured order.
func OrderQuotaCandidates(
	providers []string,
	unreachable []bool,
	snaps []TargetSnapshot,
	rateLimits map[string]RateLimitObservation,
	budgets map[string]config.ProviderBudget,
	now time.Time,
) (ordered []int, skipped []SkippedQuotaCandidate, evals []ProviderQuotaEval, allSkipped bool) {
	n := len(providers)
	evals = make([]ProviderQuotaEval, n)
	eligible := make([]int, 0, n)
	skippedList := make([]SkippedQuotaCandidate, 0)

	for i, prov := range providers {
		if i < len(unreachable) && unreachable[i] {
			evals[i] = ProviderQuotaEval{Category: QuotaCategoryUnknown, SkipReason: QuotaSkipUnhealthy}
			skippedList = append(skippedList, SkippedQuotaCandidate{Index: i, Reason: QuotaSkipUnhealthy})
			continue
		}
		e := EvaluateProviderQuota(prov, snaps, rateLimits, budgets, now)
		evals[i] = e
		if e.SkipReason != QuotaSkipNone {
			skippedList = append(skippedList, SkippedQuotaCandidate{Index: i, Reason: e.SkipReason})
			continue
		}
		eligible = append(eligible, i)
	}

	if len(eligible) == 0 {
		ordered = make([]int, n)
		for i := 0; i < n; i++ {
			ordered[i] = i
		}
		return ordered, nil, evals, true
	}

	sort.SliceStable(eligible, func(a, b int) bool {
		ia, ib := eligible[a], eligible[b]
		ea, eb := evals[ia], evals[ib]
		if ea.Category != eb.Category {
			return ea.Category < eb.Category
		}
		if ea.Score != eb.Score {
			return ea.Score > eb.Score
		}
		return ia < ib
	})
	return eligible, skippedList, evals, false
}

func evalBetter(a, b ProviderQuotaEval) bool {
	if a.Category != b.Category {
		return a.Category < b.Category
	}
	return a.Score > b.Score
}

func skipPriority(reason string) int {
	switch reason {
	case QuotaSkipOverBudget:
		return 3
	case QuotaSkipZeroHeadroom:
		return 2
	case QuotaSkipUnhealthy:
		return 1
	default:
		return 0
	}
}

func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}
