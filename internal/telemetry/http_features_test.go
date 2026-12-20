package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/arhammahajan/router/internal/config"
)

func TestHTTPScopedViewerAuth(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "telemetry.db")
	st, err := OpenStore(dbPath)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer st.Close()

	keyA := "sk-client-alpha-1234567890"
	keyB := "sk-client-beta-0987654321"
	idA := config.KeyFingerprint(keyA)
	idB := config.KeyFingerprint(keyB)
	now := time.Now().UTC()

	if err := st.InsertBatch(context.Background(), []RequestRecord{
		{
			ID: "req-a", TS: now.Add(-2 * time.Minute).UnixMilli(),
			Model: "claude-sonnet-5-5", Provider: "cliproxyapi", AccountID: "cliproxyapi",
			Status: 200, APIKeyID: idA, APIKeyLabel: "Team Alpha",
			InputTokens: 1000, OutputTokens: 200, CostUSD: 0.01,
		},
		{
			ID: "req-b", TS: now.Add(-1 * time.Minute).UnixMilli(),
			Model: "gpt-5", Provider: "openai", AccountID: "openai",
			Status: 200, APIKeyID: idB, APIKeyLabel: "Team Beta",
			InputTokens: 2000, OutputTokens: 400, CostUSD: 0.02,
		},
	}); err != nil {
		t.Fatalf("InsertBatch: %v", err)
	}

	cfg := &config.TelemetryConfig{
		DBPath:   dbPath,
		AdminKey: "super-secret-admin-key",
		Currency: "USD",
		KeyLabels: map[string]string{
			idA: "Team Alpha",
			idB: "Team Beta",
		},
	}
	rec := NewRecorder(st, NewPricer(nil))
	defer rec.Close(context.Background())
	tm := NewTargetManager(st, rec, cfg, nil)
	srv := NewHTTPServer(cfg, rec, tm, nil, "test")
	srv.SetClientAPIKeys([]string{keyA, keyB})
	h := srv.Handler()

	// Unauthenticated request to /api/overview -> 401
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/overview", nil))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthed overview = %d, want 401", w.Code)
	}

	// Login with client key A -> viewer session cookie
	loginBody := bytes.NewBufferString(`{"key":"` + keyA + `"}`)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/auth/login", loginBody))
	if w.Code != http.StatusOK {
		t.Fatalf("viewer login status = %d, body=%s", w.Code, w.Body.String())
	}
	var loginResp struct {
		Authenticated bool   `json:"authenticated"`
		Role          string `json:"role"`
		ScopedID      string `json:"scoped_api_key_id"`
		ScopedLabel   string `json:"scoped_api_key_label"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &loginResp); err != nil {
		t.Fatalf("decode login: %v", err)
	}
	if !loginResp.Authenticated || loginResp.Role != "viewer" || loginResp.ScopedID != idA || loginResp.ScopedLabel != "Team Alpha" {
		t.Fatalf("unexpected login response: %+v", loginResp)
	}
	cookies := w.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatalf("expected session cookie")
	}

	// Viewer attempts to query Team Beta's requests via ?api_key=idB -> forced to Team Alpha only!
	req := httptest.NewRequest(http.MethodGet, "/api/requests?api_key="+idB, nil)
	req.AddCookie(cookies[0])
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("viewer requests status = %d", w.Code)
	}
	var reqResp RequestsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &reqResp); err != nil {
		t.Fatalf("decode requests: %v", err)
	}
	if reqResp.Total != 1 || len(reqResp.Items) != 1 || reqResp.Items[0].ID != "req-a" {
		t.Fatalf("viewer saw wrong requests: total=%d items=%+v", reqResp.Total, reqResp.Items)
	}

	// Viewer CSV export also strictly scoped to Team Alpha.
	req = httptest.NewRequest(http.MethodGet, "/api/export.csv?api_key="+idB, nil)
	req.AddCookie(cookies[0])
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "req-a") || strings.Contains(w.Body.String(), "req-b") {
		t.Fatalf("viewer CSV leak: status=%d body=%s", w.Code, w.Body.String())
	}

	// Viewer forbidden from admin routes (targets, pricing, system/db) -> 403
	for _, ep := range []struct{ method, path string }{
		{http.MethodGet, "/api/targets"},
		{http.MethodGet, "/api/pricing"},
		{http.MethodGet, "/api/system/db"},
		{http.MethodPost, "/api/system/backups"},
	} {
		req := httptest.NewRequest(ep.method, ep.path, nil)
		req.AddCookie(cookies[0])
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusForbidden {
			t.Fatalf("viewer %s %s = %d, want 403", ep.method, ep.path, w.Code)
		}
	}

	// Admin bearer key sees both requests and can access admin routes.
	req = httptest.NewRequest(http.MethodGet, "/api/requests", nil)
	req.Header.Set("Authorization", "Bearer super-secret-admin-key")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("admin requests = %d", w.Code)
	}
	var adminReqs RequestsResponse
	_ = json.Unmarshal(w.Body.Bytes(), &adminReqs)
	if adminReqs.Total != 2 {
		t.Fatalf("admin requests total = %d, want 2", adminReqs.Total)
	}
}

func TestHTTPPricingSyncRepriceDeleteAndBackups(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "telemetry.db")
	st, err := OpenStore(dbPath)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer st.Close()

	now := time.Now().UTC()
	if err := st.InsertBatch(context.Background(), []RequestRecord{
		{
			ID: "r1", TS: now.Add(-1 * time.Minute).UnixMilli(),
			Model: "opencode-go/my-custom-model", Provider: "cliproxyapi", AccountID: "cliproxyapi",
			Status: 200, InputTokens: 1_000_000, OutputTokens: 1_000_000, CostUSD: 0.0,
		},
	}); err != nil {
		t.Fatalf("InsertBatch: %v", err)
	}

	// Fake OpenRouter server
	orSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"acme/synced-model","pricing":{"prompt":"0.000002","completion":"0.000008"}}]}`))
	}))
	defer orSrv.Close()

	cfg := &config.TelemetryConfig{DBPath: dbPath, Currency: "USD", RetentionDays: 90, BackupKeep: 5}
	rec := NewRecorder(st, NewPricer(nil))
	defer rec.Close(context.Background())
	tm := NewTargetManager(st, rec, cfg, nil)
	srv := NewHTTPServer(cfg, rec, tm, nil, "test")
	h := srv.Handler()

	// 1. Upsert pricing override for custom model
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/api/pricing", bytes.NewBufferString(`{"model_pattern":"my-custom-model","rate":{"input_per_m":2.0,"output_per_m":10.0}}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("PUT /api/pricing = %d: %s", w.Code, w.Body.String())
	}

	// 2. Reprice historical requests
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/pricing/reprice", bytes.NewBufferString(`{"model_pattern":"my-custom-model"}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("POST /api/pricing/reprice = %d: %s", w.Code, w.Body.String())
	}
	var repr struct {
		Updated int64 `json:"updated"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &repr)
	if repr.Updated != 1 {
		t.Fatalf("reprice updated = %d, want 1", repr.Updated)
	}

	// 3. Sync from fake OpenRouter URL
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/pricing/sync", bytes.NewBufferString(`{"url":"`+orSrv.URL+`"}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("POST /api/pricing/sync = %d: %s", w.Code, w.Body.String())
	}

	// 4. Delete pricing override
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/api/pricing?model_pattern=my-custom-model", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("DELETE /api/pricing = %d: %s", w.Code, w.Body.String())
	}

	// 5. Create backup and download it
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/system/backups", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("POST /api/system/backups = %d: %s", w.Code, w.Body.String())
	}
	var bkResp struct {
		Backup BackupInfo `json:"backup"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &bkResp)
	if bkResp.Backup.Name == "" || bkResp.Backup.SizeBytes <= 0 {
		t.Fatalf("unexpected backup response: %+v", bkResp)
	}

	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/system/backups/"+bkResp.Backup.Name, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET backup download = %d", w.Code)
	}
	if !bytes.HasPrefix(w.Body.Bytes(), []byte("SQLite format 3\x00")) {
		t.Fatalf("downloaded backup does not start with SQLite header")
	}

	// 6. GET /api/system/db shows stats and backup list
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/system/db", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/system/db = %d", w.Code)
	}
	var dbResp struct {
		Stats  DBStats      `json:"stats"`
		Backup BackupStatus `json:"backup"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &dbResp)
	if dbResp.Stats.RequestCount != 1 || len(dbResp.Backup.Backups) != 1 {
		t.Fatalf("unexpected system/db response: %+v", dbResp)
	}
}

