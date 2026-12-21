package router

import (
	"time"

	"github.com/arhammahajan/router/internal/litellm"
)

// DeprecationWarning is a metadata-only notice for a configured or discovered
// route whose upstream model maps to a LiteLLM snapshot entry with a
// deprecation_date in the past or within the lookahead window.
type DeprecationWarning struct {
	Route           string `json:"route"`
	Upstream        string `json:"upstream"`
	Provider        string `json:"provider"`
	Source          string `json:"source"` // "static" | "catalog"
	LiteLLMModel    string `json:"litellm_model"`
	DeprecationDate string `json:"deprecation_date"`
	Status          string `json:"status"` // "deprecated" | "deprecating_soon"
	DaysUntil       int    `json:"days_until"`
}

// DeprecationWarnings checks enabled configured routes and discovered catalog
// routes against the pinned LiteLLM snapshot as of now, returning warnings for
// models deprecated on/before today or scheduled for deprecation within
// litellm.DefaultDeprecationSoonWindow (30 days). Returns nil when none match.
func (s *Snapshot) DeprecationWarnings(now time.Time) []DeprecationWarning {
	return s.DeprecationWarningsWithin(now, litellm.DefaultDeprecationSoonWindow)
}

// DeprecationWarningsWithin is like DeprecationWarnings with a caller-chosen
// lookahead window for upcoming deprecations.
func (s *Snapshot) DeprecationWarningsWithin(now time.Time, soonWindow time.Duration) []DeprecationWarning {
	if s == nil || s.litellm == nil {
		return nil
	}
	var out []DeprecationWarning
	check := func(route, upstream, prov, source string) {
		lookupID := upstream
		if lookupID == "" {
			lookupID = route
		}
		// Only exact and namespace-mapped matches may produce deprecation
		// warnings: LiteLLM deprecation_date is per reseller entry, so a
		// bare-name prefix-strip fallback to a different reseller's entry
		// must never trigger a false-positive deprecation warning.
		matchedKey, model, kind := s.litellm.LookupMatch(lookupID)
		if kind != litellm.MatchExact && kind != litellm.MatchNamespace {
			return
		}
		status, days, warn := model.DeprecationStatus(now, soonWindow)
		if !warn {
			return
		}
		out = append(out, DeprecationWarning{
			Route:           route,
			Upstream:        lookupID,
			Provider:        prov,
			Source:          source,
			LiteLLMModel:    matchedKey,
			DeprecationDate: model.DeprecationDate,
			Status:          status,
			DaysUntil:       days,
		})
	}
	for _, m := range s.models {
		if m.Disabled {
			continue
		}
		check(m.Name, m.Upstream, m.Provider, "static")
	}
	for _, m := range s.catalog {
		check(m.Name, m.Upstream, m.Provider, "catalog")
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
