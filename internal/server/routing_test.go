package server

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/arhammahajan/router/internal/capability"
	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/telemetry"
	_ "modernc.org/sqlite"
)

type routingCaptureUpstream struct {
	mu       sync.Mutex
	path     string
	body     []byte
	hits     int
	respBody []byte
	respHdr  http.Header
}

func newRoutingCaptureServer(t *testing.T, respBody string) (*httptest.Server, *routingCaptureUpstream) {
	t.Helper()
	cap := &routingCaptureUpstream{
		respBody: []byte(respBody),
		respHdr:  http.Header{},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		cap.mu.Lock()
		cap.path = r.URL.RequestURI()
		cap.body = append([]byte(nil), b...)
		cap.hits++
		hdr := cap.respHdr.Clone()
		rb := append([]byte(nil), cap.respBody...)
		cap.mu.Unlock()
		for k, vs := range hdr {
			for _, v := range vs {
				w.Header().Add(k, v)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		_, _ = w.Write(rb)
	}))
	t.Cleanup(srv.Close)
	return srv, cap
}

func (c *routingCaptureUpstream) snapshot() (path string, body []byte, hits int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.path, append([]byte(nil), c.body...), c.hits
}

func routingServerBaseConfig(chatURL, respURL, anthURL, gemURL string, routing *config.Routing, tel *config.TelemetryConfig) *config.Config {
	return &config.Config{
		Server: config.Server{
			Host:              "127.0.0.1",
			AuthMode:          "none",
			MaxBodyBytes:      1 << 20,
			MaxConnections:    16,
			MaxGenerations:    16,
			HeaderReadTimeout: 5,
			BodyReadTimeout:   5,
			WriteTimeout:      5,
		},
		Retry: config.Retry{MaxAttempts: 1, Deadline: 10},
		Providers: map[string]*config.Provider{
			"chat-default": {Name: "chat-default", DefaultDialect: config.DialectOpenAIChat, BaseURL: chatURL, Timeout: 5},
			"resp-target":  {Name: "resp-target", DefaultDialect: config.DialectOpenAIResponses, BaseURL: respURL, Timeout: 5},
			"anth-target": {
				Name:           "anth-target",
				DefaultDialect: config.DialectAnthropic,
				BaseURL:        anthURL,
				Timeout:        5,
				CountTokens:    boolPtrSrv(true),
			},
			"gem-target": {Name: "gem-target", DefaultDialect: config.DialectGemini, BaseURL: gemURL, Timeout: 5},
		},
		Models: []config.Model{
			{Name: "chat-model", Provider: "chat-default", Upstream: "chat-model"},
			{Name: "chat-alt", Provider: "chat-default", Upstream: "chat-alt-up"},
			{Name: "resp-model", Provider: "resp-target", Upstream: "resp-model"},
			{Name: "resp-alt", Provider: "resp-target", Upstream: "resp-alt-up"},
			{Name: "anth-model", Provider: "anth-target", Upstream: "anth-model"},
			{Name: "anth-alt", Provider: "anth-target", Upstream: "anth-alt-up"},
			{Name: "gem-model", Provider: "gem-target", Upstream: "gem-model"},
			{Name: "gem-alt", Provider: "gem-target", Upstream: "gem-alt-up"},
		},
		CapabilityOverrides: map[string]capability.Overrides{
			"anth-alt": {
				"limits.context_window": capability.IntValue(50),
			},
			"chat-alt": {
				"limits.context_window": capability.IntValue(50),
			},
			"gem-alt": {
				"limits.context_window": capability.IntValue(50),
			},
		},
		Routing:   routing,
		Telemetry: tel,
	}
}

func boolPtrSrv(b bool) *bool { return &b }

