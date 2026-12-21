package telemetry

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/arhammahajan/router/internal/config"
)

func TestSessionKeyHashingAndDomainSeparation(t *testing.T) {
	if got := SessionKey("anth", ""); got != "" {
		t.Fatalf("empty session ID must return empty key, got %q", got)
	}
	rawID := "claude-session-secret-019283"
	k1 := SessionKey("anth", rawID)
	k2 := SessionKey("anth", rawID)
	if k1 != k2 {
		t.Fatalf("SessionKey not stable: %q != %q", k1, k2)
	}
	if len(k1) != 16 {
		t.Fatalf("SessionKey len = %d, want 16 (%q)", len(k1), k1)
	}
	for _, ch := range k1 {
		if !((ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f')) {
			t.Fatalf("SessionKey not lowercase hex: %q", k1)
		}
	}
	if strings.Contains(k1, rawID) {
		t.Fatalf("SessionKey must not contain raw ID: %q", k1)
	}
	// Provider namespacing: different providers yield different keys.
	if kOtherProv := SessionKey("openai", rawID); kOtherProv == k1 {
		t.Fatalf("SessionKey must be provider-namespaced, both returned %q", k1)
	}
	// Different session IDs on same provider yield different keys.
	if kOtherSess := SessionKey("anth", "claude-session-secret-999999"); kOtherSess == k1 {
		t.Fatalf("SessionKey collision across distinct IDs: %q", k1)
	}
	// Domain separation from router:prompt_cache_key:v1 (rtr-pck-).
	pckHash := sha256.New()
	_, _ = pckHash.Write([]byte("router:prompt_cache_key:v1\x00"))
	_, _ = pckHash.Write([]byte("anth"))
	_, _ = pckHash.Write([]byte{0})
	_, _ = pckHash.Write([]byte(rawID))
	pckHex := hex.EncodeToString(pckHash.Sum(nil))
	if strings.HasPrefix(pckHex, k1) || strings.Contains(pckHex, k1) {
		t.Fatalf("telemetry SessionKey %q overlaps with prompt_cache_key hash %q", k1, pckHex)
	}
}

func TestStoreMigrationAddsSessionColumnsOnOldDB(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "old-telemetry.db")
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open old db: %v", err)
	}
	// Minimal pre-session requests schema matching an older router version.
	_, err = rawDB.Exec(`
		CREATE TABLE requests (
			id TEXT PRIMARY KEY,
			ts INTEGER NOT NULL,
			model TEXT NOT NULL,
			requested_model TEXT NOT NULL DEFAULT '',
			provider TEXT NOT NULL,
			provider_kind TEXT NOT NULL DEFAULT '',
			account_id TEXT NOT NULL DEFAULT '',
			ingress TEXT NOT NULL,
			upstream TEXT NOT NULL,
			endpoint TEXT NOT NULL DEFAULT '',
			transport TEXT NOT NULL DEFAULT 'http',
			stream INTEGER NOT NULL DEFAULT 0,
			status INTEGER NOT NULL,
			error_class TEXT NOT NULL DEFAULT '',
			error_detail TEXT NOT NULL DEFAULT '',
			retries INTEGER NOT NULL DEFAULT 0,
			retried_on TEXT NOT NULL DEFAULT '',
			api_key_id TEXT NOT NULL DEFAULT '',
			api_key_label TEXT NOT NULL DEFAULT '',
			client_name TEXT NOT NULL DEFAULT '',
			effort TEXT NOT NULL DEFAULT '',
			service_tier TEXT NOT NULL DEFAULT '',
			routing_ms INTEGER NOT NULL DEFAULT 0,
			connect_ms INTEGER NOT NULL DEFAULT 0,
			ttft_ms INTEGER NOT NULL DEFAULT 0,
			duration_ms INTEGER NOT NULL DEFAULT 0,
			input_tokens INTEGER NOT NULL DEFAULT 0,
			cache_read_tokens INTEGER NOT NULL DEFAULT 0,
			cache_write_tokens INTEGER NOT NULL DEFAULT 0,
			output_tokens INTEGER NOT NULL DEFAULT 0,
			reasoning_tokens INTEGER NOT NULL DEFAULT 0,
			cost_usd REAL NOT NULL DEFAULT 0.0
		);
		INSERT INTO requests (id, ts, model, provider, ingress, upstream, status, input_tokens, cache_read_tokens)
		VALUES ('old-req-1', 1700000000000, 'gpt-4o', 'openai', 'openai-chat', 'openai-chat', 200, 1000, 400);
	`)
	if err != nil {
		t.Fatalf("seed old db: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close old db: %v", err)
	}

	st, err := OpenStore(dbPath)
	if err != nil {
		t.Fatalf("OpenStore migration failed: %v", err)
	}
	defer st.Close()

	// Verify session_key index was created after migration.
	var idxName string
	if err := st.DB().QueryRow(`SELECT name FROM sqlite_master WHERE type='index' AND name='idx_requests_session_ts'`).Scan(&idxName); err != nil {
		t.Fatalf("expected idx_requests_session_ts after migration: %v", err)
	}

	// Insert a new row with session metadata alongside the migrated old row.
	sessKey := SessionKey("openai", "migrated-sess-1")
	now := time.UnixMilli(1700000060000).UTC()
	if err := st.InsertBatch(context.Background(), []RequestRecord{
		{
			ID: "new-req-2", TS: now.UnixMilli(),
			Model: "gpt-4o", Provider: "openai", Ingress: "openai-chat", Upstream: "openai-chat",
			Status: 200, InputTokens: 1000, CacheReadTokens: 800,
			SessionKey: sessKey, SessionSource: SessionSourceHeaderNative,
		},
	}); err != nil {
		t.Fatalf("InsertBatch after migration: %v", err)
	}

	resp, err := st.QueryCacheMetrics(context.Background(), "24h", now.Add(time.Minute).UnixMilli(), QueryFilter{}, 10, now)
	if err != nil {
		t.Fatalf("QueryCacheMetrics on migrated DB: %v", err)
	}
	if resp.Summary.Requests != 2 || resp.Summary.UsageRequests != 2 {
		t.Fatalf("unexpected migrated counts: %+v", resp.Summary)
	}
	if resp.Summary.DistinctSessions != 1 || len(resp.BySession) != 1 || resp.BySession[0].SessionKey != sessKey {
		t.Fatalf("unexpected migrated sessions: %+v", resp.BySession)
	}
}

