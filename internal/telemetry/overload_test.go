package telemetry

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestOverloadRowsWithEmptyProviderModelUpstream(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	st, err := OpenStore(filepath.Join(t.TempDir(), "telemetry.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	pricer := NewPricer(nil)
	rec := NewRecorder(st, pricer)

	// One normal successful request + two router-local overload 503s with empty
	// provider/model/upstream/account_id (one with Gemini requested_model).
	rec.Record(RequestRecord{
		ID:           "req_ok_1",
		TS:           now.Add(-2 * time.Minute).UnixMilli(),
		Model:        "gpt-4o",
		Provider:     "openai",
		ProviderKind: "generic",
		AccountID:    "openai",
		Ingress:      "openai-chat",
		Upstream:     "openai-chat",
		Endpoint:     "/v1/chat/completions",
		Status:       200,
		APIKeyID:     "key1",
		APIKeyLabel:  "laptop",
		DurationMS:   120,
		InputTokens:  1000,
		OutputTokens: 200,
	})
	rec.Record(RequestRecord{
		ID:          "req_ovl_1",
		TS:          now.Add(-1 * time.Minute).UnixMilli(),
		Ingress:     "openai-chat",
		Endpoint:    "/v1/chat/completions",
		Status:      503,
		ErrorClass:  ErrClassOverloaded,
		ErrorDetail: "Router overloaded (max_generations)",
		APIKeyID:    "key1",
		APIKeyLabel: "laptop",
		RoutingMS:   1,
		DurationMS:  1,
	})
	rec.Record(RequestRecord{
		ID:             "req_ovl_2",
		TS:             now.Add(-30 * time.Second).UnixMilli(),
		RequestedModel: "gemini-2.5-flash",
		Ingress:        "gemini",
		Endpoint:       "/v1beta/models/gemini-2.5-flash:generateContent",
		Status:         503,
		ErrorClass:     ErrClassOverloaded,
		ErrorDetail:    "Router overloaded (max_connections)",
		APIKeyID:       "key1",
		APIKeyLabel:    "laptop",
		RoutingMS:      2,
		DurationMS:     2,
	})
	if err := rec.Flush(ctx); err != nil {
		t.Fatalf("flush: %v", err)
	}

	// Attributor must NOT record empty-provider rows as pending records.
	if got := len(rec.attributor.pendingRecords); got != 1 {
		t.Fatalf("attributor pendingRecords = %d, want 1 (only openai row)", got)
	}

	// Pricer returns zero for empty model/provider.
	if cost := pricer.ComputeCost(RequestRecord{Status: 503}); cost != 0 {
		t.Fatalf("empty ComputeCost = %f, want 0", cost)
	}

	// Filter options exclude empty provider/model/account.
	opts, err := st.QueryFilterOptions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(opts.Providers) != 1 || opts.Providers[0] != "openai" {
		t.Fatalf("filter providers = %v, want [openai]", opts.Providers)
	}
	if len(opts.Models) != 1 || opts.Models[0] != "gpt-4o" {
		t.Fatalf("filter models = %v, want [gpt-4o]", opts.Models)
	}

	// TargetManager ignores empty provider and keeps real provider at 100% health.
	tm := NewTargetManager(st, rec, nil, func() []ProviderInfo {
		return []ProviderInfo{{Name: "openai", Kind: "generic", EnabledRoutes: 1}}
	})
	targets, err := tm.ListTargets(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) != 1 || targets[0].Provider != "openai" {
		t.Fatalf("targets = %+v, want only openai", targets)
	}
	if targets[0].CycleRequests != 1 || targets[0].CycleFailed != 0 || targets[0].CycleSuccessRate != 100 || targets[0].Status != "healthy" {
		t.Fatalf("openai health affected by router overload: %+v", targets[0])
	}

	// Overview: overload counts toward total requests, failures, success rate,
	// recent failures, and health matrix — with no blank provider or model entry.
	ov, err := st.QueryOverview(ctx, "24h", now.UnixMilli()+1000, "", "", rec.Live(now), targets, now)
	if err != nil {
		t.Fatal(err)
	}
	if ov.Summary.Requests != 3 || ov.Summary.Failed != 2 {
		t.Fatalf("overview summary requests/failed = %d/%d, want 3/2", ov.Summary.Requests, ov.Summary.Failed)
	}
	if len(ov.RecentFailures) != 2 {
		t.Fatalf("recent failures = %d, want 2", len(ov.RecentFailures))
	}
	var named bool
	for _, f := range ov.RecentFailures {
		if f.ID == "req_ovl_2" {
			named = f.Model == "gemini-2.5-flash"
		}
	}
	if !named {
		t.Fatalf("overload failure must show its requested model: %+v", ov.RecentFailures)
	}
	found, err := st.QueryRequests(ctx, "24h", now.UnixMilli()+1000, QueryFilter{Search: "gemini-2.5"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(found.Items) != 1 || found.Items[0].ID != "req_ovl_2" {
		t.Fatalf("search by requested model = %+v, want req_ovl_2", found.Items)
	}
	for _, p := range ov.ProvidersShare {
		if p.Provider == "" {
			t.Fatalf("blank provider leaked into ProvidersShare: %+v", ov.ProvidersShare)
		}
	}
	for _, m := range ov.TopModels {
		if m.Model == "" {
			t.Fatalf("blank model leaked into TopModels: %+v", ov.TopModels)
		}
	}
	for _, s := range ov.UsageSeries.Series {
		if s.Key == "" {
			t.Fatalf("blank key leaked into UsageSeries.Series: %+v", ov.UsageSeries.Series)
		}
	}
	if ov.UsageSeries.TotalRequests != 3 {
		t.Fatalf("UsageSeries.TotalRequests = %d, want 3", ov.UsageSeries.TotalRequests)
	}

	// Analytics: breakdown omits blank keys for model/provider/account; keeps api_key;
	// errors_by_cause includes overloaded with a non-empty context label.
	for _, gb := range []string{"model", "provider", "account"} {
		an, err := st.QueryAnalytics(ctx, "24h", now.UnixMilli()+1000, gb, "", "", now)
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range an.Breakdown {
			if row.Key == "" {
				t.Fatalf("blank key in analytics breakdown (%s): %+v", gb, an.Breakdown)
			}
		}
		if len(an.ErrorsByCause) != 1 || an.ErrorsByCause[0].ErrorClass != ErrClassOverloaded || an.ErrorsByCause[0].Count != 2 {
			t.Fatalf("errors_by_cause = %+v, want 1 overloaded row with count 2", an.ErrorsByCause)
		}
		if an.ErrorsByCause[0].TopContext == "" {
			t.Fatalf("empty TopContext in errors_by_cause: %+v", an.ErrorsByCause[0])
		}
	}
	anKey, err := st.QueryAnalytics(ctx, "24h", now.UnixMilli()+1000, "api_key", "", "", now)
	if err != nil {
		t.Fatal(err)
	}
	if len(anKey.Breakdown) != 1 || anKey.Breakdown[0].Requests != 3 || anKey.Breakdown[0].Errors != 2 {
		t.Fatalf("api_key breakdown = %+v, want 1 row with 3 req / 2 err", anKey.Breakdown)
	}

	// Requests filter by status=errors finds both overload rows.
	reqs, err := st.QueryRequests(ctx, "24h", now.UnixMilli()+1000, QueryFilter{StatusFilter: "errors"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if reqs.Total != 2 || reqs.ErrorCount != 2 || reqs.SuccessCount != 1 {
		t.Fatalf("requests errors query = total:%d err:%d ok:%d, want 2/2/1", reqs.Total, reqs.ErrorCount, reqs.SuccessCount)
	}

	// Cache metrics omit blank route/provider rows while tracking no-usage count.
	cm, err := st.QueryCacheMetrics(ctx, "24h", now.UnixMilli()+1000, QueryFilter{}, 25, now)
	if err != nil {
		t.Fatal(err)
	}
	if cm.Summary.Requests != 3 || cm.Summary.NoUsageRequests != 2 || cm.Summary.UsageRequests != 1 {
		t.Fatalf("cache summary = %+v, want 3 req / 2 no-usage / 1 usage", cm.Summary)
	}
	for _, r := range cm.ByRoute {
		if r.Model == "" && r.Provider == "" {
			t.Fatalf("blank route in cache ByRoute: %+v", cm.ByRoute)
		}
	}
	for _, p := range cm.ByProvider {
		if p.Provider == "" {
			t.Fatalf("blank provider in cache ByProvider: %+v", cm.ByProvider)
		}
	}
}
