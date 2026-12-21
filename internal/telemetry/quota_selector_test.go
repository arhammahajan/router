package telemetry

import (
	"context"
	"math"
	"sync/atomic"
	"testing"
	"time"

	"github.com/arhammahajan/router/internal/config"
)

func f64Ptr(v float64) *float64 { return &v }
func i64Ptr(v int64) *int64     { return &v }

func TestOrderQuotaCandidatesScoringAndPrecedence(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	in1h := now.Add(1 * time.Hour).UnixMilli()
	in4h := now.Add(4 * time.Hour).UnixMilli()
	expired := now.Add(-10 * time.Minute).UnixMilli()

	snaps := []TargetSnapshot{
		// p1: 80% remaining, resets in 4h -> score = 0.80 / 4 = 0.200
		{
			TargetID: "p1", Provider: "p1", Status: "healthy", WindowKind: "5h",
			RemainingPct: f64Ptr(80), ResetAt: i64Ptr(in4h),
		},
		// p2: 60% remaining, resets in 1h -> score = 0.60 / 1 = 0.600 (wins!)
		{
			TargetID: "p2", Provider: "p2", Status: "healthy", WindowKind: "5h",
			RemainingPct: f64Ptr(60), ResetAt: i64Ptr(in1h),
		},
		// p3: 0% remaining, resets in 1h -> skipped (zero_headroom)
		{
			TargetID: "p3", Provider: "p3", Status: "warning", WindowKind: "5h",
			RemainingPct: f64Ptr(0), ResetAt: i64Ptr(in1h),
		},
		// p4: local slots balance (no reset), 75% free -> category balance, score 0.750
		{
			TargetID: "p4", Provider: "p4", Status: "healthy", WindowKind: "slots",
			RemainingPct: f64Ptr(75),
		},
		// p5: expired 0% window -> ignored, treated as unknown (not exhausted!)
		{
			TargetID: "p5", Provider: "p5", Status: "healthy", WindowKind: "5h",
			RemainingPct: f64Ptr(0), ResetAt: i64Ptr(expired),
		},
	}

	providers := []string{"p1", "p2", "p3", "p4", "p5", "p6"}
	ordered, skipped, evals, allSkipped := OrderQuotaCandidates(providers, nil, snaps, nil, nil, now)
	if allSkipped {
		t.Fatalf("expected allSkipped=false")
	}
	if len(skipped) != 1 || skipped[0].Index != 2 || skipped[0].Reason != QuotaSkipZeroHeadroom {
		t.Fatalf("skipped = %+v, want [{Index:2 Reason:zero_headroom}]", skipped)
	}
	// Expected order: p2 (expiring 0.600), p1 (expiring 0.200), p4 (balance 0.750), p5 (unknown), p6 (unknown)
	wantOrder := []int{1, 0, 3, 4, 5}
	if len(ordered) != len(wantOrder) {
		t.Fatalf("ordered = %v, want %v", ordered, wantOrder)
	}
	for i := range wantOrder {
		if ordered[i] != wantOrder[i] {
			t.Fatalf("ordered = %v, want %v", ordered, wantOrder)
		}
	}
	if math.Abs(evals[1].Score-0.6) > 1e-6 || math.Abs(evals[0].Score-0.2) > 1e-6 {
		t.Fatalf("unexpected scores: p2=%v p1=%v", evals[1].Score, evals[0].Score)
	}
	if evals[4].Category != QuotaCategoryUnknown {
		t.Fatalf("expired window should be unknown, got %v", evals[4])
	}
}

func TestOrderQuotaCandidatesAllExhaustedFallsBackToConfiguredOrder(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	in2h := now.Add(2 * time.Hour).UnixMilli()

	snaps := []TargetSnapshot{
		{TargetID: "p1", Provider: "p1", Status: "warning", RemainingPct: f64Ptr(0), ResetAt: i64Ptr(in2h)},
		{TargetID: "p2", Provider: "p2", Status: "healthy", UsedValue: 50, LimitValue: 50, ResetAt: i64Ptr(in2h)},
		{TargetID: "p3", Provider: "p3", Status: "unavailable"},
	}
	ordered, skipped, _, allSkipped := OrderQuotaCandidates([]string{"p1", "p2", "p3"}, nil, snaps, nil, nil, now)
	if !allSkipped {
		t.Fatalf("expected allSkipped=true")
	}
	if len(skipped) != 0 {
		t.Fatalf("expected no skipped entries when falling back to configured order, got %+v", skipped)
	}
	want := []int{0, 1, 2}
	for i := range want {
		if ordered[i] != want[i] {
			t.Fatalf("ordered = %v, want %v", ordered, want)
		}
	}
}

