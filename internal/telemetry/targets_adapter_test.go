package telemetry

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/arhammahajan/router/internal/config"
)

type stubAdapter struct {
	name  string
	snaps []TargetSnapshot
	err   error
}

func (s *stubAdapter) Name() string { return s.name }
func (s *stubAdapter) Collect(_ context.Context, _ time.Time) ([]TargetSnapshot, error) {
	if s.err != nil {
		return nil, s.err
	}
	return append([]TargetSnapshot(nil), s.snaps...), nil
}

func TestTargetManager_AdapterCoexistenceEnrichmentAndEviction(t *testing.T) {
	st, err := OpenStore(filepath.Join(t.TempDir(), "telemetry.db"))
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer st.Close()

	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	// Seed provider-level historical traffic on cliproxyapi and llama-0.
	if err := st.InsertBatch(context.Background(), []RequestRecord{
		{
			ID: "r1", TS: now.Add(-10 * time.Minute).UnixMilli(),
			Model: "claude-sonnet-5-5", Provider: "cliproxyapi", AccountID: "cliproxyapi",
			Status: 200, InputTokens: 1000, OutputTokens: 200, CostUSD: 0.05,
		},
		{
			ID: "r2", TS: now.Add(-5 * time.Minute).UnixMilli(),
			Model: "qwen3-32b", Provider: "llama-0", AccountID: "llama-0",
			Status: 200, InputTokens: 500, OutputTokens: 100, CostUSD: 0,
		},
	}); err != nil {
		t.Fatalf("InsertBatch: %v", err)
	}

	cfg := &config.TelemetryConfig{Currency: "USD"}
	lister := func() []ProviderInfo {
		return []ProviderInfo{
			{Name: "cliproxyapi", Kind: "cliproxyapi", Reachable: true, ReachKnown: true, EnabledRoutes: 4},
			{Name: "llama-0", Kind: "llama_cpp", Reachable: true, ReachKnown: true, EnabledRoutes: 2},
		}
	}
	tm := NewTargetManager(st, nil, cfg, lister)

	rem80 := 80.0
	rem75 := 75.0
	resetMS := now.Add(3 * time.Hour).UnixMilli()
	cpaAdapter := &stubAdapter{
		name: "cliproxyapi",
		snaps: []TargetSnapshot{
			{
				TargetID:     "cliproxyapi:codex-1",
				Provider:     "cliproxyapi",
				ProviderKind: "cliproxyapi",
				Label:        "codex-1",
				Tier:         "CODEX · PRO",
				Status:       "healthy",
				StatusDetail: "CODEX · 80% remaining",
				WindowKind:   "5h",
				RemainingPct: &rem80,
				ResetAt:      &resetMS,
			},
			{
				TargetID:     "cliproxyapi:expired-1",
				Provider:     "cliproxyapi",
				ProviderKind: "cliproxyapi",
				Label:        "expired-1",
				Tier:         "CLAUDE",
				Status:       "auth_required",
				StatusDetail: "Access token expired",
			},
		},
	}
	llamaAdapter := &stubAdapter{
		name: "local_fleet",
		snaps: []TargetSnapshot{
			{
				TargetID:     "llama-0",
				Provider:     "llama-0",
				ProviderKind: "llama_cpp",
				Label:        "llama-0",
				Tier:         "LLAMA.CPP",
				Status:       "healthy",
				StatusDetail: "3/4 slots free · ctx 32768",
				WindowKind:   "slots",
				RemainingPct: &rem75,
			},
		},
	}
	tm.RegisterAdapter(cpaAdapter)
	tm.RegisterAdapter(llamaAdapter)

	if err := tm.SnapshotOnce(context.Background(), now); err != nil {
		t.Fatalf("SnapshotOnce: %v", err)
	}

	targets, err := tm.ListTargets(context.Background(), now)
	if err != nil {
		t.Fatalf("ListTargets: %v", err)
	}
	// Expect 4 targets: parent cliproxyapi + 2 sub-targets + 1 enriched llama-0 (no duplicate llama-0!).
	if len(targets) != 4 {
		t.Fatalf("got %d targets, want 4: %+v", len(targets), targets)
	}
	byID := map[string]TargetSummary{}
	for _, tg := range targets {
		byID[tg.TargetID] = tg
	}

	// Parent cliproxyapi retains its aggregate traffic.
	if byID["cliproxyapi"].CycleRequests != 1 {
		t.Fatalf("cliproxyapi parent cycle_requests = %d, want 1", byID["cliproxyapi"].CycleRequests)
	}
	// Sub-targets preserve explicit adapter status & detail despite 0 sub-target requests.
	if byID["cliproxyapi:codex-1"].Status != "healthy" || byID["cliproxyapi:codex-1"].StatusDetail != "CODEX · 80% remaining" {
		t.Fatalf("codex-1 status/detail clobbered: %+v", byID["cliproxyapi:codex-1"])
	}
	if byID["cliproxyapi:expired-1"].Status != "auth_required" || byID["cliproxyapi:expired-1"].StatusDetail != "Access token expired" {
		t.Fatalf("expired-1 status/detail clobbered: %+v", byID["cliproxyapi:expired-1"])
	}
	// Enriched llama-0 combines adapter slots with provider request stats without duplication.
	if byID["llama-0"].WindowKind != "slots" || byID["llama-0"].RemainingPct == nil || *byID["llama-0"].RemainingPct != 75 {
		t.Fatalf("llama-0 not enriched with slots: %+v", byID["llama-0"])
	}
	if byID["llama-0"].CycleRequests != 1 {
		t.Fatalf("llama-0 lost provider request count: %+v", byID["llama-0"])
	}

	// Verify TargetDetail anchors 5h cycle bounds to ResetAt for codex-1.
	detail, found, err := tm.TargetDetail(context.Background(), "cliproxyapi:codex-1", now)
	if err != nil || !found {
		t.Fatalf("TargetDetail: found=%v err=%v", found, err)
	}
	if detail.CurrentWindow.EndTS != resetMS || detail.CurrentWindow.StartTS != now.Add(-2*time.Hour).UnixMilli() {
		t.Fatalf("5h reset bounds mismatch: start=%d end=%d", detail.CurrentWindow.StartTS, detail.CurrentWindow.EndTS)
	}

	// Verify stale sub-target eviction when an account disappears.
	cpaAdapter.snaps = cpaAdapter.snaps[:1]
	if err := tm.SnapshotOnce(context.Background(), now.Add(time.Minute)); err != nil {
		t.Fatalf("SnapshotOnce 2: %v", err)
	}
	targets2, err := tm.ListTargets(context.Background(), now.Add(time.Minute))
	if err != nil {
		t.Fatalf("ListTargets 2: %v", err)
	}
	for _, tg := range targets2 {
		if tg.TargetID == "cliproxyapi:expired-1" {
			t.Fatalf("stale sub-target expired-1 was not evicted")
		}
	}

	// Verify POST /api/targets/refresh triggers adapter collection.
	rem50 := 50.0
	cpaAdapter.snaps[0].RemainingPct = &rem50
	srv := NewHTTPServer(cfg, nil, tm, nil, "test")
	req := httptest.NewRequest(http.MethodPost, "/api/targets/refresh", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/targets/refresh status = %d", rec.Code)
	}
	var payload struct {
		Targets []TargetSummary `json:"targets"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode refresh response: %v", err)
	}
	foundUpdated := false
	for _, tg := range payload.Targets {
		if tg.TargetID == "cliproxyapi:codex-1" && tg.RemainingPct != nil && *tg.RemainingPct == 50 {
			foundUpdated = true
		}
	}
	if !foundUpdated {
		t.Fatalf("expected refreshed remaining_pct=50 for codex-1, got %+v", payload.Targets)
	}
}
