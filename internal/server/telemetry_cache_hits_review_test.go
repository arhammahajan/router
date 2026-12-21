package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/arhammahajan/router/internal/router"
	"github.com/arhammahajan/router/internal/telemetry"
)

func TestTelemetrySessionCaptureAllSourcesDomainSeparationAndPrivacy(t *testing.T) {
	var lastNativeChatBody []byte
	var lastRespBody []byte

	chatUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		lastNativeChatBody = append([]byte(nil), body...)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"c1","object":"chat.completion","model":"gpt-4o",
			"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],
			"usage":{"prompt_tokens":1000,"completion_tokens":20,"prompt_tokens_details":{"cached_tokens":750}}
		}`))
	}))
	defer chatUp.Close()

	respUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		lastRespBody = append([]byte(nil), body...)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"resp_1","object":"response","status":"completed","model":"gpt-5",
			"output":[{"type":"message","id":"m1","status":"completed","role":"assistant","content":[{"type":"output_text","text":"ok","annotations":[]}]}],
			"usage":{"input_tokens":800,"input_tokens_details":{"cached_tokens":400},"output_tokens":30,"total_tokens":830}
		}`))
	}))
	defer respUp.Close()

	gemUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}],
			"usageMetadata":{"promptTokenCount":2000,"candidatesTokenCount":40,"cachedContentTokenCount":1500}
		}`))
	}))
	defer gemUp.Close()

	dbPath := filepath.Join(t.TempDir(), "telemetry.db")
	cfg := loadServerTOML(t, `
[server]
auth_mode = "none"
bearer_session_compat = true

[telemetry]
db_path = "`+dbPath+`"

[providers.chat_aff]
dialect = "openai-chat"
base_url = "`+chatUp.URL+`/v1"
api_key = "k"
session_header = "x-dest-sess"
session_prompt_cache_key = true

[providers.resp_aff]
dialect = "openai-responses"
base_url = "`+respUp.URL+`/v1"
api_key = "k"
session_header = "session_id"
session_body_prompt_cache_key = true

[providers.gem_aff]
dialect = "gemini"
base_url = "`+gemUp.URL+`/v1beta"
api_key = "k"
session_header = "x-gem-sess"

[providers.no_aff]
dialect = "openai-chat"
base_url = "`+chatUp.URL+`/v1"
api_key = "k"

[[models]]
name = "gpt-4o"
provider = "chat_aff"
model = "gpt-4o"

[[models]]
name = "resp-aff"
provider = "resp_aff"
model = "gpt-5"

[[models]]
name = "gem-aff"
provider = "gem_aff"
model = "gemini-2.5-pro"

