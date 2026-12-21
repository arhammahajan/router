package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/protocol"
	"github.com/arhammahajan/router/internal/telemetry"
)

type telemetryErrRow struct {
	Status           int
	ErrorClass       string
	ErrorDetail      string
	InputTokens      int64
	CacheReadTokens  int64
	CacheWriteTokens int64
	OutputTokens     int64
	ReasoningTokens  int64
}

func queryTelemetryErrRows(t *testing.T, srv *Server) []telemetryErrRow {
	t.Helper()
	if err := srv.Telemetry().Flush(context.Background()); err != nil {
		t.Fatalf("flush telemetry: %v", err)
	}
	rows, err := srv.Telemetry().Store().DB().Query(`
		SELECT status, error_class, error_detail,
		       input_tokens, cache_read_tokens, cache_write_tokens, output_tokens, reasoning_tokens
		FROM requests ORDER BY rowid ASC`)
	if err != nil {
		t.Fatalf("query requests: %v", err)
	}
	defer rows.Close()
	var out []telemetryErrRow
	for rows.Next() {
		var r telemetryErrRow
		if err := rows.Scan(
			&r.Status, &r.ErrorClass, &r.ErrorDetail,
			&r.InputTokens, &r.CacheReadTokens, &r.CacheWriteTokens, &r.OutputTokens, &r.ReasoningTokens,
		); err != nil {
			t.Fatalf("scan: %v", err)
		}
		out = append(out, r)
	}
	return out
}