func TestCacheHitRatioDialectNormalizationAndZeroTokens(t *testing.T) {
	cases := []struct {
		name       string
		rec        RequestRecord
		wantPrompt int64
		wantRatio  float64
		wantOK     bool
	}{
		{
			// Anthropic: uncached=500, cache_read=1500, cache_write=250.
			// Capture normalizes InputTokens = uncached + cache_read = 2000.
			// Total prompt tokens = 2000 + 250 = 2250 (never double-counts 1500).
			name: "anthropic-warm-with-write",
			rec: RequestRecord{
				InputTokens: 2000, CacheReadTokens: 1500, CacheWriteTokens: 250,
			},
			wantPrompt: 2250,
			wantRatio:  1500.0 / 2250.0,
			wantOK:     true,
		},
		{
			// Anthropic cold turn: uncached=100, cache_read=0, cache_write=2000.
			name: "anthropic-cold-write-only",
			rec: RequestRecord{
				InputTokens: 100, CacheReadTokens: 0, CacheWriteTokens: 2000,
			},
			wantPrompt: 2100,
			wantRatio:  0,
			wantOK:     true,
		},
		{
			// OpenAI Chat: prompt_tokens=1000 already includes cached_tokens=600.
			name: "openai-chat",
			rec: RequestRecord{
				InputTokens: 1000, CacheReadTokens: 600,
			},
			wantPrompt: 1000,
			wantRatio:  0.6,
			wantOK:     true,
		},
		{
			// OpenAI Responses: input_tokens=800 already includes cached_tokens=300.
			name: "openai-responses",
			rec: RequestRecord{
				InputTokens: 800, CacheReadTokens: 300,
			},
			wantPrompt: 800,
			wantRatio:  0.375,
			wantOK:     true,
		},
		{
			// Gemini: promptTokenCount=4000 already includes cachedContentTokenCount=3000.
			name: "gemini",
			rec: RequestRecord{
				InputTokens: 4000, CacheReadTokens: 3000,
			},
			wantPrompt: 4000,
			wantRatio:  0.75,
			wantOK:     true,
		},
		{
			// KB-16 streaming Chat without include_usage or failed request: 0 tokens.
			name:       "zero-tokens-no-usage",
			rec:        RequestRecord{InputTokens: 0, CacheReadTokens: 0, CacheWriteTokens: 0},
			wantPrompt: 0,
			wantRatio:  0,
			wantOK:     false,
		},
		{
			// Defensive bound if a buggy upstream reports cache_read > input_tokens.
			name: "cache-read-exceeds-input-clamped",
			rec: RequestRecord{
				InputTokens: 100, CacheReadTokens: 500,
			},
			wantPrompt: 500,
			wantRatio:  1.0,
			wantOK:     true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.rec.PromptTokens(); got != tc.wantPrompt {
				t.Fatalf("PromptTokens = %d, want %d", got, tc.wantPrompt)
			}
			ratio, ok := tc.rec.CacheHitRatio()
			if ok != tc.wantOK {
				t.Fatalf("CacheHitRatio ok = %v, want %v", ok, tc.wantOK)
			}
			if math.Abs(ratio-tc.wantRatio) > 1e-9 {
				t.Fatalf("CacheHitRatio = %v, want %v", ratio, tc.wantRatio)
			}
		})
	}
}