[[models]]
name = "chat-plain"
provider = "no_aff"
model = "gpt-4o"
`)
	srv := New(cfg)
	defer srv.CloseTelemetry(context.Background())

	rawDest := "RAW_DEST_SESSION_1111"
	rawNative := "RAW_NATIVE_CLAUDE_2222"
	rawBodyPCK := "RAW_BODY_PCK_3333"
	rawChatCompat := "router-session-12345678-1234-4123-8123-1234567890ab"
	rawGemCompat := "RAW_GEMINI_SESSION_ID_4444"

	// 1. Native Chat with destination header -> header_destination + byte-identical native body!
	nativeChatPayload := `{"model":"gpt-4o",  "messages":[{"role":"user","content":"hello"}],"temperature":0.1000}`
	if rec := postJSONWithHeaders(t, srv, "/v1/chat/completions",
		nativeChatPayload,
		map[string]string{"X-Dest-Sess": rawDest}); rec.Code != 200 {
		t.Fatalf("dest chat status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !bytes.Equal(lastNativeChatBody, []byte(nativeChatPayload)) {
		t.Fatalf("native body not byte-identical:\ngot:  %s\nwant: %s", lastNativeChatBody, nativeChatPayload)
	}

	// 2. Anthropic -> Responses translated with x-claude-code-session-id + session_body_prompt_cache_key = true.
	if rec := postJSONWithHeaders(t, srv, "/v1/messages",
		`{"model":"resp-aff","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`,
		map[string]string{"X-Claude-Code-Session-Id": rawNative}); rec.Code != 200 {
		t.Fatalf("anth->resp status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Verify outbound body got rtr-pck-... and that telemetry session_key is domain-separated from it!
	var sentResp map[string]any
	if err := json.Unmarshal(lastRespBody, &sentResp); err != nil {
		t.Fatalf("decode resp upstream body: %v", err)
	}
	sentPCK, _ := sentResp["prompt_cache_key"].(string)
	wantPCK := router.SessionPromptCacheKey(cfg.Providers["resp_aff"], router.Session{ID: rawNative, Has: true})
	if sentPCK != wantPCK || !strings.HasPrefix(sentPCK, "rtr-pck-") {
		t.Fatalf("outbound prompt_cache_key = %q, want %q", sentPCK, wantPCK)
	}
	wantTelKey := telemetry.SessionKey("resp_aff", rawNative)
	if strings.Contains(sentPCK, wantTelKey) || sentPCK == wantTelKey {
		t.Fatalf("telemetry session_key %q must be domain-separated from outbound %q", wantTelKey, sentPCK)
	}

	// 3. Body prompt_cache_key fallback -> body_prompt_cache_key
	if rec := postJSONWithHeaders(t, srv, "/v1/chat/completions",
		`{"model":"gpt-4o","prompt_cache_key":"`+rawBodyPCK+`","messages":[{"role":"user","content":"hi"}]}`,
		nil); rec.Code != 200 {
		t.Fatalf("body pck status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 4. Chat bearer_session_compat -> bearer_compat
	if rec := postJSONWithHeaders(t, srv, "/v1/chat/completions",
		`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`,
		map[string]string{"Authorization": "Bearer " + rawChatCompat}); rec.Code != 200 {
		t.Fatalf("chat compat status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 5. Gemini bearer_session_compat via sessionId -> bearer_compat
	if rec := postJSONWithHeaders(t, srv, "/v1beta/models/gem-aff:generateContent",
		`{"sessionId":"`+rawGemCompat+`","contents":[{"role":"user","parts":[{"text":"hi"}]}]}`,
		nil); rec.Code != 200 {
		t.Fatalf("gemini compat status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 6. Provider with no session_header -> empty session_key and session_source even if client sends header
	if rec := postJSONWithHeaders(t, srv, "/v1/chat/completions",
		`{"model":"chat-plain","messages":[{"role":"user","content":"hi"}]}`,
		map[string]string{"Session-Id": "IGNORED_WITHOUT_POLICY_5555"}); rec.Code != 200 {
		t.Fatalf("plain chat status=%d body=%s", rec.Code, rec.Body.String())
	}

	if err := srv.Telemetry().Flush(context.Background()); err != nil {
		t.Fatalf("flush: %v", err)
	}

	rows, err := srv.Telemetry().Store().DB().Query(`SELECT provider, session_key, session_source FROM requests ORDER BY rowid ASC`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	type row struct{ prov, key, src string }
	var got []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.prov, &r.key, &r.src); err != nil {
			t.Fatal(err)
		}
		got = append(got, r)
	}
	if len(got) != 6 {
		t.Fatalf("got %d rows, want 6: %+v", len(got), got)
	}
	if got[0].key != telemetry.SessionKey("chat_aff", rawDest) || got[0].src != telemetry.SessionSourceHeaderDestination {
		t.Fatalf("row 0 (header_destination) wrong: %+v", got[0])
	}
	if got[1].key != wantTelKey || got[1].src != telemetry.SessionSourceHeaderNative {
		t.Fatalf("row 1 (header_native) wrong: %+v", got[1])
	}
	if got[2].key != telemetry.SessionKey("chat_aff", rawBodyPCK) || got[2].src != telemetry.SessionSourceBodyPromptCacheKey {
		t.Fatalf("row 2 (body_prompt_cache_key) wrong: %+v", got[2])
	}
	if got[3].key != telemetry.SessionKey("chat_aff", rawChatCompat) || got[3].src != telemetry.SessionSourceBearerCompat {
		t.Fatalf("row 3 (chat bearer_compat) wrong: %+v", got[3])
	}
	if got[4].key == "" || len(got[4].key) != 16 || got[4].src != telemetry.SessionSourceBearerCompat {
		t.Fatalf("row 4 (gemini bearer_compat) wrong: %+v", got[4])
	}
	if got[5].key != "" || got[5].src != "" {
		t.Fatalf("row 5 (no session policy) must be empty: %+v", got[5])
	}

	// Verify API output and raw SQLite DB file (+ WAL) contain ZERO raw session IDs.
	telHTTP := telemetry.NewHTTPServer(cfg.Telemetry, srv.Telemetry(), nil, nil, "test")
	apiRec := httptest.NewRecorder()
	telHTTP.Handler().ServeHTTP(apiRec, httptest.NewRequest(http.MethodGet, "/api/cache?range=24h", nil))
	if apiRec.Code != 200 {
		t.Fatalf("GET /api/cache status=%d", apiRec.Code)
	}
	apiBody := apiRec.Body.String()

	rawDB, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	rawWAL, _ := os.ReadFile(dbPath + "-wal")
	for _, forbidden := range []string{rawDest, rawNative, rawBodyPCK, rawChatCompat, rawGemCompat, "IGNORED_WITHOUT_POLICY_5555", sentPCK} {
		if strings.Contains(apiBody, forbidden) {
			t.Fatalf("API /api/cache leaked %q", forbidden)
		}
		if strings.Contains(string(rawDB), forbidden) || strings.Contains(string(rawWAL), forbidden) {
			t.Fatalf("SQLite DB/WAL leaked %q", forbidden)
		}
	}
}

func TestTelemetryStickyFallbackSessionAndCacheHits(t *testing.T) {
	var primaryCalls atomic.Int32
	primaryUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(429)
		_, _ = w.Write([]byte(`{"error":{"type":"rate_limit_error","message":"rate limited"}}`))
	}))
	defer primaryUp.Close()

	var fbCalls atomic.Int32
	fallbackUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := fbCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			// Turn 1: cold miss
			_, _ = w.Write([]byte(`{
				"id":"c1","object":"chat.completion","model":"fb-model",
				"choices":[{"index":0,"message":{"role":"assistant","content":"turn1"},"finish_reason":"stop"}],
				"usage":{"prompt_tokens":2000,"completion_tokens":20,"prompt_tokens_details":{"cached_tokens":0}}
			}`))
			return
		}
		// Turn 2: warm cache hit on sticky-pinned fallback target
		_, _ = w.Write([]byte(`{
			"id":"c2","object":"chat.completion","model":"fb-model",
			"choices":[{"index":0,"message":{"role":"assistant","content":"turn2"},"finish_reason":"stop"}],
			"usage":{"prompt_tokens":2000,"completion_tokens":20,"prompt_tokens_details":{"cached_tokens":1600}}
		}`))
	}))
	defer fallbackUp.Close()

	dbPath := filepath.Join(t.TempDir(), "telemetry.db")
	// Note: neither provider sets session_header, so StickySession provides the session identity.
	cfg := loadServerTOML(t, `
[server]
auth_mode = "none"

[telemetry]
db_path = "`+dbPath+`"

[providers.p1]
dialect = "openai-chat"
base_url = "`+primaryUp.URL+`/v1"
api_key = "k"

[providers.p2]
dialect = "openai-chat"
base_url = "`+fallbackUp.URL+`/v1"
api_key = "k"

[[models]]
name = "smart"
provider = "p1"
model = "primary-model"
fallbacks = ["smart-fb"]
sticky_session = true
sticky_session_ttl = 300

[[models]]
name = "smart-fb"
provider = "p2"
model = "fb-model"
`)
	srv := New(cfg)
	defer srv.CloseTelemetry(context.Background())

	rawSess := "STICKY_SECRET_SESSION_42"
	reqBody := `{"model":"smart","messages":[{"role":"user","content":"hello"}]}`

	// Turn 1: primary returns 429 -> falls back to smart-fb (p2) and pins session.
	if rec := postJSONWithHeaders(t, srv, "/v1/chat/completions", reqBody, map[string]string{"Session-Id": rawSess}); rec.Code != 200 {
		t.Fatalf("turn 1 status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Turn 2: sticky routes directly to smart-fb (p2) without calling primary again.
	if rec := postJSONWithHeaders(t, srv, "/v1/chat/completions", reqBody, map[string]string{"Session-Id": rawSess}); rec.Code != 200 {
		t.Fatalf("turn 2 status=%d body=%s", rec.Code, rec.Body.String())
	}
	if primaryCalls.Load() != 1 || fbCalls.Load() != 2 {
		t.Fatalf("unexpected call counts: primary=%d fb=%d", primaryCalls.Load(), fbCalls.Load())
	}

	if err := srv.Telemetry().Flush(context.Background()); err != nil {
		t.Fatal(err)
	}

	telHTTP := telemetry.NewHTTPServer(cfg.Telemetry, srv.Telemetry(), nil, nil, "test")
	w := httptest.NewRecorder()
	telHTTP.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/cache?range=24h", nil))
	if w.Code != 200 {
		t.Fatalf("GET /api/cache status=%d body=%s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), rawSess) {
		t.Fatalf("API leaked raw sticky session ID")
	}
	var resp telemetry.CacheMetricsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	wantKey := telemetry.SessionKey("p2", rawSess)
	if len(resp.BySession) != 1 {
		t.Fatalf("expected 1 sticky session, got %+v", resp.BySession)
	}
	s := resp.BySession[0]
	if s.SessionKey != wantKey || s.SessionSource != telemetry.SessionSourceHeaderNative {
		t.Fatalf("sticky session identity wrong: %+v", s)
	}
	if s.Requests != 2 || !s.StickyUsed || !s.SubsequentTurnsHitCache || s.SubsequentHitTurns != 1 {
		t.Fatalf("sticky session turn metrics wrong: %+v", s)
	}
	if math.Abs(s.SubsequentHitRatio-0.8) > 1e-9 || math.Abs(s.CacheHitRatio-0.4) > 1e-9 {
		t.Fatalf("sticky session ratios wrong: overall=%v subsequent=%v", s.CacheHitRatio, s.SubsequentHitRatio)
	}
}

func TestTelemetryRecordSessionsOptOut(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"c1","object":"chat.completion","model":"gpt-4o",
			"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],
			"usage":{"prompt_tokens":1000,"completion_tokens":10,"prompt_tokens_details":{"cached_tokens":500}}
		}`))
	}))
	defer up.Close()

	dbPath := filepath.Join(t.TempDir(), "telemetry.db")
	cfg := loadServerTOML(t, `
[server]
auth_mode = "none"

[telemetry]
db_path = "`+dbPath+`"
record_sessions = false

[providers.up]
dialect = "openai-chat"
base_url = "`+up.URL+`/v1"
api_key = "k"
session_header = "session_id"

[[models]]
name = "gpt-4o"
provider = "up"
model = "gpt-4o"
`)
	srv := New(cfg)
	defer srv.CloseTelemetry(context.Background())

	if rec := postJSONWithHeaders(t, srv, "/v1/chat/completions",
		`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`,
		map[string]string{"Session-Id": "OPT_OUT_SESSION_SECRET"}); rec.Code != 200 {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if err := srv.Telemetry().Flush(context.Background()); err != nil {
		t.Fatal(err)
	}

	var sk, ss string
	if err := srv.Telemetry().Store().DB().QueryRow(`SELECT session_key, session_source FROM requests`).Scan(&sk, &ss); err != nil {
		t.Fatal(err)
	}
	if sk != "" || ss != "" {
		t.Fatalf("record_sessions=false must store empty session fields, got key=%q src=%q", sk, ss)
	}

	telHTTP := telemetry.NewHTTPServer(cfg.Telemetry, srv.Telemetry(), nil, nil, "test")
	w := httptest.NewRecorder()
	telHTTP.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/cache?range=24h", nil))
	if w.Code != 200 {
		t.Fatalf("GET /api/cache status=%d", w.Code)
	}
	var resp telemetry.CacheMetricsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Summary.DistinctSessions != 0 || len(resp.BySession) != 0 {
		t.Fatalf("opt-out should record zero sessions: %+v", resp.BySession)
	}
	if len(resp.ByRoute) != 1 || math.Abs(resp.ByRoute[0].CacheHitRatio-0.5) > 1e-9 {
		t.Fatalf("route hit rate should still work with record_sessions=false: %+v", resp.ByRoute)
	}
}

func TestTelemetryCacheHitRatioEndToEndAllDialectsAndZeroUsageStream(t *testing.T) {
	chatUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if bytes.Contains(body, []byte(`"stream":true`)) {
			// KB-16 style stream without usage chunk -> 0 tokens reported.
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"id\":\"s1\",\"object\":\"chat.completion.chunk\",\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"c1","object":"chat.completion","model":"gpt-4o",
			"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],
			"usage":{"prompt_tokens":1000,"completion_tokens":10,"prompt_tokens_details":{"cached_tokens":600}}
		}`))
	}))
	defer chatUp.Close()

	anthUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"m1","type":"message","role":"assistant","model":"claude-sonnet-4-5",
			"content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn",
			"usage":{"input_tokens":500,"cache_read_input_tokens":1500,"cache_creation_input_tokens":250,"output_tokens":20}
		}`))
	}))
	defer anthUp.Close()

	respUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"r1","object":"response","status":"completed","model":"gpt-5",
			"output":[{"type":"message","id":"m1","status":"completed","role":"assistant","content":[{"type":"output_text","text":"ok","annotations":[]}]}],
			"usage":{"input_tokens":800,"input_tokens_details":{"cached_tokens":200},"output_tokens":15}
		}`))
	}))
	defer respUp.Close()

	gemUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}],
			"usageMetadata":{"promptTokenCount":4000,"candidatesTokenCount":30,"cachedContentTokenCount":3000}
		}`))
	}))
	defer gemUp.Close()

	dbPath := filepath.Join(t.TempDir(), "telemetry.db")
	cfg := loadServerTOML(t, `