func TestKB1PostCommitStreamErrorsRecordedInTelemetry(t *testing.T) {
	const secretCanary = "KB1_SECRET_UPSTREAM_BODY"

	t.Run("decoder_rejection_responses_from_chat", func(t *testing.T) {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			_, _ = w.Write([]byte("data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hi\"}}]}\n\n"))
			w.(http.Flusher).Flush()
			_, _ = w.Write([]byte("data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"unsupported_secret\":\"" + secretCanary + "\"}}]}\n\n"))
			w.(http.Flusher).Flush()
		}))
		defer up.Close()

		dbPath := filepath.Join(t.TempDir(), "t.db")
		srv := New(testTelemetryConfig(t, up.URL+"/v1", config.DialectOpenAIChat, dbPath))
		defer srv.CloseTelemetry(context.Background())

		rec := postJSONWithHeaders(t, srv, "/v1/responses",
			`{"model":"gpt-4o","stream":true,"input":"hi"}`,
			map[string]string{"Authorization": "Bearer sk-client-secret-9999"})
		if rec.Code != 200 {
			t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), secretCanary) {
			t.Fatalf("response leaked upstream secret: %s", rec.Body.String())
		}
		rows := queryTelemetryErrRows(t, srv)
		if len(rows) != 1 || rows[0].Status != 200 ||
			rows[0].ErrorClass != telemetry.ErrClassUpstreamInvalid ||
			rows[0].ErrorDetail != "Upstream response invalid" {
			t.Fatalf("telemetry wrong: %+v", rows)
		}
		rawDB, _ := os.ReadFile(dbPath)
		if strings.Contains(string(rawDB), secretCanary) {
			t.Fatal("DB leaked upstream canary")
		}
	})

	t.Run("decoder_rejection_chat_from_anthropic", func(t *testing.T) {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			_, _ = w.Write([]byte("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"gpt-4o\",\"content\":[],\"usage\":{\"input_tokens\":10,\"output_tokens\":0}}}\n\n"))
			_, _ = w.Write([]byte("event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n"))
			_, _ = w.Write([]byte("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hello\"}}\n\n"))
			_, _ = w.Write([]byte("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"bad_delta\",\"text\":\"" + secretCanary + "\"}}\n\n"))
		}))
		defer up.Close()

		dbPath := filepath.Join(t.TempDir(), "t.db")
		srv := New(testTelemetryConfig(t, up.URL, config.DialectAnthropic, dbPath))
		defer srv.CloseTelemetry(context.Background())

		rec := postJSONWithHeaders(t, srv, "/v1/chat/completions",
			`{"model":"gpt-4o","stream":true,"messages":[{"role":"user","content":"hi"}]}`,
			map[string]string{"Authorization": "Bearer sk-client-secret-9999"})
		if rec.Code != 200 {
			t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "[DONE]") {
			t.Fatalf("chat stream must not emit [DONE] on error: %s", rec.Body.String())
		}
		rows := queryTelemetryErrRows(t, srv)
		if len(rows) != 1 || rows[0].Status != 200 || rows[0].ErrorClass != telemetry.ErrClassUpstreamInvalid {
			t.Fatalf("telemetry wrong: %+v", rows)
		}
	})

	t.Run("truncation_anthropic_from_chat", func(t *testing.T) {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			_, _ = w.Write([]byte("data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hello\"}}]}\n\n"))
		}))
		defer up.Close()

		dbPath := filepath.Join(t.TempDir(), "t.db")
		srv := New(testTelemetryConfig(t, up.URL+"/v1", config.DialectOpenAIChat, dbPath))
		defer srv.CloseTelemetry(context.Background())

		rec := postJSONWithHeaders(t, srv, "/v1/messages",
			`{"model":"gpt-4o","max_tokens":32,"stream":true,"messages":[{"role":"user","content":"hi"}]}`,
			map[string]string{"x-api-key": "sk-client-secret-9999", "anthropic-version": "2023-06-01"})
		if rec.Code != 200 {
			t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "event: message_stop") {
			t.Fatalf("must not emit message_stop on truncation: %s", rec.Body.String())
		}
		rows := queryTelemetryErrRows(t, srv)
		if len(rows) != 1 || rows[0].Status != 200 ||
			rows[0].ErrorClass != telemetry.ErrClassUpstreamTruncated ||
			rows[0].ErrorDetail != "Upstream stream truncated" {
			t.Fatalf("telemetry wrong: %+v", rows)
		}
	})

	t.Run("truncation_gemini_from_anthropic", func(t *testing.T) {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			_, _ = w.Write([]byte("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"gpt-4o\",\"content\":[],\"usage\":{\"input_tokens\":5,\"output_tokens\":0}}}\n\n"))
			_, _ = w.Write([]byte("event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n"))
			_, _ = w.Write([]byte("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\n"))
		}))
		defer up.Close()

		dbPath := filepath.Join(t.TempDir(), "t.db")
		srv := New(testTelemetryConfig(t, up.URL, config.DialectAnthropic, dbPath))
		defer srv.CloseTelemetry(context.Background())

		rec := postJSONWithHeaders(t, srv, "/v1beta/models/gpt-4o:streamGenerateContent?alt=sse",
			`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`,
			map[string]string{"x-goog-api-key": "sk-client-secret-9999"})
		if rec.Code != 200 {
			t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
		rows := queryTelemetryErrRows(t, srv)
		if len(rows) != 1 || rows[0].Status != 200 || rows[0].ErrorClass != telemetry.ErrClassUpstreamTruncated {
			t.Fatalf("telemetry wrong: %+v", rows)
		}
	})

	t.Run("post_commit_deadline_timeout_recorded_as_timeout", func(t *testing.T) {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			_, _ = w.Write([]byte("data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hello\"}}]}\n\n"))
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
		}))
		defer up.Close()

		dbPath := filepath.Join(t.TempDir(), "t.db")
		cfg := testTelemetryConfig(t, up.URL+"/v1", config.DialectOpenAIChat, dbPath)
		cfg.Retry.Deadline = 0.08
		srv := New(cfg)
		defer srv.CloseTelemetry(context.Background())

		rec := postJSONWithHeaders(t, srv, "/v1/responses",
			`{"model":"gpt-4o","stream":true,"input":"hi"}`,
			map[string]string{"Authorization": "Bearer sk-client-secret-9999"})
		if rec.Code != 200 {
			t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
		rows := queryTelemetryErrRows(t, srv)
		if len(rows) != 1 || rows[0].Status != 200 || rows[0].ErrorClass != telemetry.ErrClassTimeout {
			t.Fatalf("telemetry wrong: %+v", rows)
		}
	})

	t.Run("downstream_flush_failure_not_blamed_on_upstream", func(t *testing.T) {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			_, _ = w.Write([]byte("data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hello\"}}]}\n\n"))
			w.(http.Flusher).Flush()
			time.Sleep(100 * time.Millisecond)
		}))
		defer up.Close()

		dbPath := filepath.Join(t.TempDir(), "t.db")
		srv := New(testTelemetryConfig(t, up.URL+"/v1", config.DialectOpenAIChat, dbPath))
		defer srv.CloseTelemetry(context.Background())

		req := httptest.NewRequest(http.MethodPost, "/v1/messages",
			strings.NewReader(`{"model":"gpt-4o","max_tokens":32,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("x-api-key", "sk-client-secret-9999")
		req.Header.Set("anthropic-version", "2023-06-01")
		req.Header.Set("Content-Type", "application/json")
		fw := &flushFailWriter{}
		srv.Handler().ServeHTTP(fw, req)

		rows := queryTelemetryErrRows(t, srv)
		if len(rows) != 1 || rows[0].ErrorClass != telemetry.ErrClassNone {
			t.Fatalf("downstream flush failure must not record upstream error class: %+v", rows)
		}
	})
}

func TestKB2PreCommitInvalidVsTransportResetAndFallback(t *testing.T) {
	t.Run("chat_from_anthropic_pre_commit_502_invalid_response", func(t *testing.T) {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"m1","type":"message","role":"assistant","model":"gpt-4o","content":[{"type":"unknown_block","x":1}],"usage":{"input_tokens":5,"output_tokens":1}}`))
		}))
		defer up.Close()

		dbPath := filepath.Join(t.TempDir(), "t.db")
		srv := New(testTelemetryConfig(t, up.URL, config.DialectAnthropic, dbPath))
		defer srv.CloseTelemetry(context.Background())

		rec := postJSONWithHeaders(t, srv, "/v1/chat/completions",
			`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`,
			map[string]string{"Authorization": "Bearer sk-client-secret-9999"})
		if rec.Code != 502 {
			t.Fatalf("status = %d, want 502; body=%s", rec.Code, rec.Body.String())
		}
		rows := queryTelemetryErrRows(t, srv)
		if len(rows) != 1 || rows[0].Status != 502 ||
			rows[0].ErrorClass != telemetry.ErrClassUpstreamInvalid ||
			rows[0].ErrorDetail != "Upstream response invalid" {
			t.Fatalf("telemetry wrong: %+v", rows)
		}
	})

	t.Run("anthropic_from_chat_pre_commit_502_invalid_response", func(t *testing.T) {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"c1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"hi","bogus":true},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
		}))
		defer up.Close()

		dbPath := filepath.Join(t.TempDir(), "t.db")
		srv := New(testTelemetryConfig(t, up.URL+"/v1", config.DialectOpenAIChat, dbPath))
		defer srv.CloseTelemetry(context.Background())

		rec := postJSONWithHeaders(t, srv, "/v1/messages",
			`{"model":"gpt-4o","max_tokens":32,"messages":[{"role":"user","content":"hi"}]}`,
			map[string]string{"x-api-key": "sk-client-secret-9999", "anthropic-version": "2023-06-01"})
		if rec.Code != 502 {
			t.Fatalf("status = %d, want 502; body=%s", rec.Code, rec.Body.String())
		}
		rows := queryTelemetryErrRows(t, srv)
		if len(rows) != 1 || rows[0].Status != 502 ||
			rows[0].ErrorClass != telemetry.ErrClassUpstreamInvalid ||
			rows[0].ErrorDetail != "Upstream response invalid" {
			t.Fatalf("telemetry wrong: %+v", rows)
		}
	})

	t.Run("genuine_transport_reset_remains_upstream_reset", func(t *testing.T) {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Error("hijack unsupported")
				return
			}
			conn, _, err := hj.Hijack()
			if err == nil {
				_ = conn.Close()
			}
		}))
		defer up.Close()

		dbPath := filepath.Join(t.TempDir(), "t.db")
		srv := New(testTelemetryConfig(t, up.URL+"/v1", config.DialectOpenAIChat, dbPath))
		defer srv.CloseTelemetry(context.Background())

		rec := postJSONWithHeaders(t, srv, "/v1/chat/completions",
			`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`,
			map[string]string{"Authorization": "Bearer sk-client-secret-9999"})
		if rec.Code != 502 {
			t.Fatalf("status = %d, want 502; body=%s", rec.Code, rec.Body.String())
		}
		rows := queryTelemetryErrRows(t, srv)
		if len(rows) != 1 || rows[0].Status != 502 ||
			rows[0].ErrorClass != telemetry.ErrClassUpstreamReset ||
			rows[0].ErrorDetail != "Upstream connection error" {
			t.Fatalf("genuine reset telemetry wrong: %+v", rows)
		}
	})

	t.Run("fallback_winning_attempt_not_polluted_by_primary_invalid", func(t *testing.T) {
		var calls atomic.Int32
		primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(503)
			_, _ = w.Write([]byte(`{"error":{"message":"down"}}`))
		}))
		defer primary.Close()

		secondary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"m1","type":"message","role":"assistant","model":"fb","content":[{"type":"unknown_block"}],"usage":{"input_tokens":5,"output_tokens":1}}`))
		}))
		defer secondary.Close()

		dbPath := filepath.Join(t.TempDir(), "t.db")
		cfg := loadServerTOML(t, `
