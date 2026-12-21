package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/telemetry"
)

func overflowTestConfig(upURL, upstreamDialect string, retryStatuses []int, maxAttempts int) *config.Config {
	return &config.Config{
		Server: config.Server{
			Host: "127.0.0.1", Port: 4000, AuthMode: "none",
			MaxBodyBytes:   1 << 20,
			MaxConnections: 16, MaxGenerations: 16,
			HeaderReadTimeout: 5, BodyReadTimeout: 5, WriteTimeout: 5,
		},
		Retry: config.Retry{
			MaxAttempts: maxAttempts, Statuses: retryStatuses,
			BackoffBase: 0.001, BackoffMax: 0.002, Deadline: 10,
		},
		Providers: map[string]*config.Provider{
			"up": {
				Name:           "up",
				Kind:           "generic",
				DefaultDialect: upstreamDialect,
				BaseURL:        upURL,
				APIKey:         "up-secret",
				Timeout:        10,
			},
		},
		Models: []config.Model{
			{Name: "test-model", Provider: "up", Upstream: "up-model", Dialect: upstreamDialect},
		},
	}
}

func TestTranslatedOverflowEnvelopesPerIngress(t *testing.T) {
	const secretCanary = "CANARY_UPSTREAM_SECRET_DO_NOT_LEAK"

	t.Run("anthropic_ingress_from_chat_with_counts", func(t *testing.T) {
		var calls atomic.Int32
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(400)
			_, _ = w.Write([]byte(`{"error":{"message":"This model's maximum context length is 128000 tokens. However, your messages resulted in 150000 tokens. ` + secretCanary + `","type":"invalid_request_error","code":"context_length_exceeded"}}`))
		}))
		defer up.Close()

		srv := New(overflowTestConfig(up.URL+"/v1", config.DialectOpenAIChat, []int{429, 500}, 3))
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewBufferString(`{"model":"test-model","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		if rec.Code != 400 {
			t.Fatalf("status = %d, want 400; body = %s", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), secretCanary) {
			t.Fatalf("translated error leaked upstream text: %s", rec.Body.String())
		}
		var env struct {
			Type  string `json:"type"`
			Error struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
			t.Fatalf("invalid json: %v (%s)", err, rec.Body.String())
		}
		if env.Type != "error" || env.Error.Type != "invalid_request_error" {
			t.Fatalf("unexpected anthropic envelope: %+v", env)
		}
		want := "prompt is too long: 150000 tokens > 128000 maximum"
		if env.Error.Message != want {
			t.Fatalf("message = %q, want %q", env.Error.Message, want)
		}
		if calls.Load() != 1 {
			t.Fatalf("calls = %d, want 1", calls.Load())
		}
	})

	t.Run("anthropic_ingress_from_responses_without_counts_and_proxy_500_not_retried", func(t *testing.T) {
		var calls atomic.Int32
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(500)
			_, _ = w.Write([]byte(`{"error":{"message":"Your input exceeds the context window of this model. ` + secretCanary + `","type":"invalid_request_error","code":"context_length_exceeded"}}`))
		}))
		defer up.Close()

		srv := New(overflowTestConfig(up.URL+"/v1", config.DialectOpenAIResponses, []int{429, 500, 502}, 3))
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewBufferString(`{"model":"test-model","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		if rec.Code != 400 {
			t.Fatalf("status = %d, want 400; body = %s", rec.Code, rec.Body.String())
		}
		if calls.Load() != 1 {
			t.Fatalf("500 context_overflow must not retry, got %d calls", calls.Load())
		}
		if strings.Contains(rec.Body.String(), secretCanary) {
			t.Fatalf("translated error leaked upstream text: %s", rec.Body.String())
		}
		var env struct {
			Type  string `json:"type"`
			Error struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
			t.Fatalf("invalid json: %v", err)
		}
		want := "prompt is too long: your prompt exceeds the model's context window"
		if env.Type != "error" || env.Error.Type != "invalid_request_error" || env.Error.Message != want {
			t.Fatalf("unexpected envelope: %+v", env)
		}
	})

	t.Run("anthropic_ingress_from_gemini_with_counts", func(t *testing.T) {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(400)
			_, _ = w.Write([]byte(`{"error":{"code":400,"message":"The input token count (1050000) exceeds the maximum number of tokens allowed (1048576). ` + secretCanary + `","status":"INVALID_ARGUMENT"}}`))
		}))
		defer up.Close()

		srv := New(overflowTestConfig(up.URL, config.DialectGemini, []int{429, 500}, 2))
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewBufferString(`{"model":"test-model","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		if rec.Code != 400 {
			t.Fatalf("status = %d, want 400; body = %s", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), secretCanary) {
			t.Fatalf("translated error leaked upstream text: %s", rec.Body.String())
		}
		var env struct {
			Type  string `json:"type"`
			Error struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
			t.Fatalf("invalid json: %v", err)
		}
		want := "prompt is too long: 1050000 tokens > 1048576 maximum"
		if env.Error.Type != "invalid_request_error" || env.Error.Message != want {
			t.Fatalf("unexpected envelope: %+v", env)
		}
	})

	t.Run("chat_ingress_from_anthropic", func(t *testing.T) {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(400)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: 210000 tokens > 200000 maximum ` + secretCanary + `"}}`))
		}))
		defer up.Close()

		srv := New(overflowTestConfig(up.URL, config.DialectAnthropic, []int{429, 500}, 2))
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{"model":"test-model","messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		if rec.Code != 400 {
			t.Fatalf("status = %d, want 400; body = %s", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), secretCanary) {
			t.Fatalf("translated error leaked upstream text: %s", rec.Body.String())
		}
		var env struct {
			Error struct {
				Code    string `json:"code"`
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
			t.Fatalf("invalid json: %v", err)
		}
		if env.Error.Code != "context_length_exceeded" || env.Error.Type != "invalid_request_error" {
			t.Fatalf("unexpected chat error envelope: %+v", env)
		}
		if !strings.Contains(strings.ToLower(env.Error.Message), "context window") {
			t.Fatalf("unexpected message: %q", env.Error.Message)
		}
	})

	t.Run("responses_ingress_from_anthropic", func(t *testing.T) {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(400)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: 210000 tokens > 200000 maximum ` + secretCanary + `"}}`))
		}))
		defer up.Close()

		srv := New(overflowTestConfig(up.URL, config.DialectAnthropic, []int{429, 500}, 2))
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewBufferString(`{"model":"test-model","input":"hi"}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		if rec.Code != 400 {
			t.Fatalf("status = %d, want 400; body = %s", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), secretCanary) {
			t.Fatalf("translated error leaked upstream text: %s", rec.Body.String())
		}
		var env struct {
			Error struct {
				Code    string `json:"code"`
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
			t.Fatalf("invalid json: %v", err)
		}
		if env.Error.Code != "context_length_exceeded" || env.Error.Type != "invalid_request_error" {
			t.Fatalf("unexpected responses error envelope: %+v", env)
		}
	})

	t.Run("gemini_ingress_from_chat", func(t *testing.T) {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(400)
			_, _ = w.Write([]byte(`{"error":{"message":"prompt tokens (140000) exceed model maximum (128000) ` + secretCanary + `","code":"context_length_exceeded"}}`))
		}))
		defer up.Close()

		srv := New(overflowTestConfig(up.URL+"/v1", config.DialectOpenAIChat, []int{429, 500}, 2))
		req := httptest.NewRequest(http.MethodPost, "/v1beta/models/test-model:generateContent", bytes.NewBufferString(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		if rec.Code != 400 {
			t.Fatalf("status = %d, want 400; body = %s", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), secretCanary) {
			t.Fatalf("translated error leaked upstream text: %s", rec.Body.String())
		}
		var env struct {
			Error struct {
				Code    int    `json:"code"`
				Status  string `json:"status"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
			t.Fatalf("invalid json: %v", err)
		}
		if env.Error.Code != 400 || env.Error.Status != "INVALID_ARGUMENT" {
			t.Fatalf("unexpected gemini error envelope: %+v", env)
		}
		if !strings.Contains(strings.ToLower(env.Error.Message), "context window") {
			t.Fatalf("unexpected gemini message: %q", env.Error.Message)
		}
	})

	t.Run("native_path_preserves_raw_upstream_body_and_status", func(t *testing.T) {
		rawBody := `{"error":{"message":"This model's maximum context length is 128000 tokens. ` + secretCanary + `","code":"context_length_exceeded"}}`
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(422)
			_, _ = w.Write([]byte(rawBody))
		}))
		defer up.Close()

		srv := New(overflowTestConfig(up.URL+"/v1", config.DialectOpenAIChat, []int{429, 500}, 2))
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{"model":"test-model","messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		if rec.Code != 422 {
			t.Fatalf("native status = %d, want 422", rec.Code)
		}
		if rec.Body.String() != rawBody {
			t.Fatalf("native body changed:\ngot:  %s\nwant: %s", rec.Body.String(), rawBody)
		}
	})
}