// No-rules zero-change invariant: native body is byte-identical (whitespace,
// key order, 64-bit integer) and X-Model-Router-Route is never emitted.
func TestNoRulesZeroChangeNativeByteIdentical(t *testing.T) {
	chatSrv, chatCap := newRoutingCaptureServer(t, `{"id":"chatcmpl-1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	// Upstream attempts to spoof X-Model-Router-Route; router must strip it.
	chatCap.respHdr.Set("X-Model-Router-Route", "spoofed-by-upstream")

	srv := New(routingServerBaseConfig(chatSrv.URL, chatSrv.URL, chatSrv.URL, chatSrv.URL, nil, nil))
	rawBody := []byte(`{  "seed": 9007199254740993,  "model": "chat-model",  "messages": [ { "role": "user", "content": "hi" } ] }`)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(rawBody))
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get(RouteRuleHeader); got != "" {
		t.Fatalf("expected no %s header when no rules configured, got %q", RouteRuleHeader, got)
	}
	_, upBody, hits := chatCap.snapshot()
	if hits != 1 {
		t.Fatalf("hits = %d, want 1", hits)
	}
	if !bytes.Equal(upBody, rawBody) {
		t.Fatalf("native body mutated:\ngot:  %s\nwant: %s", upBody, rawBody)
	}
}

// One end-to-end server test per ingress dialect (Chat, Responses, Anthropic,
// Gemini) plus Anthropic count_tokens.
func TestRoutingRulesEndToEndAllIngressDialects(t *testing.T) {
	chatSrv, chatCap := newRoutingCaptureServer(t, `{"id":"c1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`)
	respSrv, respCap := newRoutingCaptureServer(t, `{"id":"resp_1","object":"response","status":"completed","output":[],"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15}}`)
	anthSrv, anthCap := newRoutingCaptureServer(t, `{"id":"msg_1","type":"message","role":"assistant","model":"anth-alt-up","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":5}}`)
	gemSrv, gemCap := newRoutingCaptureServer(t, `{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}}`)

	routing := &config.Routing{
		AllowedHeaders: []string{"x-route-tier"},
		Rules: []config.RoutingRule{
			{
				Name:   "chat-tier-rule",
				Models: []string{"chat-model"},
				Target: "chat-alt",
				Match: config.RoutingMatch{
					Ingress: []string{config.DialectOpenAIChat},
					Header:  map[string]string{"x-route-tier": "alt"},
				},
			},
			{
				Name:   "resp-thinking-rule",
				Models: []string{"resp-model"},
				Target: "resp-alt",
				Match: config.RoutingMatch{
					Ingress:     []string{config.DialectOpenAIResponses},
					HasThinking: boolPtrSrv(true),
				},
			},
			{
				Name:   "anth-subagent-rule",
				Models: []string{"anth-model"},
				Target: "anth-alt",
				Match: config.RoutingMatch{
					Ingress:            []string{config.DialectAnthropic},
					ClaudeCodeSubagent: boolPtrSrv(true),
				},
			},
			{
				Name:   "gem-image-rule",
				Models: []string{"gem-model"},
				Target: "gem-alt",
				Match: config.RoutingMatch{
					Ingress:   []string{config.DialectGemini},
					HasImages: boolPtrSrv(true),
				},
			},
		},
	}

	srv := New(routingServerBaseConfig(chatSrv.URL, respSrv.URL, anthSrv.URL, gemSrv.URL, routing, nil))

	t.Run("openai-chat", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
			strings.NewReader(`{"model":"chat-model","messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("X-Route-Tier", "alt")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get(RouteRuleHeader); got != "chat-tier-rule" {
			t.Fatalf("%s = %q, want chat-tier-rule", RouteRuleHeader, got)
		}
		_, upBody, _ := chatCap.snapshot()
		if !strings.Contains(string(upBody), `"chat-alt-up"`) {
			t.Fatalf("expected rewritten upstream model chat-alt-up, got %s", upBody)
		}
	})

	t.Run("openai-responses", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/v1/responses",
			strings.NewReader(`{"model":"resp-model","reasoning":{"effort":"high"},"input":"hi"}`))
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get(RouteRuleHeader); got != "resp-thinking-rule" {
			t.Fatalf("%s = %q, want resp-thinking-rule", RouteRuleHeader, got)
		}
		_, upBody, _ := respCap.snapshot()
		if !strings.Contains(string(upBody), `"resp-alt-up"`) {
			t.Fatalf("expected rewritten upstream model resp-alt-up, got %s", upBody)
		}
	})

	t.Run("anthropic-messages-no-body-mutation-beyond-model", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/v1/messages",
			strings.NewReader(`{"model":"anth-model","max_tokens":64,"system":"<CCR-SUBAGENT-MODEL>fast</CCR-SUBAGENT-MODEL> keep verbatim","messages":[{"role":"user","content":"hi"}]}`))
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get(RouteRuleHeader); got != "anth-subagent-rule" {
			t.Fatalf("%s = %q, want anth-subagent-rule", RouteRuleHeader, got)
		}
		_, upBody, _ := anthCap.snapshot()
		if !strings.Contains(string(upBody), `"anth-alt-up"`) {
			t.Fatalf("expected rewritten upstream model anth-alt-up, got %s", upBody)
		}
		// Router invariant: routing rules must NEVER strip or mutate prompt content.
		var decoded struct {
			Model  string `json:"model"`
			System string `json:"system"`
		}
		if err := json.Unmarshal(upBody, &decoded); err != nil {
			t.Fatalf("unmarshal upstream body: %v (%s)", err, upBody)
		}
		if decoded.Model != "anth-alt-up" || decoded.System != `<CCR-SUBAGENT-MODEL>fast</CCR-SUBAGENT-MODEL> keep verbatim` {
			t.Fatalf("unexpected decoded upstream body: %+v", decoded)
		}
	})

	t.Run("anthropic-count-tokens-matches-same-rule", func(t *testing.T) {
		anthCap.mu.Lock()
		anthCap.respBody = []byte(`{"input_tokens":42}`)
		anthCap.mu.Unlock()
		req := httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens",
			strings.NewReader(`{"model":"anth-model","system":"<CCR-SUBAGENT-MODEL>fast</CCR-SUBAGENT-MODEL>","messages":[{"role":"user","content":"hi"}]}`))
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("count_tokens status = %d, body = %s", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get(RouteRuleHeader); got != "anth-subagent-rule" {
			t.Fatalf("count_tokens %s = %q, want anth-subagent-rule", RouteRuleHeader, got)
		}
		path, upBody, _ := anthCap.snapshot()
		if !strings.HasSuffix(path, "/messages/count_tokens") || !strings.Contains(string(upBody), `"anth-alt-up"`) {
			t.Fatalf("count_tokens did not route to anth-alt-up: path=%s body=%s", path, upBody)
		}
		if strings.TrimSpace(rec.Body.String()) != `{"input_tokens":42}` {
			t.Fatalf("count_tokens body = %s, want exact upstream count 42", rec.Body.String())
		}
	})

	t.Run("gemini", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gem-model:generateContent",
			strings.NewReader(`{"contents":[{"role":"user","parts":[{"inlineData":{"mimeType":"image/png","data":"AA=="}}]}]}`))
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("gemini status = %d, body = %s", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get(RouteRuleHeader); got != "gem-image-rule" {
			t.Fatalf("gemini %s = %q, want gem-image-rule", RouteRuleHeader, got)
		}
		path, _, _ := gemCap.snapshot()
		if !strings.Contains(path, "/models/gem-alt-up:generateContent") {
			t.Fatalf("expected gemini upstream path to use gem-alt-up, got %s", path)
		}
	})
}

func TestRoutingContextWindowRefuseNativeEnvelopes(t *testing.T) {
	upSrv, upCap := newRoutingCaptureServer(t, `{}`)
	routing := &config.Routing{
		ContextWindowCheck: config.ContextWindowCheckRefuse,
		Rules: []config.RoutingRule{
			{Name: "chat-small", Models: []string{"chat-model"}, Target: "chat-alt"},
			{Name: "anth-small", Models: []string{"anth-model"}, Target: "anth-alt"},
			{Name: "gem-small", Models: []string{"gem-model"}, Target: "gem-alt"},
		},
	}
	srv := New(routingServerBaseConfig(upSrv.URL, upSrv.URL, upSrv.URL, upSrv.URL, routing, nil))
	bigText := strings.Repeat("word ", 80) // 400 chars -> 100 est tokens > 50 context_window

	// Chat -> OpenAI context_length_exceeded 400
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"chat-model","messages":[{"role":"user","content":"`+bigText+`"}]}`)))
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), `"context_length_exceeded"`) {
		t.Fatalf("chat refuse = %d %s", rec.Code, rec.Body.String())
	}

	// Anthropic -> Anthropic generic overflow 400 (must NOT contain heuristic number "100 tokens")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"anth-model","max_tokens":64,"messages":[{"role":"user","content":"`+bigText+`"}]}`)))
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "your prompt exceeds the model's context window") || strings.Contains(rec.Body.String(), "100 tokens") {
		t.Fatalf("anthropic refuse = %d %s", rec.Code, rec.Body.String())
	}

	// Gemini -> google.rpc.Status INVALID_ARGUMENT 400
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1beta/models/gem-model:generateContent",
		strings.NewReader(`{"contents":[{"role":"user","parts":[{"text":"`+bigText+`"}]}]}`)))
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), `"INVALID_ARGUMENT"`) {
		t.Fatalf("gemini refuse = %d %s", rec.Code, rec.Body.String())
	}

	// Zero upstream calls made for refused requests!
	if _, _, hits := upCap.snapshot(); hits != 0 {
		t.Fatalf("refused requests must not hit upstream, got %d hits", hits)
	}
}