[server]
auth_mode = "none"

[telemetry]
db_path = "`+dbPath+`"

[providers.p1]
dialect = "openai-chat"
base_url = "`+primary.URL+`/v1"
api_key = "k"

[providers.p2]
dialect = "anthropic"
base_url = "`+secondary.URL+`"
api_key = "k"

[[models]]
name = "primary"
provider = "p1"
model = "p"
fallbacks = ["fb"]

[[models]]
name = "fb"
provider = "p2"
model = "fb"
`)
		srv := New(cfg)
		defer srv.CloseTelemetry(context.Background())

		rec := postJSONWithHeaders(t, srv, "/v1/chat/completions",
			`{"model":"primary","messages":[{"role":"user","content":"hi"}]}`, nil)
		if rec.Code != 502 {
			t.Fatalf("status = %d, want 502; body=%s", rec.Code, rec.Body.String())
		}
		if calls.Load() != 1 {
			t.Fatalf("expected primary called once, got %d", calls.Load())
		}
		rows := queryTelemetryErrRows(t, srv)
		if len(rows) != 1 || rows[0].Status != 502 ||
			rows[0].ErrorClass != telemetry.ErrClassUpstreamInvalid {
			t.Fatalf("fallback telemetry wrong: %+v", rows)
		}
	})

	t.Run("fallback_success_not_polluted_by_primary_translation_loss", func(t *testing.T) {
		primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Fatal("strict primary must fail pre-I/O with translation_loss")
		}))
		defer primary.Close()

		secondary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"c1","object":"chat.completion","model":"fb","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`))
		}))
		defer secondary.Close()

		dbPath := filepath.Join(t.TempDir(), "t.db")
		cfg := loadServerTOML(t, `
[server]
auth_mode = "none"

[telemetry]
db_path = "`+dbPath+`"

[providers.p1]
dialect = "anthropic"
compatibility = "strict"
base_url = "`+primary.URL+`"
api_key = "k"

[providers.p2]
dialect = "openai-chat"
base_url = "`+secondary.URL+`/v1"
api_key = "k"

[[models]]
name = "primary"
provider = "p1"
model = "p"
fallbacks = ["fb"]

[[models]]
name = "fb"
provider = "p2"
model = "fb"
`)
		srv := New(cfg)
		defer srv.CloseTelemetry(context.Background())

		rec := postJSONWithHeaders(t, srv, "/v1/chat/completions",
			`{"model":"primary","seed":42,"messages":[{"role":"user","content":"hi"}]}`, nil)
		if rec.Code != 200 {
			t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
		rows := queryTelemetryErrRows(t, srv)
		if len(rows) != 1 || rows[0].Status != 200 || rows[0].ErrorClass != telemetry.ErrClassNone {
			t.Fatalf("fallback success must not inherit primary error code: %+v", rows)
		}
	})
}

