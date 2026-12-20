package telemetry

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/arhammahajan/router/internal/bifrost"
)

// BifrostProviderSource supplies secret-free upstream provider snapshots from
// an embedded Bifrost manager.
type BifrostProviderSource interface {
	ProviderSnapshots() []bifrost.ProviderSnapshot
}

// BifrostQuotaAdapter implements QuotaAdapter for an embedded Bifrost gateway,
// emitting one normalized TargetSnapshot per configured upstream provider.
type BifrostQuotaAdapter struct {
	providerName string
	src          BifrostProviderSource
}

var _ QuotaAdapter = (*BifrostQuotaAdapter)(nil)

type bifrostSnapshotMeta struct {
	TotalKeys   int `json:"total_keys"`
	ActiveKeys  int `json:"active_keys"`
	Concurrency int `json:"concurrency"`
	BufferSize  int `json:"buffer_size"`
	ModelCount  int `json:"model_count"`
}

// NewBifrostQuotaAdapter constructs a QuotaAdapter backed by src.
// providerName is the router provider name (defaulting to "bifrost" if empty).
func NewBifrostQuotaAdapter(providerName string, src BifrostProviderSource) *BifrostQuotaAdapter {
	name := strings.TrimSpace(providerName)
	if name == "" {
		name = "bifrost"
	}
	return &BifrostQuotaAdapter{
		providerName: name,
		src:          src,
	}
}

// Name returns the adapter's identifier.
func (a *BifrostQuotaAdapter) Name() string {
	return "bifrost"
}

// Collect snapshots all configured upstream providers from embedded Bifrost.
func (a *BifrostQuotaAdapter) Collect(ctx context.Context, now time.Time) ([]TargetSnapshot, error) {
	if a == nil || a.src == nil {
		return nil, nil
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	providers := a.src.ProviderSnapshots()
	if len(providers) == 0 {
		return nil, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	ts := now.UTC().UnixMilli()

	out := make([]TargetSnapshot, 0, len(providers))
	for _, ps := range providers {
		var windowKind string
		var remPct *float64
		if ps.TotalKeys > 0 {
			windowKind = "keys"
			pct := float64(ps.ActiveKeys) / float64(ps.TotalKeys) * 100.0
			if pct < 0 {
				pct = 0
			} else if pct > 100 {
				pct = 100
			}
			remPct = &pct
		}

		status, detail := bifrostStatusAndDetail(ps)

		metaBytes, _ := json.Marshal(bifrostSnapshotMeta{
			TotalKeys:   ps.TotalKeys,
			ActiveKeys:  ps.ActiveKeys,
			Concurrency: ps.Concurrency,
			BufferSize:  ps.BufferSize,
			ModelCount:  ps.ModelCount,
		})

		out = append(out, TargetSnapshot{
			TS:           ts,
			TargetID:     a.providerName + ":" + ps.Name,
			Provider:     a.providerName,
			ProviderKind: "bifrost",
			Label:        ps.Name,
			Tier:         "BIFROST · " + strings.ToUpper(ps.Name),
			Status:       status,
			StatusDetail: detail,
			WindowKind:   windowKind,
			RemainingPct: remPct,
			MetaJSON:     string(metaBytes),
		})
	}

	sort.Slice(out, func(i, j int) bool {
		return out[i].TargetID < out[j].TargetID
	})
	return out, nil
}

func bifrostStatusAndDetail(ps bifrost.ProviderSnapshot) (status, detail string) {
	if !ps.Running {
		return "unavailable", "Bifrost stopped"
	}

	switch {
	case ps.TotalKeys > 0 && ps.ActiveKeys == 0:
		status = "warning"
	case ps.ActiveKeys < ps.TotalKeys:
		status = "degraded"
	default:
		status = "healthy"
	}

	if ps.TotalKeys > 0 {
		detail = fmt.Sprintf("%d/%d keys active", ps.ActiveKeys, ps.TotalKeys)
		if ps.ActiveKeys > 0 && ps.Concurrency > 0 {
			detail += fmt.Sprintf(" · conc %d", ps.Concurrency)
		}
		return status, detail
	}

	if ps.Concurrency > 0 {
		return status, fmt.Sprintf("0 keys · conc %d", ps.Concurrency)
	}
	return status, "0 keys configured"
}
