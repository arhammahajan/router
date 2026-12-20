package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/arhammahajan/router/internal/config"
)

func TestHTTPServerEndToEnd(t *testing.T) {
	st, err := OpenStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := &config.TelemetryConfig{
		DBPath:                  ":memory:",
		Listen:                  "127.0.0.1:4001",
		AdminKey:                "admin-secret",
		RetentionDays:           90,
		SnapshotIntervalSeconds: 0,
		Currency:                "USD",
		Budgets: map[string]config.ProviderBudget{
			"cliproxyapi": {Window: "weekly", LimitUSD: 100.0, Priority: 1},
		},
	}
	pricer := NewPricer(nil)
	rec := NewRecorder(st, pricer)
	defer rec.Close(context.Background())

	now := time.Now().UTC()
	// Seed multi-provider records: cliproxyapi, bifrost, llama_cpp, custom generic
	rec.Record(RequestRecord{
		TS:               now.Add(-2 * time.Hour).UnixMilli(),
		Model:            "opencode-go/claude-sonnet-4-5",
		Provider:         "cliproxyapi",
		ProviderKind:     "cliproxyapi",
		Ingress:          "anthropic",
		Upstream:         "anthropic",
		Endpoint:         "/v1/messages",
		Stream:           true,
		Status:           200,
		APIKeyID:         "abc123def456",
		APIKeyLabel:      "laptop",
		ClientName:       "claude-code 1.0",
		Effort:           "high",
		RoutingMS:        3,
		ConnectMS:        22,
		TTFTMS:           400,
		DurationMS:       2400,
		InputTokens:      50000,
		CacheReadTokens:  40000,
		CacheWriteTokens: 2000,
		OutputTokens:     1000,
		ReasoningTokens:  200,
	})
	rec.Record(RequestRecord{
		TS:           now.Add(-1 * time.Hour).UnixMilli(),
		Model:        "gpt-4o",
		Provider:     "bifrost",
		ProviderKind: "bifrost",
		Ingress:      "openai-responses",
		Upstream:     "openai-responses",
		Endpoint:     "/v1/responses",
		Stream:       true,
		Status:       429,
		ErrorClass:   ErrClassRateLimit,
		ErrorDetail:  "Upstream rate limit",
		APIKeyID:     "abc123def456",
		APIKeyLabel:  "laptop",
		DurationMS:   180,
	})
	rec.Record(RequestRecord{
		TS:           now.Add(-30 * time.Minute).UnixMilli(),
		Model:        "qwen3-coder",
		Provider:     "llama_cpp",
		ProviderKind: "llama_cpp",
		Ingress:      "openai-chat",
		Upstream:     "openai-chat",
		Endpoint:     "/v1/chat/completions",
		Stream:       true,
		Status:       200,
		APIKeyID:     "abc123def456",
		APIKeyLabel:  "laptop",
		TTFTMS:       120,
		DurationMS:   1120,
		InputTokens:  8000,
		OutputTokens: 500,
	})
	rec.ObserveRateLimit(RateLimitObservation{
		Provider:          "bifrost",
		ObservedAt:        now,
		LimitRequests:     100,
		RemainingRequests: 75,
		ResetRequestsAt:   now.Add(45 * time.Second),
	})
	if err := rec.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}

	tm := NewTargetManager(st, rec, cfg, func() []ProviderInfo {
		return []ProviderInfo{
			{Name: "cliproxyapi", Kind: "cliproxyapi", Reachable: true, ReachKnown: true, EnabledRoutes: 12},
			{Name: "bifrost", Kind: "bifrost", Reachable: true, ReachKnown: true, EnabledRoutes: 6},
			{Name: "llama_cpp", Kind: "llama_cpp", Reachable: true, ReachKnown: true, EnabledRoutes: 2},
			{Name: "custom_idle", Kind: "generic", Reachable: true, ReachKnown: false, EnabledRoutes: 1},
		}
	})
	srv := NewHTTPServer(cfg, rec, tm, nil, "test-1.0")
	h := srv.Handler()

	// 1. Unauthenticated /api/overview must be rejected with 401
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/overview?range=7d", nil))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without auth, got %d", w.Code)
	}

	// 2. Login issues HttpOnly session cookie
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/auth/login", bytes.NewBufferString(`{"key":"admin-secret"}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("login status = %d, body = %s", w.Code, w.Body.String())
	}
	cookies := w.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatal("expected session cookie on login")
	}
	cookie := cookies[0]

	doGet := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.AddCookie(cookie)
		rw := httptest.NewRecorder()
		h.ServeHTTP(rw, req)
		return rw
	}

	// 3. Overview
	w = doGet("/api/overview?range=7d")
	if w.Code != 200 {
		t.Fatalf("overview status = %d body = %s", w.Code, w.Body.String())
	}
	var ov OverviewResponse
	if err := json.Unmarshal(w.Body.Bytes(), &ov); err != nil {
		t.Fatal(err)
	}
	if ov.Summary.Requests != 3 || ov.Summary.Failed != 1 {
		t.Fatalf("overview summary wrong: %+v", ov.Summary)
	}
	if len(ov.ProvidersShare) < 4 {
		t.Fatalf("expected all 4 providers (including idle) in share: %+v", ov.ProvidersShare)
	}

	// 4. Requests with filters
	w = doGet("/api/requests?range=7d&status=errors")
	if w.Code != 200 {
		t.Fatalf("requests status = %d", w.Code)
	}
	var rr RequestsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &rr); err != nil {
		t.Fatal(err)
	}
	if rr.Total != 1 || rr.SuccessCount != 2 || rr.ErrorCount != 1 {
		t.Fatalf("requests counts wrong: %+v", rr)
	}

	// 5. Analytics across all group_by dimensions
	for _, grp := range []string{"model", "provider", "account", "api_key"} {
		w = doGet("/api/analytics?range=7d&group_by=" + grp)
		if w.Code != 200 {
			t.Fatalf("analytics %s status = %d", grp, w.Code)
		}
		var ar AnalyticsResponse
		if err := json.Unmarshal(w.Body.Bytes(), &ar); err != nil {
			t.Fatal(err)
		}
		if len(ar.Breakdown) == 0 {
			t.Fatalf("analytics %s empty breakdown", grp)
		}
	}

	// 6. Targets & detail (provider-invariant!)
	w = doGet("/api/targets")
	if w.Code != 200 {
		t.Fatalf("targets status = %d", w.Code)
	}
	var tr struct {
		Total   int             `json:"total"`
		Targets []TargetSummary `json:"targets"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &tr); err != nil {
		t.Fatal(err)
	}
	if tr.Total != 4 {
		t.Fatalf("targets total = %d, want 4", tr.Total)
	}

	// Detail for budgeted cliproxyapi and rate-limited bifrost and local llama_cpp
	for _, tid := range []string{"cliproxyapi", "bifrost", "llama_cpp", "custom_idle"} {
		w = doGet("/api/targets/" + tid)
		if w.Code != 200 {
			t.Fatalf("target detail %s status = %d body = %s", tid, w.Code, w.Body.String())
		}
	}

	// 7. Update settings on any provider via PATCH
	patchReq := httptest.NewRequest(http.MethodPatch, "/api/targets/llama_cpp/settings",
		bytes.NewBufferString(`{"priority":2,"alert_below_pct":15,"custom_label":"Studio M3 Max","budget_window":"monthly","budget_limit_usd":0}`))
	patchReq.AddCookie(cookie)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, patchReq)
	if w.Code != 200 {
		t.Fatalf("patch target settings status = %d body = %s", w.Code, w.Body.String())
	}
	var det TargetDetailResponse
	if err := json.Unmarshal(w.Body.Bytes(), &det); err != nil {
		t.Fatal(err)
	}
	if det.Target.Label != "Studio M3 Max" || det.Target.Priority != 2 {
		t.Fatalf("settings not applied: %+v", det.Target)
	}

	// 8. CSV export
	w = doGet("/api/export.csv?range=7d")
	if w.Code != 200 || !strings.Contains(w.Header().Get("Content-Type"), "text/csv") {
		t.Fatalf("csv export failed: status=%d ct=%q", w.Code, w.Header().Get("Content-Type"))
	}
	if !strings.Contains(w.Body.String(), "opencode-go/claude-sonnet-4-5") {
		t.Fatalf("csv missing expected row: %s", w.Body.String())
	}
}