func TestKB6PostCommitIdleStallErrorFrames(t *testing.T) {
	chatFirst := "data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"test-model\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hello\"},\"finish_reason\":null}]}\n\n"
	anthFirst := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"test-model\",\"content\":[],\"usage\":{\"input_tokens\":5,\"output_tokens\":0}}}\n\n" +
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hello\"}}\n\n"
	respFirst := "event: response.created\ndata: {\"type\":\"response.created\",\"sequence_number\":0,\"response\":{\"id\":\"resp_1\",\"object\":\"response\",\"status\":\"in_progress\",\"model\":\"test-model\",\"output\":[]}}\n\n" +
		"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"sequence_number\":1,\"output_index\":0,\"item\":{\"type\":\"message\",\"id\":\"msg_1\",\"status\":\"in_progress\",\"role\":\"assistant\",\"content\":[]}}\n\n" +
		"event: response.content_part.added\ndata: {\"type\":\"response.content_part.added\",\"sequence_number\":2,\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"part\":{\"type\":\"output_text\",\"text\":\"\"}}\n\n" +
		"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"sequence_number\":3,\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"delta\":\"hello\"}\n\n"
	gemSSEFirst := "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"hello\"}]},\"index\":0}]}\n\n"
	gemArrFirst := "[{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"hello\"}]},\"index\":0}]},"

	cases := []struct {
		name        string
		upDialect   string
		upCT        string
		upFirst     string
		path        string
		reqBody     string
		headers     map[string]string
		wantSubstrs []string
		banSubstrs  []string
	}{
		{
			name:        "anthropic_from_chat",
			upDialect:   config.DialectOpenAIChat,
			upCT:        "text/event-stream",
			upFirst:     chatFirst,
			path:        "/v1/messages",
			reqBody:     `{"model":"test-model","max_tokens":32,"stream":true,"messages":[{"role":"user","content":"hi"}]}`,
			headers:     map[string]string{"anthropic-version": "2023-06-01"},
			wantSubstrs: []string{"event: error", `"message":"` + protocol.MsgUpstreamStreamStalled + `"`},
			banSubstrs:  []string{"event: message_stop", "Upstream stream reported an error"},
		},
		{
			name:        "anthropic_from_responses",
			upDialect:   config.DialectOpenAIResponses,
			upCT:        "text/event-stream",
			upFirst:     respFirst,
			path:        "/v1/messages",
			reqBody:     `{"model":"test-model","max_tokens":32,"stream":true,"messages":[{"role":"user","content":"hi"}]}`,
			headers:     map[string]string{"anthropic-version": "2023-06-01"},
			wantSubstrs: []string{"event: error", `"message":"` + protocol.MsgUpstreamStreamStalled + `"`},
			banSubstrs:  []string{"event: message_stop", "Upstream stream reported an error"},
		},
		{
			name:        "anthropic_from_gemini_json_array",
			upDialect:   config.DialectGemini,
			upCT:        "application/json",
			upFirst:     gemArrFirst,
			path:        "/v1/messages",
			reqBody:     `{"model":"test-model","max_tokens":32,"stream":true,"messages":[{"role":"user","content":"hi"}]}`,
			headers:     map[string]string{"anthropic-version": "2023-06-01"},
			wantSubstrs: []string{"event: error", `"message":"` + protocol.MsgUpstreamStreamStalled + `"`},
			banSubstrs:  []string{"event: message_stop", "Upstream stream reported an error"},
		},
		{
			name:        "responses_from_chat",
			upDialect:   config.DialectOpenAIChat,
			upCT:        "text/event-stream",
			upFirst:     chatFirst,
			path:        "/v1/responses",
			reqBody:     `{"model":"test-model","stream":true,"input":"hi"}`,
			wantSubstrs: []string{"event: response.failed", `"code":"` + protocol.CodeUpstreamStreamStalled + `"`, `"message":"` + protocol.MsgUpstreamStreamStalled + `"`},
			banSubstrs:  []string{"event: response.completed", "Upstream stream reported an error"},
		},
		{
			name:        "responses_from_anthropic",
			upDialect:   config.DialectAnthropic,
			upCT:        "text/event-stream",
			upFirst:     anthFirst,
			path:        "/v1/responses",
			reqBody:     `{"model":"test-model","stream":true,"input":"hi"}`,
			wantSubstrs: []string{"event: response.failed", `"code":"` + protocol.CodeUpstreamStreamStalled + `"`, `"message":"` + protocol.MsgUpstreamStreamStalled + `"`},
			banSubstrs:  []string{"event: response.completed", "Upstream stream reported an error"},
		},
		{
			name:        "responses_from_gemini_sse",
			upDialect:   config.DialectGemini,
			upCT:        "text/event-stream",
			upFirst:     gemSSEFirst,
			path:        "/v1/responses",
			reqBody:     `{"model":"test-model","stream":true,"input":"hi"}`,
			wantSubstrs: []string{"event: response.failed", `"code":"` + protocol.CodeUpstreamStreamStalled + `"`, `"message":"` + protocol.MsgUpstreamStreamStalled + `"`},
			banSubstrs:  []string{"event: response.completed", "Upstream stream reported an error"},
		},
		{
			name:        "gemini_sse_from_chat",
			upDialect:   config.DialectOpenAIChat,
			upCT:        "text/event-stream",
			upFirst:     chatFirst,
			path:        "/v1beta/models/test-model:streamGenerateContent?alt=sse",
			reqBody:     `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`,
			wantSubstrs: []string{`"code":504`, `"status":"DEADLINE_EXCEEDED"`, `"reason":"UPSTREAM_STREAM_STALLED"`, `"message":"` + protocol.MsgUpstreamStreamStalled + `"`},
			banSubstrs:  []string{"UPSTREAM_RESPONSE_INVALID", "Upstream stream reported an error", `"finishReason":"STOP"`, "[DONE]"},
		},
		{
			name:        "gemini_sse_from_anthropic",
			upDialect:   config.DialectAnthropic,
			upCT:        "text/event-stream",
			upFirst:     anthFirst,
			path:        "/v1beta/models/test-model:streamGenerateContent?alt=sse",
			reqBody:     `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`,
			wantSubstrs: []string{`"code":504`, `"status":"DEADLINE_EXCEEDED"`, `"reason":"UPSTREAM_STREAM_STALLED"`, `"message":"` + protocol.MsgUpstreamStreamStalled + `"`},
			banSubstrs:  []string{"UPSTREAM_RESPONSE_INVALID", "Upstream stream reported an error", `"finishReason":"STOP"`, "[DONE]"},
		},
		{
			name:        "gemini_sse_from_responses",
			upDialect:   config.DialectOpenAIResponses,
			upCT:        "text/event-stream",
			upFirst:     respFirst,
			path:        "/v1beta/models/test-model:streamGenerateContent?alt=sse",
			reqBody:     `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`,
			wantSubstrs: []string{`"code":504`, `"status":"DEADLINE_EXCEEDED"`, `"reason":"UPSTREAM_STREAM_STALLED"`, `"message":"` + protocol.MsgUpstreamStreamStalled + `"`},
			banSubstrs:  []string{"UPSTREAM_RESPONSE_INVALID", "Upstream stream reported an error", `"finishReason":"STOP"`, "[DONE]"},
		},
		{
			name:        "chat_from_anthropic_stays_silent",
			upDialect:   config.DialectAnthropic,
			upCT:        "text/event-stream",
			upFirst:     anthFirst,
			path:        "/v1/chat/completions",
			reqBody:     `{"model":"test-model","stream":true,"messages":[{"role":"user","content":"hi"}]}`,
			wantSubstrs: []string{`"content":"hello"`},
			banSubstrs:  []string{"[DONE]", `"finish_reason":"stop"`, "upstream_stream_stalled", "Upstream stream stalled"},
		},
		{
			name:        "chat_from_responses_stays_silent",
			upDialect:   config.DialectOpenAIResponses,
			upCT:        "text/event-stream",
			upFirst:     respFirst,
			path:        "/v1/chat/completions",
			reqBody:     `{"model":"test-model","stream":true,"messages":[{"role":"user","content":"hi"}]}`,
			wantSubstrs: []string{`"content":"hello"`},
			banSubstrs:  []string{"[DONE]", `"finish_reason":"stop"`, "upstream_stream_stalled", "Upstream stream stalled"},
		},
		{
			name:        "chat_from_gemini_stays_silent",
			upDialect:   config.DialectGemini,
			upCT:        "text/event-stream",
			upFirst:     gemSSEFirst,
			path:        "/v1/chat/completions",
			reqBody:     `{"model":"test-model","stream":true,"messages":[{"role":"user","content":"hi"}]}`,
			wantSubstrs: []string{`"content":"hello"`},
			banSubstrs:  []string{"[DONE]", `"finish_reason":"stop"`, "upstream_stream_stalled", "Upstream stream stalled"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			upCanceled := make(chan struct{})
			var once sync.Once
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", tc.upCT)
				w.WriteHeader(200)
				_, _ = w.Write([]byte(tc.upFirst))
				w.(http.Flusher).Flush()
				select {
				case <-r.Context().Done():
					once.Do(func() { close(upCanceled) })
				case <-time.After(5 * time.Second):
				}
			}))
			defer up.Close()

			baseURL := up.URL
			if tc.upDialect == config.DialectOpenAIChat || tc.upDialect == config.DialectOpenAIResponses {
				baseURL = up.URL + "/v1"
			}
			dbPath := filepath.Join(t.TempDir(), "t.db")
			srv := New(stallTestConfig(t, baseURL, tc.upDialect, dbPath, 0.06, 0))
			defer srv.CloseTelemetry(context.Background())

			rec := postJSONWithHeaders(t, srv, tc.path, tc.reqBody, tc.headers)
			if rec.Code != 200 {
				t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
			}
			body := rec.Body.String()
			for _, want := range tc.wantSubstrs {
				if !strings.Contains(body, want) {
					t.Fatalf("body missing %q:\n%s", want, body)
				}
			}
			for _, ban := range tc.banSubstrs {
				if strings.Contains(body, ban) {
					t.Fatalf("body must not contain %q:\n%s", ban, body)
				}
			}
			select {
			case <-upCanceled:
			case <-time.After(2 * time.Second):
				t.Fatal("upstream not canceled promptly")
			}
			rows := queryTelemetryErrRows(t, srv)
			if len(rows) != 1 || rows[0].Status != 200 ||
				rows[0].ErrorClass != telemetry.ErrClassStreamStalled ||
				rows[0].ErrorDetail != "Upstream stream stalled" {
				t.Fatalf("telemetry wrong: %+v", rows)
			}
		})
	}
}

