package server

import (
	"bytes"
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/telemetry"
)

func testTelemetryConfig(t *testing.T, upURL, dialect, dbPath string) *config.Config {
	t.Helper()
	return &config.Config{
		Server: config.Server{
			Host: "127.0.0.1", Port: 4000, AuthMode: "required",
			APIKeys:        []string{"sk-client-secret-9999"},
			MaxBodyBytes:   1 << 20,
			MaxConnections: 16, MaxGenerations: 16,
			HeaderReadTimeout: 5, BodyReadTimeout: 5, WriteTimeout: 5,
		},
		Retry: config.Retry{MaxAttempts: 1, Statuses: []int{429, 503}, BackoffBase: 0.01, BackoffMax: 0.05, Deadline: 10},
		Providers: map[string]*config.Provider{
			"up": {
				Name:           "up",
				Kind:           "generic",
				DefaultDialect: dialect,
				BaseURL:        upURL,
				APIKey:         "up-key",
				Timeout:        10,
			},
		},
		Models: []config.Model{
			{Name: "gpt-4o", Provider: "up", Upstream: "gpt-4o", Dialect: dialect},
		},
		Telemetry: &config.TelemetryConfig{
			DBPath:                  dbPath,
			RetentionDays:           90,
			SnapshotIntervalSeconds: 300,
			Currency:                "USD",
			KeyLabels: map[string]string{
				config.KeyFingerprint("sk-client-secret-9999"): "laptop",
			},
		},
	}
}

func queryAllRequests(t *testing.T, db *sql.DB) []telemetry.RequestRecord {
	t.Helper()
	rows, err := db.Query(`
		SELECT id, ts, model, requested_model, provider, ingress, upstream, endpoint, stream, status,
		       error_class, api_key_id, api_key_label, client_name, effort,
		       routing_ms, connect_ms, ttft_ms, duration_ms,
		       input_tokens, cache_read_tokens, cache_write_tokens, output_tokens, reasoning_tokens, cost_usd
		FROM requests ORDER BY ts ASC`)
	if err != nil {
		t.Fatalf("query requests: %v", err)
	}
	defer rows.Close()
	var out []telemetry.RequestRecord
	for rows.Next() {
		var r telemetry.RequestRecord
		var stream int
		if err := rows.Scan(
			&r.ID, &r.TS, &r.Model, &r.RequestedModel, &r.Provider, &r.Ingress, &r.Upstream, &r.Endpoint, &stream, &r.Status,
			&r.ErrorClass, &r.APIKeyID, &r.APIKeyLabel, &r.ClientName, &r.Effort,
			&r.RoutingMS, &r.ConnectMS, &r.TTFTMS, &r.DurationMS,
			&r.InputTokens, &r.CacheReadTokens, &r.CacheWriteTokens, &r.OutputTokens, &r.ReasoningTokens, &r.CostUSD,
		); err != nil {
			t.Fatalf("scan: %v", err)
		}
		r.Stream = stream != 0
		out = append(out, r)
	}
	return out
}