func TestRoutingTelemetryMatchedRuleAndMigration(t *testing.T) {
	chatSrv, _ := newRoutingCaptureServer(t, `{"id":"c1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":12,"completion_tokens":4,"total_tokens":16}}`)
	dbPath := filepath.Join(t.TempDir(), "telemetry.db")
	routing := &config.Routing{
		AllowedHeaders: []string{"x-tier"},
		Rules: []config.RoutingRule{
			{
				Name:   "tier-alt",
				Models: []string{"chat-model"},
				Target: "chat-alt",
				Match:  config.RoutingMatch{Header: map[string]string{"x-tier": "secret-tier-val"}},
			},
		},
	}
	cfg := routingServerBaseConfig(chatSrv.URL, chatSrv.URL, chatSrv.URL, chatSrv.URL, routing, &config.TelemetryConfig{
		DBPath: dbPath,
	})
	srv := New(cfg)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		srv.CloseTelemetry(ctx)
	})

	// Matched request
	req1 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"chat-model","messages":[{"role":"user","content":"hello"}]}`))
	req1.Header.Set("X-Tier", "secret-tier-val")
	rec1 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec1, req1)
	if rec1.Code != 200 {
		t.Fatalf("req1 status = %d %s", rec1.Code, rec1.Body.String())
	}

	// Unmatched request
	req2 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"chat-model","messages":[{"role":"user","content":"hello"}]}`))
	rec2 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec2, req2)
	if rec2.Code != 200 {
		t.Fatalf("req2 status = %d %s", rec2.Code, rec2.Body.String())
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	srv.Telemetry().Flush(ctx)

	rows, err := srv.Telemetry().Store().DB().Query(`SELECT model, matched_rule FROM requests`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	byModel := map[string]string{}
	for rows.Next() {
		var m, r string
		if err := rows.Scan(&m, &r); err != nil {
			t.Fatal(err)
		}
		byModel[m] = r
	}
	if len(byModel) != 2 {
		t.Fatalf("expected 2 telemetry rows, got %+v", byModel)
	}
	if byModel["chat-alt-up"] != "tier-alt" || byModel["chat-model"] != "" {
		t.Fatalf("unexpected matched_rule values: %+v", byModel)
	}
	if strings.Contains(byModel["chat-alt-up"], "secret-tier-val") {
		t.Fatalf("telemetry leaked header value: %q", byModel["chat-alt-up"])
	}

	// Verify migration on an existing SQLite DB lacking the matched_rule column.
	legacyDBPath := filepath.Join(t.TempDir(), "legacy.db")
	rawDB, err := sql.Open("sqlite", legacyDBPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = rawDB.Exec(`CREATE TABLE requests (
		id TEXT PRIMARY KEY, ts INTEGER NOT NULL, model TEXT NOT NULL,
		requested_model TEXT NOT NULL DEFAULT '', provider TEXT NOT NULL,
		provider_kind TEXT NOT NULL DEFAULT '', account_id TEXT NOT NULL DEFAULT '',
		ingress TEXT NOT NULL, upstream TEXT NOT NULL, endpoint TEXT NOT NULL DEFAULT '',
		transport TEXT NOT NULL DEFAULT 'http', stream INTEGER NOT NULL DEFAULT 0,
		status INTEGER NOT NULL, error_class TEXT NOT NULL DEFAULT '',
		error_detail TEXT NOT NULL DEFAULT '', retries INTEGER NOT NULL DEFAULT 0,
		retried_on TEXT NOT NULL DEFAULT '', api_key_id TEXT NOT NULL DEFAULT '',
		api_key_label TEXT NOT NULL DEFAULT '', client_name TEXT NOT NULL DEFAULT '',
		effort TEXT NOT NULL DEFAULT '', service_tier TEXT NOT NULL DEFAULT '',
		params_applied TEXT NOT NULL DEFAULT '',
		routing_ms INTEGER NOT NULL DEFAULT 0, connect_ms INTEGER NOT NULL DEFAULT 0,
		ttft_ms INTEGER NOT NULL DEFAULT 0, duration_ms INTEGER NOT NULL DEFAULT 0,
		input_tokens INTEGER NOT NULL DEFAULT 0, cache_read_tokens INTEGER NOT NULL DEFAULT 0,
		cache_write_tokens INTEGER NOT NULL DEFAULT 0, output_tokens INTEGER NOT NULL DEFAULT 0,
		reasoning_tokens INTEGER NOT NULL DEFAULT 0, cost_usd REAL NOT NULL DEFAULT 0.0
	)`)
	if err != nil {
		t.Fatal(err)
	}
	_ = rawDB.Close()

	st, err := telemetry.OpenStore(legacyDBPath)
	if err != nil {
		t.Fatalf("migration OpenStore failed: %v", err)
	}
	defer st.Close()
	var dummy string
	if err := st.DB().QueryRow(`SELECT matched_rule FROM requests LIMIT 0`).Scan(&dummy); err != nil && err != sql.ErrNoRows {
		t.Fatalf("matched_rule column missing after migration: %v", err)
	}
}

// Native Responses and Anthropic ingress must record matched_rule on the
// single-target path (regression: the fallback merge restructured these
// handlers and dropped the observation).
func TestRoutingTelemetryMatchedRuleNativeResponsesAndAnthropic(t *testing.T) {
	respSrv, _ := newRoutingCaptureServer(t, `{"id":"r1","object":"response","status":"completed","output":[],"usage":{"input_tokens":3,"output_tokens":1,"total_tokens":4}}`)
	anthSrv, _ := newRoutingCaptureServer(t, `{"id":"m1","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":1}}`)
	dbPath := filepath.Join(t.TempDir(), "telemetry.db")
	routing := &config.Routing{
		Rules: []config.RoutingRule{
			{Name: "resp-stream", Models: []string{"resp-model"}, Target: "resp-alt", Match: config.RoutingMatch{Stream: boolPtrRouting(false)}},
			{Name: "anth-stream", Models: []string{"anth-model"}, Target: "anth-alt", Match: config.RoutingMatch{Stream: boolPtrRouting(false)}},
		},
	}
	cfg := routingServerBaseConfig(respSrv.URL, respSrv.URL, anthSrv.URL, respSrv.URL, routing, &config.TelemetryConfig{DBPath: dbPath})
	srv := New(cfg)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		srv.CloseTelemetry(ctx)
	})
	for _, c := range []struct{ path, body string }{
		{"/v1/responses", `{"model":"resp-model","input":"hi"}`},
		{"/v1/messages", `{"model":"anth-model","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`},
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, c.path, strings.NewReader(c.body))
		req.Header.Set("anthropic-version", "2023-06-01")
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != 200 || rec.Header().Get(RouteRuleHeader) == "" {
			t.Fatalf("%s: status=%d route=%q body=%s", c.path, rec.Code, rec.Header().Get(RouteRuleHeader), rec.Body.String())
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	srv.Telemetry().Flush(ctx)
	rows, err := srv.Telemetry().Store().DB().Query(`SELECT model, matched_rule FROM requests`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got := map[string]string{}
	for rows.Next() {
		var m, r string
		if err := rows.Scan(&m, &r); err != nil {
			t.Fatal(err)
		}
		got[m] = r
	}
	if got["resp-alt-up"] != "resp-stream" || got["anth-alt-up"] != "anth-stream" {
		t.Fatalf("matched_rule rows = %+v", got)
	}
}

func boolPtrRouting(b bool) *bool { return &b }