func TestKB16ChatStreamUsageWithoutIncludeUsage(t *testing.T) {
	anthStream := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"gpt-4o\",\"content\":[],\"usage\":{\"input_tokens\":500,\"cache_read_input_tokens\":1500,\"cache_creation_input_tokens\":250,\"output_tokens\":0}}}\n\n" +
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hello\"}}\n\n" +
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":77}}\n\n" +
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"

	t.Run("chat_from_anthropic_without_include_usage", func(t *testing.T) {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(anthStream))
		}))
		defer up.Close()

		dbPath := filepath.Join(t.TempDir(), "t.db")
		srv := New(testTelemetryConfig(t, up.URL, config.DialectAnthropic, dbPath))
		defer srv.CloseTelemetry(context.Background())

		rec := postJSONWithHeaders(t, srv, "/v1/chat/completions",
			`{"model":"gpt-4o","stream":true,"messages":[{"role":"user","content":"hi"}]}`,
			map[string]string{"Authorization": "Bearer sk-client-secret-9999"})
		if rec.Code != 200 {
			t.Fatalf("status = %d; body=%s", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), `"usage"`) {
			t.Fatalf("downstream must omit usage when include_usage is false: %s", rec.Body.String())
		}
		rows := queryTelemetryErrRows(t, srv)
		if len(rows) != 1 {
			t.Fatalf("got %d rows, want 1", len(rows))
		}
		r := rows[0]
		if r.InputTokens != 2000 || r.CacheReadTokens != 1500 || r.CacheWriteTokens != 250 || r.OutputTokens != 77 || r.ReasoningTokens != 0 {
			t.Fatalf("usage wrong: %+v", r)
		}
		if r.ErrorClass != telemetry.ErrClassNone {
			t.Fatalf("unexpected error class: %+v", r)
		}
	})

	t.Run("chat_from_anthropic_with_include_usage_preserves_cache_write", func(t *testing.T) {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(anthStream))
		}))
		defer up.Close()

		dbPath := filepath.Join(t.TempDir(), "t.db")
		srv := New(testTelemetryConfig(t, up.URL, config.DialectAnthropic, dbPath))
		defer srv.CloseTelemetry(context.Background())

		rec := postJSONWithHeaders(t, srv, "/v1/chat/completions",
			`{"model":"gpt-4o","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"hi"}]}`,
			map[string]string{"Authorization": "Bearer sk-client-secret-9999"})
		if rec.Code != 200 {
			t.Fatalf("status = %d; body=%s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), `"usage"`) {
			t.Fatalf("downstream should include usage: %s", rec.Body.String())
		}
		rows := queryTelemetryErrRows(t, srv)
		if len(rows) != 1 {
			t.Fatalf("got %d rows, want 1", len(rows))
		}
		r := rows[0]
		if r.InputTokens != 2000 || r.CacheReadTokens != 1500 || r.CacheWriteTokens != 250 || r.OutputTokens != 77 {
			t.Fatalf("usage wrong: %+v", r)
		}
	})

	t.Run("chat_from_responses_without_include_usage", func(t *testing.T) {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(
				"event: response.created\ndata: {\"type\":\"response.created\",\"sequence_number\":0,\"response\":{\"id\":\"resp_1\",\"object\":\"response\",\"status\":\"in_progress\",\"model\":\"gpt-4o\",\"output\":[]}}\n\n" +
					"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"sequence_number\":1,\"output_index\":0,\"item\":{\"type\":\"message\",\"id\":\"msg_1\",\"status\":\"in_progress\",\"role\":\"assistant\",\"content\":[]}}\n\n" +
					"event: response.content_part.added\ndata: {\"type\":\"response.content_part.added\",\"sequence_number\":2,\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"part\":{\"type\":\"output_text\",\"text\":\"\"}}\n\n" +
					"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"sequence_number\":3,\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"delta\":\"hello\"}\n\n" +
					"event: response.output_text.done\ndata: {\"type\":\"response.output_text.done\",\"sequence_number\":4,\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"text\":\"hello\"}\n\n" +
					"event: response.content_part.done\ndata: {\"type\":\"response.content_part.done\",\"sequence_number\":5,\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"part\":{\"type\":\"output_text\",\"text\":\"hello\"}}\n\n" +
					"event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"sequence_number\":6,\"output_index\":0,\"item\":{\"type\":\"message\",\"id\":\"msg_1\",\"status\":\"completed\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"hello\"}]}}\n\n" +
					"event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":7,\"response\":{\"id\":\"resp_1\",\"object\":\"response\",\"status\":\"completed\",\"model\":\"gpt-4o\",\"output\":[{\"type\":\"message\",\"id\":\"msg_1\",\"status\":\"completed\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"hello\"}]}],\"usage\":{\"input_tokens\":800,\"input_tokens_details\":{\"cached_tokens\":300},\"output_tokens\":200,\"output_tokens_details\":{\"reasoning_tokens\":50},\"total_tokens\":1000}}}\n\n",
			))
		}))
		defer up.Close()

		dbPath := filepath.Join(t.TempDir(), "t.db")
		srv := New(testTelemetryConfig(t, up.URL+"/v1", config.DialectOpenAIResponses, dbPath))
		defer srv.CloseTelemetry(context.Background())

		rec := postJSONWithHeaders(t, srv, "/v1/chat/completions",
			`{"model":"gpt-4o","stream":true,"messages":[{"role":"user","content":"hi"}]}`,
			map[string]string{"Authorization": "Bearer sk-client-secret-9999"})
		if rec.Code != 200 {
			t.Fatalf("status = %d; body=%s", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), `"usage"`) {
			t.Fatalf("downstream must omit usage when include_usage is false: %s", rec.Body.String())
		}
		rows := queryTelemetryErrRows(t, srv)
		if len(rows) != 1 {
			t.Fatalf("got %d rows, want 1", len(rows))
		}
		r := rows[0]
		if r.InputTokens != 800 || r.CacheReadTokens != 300 || r.OutputTokens != 150 || r.ReasoningTokens != 50 {
			t.Fatalf("usage wrong: %+v", r)
		}
	})

	for _, tc := range []struct {
		name string
		ct   string
		body string
	}{
		{
			name: "chat_from_gemini_sse_without_include_usage",
			ct:   "text/event-stream",
			body: "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"hello\"}]},\"index\":0}]}\n\n" +
				"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[]},\"finishReason\":\"STOP\",\"index\":0}],\"usageMetadata\":{\"promptTokenCount\":900,\"cachedContentTokenCount\":400,\"candidatesTokenCount\":110,\"totalTokenCount\":1010}}\n\n",
		},
		{
			name: "chat_from_gemini_json_array_without_include_usage",
			ct:   "application/json",
			body: "[{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"hello\"}]},\"index\":0}]}," +
				"{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[]},\"finishReason\":\"STOP\",\"index\":0}],\"usageMetadata\":{\"promptTokenCount\":900,\"cachedContentTokenCount\":400,\"candidatesTokenCount\":110,\"totalTokenCount\":1010}}]",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tc.ct)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer up.Close()

			dbPath := filepath.Join(t.TempDir(), "t.db")
			srv := New(testTelemetryConfig(t, up.URL, config.DialectGemini, dbPath))
			defer srv.CloseTelemetry(context.Background())

			rec := postJSONWithHeaders(t, srv, "/v1/chat/completions",
				`{"model":"gpt-4o","stream":true,"messages":[{"role":"user","content":"hi"}]}`,
				map[string]string{"Authorization": "Bearer sk-client-secret-9999"})
			if rec.Code != 200 {
				t.Fatalf("status = %d; body=%s", rec.Code, rec.Body.String())
			}
			if strings.Contains(rec.Body.String(), `"usage"`) {
				t.Fatalf("downstream must omit usage when include_usage is false: %s", rec.Body.String())
			}
			rows := queryTelemetryErrRows(t, srv)
			if len(rows) != 1 {
				t.Fatalf("got %d rows, want 1", len(rows))
			}
			r := rows[0]
			if r.InputTokens != 900 || r.CacheReadTokens != 400 || r.OutputTokens != 110 || r.ReasoningTokens != 0 {
				t.Fatalf("usage wrong: %+v", r)
			}
			// Verify /api/cache sees this as a usage-bearing request with the right ratio.
			telHTTP := telemetry.NewHTTPServer(srv.cfg.Telemetry, srv.Telemetry(), nil, nil, "test")
			apiRec := httptest.NewRecorder()
			telHTTP.Handler().ServeHTTP(apiRec, httptest.NewRequest(http.MethodGet, "/api/cache?range=24h", nil))
			if apiRec.Code != 200 {
				t.Fatalf("GET /api/cache status = %d", apiRec.Code)
			}
			var cacheResp telemetry.CacheMetricsResponse
			if err := json.Unmarshal(apiRec.Body.Bytes(), &cacheResp); err != nil {
				t.Fatal(err)
			}
			if cacheResp.Summary.UsageRequests != 1 || cacheResp.Summary.NoUsageRequests != 0 {
				t.Fatalf("cache summary wrong: %+v", cacheResp.Summary)
			}
		})
	}

	t.Run("chat_from_anthropic_truncated_records_zero_usage", func(t *testing.T) {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(strings.Split(anthStream, "event: message_stop")[0]))
		}))
		defer up.Close()

		dbPath := filepath.Join(t.TempDir(), "t.db")
		srv := New(testTelemetryConfig(t, up.URL, config.DialectAnthropic, dbPath))
		defer srv.CloseTelemetry(context.Background())

		rec := postJSONWithHeaders(t, srv, "/v1/chat/completions",
			`{"model":"gpt-4o","stream":true,"messages":[{"role":"user","content":"hi"}]}`,
			map[string]string{"Authorization": "Bearer sk-client-secret-9999"})
		if rec.Code != 200 {
			t.Fatalf("status = %d; body=%s", rec.Code, rec.Body.String())
		}
		rows := queryTelemetryErrRows(t, srv)
		if len(rows) != 1 {
			t.Fatalf("got %d rows, want 1", len(rows))
		}
		r := rows[0]
		if r.InputTokens != 0 || r.OutputTokens != 0 || r.CacheReadTokens != 0 || r.CacheWriteTokens != 0 {
			t.Fatalf("truncated stream must record zero tokens: %+v", r)
		}
		if r.ErrorClass != telemetry.ErrClassUpstreamTruncated {
			t.Fatalf("truncated stream error class wrong: %+v", r)
		}
	})
}