func TestTelemetryHookChatAndRateLimitHeaders(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("x-ratelimit-limit-requests", "100")
		w.Header().Set("x-ratelimit-remaining-requests", "42")
		w.Header().Set("x-ratelimit-reset-requests", "10s")
		_, _ = w.Write([]byte(`{
			"id":"chatcmpl-1","object":"chat.completion","model":"gpt-4o",
			"choices":[{"index":0,"message":{"role":"assistant","content":"SUPER_SECRET_REPLY"},"finish_reason":"stop"}],
			"usage":{"prompt_tokens":1000,"completion_tokens":300,
			  "prompt_tokens_details":{"cached_tokens":600},
			  "completion_tokens_details":{"reasoning_tokens":120}}
		}`))
	}))
	defer up.Close()

	dbPath := filepath.Join(t.TempDir(), "telemetry.db")
	srv := New(testTelemetryConfig(t, up.URL+"/v1", config.DialectOpenAIChat, dbPath))
	defer srv.CloseTelemetry(context.Background())

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{
		"model":"gpt-4o","reasoning_effort":"high",
		"messages":[{"role":"user","content":"SUPER_SECRET_PROMPT"}]
	}`))
	req.Header.Set("Authorization", "Bearer sk-client-secret-9999")
	req.Header.Set("User-Agent", "codex-cli/0.48.0 (linux)")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if err := srv.Telemetry().Flush(context.Background()); err != nil {
		t.Fatalf("flush: %v", err)
	}

	got := queryAllRequests(t, srv.Telemetry().Store().DB())
	if len(got) != 1 {
		t.Fatalf("got %d rows, want 1", len(got))
	}
	r := got[0]
	if r.InputTokens != 1000 || r.CacheReadTokens != 600 || r.OutputTokens != 180 || r.ReasoningTokens != 120 {
		t.Fatalf("tokens wrong: %+v", r)
	}
	if r.APIKeyLabel != "laptop" || r.APIKeyID != config.KeyFingerprint("sk-client-secret-9999") {
		t.Fatalf("key metadata wrong: id=%q label=%q", r.APIKeyID, r.APIKeyLabel)
	}
	if r.ClientName != "codex-cli 0.48.0" || r.Effort != "high" {
		t.Fatalf("client/effort wrong: client=%q effort=%q", r.ClientName, r.Effort)
	}
	if r.CostUSD <= 0 {
		t.Fatalf("expected positive cost_usd, got %f", r.CostUSD)
	}
	rls := srv.Telemetry().RateLimits()
	if rl, ok := rls["up"]; !ok || rl.LimitRequests != 100 || rl.RemainingRequests != 42 {
		t.Fatalf("rate limit observation missing/wrong: %+v", rls)
	}

	// Privacy check: raw API key and prompt/reply strings must NEVER exist in the DB file.
	rawDB, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"sk-client-secret-9999", "SUPER_SECRET_PROMPT", "SUPER_SECRET_REPLY"} {
		if strings.Contains(string(rawDB), forbidden) {
			t.Fatalf("privacy violation: DB file contains %q", forbidden)
		}
	}
}

func TestTelemetryHookAnthropicStreamHeadTailAndCacheWrite(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[],\"model\":\"gpt-4o\",\"usage\":{\"input_tokens\":500,\"cache_read_input_tokens\":1500,\"cache_creation_input_tokens\":250,\"output_tokens\":0}}}\n\n"))
		_, _ = w.Write([]byte("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hello\"}}\n\n"))
		_, _ = w.Write([]byte("event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":77}}\n\n"))
		_, _ = w.Write([]byte("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"))
	}))
	defer up.Close()

	dbPath := filepath.Join(t.TempDir(), "telemetry.db")
	srv := New(testTelemetryConfig(t, up.URL, config.DialectAnthropic, dbPath))
	defer srv.CloseTelemetry(context.Background())

	req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewBufferString(`{
		"model":"gpt-4o","max_tokens":128,"stream":true,
		"messages":[{"role":"user","content":"hi"}]
	}`))
	req.Header.Set("x-api-key", "sk-client-secret-9999")
	req.Header.Set("anthropic-version", "2023-06-01")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
	}
	_ = srv.Telemetry().Flush(context.Background())
	got := queryAllRequests(t, srv.Telemetry().Store().DB())
	if len(got) != 1 {
		t.Fatalf("got %d rows", len(got))
	}
	r := got[0]
	// Normalized input = uncached(500) + cache_read(1500) = 2000
	if r.InputTokens != 2000 || r.CacheReadTokens != 1500 || r.CacheWriteTokens != 250 || r.OutputTokens != 77 || !r.Stream {
		t.Fatalf("anthropic stream usage wrong: %+v", r)
	}
}

func TestTelemetryHookResponsesAndGeminiReasoning(t *testing.T) {
	// 1. Responses with reasoning_tokens
	upResp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"resp_1","object":"response","status":"completed","model":"gpt-4o",
			"output":[],
			"usage":{"input_tokens":800,"input_tokens_details":{"cached_tokens":300},
			         "output_tokens":200,"output_tokens_details":{"reasoning_tokens":50}}
		}`))
	}))
	defer upResp.Close()

	db1 := filepath.Join(t.TempDir(), "r.db")
	srv1 := New(testTelemetryConfig(t, upResp.URL+"/v1", config.DialectOpenAIResponses, db1))
	defer srv1.CloseTelemetry(context.Background())
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewBufferString(`{"model":"gpt-4o","input":"hi"}`))
	req.Header.Set("Authorization", "Bearer sk-client-secret-9999")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv1.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("responses status = %d body = %s", rec.Code, rec.Body.String())
	}
	_ = srv1.Telemetry().Flush(context.Background())
	got1 := queryAllRequests(t, srv1.Telemetry().Store().DB())
	if len(got1) != 1 || got1[0].InputTokens != 800 || got1[0].CacheReadTokens != 300 || got1[0].OutputTokens != 150 || got1[0].ReasoningTokens != 50 {
		t.Fatalf("responses usage wrong: %+v", got1)
	}

	// 2. Gemini with thoughtsTokenCount
	upGem := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}],
			"usageMetadata":{"promptTokenCount":900,"cachedContentTokenCount":400,"candidatesTokenCount":110,"thoughtsTokenCount":60}
		}`))
	}))
	defer upGem.Close()

	db2 := filepath.Join(t.TempDir(), "g.db")
	srv2 := New(testTelemetryConfig(t, upGem.URL, config.DialectGemini, db2))
	defer srv2.CloseTelemetry(context.Background())
	req2 := httptest.NewRequest(http.MethodPost, "/v1beta/models/gpt-4o:generateContent", bytes.NewBufferString(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`))
	req2.Header.Set("x-goog-api-key", "sk-client-secret-9999")
	req2.Header.Set("Content-Type", "application/json")
	rec2 := httptest.NewRecorder()
	srv2.Handler().ServeHTTP(rec2, req2)
	if rec2.Code != 200 {
		t.Fatalf("gemini status = %d body = %s", rec2.Code, rec2.Body.String())
	}
	_ = srv2.Telemetry().Flush(context.Background())
	got2 := queryAllRequests(t, srv2.Telemetry().Store().DB())
	if len(got2) != 1 || got2[0].InputTokens != 900 || got2[0].CacheReadTokens != 400 || got2[0].OutputTokens != 110 || got2[0].ReasoningTokens != 60 {
		t.Fatalf("gemini usage wrong: %+v", got2)
	}
}