[server]
auth_mode = "none"

[telemetry]
db_path = "`+dbPath+`"

[providers.pchat]
dialect = "openai-chat"
base_url = "`+chatUp.URL+`/v1"
api_key = "k"

[providers.panth]
dialect = "anthropic"
base_url = "`+anthUp.URL+`/v1"
api_key = "k"

[providers.presp]
dialect = "openai-responses"
base_url = "`+respUp.URL+`/v1"
api_key = "k"

[providers.pgem]
dialect = "gemini"
base_url = "`+gemUp.URL+`/v1beta"
api_key = "k"

[[models]]
name = "gpt-4o"
provider = "pchat"
model = "gpt-4o"

[[models]]
name = "claude-sonnet-4-5"
provider = "panth"
model = "claude-sonnet-4-5"

[[models]]
name = "gpt-5"
provider = "presp"
model = "gpt-5"

[[models]]
name = "gemini-2.5-pro"
provider = "pgem"
model = "gemini-2.5-pro"
`)
	srv := New(cfg)
	defer srv.CloseTelemetry(context.Background())

	if rec := postJSONWithHeaders(t, srv, "/v1/chat/completions", `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`, nil); rec.Code != 200 {
		t.Fatalf("chat non-stream=%d", rec.Code)
	}
	if rec := postJSONWithHeaders(t, srv, "/v1/chat/completions", `{"model":"gpt-4o","stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil); rec.Code != 200 {
		t.Fatalf("chat stream=%d", rec.Code)
	}
	if rec := postJSONWithHeaders(t, srv, "/v1/messages", `{"model":"claude-sonnet-4-5","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`, nil); rec.Code != 200 {
		t.Fatalf("anthropic=%d", rec.Code)
	}
	if rec := postJSONWithHeaders(t, srv, "/v1/responses", `{"model":"gpt-5","input":"hi"}`, nil); rec.Code != 200 {
		t.Fatalf("responses=%d", rec.Code)
	}
	if rec := postJSONWithHeaders(t, srv, "/v1beta/models/gemini-2.5-pro:generateContent", `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`, nil); rec.Code != 200 {
		t.Fatalf("gemini=%d", rec.Code)
	}

	if err := srv.Telemetry().Flush(context.Background()); err != nil {
		t.Fatal(err)
	}

	telHTTP := telemetry.NewHTTPServer(cfg.Telemetry, srv.Telemetry(), nil, nil, "test")
	w := httptest.NewRecorder()
	telHTTP.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/cache?range=24h", nil))
	if w.Code != 200 {
		t.Fatalf("GET /api/cache status=%d", w.Code)
	}
	var resp telemetry.CacheMetricsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Summary.Requests != 5 || resp.Summary.UsageRequests != 4 || resp.Summary.NoUsageRequests != 1 {
		t.Fatalf("summary usage/no-usage counts wrong: %+v", resp.Summary)
	}
	byModel := map[string]telemetry.CacheRouteRow{}
	for _, r := range resp.ByRoute {
		byModel[r.Model] = r
	}
	// Chat: 1 usage row (600/1000 = 0.6) + 1 no-usage stream row (excluded from denominator!)
	if r := byModel["gpt-4o"]; r.UsageRequests != 1 || r.NoUsageRequests != 1 || math.Abs(r.CacheHitRatio-0.6) > 1e-9 {
		t.Fatalf("chat route ratio wrong: %+v", r)
	}
	// Anthropic: uncached(500) + cache_read(1500) + cache_write(250) = 2250 -> 1500/2250 = 2/3
	if r := byModel["claude-sonnet-4-5"]; r.PromptTokens != 2250 || math.Abs(r.CacheHitRatio-(1500.0/2250.0)) > 1e-9 {
		t.Fatalf("anthropic route ratio wrong: %+v", r)
	}
	// Responses: 200 / 800 = 0.25
	if r := byModel["gpt-5"]; r.PromptTokens != 800 || math.Abs(r.CacheHitRatio-0.25) > 1e-9 {
		t.Fatalf("responses route ratio wrong: %+v", r)
	}
	// Gemini: 3000 / 4000 = 0.75
	if r := byModel["gemini-2.5-pro"]; r.PromptTokens != 4000 || math.Abs(r.CacheHitRatio-0.75) > 1e-9 {
		t.Fatalf("gemini route ratio wrong: %+v", r)
	}
}