func TestHTTPCacheMetricsEndpointsAndAggregation(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "telemetry.db")
	st, err := OpenStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	keyA := "sk-viewer-alpha-111111"
	keyB := "sk-viewer-beta-222222"
	idA := config.KeyFingerprint(keyA)
	idB := config.KeyFingerprint(keyB)

	rawSessA := "RAW_SECRET_SESSION_ALPHA_999"
	rawSessB := "RAW_SECRET_SESSION_BETA_888"
	rawSessC := "RAW_SECRET_SESSION_CHARLIE_777"
	hashA := SessionKey("anthropic", rawSessA)
	hashB := SessionKey("openai", rawSessB)
	hashC := SessionKey("anthropic", rawSessC)

	now := time.Now().UTC()
	recs := []RequestRecord{
		// Session A (3 turns on claude-sonnet / anthropic): turn 1 cold write, turns 2 & 3 warm hits.
		{
			ID: "a-1", TS: now.Add(-3 * time.Hour).UnixMilli(),
			Model: "claude-sonnet-4-5", Provider: "anthropic", ProviderKind: "generic",
			Ingress: "openai-chat", Upstream: "anthropic", Status: 200, APIKeyID: idA,
			PromptCacheHint: "anthropic_breakpoints",
			SessionKey:      hashA, SessionSource: SessionSourceHeaderNative,
			InputTokens: 200, CacheReadTokens: 0, CacheWriteTokens: 1800, OutputTokens: 100,
		},
		{
			ID: "a-2", TS: now.Add(-2 * time.Hour).UnixMilli(),
			Model: "claude-sonnet-4-5", Provider: "anthropic", ProviderKind: "generic",
			Ingress: "openai-chat", Upstream: "anthropic", Status: 200, APIKeyID: idA,
			PromptCacheHint: "anthropic_breakpoints",
			SessionKey:      hashA, SessionSource: SessionSourceHeaderNative,
			InputTokens: 2200, CacheReadTokens: 1800, CacheWriteTokens: 200, OutputTokens: 120,
		},
		{
			ID: "a-3", TS: now.Add(-1 * time.Hour).UnixMilli(),
			Model: "claude-sonnet-4-5", Provider: "anthropic", ProviderKind: "generic",
			Ingress: "openai-chat", Upstream: "anthropic", Status: 200, APIKeyID: idA,
			PromptCacheHint: "anthropic_breakpoints",
			SessionKey:      hashA, SessionSource: SessionSourceHeaderNative,
			InputTokens: 2500, CacheReadTokens: 2000, CacheWriteTokens: 0, OutputTokens: 80,
		},
		// Session B (2 turns on gpt-5 / openai): neither hits cache (subsequent_turns_hit_cache = false).
		{
			ID: "b-1", TS: now.Add(-90 * time.Minute).UnixMilli(),
			Model: "gpt-5", Provider: "openai", ProviderKind: "generic",
			Ingress: "openai-responses", Upstream: "openai-responses", Status: 200, APIKeyID: idA,
			PromptCacheHint: "openai_prefix_key",
			SessionKey:      hashB, SessionSource: SessionSourceBodyPromptCacheKey,
			InputTokens: 1000, CacheReadTokens: 0, OutputTokens: 50,
		},
		{
			ID: "b-2", TS: now.Add(-80 * time.Minute).UnixMilli(),
			Model: "gpt-5", Provider: "openai", ProviderKind: "generic",
			Ingress: "openai-responses", Upstream: "openai-responses", Status: 200, APIKeyID: idA,
			PromptCacheHint: "openai_prefix_key",
			SessionKey:      hashB, SessionSource: SessionSourceBodyPromptCacheKey,
			InputTokens: 1000, CacheReadTokens: 0, OutputTokens: 60,
		},
		// Session C (2 turns, sticky fallback on anthropic): turn 1 fallback, turn 2 sticky_pin hit.
		{
			ID: "c-1", TS: now.Add(-50 * time.Minute).UnixMilli(),
			Model: "claude-sonnet-4-5", Provider: "anthropic", ProviderKind: "generic",
			Ingress: "anthropic", Upstream: "anthropic", Status: 200, APIKeyID: idA,
			AttemptCount: 2, FallbackFrom: "primary-model",
			FallbackChain: "primary-model;status=429;class=rate_limit, claude-sonnet-4-5;status=200",
			SessionKey:    hashC, SessionSource: SessionSourceHeaderDestination,
			InputTokens: 500, CacheReadTokens: 0, CacheWriteTokens: 1500, OutputTokens: 90,
		},
		{
			ID: "c-2", TS: now.Add(-40 * time.Minute).UnixMilli(),
			Model: "claude-sonnet-4-5", Provider: "anthropic", ProviderKind: "generic",
			Ingress: "anthropic", Upstream: "anthropic", Status: 200, APIKeyID: idA,
			AttemptCount: 1, FallbackFrom: "primary-model",
			FallbackChain: "claude-sonnet-4-5;status=200;sticky=1",
			SessionKey:    hashC, SessionSource: SessionSourceHeaderDestination,
			InputTokens: 2000, CacheReadTokens: 1500, CacheWriteTokens: 0, OutputTokens: 90,
		},
		// Zero-token row (KB-16 streaming Chat without include_usage): excluded from denominators!
		{
			ID: "z-1", TS: now.Add(-30 * time.Minute).UnixMilli(),
			Model: "gpt-5", Provider: "openai", ProviderKind: "generic",
			Ingress: "openai-chat", Upstream: "openai-chat", Stream: true, Status: 200, APIKeyID: idA,
			InputTokens: 0, CacheReadTokens: 0, CacheWriteTokens: 0, OutputTokens: 0,
		},
		// Other viewer (keyB) row: must not leak to keyA viewer.
		{
			ID: "other-1", TS: now.Add(-20 * time.Minute).UnixMilli(),
			Model: "gemini-2.5-pro", Provider: "gemini", ProviderKind: "generic",
			Ingress: "gemini", Upstream: "gemini", Status: 200, APIKeyID: idB,
			InputTokens: 4000, CacheReadTokens: 3000, OutputTokens: 100,
		},
		// Outside 7d window (10 days ago): only appears in range=30d.
		{
			ID: "old-10d", TS: now.Add(-10 * 24 * time.Hour).UnixMilli(),
			Model: "gpt-5", Provider: "openai", ProviderKind: "generic",
			Ingress: "openai-chat", Upstream: "openai-chat", Status: 200, APIKeyID: idA,
			InputTokens: 10000, CacheReadTokens: 9000, OutputTokens: 100,
		},
	}
	if err := st.InsertBatch(context.Background(), recs); err != nil {
		t.Fatal(err)
	}

	cfg := &config.TelemetryConfig{
		DBPath:   dbPath,
		AdminKey: "admin-key",
		Currency: "USD",
	}
	rec := NewRecorder(st, NewPricer(nil))
	defer rec.Close(context.Background())
	srv := NewHTTPServer(cfg, rec, nil, nil, "test")
	srv.SetClientAPIKeys([]string{keyA, keyB})
	h := srv.Handler()

	doAdminGet := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer admin-key")
		rw := httptest.NewRecorder()
		h.ServeHTTP(rw, req)
		return rw
	}

	// 1. GET /api/cache?range=7d&limit=2 (admin sees 9 in-window rows: 8 usage + 1 no-usage)
	w := doAdminGet("/api/cache?range=7d&limit=2")
	if w.Code != 200 {
		t.Fatalf("GET /api/cache status=%d body=%s", w.Code, w.Body.String())
	}
	bodyStr := w.Body.String()
	for _, secret := range []string{rawSessA, rawSessB, rawSessC} {
		if strings.Contains(bodyStr, secret) {
			t.Fatalf("API output leaked raw session ID %q", secret)
		}
	}
	var full CacheMetricsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &full); err != nil {
		t.Fatal(err)
	}
	if full.Summary.Requests != 9 || full.Summary.UsageRequests != 8 || full.Summary.NoUsageRequests != 1 {
		t.Fatalf("summary counts wrong: %+v", full.Summary)
	}
	// Total prompt tokens in 7d:
	// a-1(2000) + a-2(2400) + a-3(2500) + b-1(1000) + b-2(1000) + c-1(2000) + c-2(2000) + other-1(4000) = 16900
	// Total cache_read: 0 + 1800 + 2000 + 0 + 0 + 0 + 1500 + 3000 = 8300
	if full.Summary.PromptTokens != 16900 || full.Summary.CacheReadTokens != 8300 {
		t.Fatalf("summary tokens wrong: prompt=%d read=%d", full.Summary.PromptTokens, full.Summary.CacheReadTokens)
	}
	wantRatio := 8300.0 / 16900.0
	if math.Abs(full.Summary.CacheHitRatio-wantRatio) > 1e-9 {
		t.Fatalf("summary ratio = %v, want %v", full.Summary.CacheHitRatio, wantRatio)
	}
	if full.TotalSessions != 3 || len(full.BySession) != 2 {
		t.Fatalf("limit=2 session paging wrong: total=%d len=%d", full.TotalSessions, len(full.BySession))
	}
	if full.Summary.MultiTurnSessions != 3 || full.Summary.SessionsWithSubsequentHit != 2 {
		t.Fatalf("multi-turn session stats wrong: %+v", full.Summary)
	}
	// Top session must be hashA (3 requests).
	topSess := full.BySession[0]
	if topSess.SessionKey != hashA || topSess.Requests != 3 || !topSess.SubsequentTurnsHitCache {
		t.Fatalf("top session wrong: %+v", topSess)
	}
	// Session A subsequent turns: a-2 (read=1800, prompt=2400) + a-3 (read=2000, prompt=2500) => 3800 / 4900
	if topSess.SubsequentTurns != 2 || topSess.SubsequentHitTurns != 2 || math.Abs(topSess.SubsequentHitRatio-(3800.0/4900.0)) > 1e-9 {
		t.Fatalf("top session subsequent metrics wrong: %+v", topSess)
	}
	if topSess.FirstSeenMS != recs[0].TS || topSess.LastSeenMS != recs[2].TS {
		t.Fatalf("session first/last seen wrong: first=%d last=%d", topSess.FirstSeenMS, topSess.LastSeenMS)
	}

	// Verify routing-mode and hint breakdowns exist.
	modes := map[string]CacheBucketRow{}
	for _, b := range full.ByRoutingMode {
		modes[b.Key] = b
	}
	if modes["fallback"].Requests != 1 || modes["sticky_pin"].Requests != 1 || modes["direct"].Requests != 7 {
		t.Fatalf("by_routing_mode wrong: %+v", modes)
	}
	hints := map[string]CacheBucketRow{}
	for _, b := range full.ByHint {
		hints[b.Key] = b
	}
	if hints["anthropic_breakpoints"].Requests != 3 || hints["openai_prefix_key"].Requests != 2 || hints["none"].Requests != 4 {
		t.Fatalf("by_hint wrong: %+v", hints)
	}

	// 2. GET /api/cache/sessions?range=7d&limit=10 -> check Session B miss and Session C sticky_used
	w = doAdminGet("/api/cache/sessions?range=7d&limit=10")
	if w.Code != 200 {
		t.Fatalf("GET /api/cache/sessions status=%d", w.Code)
	}
	var sr CacheSessionsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &sr); err != nil {
		t.Fatal(err)
	}
	byKey := map[string]CacheSessionRow{}
	for _, s := range sr.Sessions {
		byKey[s.SessionKey] = s
	}
	if byKey[hashB].SubsequentTurnsHitCache || byKey[hashB].SubsequentTurns != 1 || byKey[hashB].SubsequentHitTurns != 0 {
		t.Fatalf("session B should show subsequent miss: %+v", byKey[hashB])
	}
	if !byKey[hashC].StickyUsed || byKey[hashC].FallbackRequests != 2 || !byKey[hashC].SubsequentTurnsHitCache {
		t.Fatalf("session C sticky/fallback metrics wrong: %+v", byKey[hashC])
	}

	// 3. GET /api/cache/routes?range=30d includes the 10-day-old row
	w = doAdminGet("/api/cache/routes?range=30d")
	if w.Code != 200 {
		t.Fatalf("GET /api/cache/routes status=%d", w.Code)
	}
	var rr CacheRoutesResponse
	if err := json.Unmarshal(w.Body.Bytes(), &rr); err != nil {
		t.Fatal(err)
	}
	if rr.Summary.Requests != 10 {
		t.Fatalf("30d requests = %d, want 10", rr.Summary.Requests)
	}

	// 4. Scoped viewer only sees keyA rows (never keyB's gemini row)
	req := httptest.NewRequest(http.MethodGet, "/api/cache?range=7d&api_key="+idB, nil)
	req.Header.Set("Authorization", "Bearer "+keyA)
	vw := httptest.NewRecorder()
	h.ServeHTTP(vw, req)
	if vw.Code != 200 {
		t.Fatalf("viewer /api/cache status=%d", vw.Code)
	}
	var viewerResp CacheMetricsResponse
	if err := json.Unmarshal(vw.Body.Bytes(), &viewerResp); err != nil {
		t.Fatal(err)
	}
	if viewerResp.Summary.Requests != 8 {
		t.Fatalf("viewer saw %d requests, want 8 (keyA only)", viewerResp.Summary.Requests)
	}
	for _, route := range viewerResp.ByRoute {
		if route.Provider == "gemini" {
			t.Fatalf("viewer leak: saw keyB gemini route %+v", route)
		}
	}

	// 5. GET /api/requests?session_key=<hashA> filters cleanly to Session A's 3 turns
	w = doAdminGet("/api/requests?range=7d&session_key=" + hashA)
	if w.Code != 200 {
		t.Fatalf("GET /api/requests?session_key status=%d", w.Code)
	}
	var reqList RequestsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &reqList); err != nil {
		t.Fatal(err)
	}
	if reqList.Total != 3 {
		t.Fatalf("session_key filter total = %d, want 3", reqList.Total)
	}

	// 6. Privacy check on the SQLite DB file on disk.
	rawBytes, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{rawSessA, rawSessB, rawSessC} {
		if strings.Contains(string(rawBytes), secret) {
			t.Fatalf("SQLite file leaked raw session ID %q", secret)
		}
	}
}