func TestTelemetryFailOpenOnUnwritablePath(t *testing.T) {
	dir := t.TempDir()
	// Make dbPath an existing directory so sqlite open fails.
	badPath := filepath.Join(dir, "is-a-dir")
	if err := os.Mkdir(badPath, 0o755); err != nil {
		t.Fatal(err)
	}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
	}))
	defer up.Close()

	srv := New(testTelemetryConfig(t, up.URL+"/v1", config.DialectOpenAIChat, badPath))
	if srv.Telemetry() != nil {
		t.Fatal("expected nil recorder on unwritable db path")
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer sk-client-secret-9999")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("expected 200 even when telemetry store failed to open, got %d", rec.Code)
	}
}

func TestExtractAnthropicUsageMessageDeltaFallback(t *testing.T) {
	head := []byte("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":0,\"output_tokens\":0}}}\n\n")
	tail := []byte("event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"input_tokens\":420,\"cache_read_input_tokens\":180,\"cache_creation_input_tokens\":40,\"output_tokens\":95}}\n\n")
	got := extractAnthropicUsage(head, tail)
	if got.Input != 600 || got.CacheRead != 180 || got.CacheWrite != 40 || got.Output != 95 {
		t.Fatalf("unexpected usage from message_delta fallback: %+v", got)
	}
}

func TestTelemetryLogsActualUpstreamModelForCustomRoute(t *testing.T) {
	const routeID = "claude-sonnet-5-5"
	const upstreamModel = "opencode-go/deepseek-v4.1-flash"

	cases := []struct {
		name     string
		dialect  string
		basePath string
		path     string
		body     string
		headers  map[string]string
		reply    string
	}{
		{
			name:     "openai-chat",
			dialect:  config.DialectOpenAIChat,
			basePath: "/v1",
			path:     "/v1/chat/completions",
			body:     `{"model":"` + routeID + `","messages":[{"role":"user","content":"hi"}]}`,
			headers:  map[string]string{"Authorization": "Bearer sk-client-secret-9999"},
			reply:    `{"id":"1","object":"chat.completion","model":"` + upstreamModel + `","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`,
		},
		{
			name:    "anthropic",
			dialect: config.DialectAnthropic,
			path:    "/v1/messages",
			body:    `{"model":"` + routeID + `","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`,
			headers: map[string]string{"x-api-key": "sk-client-secret-9999", "anthropic-version": "2023-06-01"},
			reply:   `{"id":"m1","type":"message","role":"assistant","model":"` + upstreamModel + `","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":10,"output_tokens":5}}`,
		},
		{
			name:     "openai-responses",
			dialect:  config.DialectOpenAIResponses,
			basePath: "/v1",
			path:     "/v1/responses",
			body:     `{"model":"` + routeID + `","input":"hi"}`,
			headers:  map[string]string{"Authorization": "Bearer sk-client-secret-9999"},
			reply:    `{"id":"r1","object":"response","status":"completed","model":"` + upstreamModel + `","output":[],"usage":{"input_tokens":10,"output_tokens":5}}`,
		},
		{
			name:    "gemini",
			dialect: config.DialectGemini,
			path:    "/v1beta/models/" + routeID + ":generateContent",
			body:    `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`,
			headers: map[string]string{"x-goog-api-key": "sk-client-secret-9999"},
			reply:   `{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5}}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.reply))
			}))
			defer up.Close()

			dbPath := filepath.Join(t.TempDir(), "telemetry.db")
			cfg := testTelemetryConfig(t, up.URL+tc.basePath, tc.dialect, dbPath)
			cfg.Models = []config.Model{
				{Name: routeID, Provider: "up", Upstream: upstreamModel, Dialect: tc.dialect},
			}
			srv := New(cfg)
			defer srv.CloseTelemetry(context.Background())

			req := httptest.NewRequest(http.MethodPost, tc.path, bytes.NewBufferString(tc.body))
			req.Header.Set("Content-Type", "application/json")
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			if rec.Code != 200 {
				t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
			}
			if err := srv.Telemetry().Flush(context.Background()); err != nil {
				t.Fatalf("flush: %v", err)
			}
			got := queryAllRequests(t, srv.Telemetry().Store().DB())
			if len(got) != 1 {
				t.Fatalf("got %d rows, want 1", len(got))
			}
			if got[0].Model != upstreamModel {
				t.Fatalf("Model = %q, want %q", got[0].Model, upstreamModel)
			}
			if got[0].RequestedModel != routeID {
				t.Fatalf("RequestedModel = %q, want %q", got[0].RequestedModel, routeID)
			}
		})
	}
}
