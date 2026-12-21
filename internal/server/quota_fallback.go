package server

import (
	"time"

	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/router"
	"github.com/arhammahajan/router/internal/telemetry"
)

// SetQuotaSource attaches a concurrent-safe in-memory QuotaSnapshotSource
// (typically *telemetry.TargetManager in production or a StaticQuotaSource in
// tests) for routes configured with fallback_strategy = "quota".
func (s *Server) SetQuotaSource(src telemetry.QuotaSnapshotSource) {
	if s == nil {
		return
	}
	s.quotaMu.Lock()
	s.quota = src
	s.quotaMu.Unlock()
}

func (s *Server) quotaSource() telemetry.QuotaSnapshotSource {
	if s == nil {
		return nil
	}
	s.quotaMu.RLock()
	src := s.quota
	s.quotaMu.RUnlock()
	return src
}

// orderCandidatesByQuota orders resolved candidates using already-collected
// telemetry TargetSnapshots, passive rate-limit observations, and configured
// [telemetry.budgets] without making any upstream network calls.
//
// Targets that are over budget, report zero headroom until reset, or are
// unhealthy/unreachable are skipped and recorded in skipped, UNLESS every
// candidate is skipped — in which case all candidates are returned in their
// configured order with healthy=false (so sticky sessions will not override
// the configured fallback order on an exhausted target).
func (s *Server) quotaInputs() (
	snaps []telemetry.TargetSnapshot,
	rateLimits map[string]telemetry.RateLimitObservation,
	budgets map[string]config.ProviderBudget,
) {
	if src := s.quotaSource(); src != nil {
		snaps = src.QuotaSnapshots()
	}
	if s.tel != nil {
		rateLimits = s.tel.RateLimits()
	}
	if s.cfg != nil && s.cfg.Telemetry != nil {
		budgets = s.cfg.Telemetry.Budgets
	}
	return snaps, rateLimits, budgets
}

func (s *Server) orderCandidatesByQuota(
	snap *router.Snapshot,
	resolved []fallbackCandidate,
	skipped []attemptRecord,
) ([]fallbackCandidate, []attemptRecord) {
	if len(resolved) == 0 {
		return resolved, skipped
	}

	snaps, rateLimits, budgets := s.quotaInputs()

	providers := make([]string, len(resolved))
	unreachable := make([]bool, len(resolved))
	for i, c := range resolved {
		if c.prov != nil {
			providers[i] = c.prov.Name
			unreachable[i] = snap.IsUnreachable(c.prov.Name)
		}
	}

	now := time.Now().UTC()
	orderedIdx, skippedList, evals, allSkipped := telemetry.OrderQuotaCandidates(
		providers, unreachable, snaps, rateLimits, budgets, now,
	)

	for _, sk := range skippedList {
		c := resolved[sk.Index]
		skipped = append(skipped, attemptRecord{
			Route:   c.name,
			Skipped: sk.Reason,
		})
	}

	out := make([]fallbackCandidate, 0, len(orderedIdx))
	for _, idx := range orderedIdx {
		c := resolved[idx]
		e := evals[idx]
		c.hasScore = true
		c.score = e.ScoreLabel()
		if allSkipped || e.SkipReason != telemetry.QuotaSkipNone {
			c.healthy = false
		}
		out = append(out, c)
	}
	return out, skipped
}