func TestTranslatedInBandStreamOverflowErrors(t *testing.T) {
	const secretCanary = "CANARY_STREAM_SECRET"

	t.Run("responses_ingress_post_commit_inband_overflow_from_anthropic", func(t *testing.T) {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			_, _ = w.Write([]byte(
				"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"up-model\",\"content\":[],\"usage\":{\"input_tokens\":10,\"output_tokens\":0}}}\n\n" +
					"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
					"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hello\"}}\n\n" +
					"event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"invalid_request_error\",\"message\":\"prompt is too long: 210000 tokens > 200000 maximum " + secretCanary + "\"}}\n\n",
			))
		}))
		defer up.Close()

		srv := New(overflowTestConfig(up.URL, config.DialectAnthropic, []int{429}, 1))
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewBufferString(`{"model":"test-model","input":"hi","stream":true}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		body := rec.Body.String()
		if rec.Code != 200 {
			t.Fatalf("post-commit status = %d, want 200; body=%s", rec.Code, body)
		}
		if strings.Contains(body, secretCanary) {
			t.Fatalf("stream error leaked upstream text: %s", body)
		}
		if strings.Contains(body, "response.completed") {
			t.Fatalf("must never emit synthetic response.completed: %s", body)
		}
		if strings.Count(body, "event: response.failed") != 1 {
			t.Fatalf("expected exactly one response.failed, got:\n%s", body)
		}
		if !strings.Contains(body, `"code":"context_length_exceeded"`) {
			t.Fatalf("response.failed missing context_length_exceeded code:\n%s", body)
		}
	})

	t.Run("anthropic_ingress_post_commit_inband_overflow_from_responses", func(t *testing.T) {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			_, _ = w.Write([]byte(
				"event: response.created\ndata: {\"type\":\"response.created\",\"sequence_number\":0,\"response\":{\"id\":\"resp_1\",\"object\":\"response\",\"status\":\"in_progress\",\"model\":\"up-model\",\"output\":[]}}\n\n" +
					"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"sequence_number\":1,\"output_index\":0,\"item\":{\"type\":\"message\",\"id\":\"msg_1\",\"status\":\"in_progress\",\"role\":\"assistant\",\"content\":[]}}\n\n" +
					"event: response.content_part.added\ndata: {\"type\":\"response.content_part.added\",\"sequence_number\":2,\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"part\":{\"type\":\"output_text\",\"text\":\"\"}}\n\n" +
					"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"sequence_number\":3,\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"delta\":\"hi\"}\n\n" +
					"event: response.failed\ndata: {\"type\":\"response.failed\",\"sequence_number\":4,\"response\":{\"id\":\"resp_1\",\"status\":\"failed\",\"error\":{\"code\":\"context_length_exceeded\",\"message\":\"prompt tokens (140000) exceed model maximum (128000) " + secretCanary + "\"}}}\n\n",
			))
		}))
		defer up.Close()

		srv := New(overflowTestConfig(up.URL+"/v1", config.DialectOpenAIResponses, []int{429}, 1))
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewBufferString(`{"model":"test-model","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		body := rec.Body.String()
		if rec.Code != 200 {
			t.Fatalf("post-commit status = %d, want 200; body=%s", rec.Code, body)
		}
		if strings.Contains(body, secretCanary) {
			t.Fatalf("stream error leaked upstream text: %s", body)
		}
		if strings.Contains(body, "message_stop") {
			t.Fatalf("must never emit synthetic message_stop: %s", body)
		}
		if strings.Count(body, "event: error") != 1 {
			t.Fatalf("expected exactly one error event, got:\n%s", body)
		}
		if !strings.Contains(body, `"type":"invalid_request_error"`) ||
			!strings.Contains(body, `"message":"prompt is too long: 140000 tokens > 128000 maximum"`) {
			t.Fatalf("anthropic stream error missing overflow envelope:\n%s", body)
		}
	})

	t.Run("anthropic_ingress_pre_commit_inband_overflow_from_responses", func(t *testing.T) {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			_, _ = w.Write([]byte(
				"event: response.failed\ndata: {\"type\":\"response.failed\",\"sequence_number\":0,\"response\":{\"id\":\"resp_1\",\"status\":\"failed\",\"error\":{\"code\":\"context_length_exceeded\",\"message\":\"Your input exceeds the context window of this model. " + secretCanary + "\"}}}\n\n",
			))
		}))
		defer up.Close()

		srv := New(overflowTestConfig(up.URL+"/v1", config.DialectOpenAIResponses, []int{429}, 1))
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewBufferString(`{"model":"test-model","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		if rec.Code != 400 {
			t.Fatalf("pre-commit overflow status = %d, want 400; body=%s", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), secretCanary) {
			t.Fatalf("stream error leaked upstream text: %s", rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), `"message":"prompt is too long: your prompt exceeds the model's context window"`) {
			t.Fatalf("unexpected pre-commit anthropic overflow body: %s", rec.Body.String())
		}
	})

	t.Run("gemini_sse_ingress_post_commit_inband_overflow_from_chat", func(t *testing.T) {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			_, _ = w.Write([]byte(
				"data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"up-model\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hi\"},\"finish_reason\":null}]}\n\n" +
					"data: {\"error\":{\"code\":\"context_length_exceeded\",\"message\":\"maximum context length exceeded " + secretCanary + "\"}}\n\n",
			))
		}))
		defer up.Close()

		srv := New(overflowTestConfig(up.URL+"/v1", config.DialectOpenAIChat, []int{429}, 1))
		req := httptest.NewRequest(http.MethodPost, "/v1beta/models/test-model:streamGenerateContent?alt=sse", bytes.NewBufferString(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		body := rec.Body.String()
		if rec.Code != 200 {
			t.Fatalf("post-commit status = %d, want 200; body=%s", rec.Code, body)
		}
		if strings.Contains(body, secretCanary) {
			t.Fatalf("stream error leaked upstream text: %s", body)
		}
		if strings.Contains(body, `"finishReason":"STOP"`) || strings.Contains(body, "[DONE]") {
			t.Fatalf("must never emit synthetic finish or DONE: %s", body)
		}
		if !strings.Contains(body, `"status":"INVALID_ARGUMENT"`) || !strings.Contains(body, `"code":400`) {
			t.Fatalf("gemini SSE error missing INVALID_ARGUMENT overflow envelope:\n%s", body)
		}
	})
}

func TestTelemetryRecordsBodyClassifiedErrorClasses(t *testing.T) {
	const secretCanary = "TELEMETRY_SECRET_CANARY_NEVER_STORE"
	cases := []struct {
		name      string
		upStatus  int
		upBody    string
		wantClass string
	}{
		{
			name:      "context_overflow",
			upStatus:  400,
			upBody:    `{"error":{"message":"This model's maximum context length is 128000 tokens. ` + secretCanary + `","code":"context_length_exceeded"}}`,
			wantClass: telemetry.ErrClassContextOverflow,
		},
		{
			name:      "quota_exhausted",
			upStatus:  429,
			upBody:    `{"error":{"message":"You exceeded your current quota ` + secretCanary + `","type":"insufficient_quota","code":"insufficient_quota"}}`,
			wantClass: telemetry.ErrClassQuotaExhausted,
		},
		{
			name:      "content_filter",
			upStatus:  400,
			upBody:    `{"error":{"message":"Blocked by safety ` + secretCanary + `","code":"content_policy_violation"}}`,
			wantClass: telemetry.ErrClassContentFilter,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.upStatus)
				_, _ = w.Write([]byte(tc.upBody))
			}))
			defer up.Close()

			dbPath := filepath.Join(t.TempDir(), "telemetry.db")
			cfg := testTelemetryConfig(t, up.URL+"/v1", config.DialectOpenAIChat, dbPath)
			cfg.Retry.MaxAttempts = 3
			srv := New(cfg)
			defer srv.CloseTelemetry(context.Background())

			req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewBufferString(`{"model":"gpt-4o","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`))
			req.Header.Set("x-api-key", "sk-client-secret-9999")
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)

			if err := srv.Telemetry().Flush(context.Background()); err != nil {
				t.Fatalf("flush: %v", err)
			}
			got := queryAllRequests(t, srv.Telemetry().Store().DB())
			if len(got) != 1 {
				t.Fatalf("got %d rows, want 1", len(got))
			}
			if got[0].ErrorClass != tc.wantClass {
				t.Fatalf("ErrorClass = %q, want %q", got[0].ErrorClass, tc.wantClass)
			}
			rawDB, err := os.ReadFile(dbPath)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(rawDB), secretCanary) {
				t.Fatalf("privacy violation: DB file contains upstream error canary")
			}
		})
	}
}