func TestRecorderAttributeAccountBidirectional(t *testing.T) {
	st, err := OpenStore(filepath.Join(t.TempDir(), "telemetry.db"))
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer st.Close()

	rec := NewRecorder(st, NewPricer(nil))
	defer rec.Close(context.Background())

	now := time.Now().UTC()
	// Case 1: Attribution arrives BEFORE Record
	rec.AttributeAccount("cliproxyapi", "deepseek-v4.1-flash", "opencode-go/deepseek-v4.1-flash", "cliproxyapi:acct-before", now)
	rec.Record(RequestRecord{
		ID: "rec-before", TS: now.Add(50 * time.Millisecond).UnixMilli(),
		Model: "claude-sonnet-5-5", RequestedModel: "opencode-go/deepseek-v4.1-flash",
		Provider: "cliproxyapi", Status: 200,
	})

	// Case 2: Record arrives BEFORE Attribution
	rec.Record(RequestRecord{
		ID: "rec-after", TS: now.Add(200 * time.Millisecond).UnixMilli(),
		Model: "gpt-5", RequestedModel: "gpt-5",
		Provider: "cliproxyapi", Status: 200,
	})
	rec.AttributeAccount("cliproxyapi", "gpt-5", "", "cliproxyapi:acct-after", now.Add(250*time.Millisecond))

	if err := rec.Flush(context.Background()); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	resp, err := st.QueryRequests(context.Background(), "24h", 0, QueryFilter{Limit: 10}, now.Add(time.Minute))
	if err != nil {
		t.Fatalf("QueryRequests: %v", err)
	}
	got := map[string]string{}
	for _, it := range resp.Items {
		got[it.ID] = it.AccountID
	}
	if got["rec-before"] != "cliproxyapi:acct-before" {
		t.Fatalf("rec-before account_id = %q, want cliproxyapi:acct-before", got["rec-before"])
	}
	if got["rec-after"] != "cliproxyapi:acct-after" {
		t.Fatalf("rec-after account_id = %q, want cliproxyapi:acct-after", got["rec-after"])
	}
}
