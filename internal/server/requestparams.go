package server

import (
	"context"

	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/requestparams"
	"github.com/arhammahajan/router/internal/telemetry"
)

// effectiveRequestParams returns the merged provider-level and route-level
// parameter config (route wins per parameter across defaults and force).
func effectiveRequestParams(p *config.Provider, model *config.Model) requestparams.Config {
	var provCfg, routeCfg requestparams.Config
	if p != nil {
		provCfg = p.RequestParams
	}
	if model != nil {
		routeCfg = model.RequestParams
	}
	return requestparams.Effective(provCfg, routeCfg)
}

// observeRequestParams attaches strictly metadata-only information about which
// route/provider defaults or forces applied to the active telemetry probe.
func observeRequestParams(ctx context.Context, report requestparams.ApplyReport) {
	if !report.AnyApplied() {
		return
	}
	probe := telemetry.ProbeFromContext(ctx)
	if probe == nil {
		return
	}
	probe.SetParamsApplied(report.Summary(), report.EffectiveEffort)
}