func TestEvaluateProviderQuotaMultiAccountAndBudgets(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	in2h := now.Add(2 * time.Hour).UnixMilli()

	// Multi-account CLIProxyAPI: acct-1 exhausted, acct-2 has 50% in 2h -> score 0.250.
	snaps := []TargetSnapshot{
		{TargetID: "cliproxyapi:acct-1", Provider: "cliproxyapi", Status: "warning", RemainingPct: f64Ptr(0), ResetAt: i64Ptr(in2h)},
		{TargetID: "cliproxyapi:acct-2", Provider: "cliproxyapi", Status: "healthy", RemainingPct: f64Ptr(50), ResetAt: i64Ptr(in2h)},
	}
	eval := EvaluateProviderQuota("cliproxyapi", snaps, nil, nil, now)
	if eval.SkipReason != QuotaSkipNone || eval.Category != QuotaCategoryExpiring || math.Abs(eval.Score-0.25) > 1e-6 {
		t.Fatalf("multi-account eval = %+v, want expiring 0.25", eval)
	}

	// Request-budget exhaustion via MetaJSON + [telemetry.budgets].
	budgets := map[string]config.ProviderBudget{
		"api-a": {Window: "daily", LimitRequests: 10},
	}
	snapsBudget := []TargetSnapshot{
		{
			TS:       now.UnixMilli(),
			TargetID: "api-a", Provider: "api-a", Status: "healthy",
			MetaJSON: `{"cycle_requests":10,"cycle_tokens":1000,"cycle_value":0.5}`,
		},
	}
	evalOver := EvaluateProviderQuota("api-a", snapsBudget, nil, budgets, now)
	if evalOver.SkipReason != QuotaSkipOverBudget {
		t.Fatalf("expected over_budget, got %+v", evalOver)
	}
}

type fakeQuotaAdapter struct {
	calls atomic.Int32
	snaps []TargetSnapshot
}

func (f *fakeQuotaAdapter) Name() string { return "fake" }
func (f *fakeQuotaAdapter) Collect(_ context.Context, _ time.Time) ([]TargetSnapshot, error) {
	f.calls.Add(1)
	return f.snaps, nil
}

func TestTargetManagerQuotaSnapshotsAreInMemoryAndReflectBudgetDeltas(t *testing.T) {
	st, err := OpenStore(":memory:")
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer st.Close()

	rec := NewRecorder(st, NewPricer(nil))
	defer rec.Close(context.Background())

	now := time.Now().UTC()
	in1h := now.Add(1 * time.Hour).UnixMilli()
	adapter := &fakeQuotaAdapter{
		snaps: []TargetSnapshot{
			{TargetID: "p1", Provider: "p1", ProviderKind: "generic", Status: "healthy", WindowKind: "5h", RemainingPct: f64Ptr(80), ResetAt: i64Ptr(in1h)},
		},
	}
	cfg := &config.TelemetryConfig{
		Budgets: map[string]config.ProviderBudget{
			"p2": {Window: "daily", LimitRequests: 2},
		},
	}
	tm := NewTargetManager(st, rec, cfg, func() []ProviderInfo {
		return []ProviderInfo{
			{Name: "p1", Kind: "generic", EnabledRoutes: 1},
			{Name: "p2", Kind: "generic", EnabledRoutes: 1},
		}
	})
	tm.RegisterAdapter(adapter)

	if err := tm.SnapshotOnce(context.Background(), now); err != nil {
		t.Fatalf("SnapshotOnce: %v", err)
	}
	if adapter.calls.Load() != 1 {
		t.Fatalf("adapter calls = %d, want 1", adapter.calls.Load())
	}

	// Reading QuotaSnapshots must NEVER call the adapter again.
	_ = tm.QuotaSnapshots()
	_ = tm.QuotaSnapshots()
	if adapter.calls.Load() != 1 {
		t.Fatalf("QuotaSnapshots must not call adapter; calls = %d", adapter.calls.Load())
	}

	// Recording 2 requests on p2 immediately trips its limit_requests = 2
	// budget in memory via BudgetDeltas without calling SnapshotOnce again.
	rec.Record(RequestRecord{Provider: "p2", Model: "m2", Ingress: "openai-chat", Upstream: "openai-chat", Status: 200})
	rec.Record(RequestRecord{Provider: "p2", Model: "m2", Ingress: "openai-chat", Upstream: "openai-chat", Status: 200})

	snaps := tm.QuotaSnapshots()
	evalP2 := EvaluateProviderQuota("p2", snaps, nil, cfg.Budgets, now)
	if evalP2.SkipReason != QuotaSkipOverBudget {
		t.Fatalf("expected live budget delta to mark p2 over_budget, got %+v", evalP2)
	}
}
