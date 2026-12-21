package server

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/telemetry"
	_ "modernc.org/sqlite"
)

func loadTestConfig(t *testing.T, toml string) *config.Config {
	t.Helper()
	p := filepath.Join(t.TempDir(), "router.toml")
	if err := os.WriteFile(p, []byte(toml), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := config.LoadWithOptions(p, config.LoadOptions{NoDefaultEnv: true})
	if err != nil {
		t.Fatalf("Load failed: %v\nconfig:\n%s", err, toml)
	}
	return cfg
}

func doJSONPost(t *testing.T, srv *Server, path, body string, hdrs map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range hdrs {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func okChatResponse(model, text string) string {
	return fmt.Sprintf(`{"id":"chatcmpl-1","object":"chat.completion","created":1700000000,"model":%q,"choices":[{"index":0,"message":{"role":"assistant","content":%q},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`, model, text)
}

func okAnthropicResponse(model, text string) string {
	return fmt.Sprintf(`{"id":"msg_1","type":"message","role":"assistant","model":%q,"content":[{"type":"text","text":%q}],"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":10,"output_tokens":5}}`, model, text)
}

func TestFallbackFailureClassesTable(t *testing.T) {
	const secretUpstreamLeak = "SECRET_UPSTREAM_BODY_TEXT_NEVER_LEAK"

	cases := []struct {
		name          string
		status        int
		body          string
		wantFallback  bool
		wantClass     string
		wantFinalCode int
	}{
		{
			name:          "429 rate_limit falls back",
			status:        429,
			body:          `{"error":{"type":"rate_limit_error","message":"slow down ` + secretUpstreamLeak + `"}}`,
			wantFallback:  true,
			wantClass:     "rate_limit",
			wantFinalCode: 200,
		},
		{
			name:          "429 quota_exhausted falls back",
			status:        429,
			body:          `{"error":{"code":"insufficient_quota","message":"quota gone ` + secretUpstreamLeak + `"}}`,
			wantFallback:  true,
			wantClass:     "quota_exhausted",
			wantFinalCode: 200,
		},
		{
			name:          "503 overloaded falls back",
			status:        503,
			body:          `{"error":{"type":"overloaded_error","message":"busy ` + secretUpstreamLeak + `"}}`,
			wantFallback:  true,
			wantClass:     "overloaded",
			wantFinalCode: 200,
		},
		{
			name:          "500 server_error falls back",
			status:        500,
			body:          `{"error":{"type":"server_error","message":"internal oops ` + secretUpstreamLeak + `"}}`,
			wantFallback:  true,
			wantClass:     "server_error",
			wantFinalCode: 200,
		},
		{
			name:          "401 provider auth falls back",
			status:        401,
			body:          `{"error":{"code":"invalid_api_key","message":"bad upstream key ` + secretUpstreamLeak + `"}}`,
			wantFallback:  true,
			wantClass:     "auth",
			wantFinalCode: 200,
		},
		{
			name:          "400 content_filter does NOT fall back",
			status:        400,
			body:          `{"error":{"code":"content_filter","message":"blocked by safety"}}`,
			wantFallback:  false,
			wantClass:     "content_filter",
			wantFinalCode: 400,
		},
		{
			name:          "400 invalid_request does NOT fall back",
			status:        400,
			body:          `{"error":{"type":"invalid_request_error","message":"bad parameter"}}`,
			wantFallback:  false,
			wantClass:     "client_error",
			wantFinalCode: 400,
		},
		{
			name:          "504 upstream gateway timeout does NOT fall back",
			status:        504,
			body:          `{"error":{"message":"gateway timeout"}}`,
			wantFallback:  false,
			wantClass:     "upstream_timeout",
			wantFinalCode: 504,
		},
		{
			name:          "400 context_overflow does NOT use regular fallbacks",
			status:        400,
			body:          `{"error":{"code":"context_length_exceeded","message":"maximum context length is 8192 tokens"}}`,
			wantFallback:  false,
			wantClass:     "context_overflow",
			wantFinalCode: 400,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var primaryHits, backupHits atomic.Int32
			primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				primaryHits.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer primarySrv.Close()

			backupSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				backupHits.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(200)
				_, _ = w.Write([]byte(okChatResponse("m-backup", "from-backup")))
			}))
			defer backupSrv.Close()

			cfg := loadTestConfig(t, fmt.Sprintf(`
[server]
auth_mode = "none"

[retry]
max_attempts = 1
deadline = 10.0

[providers.p1]
dialect = "openai-chat"
base_url = %q
api_key = "k1"

[providers.p2]
dialect = "openai-chat"
base_url = %q
api_key = "k2"

[[models]]
name = "route-a"
provider = "p1"
model = "m-primary"
fallbacks = ["route-b"]

[[models]]
name = "route-b"
provider = "p2"
model = "m-backup"
`, primarySrv.URL+"/v1", backupSrv.URL+"/v1"))

			srv := New(cfg)
			rec := doJSONPost(t, srv, "/v1/chat/completions",
				`{"model":"route-a","messages":[{"role":"user","content":"hi"}]}`, nil)

			if rec.Code != tc.wantFinalCode {
				t.Fatalf("status = %d, want %d; body=%s", rec.Code, tc.wantFinalCode, rec.Body.String())
			}
			if primaryHits.Load() != 1 {
				t.Fatalf("primaryHits = %d, want 1", primaryHits.Load())
			}
			if tc.wantFallback {
				if backupHits.Load() != 1 {
					t.Fatalf("backupHits = %d, want 1", backupHits.Load())
				}
				if !strings.Contains(rec.Body.String(), "from-backup") {
					t.Fatalf("expected backup response, got %s", rec.Body.String())
				}
			} else {
				if backupHits.Load() != 0 {
					t.Fatalf("backupHits = %d, want 0 (must not fall back)", backupHits.Load())
				}
			}
			attemptsHdr := rec.Header().Get(AttemptsHeaderName)
			if !strings.Contains(attemptsHdr, "class="+tc.wantClass) {
				t.Fatalf("attempts header = %q, want class=%s", attemptsHdr, tc.wantClass)
			}
			if strings.Contains(attemptsHdr, secretUpstreamLeak) {
				t.Fatalf("attempts header leaked upstream body text: %q", attemptsHdr)
			}
		})
	}
}

func TestFallbackPreSendConnectionRefused(t *testing.T) {
	// Allocate and immediately close a local listener to guarantee ECONNREFUSED.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	deadAddr := ln.Addr().String()
	_ = ln.Close()

	var backupHits atomic.Int32
	backupSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backupHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(okChatResponse("m-backup", "saved")))
	}))
	defer backupSrv.Close()

	cfg := loadTestConfig(t, fmt.Sprintf(`
[server]
auth_mode = "none"

[retry]
max_attempts = 2
connect_errors = true
backoff_base = 0.01
backoff_max = 0.02
deadline = 5.0

[providers.dead]
dialect = "openai-chat"
base_url = "http://%s/v1"
api_key = "k1"

[providers.alive]
dialect = "openai-chat"
base_url = %q
api_key = "k2"

[[models]]
name = "route-a"
provider = "dead"
model = "m-a"
fallbacks = ["route-b"]

[[models]]
name = "route-b"
provider = "alive"
model = "m-backup"
`, deadAddr, backupSrv.URL+"/v1"))

	srv := New(cfg)
	rec := doJSONPost(t, srv, "/v1/chat/completions",
		`{"model":"route-a","messages":[{"role":"user","content":"hi"}]}`, nil)
	if rec.Code != 200 {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if backupHits.Load() != 1 {
		t.Fatalf("backupHits = %d, want 1", backupHits.Load())
	}
	wantHdr := "route-a;status=502;class=connect_error, route-b;status=200"
	if got := rec.Header().Get(AttemptsHeaderName); got != wantHdr {
		t.Fatalf("attempts header = %q, want %q", got, wantHdr)
	}
}

func TestFallbackContextWindowFallbacksOnly(t *testing.T) {
	var primaryHits, regularHits, longHits atomic.Int32
	primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(400)
		_, _ = w.Write([]byte(`{"error":{"code":"context_length_exceeded","message":"This model's maximum context length is 8192 tokens. However, your messages resulted in 12000 tokens."}}`))
	}))
	defer primarySrv.Close()

	regularSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		regularHits.Add(1)
		w.WriteHeader(200)
		_, _ = w.Write([]byte(okChatResponse("m-reg", "wrong")))
	}))
	defer regularSrv.Close()

	longSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		longHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		_, _ = w.Write([]byte(okChatResponse("m-long", "long-context-ok")))
	}))
	defer longSrv.Close()

	cfg := loadTestConfig(t, fmt.Sprintf(`
[server]
auth_mode = "none"

[providers.p1]
dialect = "openai-chat"
base_url = %q
api_key = "k1"

[providers.p2]
dialect = "openai-chat"
base_url = %q
api_key = "k2"

[providers.plong]
dialect = "openai-chat"
base_url = %q
api_key = "k3"

[[models]]
name = "route-a"
provider = "p1"
model = "m-a"
fallbacks = ["route-reg"]
context_window_fallbacks = ["route-long"]

[[models]]
name = "route-reg"
provider = "p2"
model = "m-reg"

[[models]]
name = "route-long"
provider = "plong"
model = "m-long"
`, primarySrv.URL+"/v1", regularSrv.URL+"/v1", longSrv.URL+"/v1"))

	srv := New(cfg)
	rec := doJSONPost(t, srv, "/v1/chat/completions",
		`{"model":"route-a","messages":[{"role":"user","content":"huge prompt"}]}`, nil)
	if rec.Code != 200 {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if primaryHits.Load() != 1 || regularHits.Load() != 0 || longHits.Load() != 1 {
		t.Fatalf("hits primary=%d regular=%d long=%d, want 1/0/1",
			primaryHits.Load(), regularHits.Load(), longHits.Load())
	}
	if !strings.Contains(rec.Body.String(), "long-context-ok") {
		t.Fatalf("body = %s", rec.Body.String())
	}
	wantHdr := "route-a;status=400;class=context_overflow, route-long;status=200"
	if got := rec.Header().Get(AttemptsHeaderName); got != wantHdr {
		t.Fatalf("attempts = %q, want %q", got, wantHdr)
	}
}

func TestFallbackCrossDialectChatToAnthropicWithParamsAndBeta(t *testing.T) {
	var seenAnthropicBody []byte
	var seenAnthropicBeta string

	chatSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(429)
		_, _ = w.Write([]byte(`{"error":{"code":"insufficient_quota","message":"no credits left"}}`))
	}))
	defer chatSrv.Close()

	anthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAnthropicBeta = r.Header.Get("Anthropic-Beta")
		seenAnthropicBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		_, _ = w.Write([]byte(okAnthropicResponse("claude-sonnet-4-5", "hello from anthropic")))
	}))
	defer anthSrv.Close()

	cfg := loadTestConfig(t, fmt.Sprintf(`
[server]
auth_mode = "none"

[providers.openai]
dialect = "openai-chat"
base_url = %q
api_key = "k-oa"

[providers.anth]
dialect = "anthropic"
base_url = %q
api_key = "k-an"
compatibility = "lossy"
anthropic_beta = "allowlist"
anthropic_beta_allow = ["prompt-caching-2024-07-31"]

[[models]]
name = "smart"
provider = "openai"
model = "gpt-5"
fallbacks = ["smart-anth"]

[[models]]
name = "smart-anth"
provider = "anth"
model = "claude-sonnet-4-5"

[models.force]
temperature = 0.25
`, chatSrv.URL+"/v1", anthSrv.URL))

	srv := New(cfg)
	rec := doJSONPost(t, srv, "/v1/chat/completions",
		`{"model":"smart","temperature":0.9,"messages":[{"role":"user","content":"hi"}]}`,
		map[string]string{"Anthropic-Beta": "prompt-caching-2024-07-31, disallowed-beta"})

	if rec.Code != 200 {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		Model   string `json:"model"`
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("invalid chat response JSON: %v (%s)", err, rec.Body.String())
	}
	if len(out.Choices) != 1 || out.Choices[0].Message.Content != "hello from anthropic" {
		t.Fatalf("unexpected translated chat response: %s", rec.Body.String())
	}
	// Verify per-target anthropic_beta allowlist applied on fallback.
	if seenAnthropicBeta != "prompt-caching-2024-07-31" {
		t.Fatalf("Anthropic-Beta = %q, want prompt-caching-2024-07-31", seenAnthropicBeta)
	}
	// Verify per-target force.temperature = 0.25 applied on fallback.
	var anthReq map[string]any
	if err := json.Unmarshal(seenAnthropicBody, &anthReq); err != nil {
		t.Fatalf("anthropic req JSON: %v", err)
	}
	if temp, _ := anthReq["temperature"].(float64); temp != 0.25 {
		t.Fatalf("anthropic req temperature = %v, want 0.25", anthReq["temperature"])
	}
	if anthReq["model"] != "claude-sonnet-4-5" {
		t.Fatalf("anthropic req model = %v", anthReq["model"])
	}
	wantHdr := "smart;status=429;class=quota_exhausted, smart-anth;status=200"
	if got := rec.Header().Get(AttemptsHeaderName); got != wantHdr {
		t.Fatalf("attempts = %q, want %q", got, wantHdr)
	}
}

func TestFallbackCrossDialectInBandSSEError(t *testing.T) {
	// Primary streams HTTP 200 text/event-stream, but its very first SSE event
	// is an in-band overloaded_error; stream-start holdback must turn it into
	// a pre-commit error and trigger fallback to Anthropic SSE!
	chatSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		_, _ = w.Write([]byte("data: {\"error\":{\"type\":\"overloaded_error\",\"message\":\"busy\"}}\n\n"))
	}))
	defer chatSrv.Close()

	anthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_s1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-s\",\"content\":[],\"stop_reason\":null,\"stop_sequence\":null,\"usage\":{\"input_tokens\":5,\"output_tokens\":0}}}\n\n")
		_, _ = io.WriteString(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		_, _ = io.WriteString(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"stream-ok\"}}\n\n")
		_, _ = io.WriteString(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		_, _ = io.WriteString(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\",\"stop_sequence\":null},\"usage\":{\"output_tokens\":2}}\n\n")
		_, _ = io.WriteString(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer anthSrv.Close()

	cfg := loadTestConfig(t, fmt.Sprintf(`
[server]
auth_mode = "none"

[providers.p1]
dialect = "openai-chat"
base_url = %q
api_key = "k1"

[providers.p2]
dialect = "anthropic"
base_url = %q
api_key = "k2"

[[models]]
name = "s-primary"
provider = "p1"
model = "m1"
fallbacks = ["s-anth"]

[[models]]
name = "s-anth"
provider = "p2"
model = "claude-s"
`, chatSrv.URL+"/v1", anthSrv.URL))

	srv := New(cfg)
	rec := doJSONPost(t, srv, "/v1/chat/completions",
		`{"model":"s-primary","stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if rec.Code != 200 {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "stream-ok") || !strings.Contains(rec.Body.String(), "data: [DONE]") {
		t.Fatalf("expected translated chat SSE stream, got: %s", rec.Body.String())
	}
	wantHdr := "s-primary;status=503;class=overloaded, s-anth;status=200"
	if got := rec.Header().Get(AttemptsHeaderName); got != wantHdr {
		t.Fatalf("attempts = %q, want %q", got, wantHdr)
	}
}

func TestNoFallbackAfterFirstCommittedByte(t *testing.T) {
	t.Run("native stream truncation after first chunk", func(t *testing.T) {
		var backupHits atomic.Int32
		primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			_, _ = io.WriteString(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\n")
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			// Abruptly end without [DONE] after first byte committed.
		}))
		defer primarySrv.Close()

		backupSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			backupHits.Add(1)
			w.WriteHeader(200)
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		}))
		defer backupSrv.Close()

		cfg := loadTestConfig(t, fmt.Sprintf(`
[server]
auth_mode = "none"

[providers.p1]
dialect = "openai-chat"
base_url = %q
api_key = "k1"

[providers.p2]
dialect = "openai-chat"
base_url = %q
api_key = "k2"

[[models]]
name = "a"
provider = "p1"
model = "m1"
fallbacks = ["b"]

[[models]]
name = "b"
provider = "p2"
model = "m2"
`, primarySrv.URL+"/v1", backupSrv.URL+"/v1"))

		srv := New(cfg)
		rec := doJSONPost(t, srv, "/v1/chat/completions",
			`{"model":"a","stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
		if rec.Code != 200 {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if backupHits.Load() != 0 {
			t.Fatalf("backupHits = %d, want 0 (no fallback after committed byte)", backupHits.Load())
		}
		if strings.Contains(rec.Body.String(), "[DONE]") {
			t.Fatalf("must not emit synthetic [DONE]: %s", rec.Body.String())
		}
	})

	t.Run("translated stream truncation after first delta", func(t *testing.T) {
		var backupHits atomic.Int32
		primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"c1\",\"content\":[],\"stop_reason\":null,\"stop_sequence\":null,\"usage\":{\"input_tokens\":5,\"output_tokens\":0}}}\n\n")
			_, _ = io.WriteString(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
			_, _ = io.WriteString(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"partial\"}}\n\n")
			// Truncate mid-stream without message_delta/message_stop.
		}))
		defer primarySrv.Close()

		backupSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			backupHits.Add(1)
			w.WriteHeader(200)
			_, _ = io.WriteString(w, okChatResponse("m2", "should-not-run"))
		}))
		defer backupSrv.Close()

		cfg := loadTestConfig(t, fmt.Sprintf(`
[server]
auth_mode = "none"

[providers.p1]
dialect = "anthropic"
base_url = %q
api_key = "k1"

[providers.p2]
dialect = "openai-chat"
base_url = %q
api_key = "k2"

[[models]]
name = "a"
provider = "p1"
model = "c1"
fallbacks = ["b"]

[[models]]
name = "b"
provider = "p2"
model = "m2"
`, primarySrv.URL, backupSrv.URL+"/v1"))

		srv := New(cfg)
		rec := doJSONPost(t, srv, "/v1/chat/completions",
			`{"model":"a","stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
		if rec.Code != 200 {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if backupHits.Load() != 0 {
			t.Fatalf("backupHits = %d, want 0 (no fallback after committed byte)", backupHits.Load())
		}
		if strings.Contains(rec.Body.String(), "[DONE]") {
			t.Fatalf("must not emit synthetic [DONE]: %s", rec.Body.String())
		}
	})

	t.Run("non-streaming translated bad upstream 200 body does NOT fall back", func(t *testing.T) {
		var backupHits atomic.Int32
		primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(200)
			_, _ = w.Write([]byte(`{"not":"valid anthropic response"}`))
		}))
		defer primarySrv.Close()

		backupSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			backupHits.Add(1)
			w.WriteHeader(200)
			_, _ = w.Write([]byte(okChatResponse("m2", "nope")))
		}))
		defer backupSrv.Close()

		cfg := loadTestConfig(t, fmt.Sprintf(`
[server]
auth_mode = "none"

[providers.p1]
dialect = "anthropic"
base_url = %q
api_key = "k1"

[providers.p2]
dialect = "openai-chat"
base_url = %q
api_key = "k2"

[[models]]
name = "a"
provider = "p1"
model = "c1"
fallbacks = ["b"]

[[models]]
name = "b"
provider = "p2"
model = "m2"
`, primarySrv.URL, backupSrv.URL+"/v1"))

		srv := New(cfg)
		rec := doJSONPost(t, srv, "/v1/chat/completions",
			`{"model":"a","messages":[{"role":"user","content":"hi"}]}`, nil)
		if rec.Code != 502 {
			t.Fatalf("status = %d, want 502; body=%s", rec.Code, rec.Body.String())
		}
		if backupHits.Load() != 0 {
			t.Fatalf("backupHits = %d, want 0 (upstream already returned 200)", backupHits.Load())
		}
	})
}

func TestFallbackStrictTargetSkip(t *testing.T) {
	var strictHits, lossyHits atomic.Int32
	strictSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		strictHits.Add(1)
		w.WriteHeader(200)
		_, _ = w.Write([]byte(okAnthropicResponse("c1", "should-not-hit")))
	}))
	defer strictSrv.Close()

	lossySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lossyHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		_, _ = w.Write([]byte(okAnthropicResponse("c2", "lossy-served")))
	}))
	defer lossySrv.Close()

	cfg := loadTestConfig(t, fmt.Sprintf(`
[server]
auth_mode = "none"

[providers.p_strict]
dialect = "anthropic"
base_url = %q
api_key = "k1"
compatibility = "strict"

[providers.p_lossy]
dialect = "anthropic"
base_url = %q
api_key = "k2"
compatibility = "lossy"

[[models]]
name = "route-strict"
provider = "p_strict"
model = "c1"
fallbacks = ["route-lossy"]

[[models]]
name = "route-lossy"
provider = "p_lossy"
model = "c2"
`, strictSrv.URL, lossySrv.URL))

	srv := New(cfg)
	// temperature = 1.5 exceeds Anthropic's [0,1] bound -> strict refuses pre-I/O with translation_loss;
	// lossy drops temperature and emits X-Model-Router-Loss.
	rec := doJSONPost(t, srv, "/v1/chat/completions",
		`{"model":"route-strict","temperature":1.5,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if rec.Code != 200 {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if strictHits.Load() != 0 {
		t.Fatalf("strict target must be skipped pre-I/O, got %d hits", strictHits.Load())
	}
	if lossyHits.Load() != 1 {
		t.Fatalf("lossyHits = %d, want 1", lossyHits.Load())
	}
	if rec.Header().Get("X-Model-Router-Loss") == "" {
		t.Fatalf("expected X-Model-Router-Loss from lossy fallback target")
	}
	wantHdr := "route-strict;status=400;class=translation_loss;skipped=strict, route-lossy;status=200"
	if got := rec.Header().Get(AttemptsHeaderName); got != wantHdr {
		t.Fatalf("attempts = %q, want %q", got, wantHdr)
	}
}

func TestFallbackFirstByteTimeoutDefaultVsOptIn(t *testing.T) {
	makeSrv := func(optIn bool) (*Server, *atomic.Int32, func()) {
		var backupHits atomic.Int32
		slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
		}))
		backupSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			backupHits.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			_, _ = io.WriteString(w, "data: {\"id\":\"c2\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"backup-stream\"}}]}\n\ndata: [DONE]\n\n")
		}))

		cfg := loadTestConfig(t, fmt.Sprintf(`
[server]
auth_mode = "none"

[retry]
max_attempts = 1
deadline = 5.0

[providers.slow]
dialect = "openai-chat"
base_url = %q
api_key = "k1"
first_byte_timeout = 0.08

[providers.fast]
dialect = "openai-chat"
base_url = %q
api_key = "k2"

[[models]]
name = "a"
provider = "slow"
model = "m1"
fallbacks = ["b"]
fallback_on_first_byte_timeout = %t

[[models]]
name = "b"
provider = "fast"
model = "m2"
`, slowSrv.URL+"/v1", backupSrv.URL+"/v1", optIn))

		cleanup := func() {
			slowSrv.Close()
			backupSrv.Close()
		}
		return New(cfg), &backupHits, cleanup
	}

	t.Run("default false does not fall back", func(t *testing.T) {
		srv, backupHits, cleanup := makeSrv(false)
		defer cleanup()
		rec := doJSONPost(t, srv, "/v1/chat/completions",
			`{"model":"a","stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
		if rec.Code != 504 {
			t.Fatalf("status = %d, want 504; body=%s", rec.Code, rec.Body.String())
		}
		if backupHits.Load() != 0 {
			t.Fatalf("backupHits = %d, want 0 by default", backupHits.Load())
		}
		if got := rec.Header().Get(AttemptsHeaderName); !strings.Contains(got, "class=first_byte_timeout") {
			t.Fatalf("attempts = %q, want class=first_byte_timeout", got)
		}
	})

	t.Run("opt-in true falls back pre-commit", func(t *testing.T) {
		srv, backupHits, cleanup := makeSrv(true)
		defer cleanup()
		rec := doJSONPost(t, srv, "/v1/chat/completions",
			`{"model":"a","stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
		if rec.Code != 200 {
			t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
		if backupHits.Load() != 1 {
			t.Fatalf("backupHits = %d, want 1", backupHits.Load())
		}
		if !strings.Contains(rec.Body.String(), "backup-stream") {
			t.Fatalf("body = %s", rec.Body.String())
		}
		wantHdr := "a;status=504;class=first_byte_timeout, b;status=200"
		if got := rec.Header().Get(AttemptsHeaderName); got != wantHdr {
			t.Fatalf("attempts = %q, want %q", got, wantHdr)
		}
	})

	t.Run("stream_idle_timeout after keepalive never falls back even when opt-in true", func(t *testing.T) {
		var backupHits atomic.Int32
		idleSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			_, _ = io.WriteString(w, ": keepalive\n\n")
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
		}))
		defer idleSrv.Close()

		backupSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			backupHits.Add(1)
			w.WriteHeader(200)
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		}))
		defer backupSrv.Close()

		cfg := loadTestConfig(t, fmt.Sprintf(`
[server]
auth_mode = "none"

[retry]
max_attempts = 1
deadline = 5.0

[providers.idle]
dialect = "openai-chat"
base_url = %q
api_key = "k1"
first_byte_timeout = 1.0
stream_idle_timeout = 0.08

[providers.fast]
dialect = "openai-chat"
base_url = %q
api_key = "k2"

[[models]]
name = "a"
provider = "idle"
model = "m1"
fallbacks = ["b"]
fallback_on_first_byte_timeout = true

[[models]]
name = "b"
provider = "fast"
model = "m2"
`, idleSrv.URL+"/v1", backupSrv.URL+"/v1"))

		srv := New(cfg)
		rec := doJSONPost(t, srv, "/v1/chat/completions",
			`{"model":"a","stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
		if rec.Code != 504 {
			t.Fatalf("status = %d, want 504; body=%s", rec.Code, rec.Body.String())
		}
		if backupHits.Load() != 0 {
			t.Fatalf("backupHits = %d, want 0 (stream_idle_timeout must never fall back)", backupHits.Load())
		}
		if got := rec.Header().Get(AttemptsHeaderName); !strings.Contains(got, "class=stream_idle_timeout") {
			t.Fatalf("attempts = %q, want class=stream_idle_timeout", got)
		}
	})
}

func TestFallbackAllTargetsFailPreservesLastUpstreamError(t *testing.T) {
	p1Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(429)
		_, _ = w.Write([]byte(`{"error":{"code":"insufficient_quota","message":"p1 out"}}`))
	}))
	defer p1Srv.Close()

	p2Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(503)
		_, _ = w.Write([]byte(`{"error":{"type":"overloaded_error","message":"p2 raw body preserved"}}`))
	}))
	defer p2Srv.Close()

	cfg := loadTestConfig(t, fmt.Sprintf(`
[server]
auth_mode = "none"

[providers.p1]
dialect = "openai-chat"
base_url = %q
api_key = "k1"

[providers.p2]
dialect = "openai-chat"
base_url = %q
api_key = "k2"

[[models]]
name = "a"
provider = "p1"
model = "m1"
fallbacks = ["b"]

[[models]]
name = "b"
provider = "p2"
model = "m2"
`, p1Srv.URL+"/v1", p2Srv.URL+"/v1"))

	srv := New(cfg)
	rec := doJSONPost(t, srv, "/v1/chat/completions",
		`{"model":"a","messages":[{"role":"user","content":"hi"}]}`, nil)
	if rec.Code != 503 {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "p2 raw body preserved") {
		t.Fatalf("expected native last-attempt raw body preserved, got: %s", rec.Body.String())
	}
	wantHdr := "a;status=429;class=quota_exhausted, b;status=503;class=overloaded"
	if got := rec.Header().Get(AttemptsHeaderName); got != wantHdr {
		t.Fatalf("attempts = %q, want %q", got, wantHdr)
	}
}

func TestFallbackSameTargetRetriesAndDeadlineExhaustion(t *testing.T) {
	var primaryHits, backupHits atomic.Int32
	primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryHits.Add(1)
		time.Sleep(70 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(503)
		_, _ = w.Write([]byte(`{"error":{"type":"overloaded_error","message":"busy"}}`))
	}))
	defer primarySrv.Close()

	backupSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backupHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		_, _ = w.Write([]byte(okChatResponse("m2", "ok")))
	}))
	defer backupSrv.Close()

	t.Run("same-target retries finish before fallback", func(t *testing.T) {
		primaryHits.Store(0)
		backupHits.Store(0)
		cfg := loadTestConfig(t, fmt.Sprintf(`
[server]
auth_mode = "none"

[retry]
max_attempts = 2
statuses = [503]
backoff_base = 0.01
backoff_max = 0.02
deadline = 5.0

[providers.p1]
dialect = "openai-chat"
base_url = %q
api_key = "k1"

[providers.p2]
dialect = "openai-chat"
base_url = %q
api_key = "k2"

[[models]]
name = "a"
provider = "p1"
model = "m1"
fallbacks = ["b"]

[[models]]
name = "b"
provider = "p2"
model = "m2"
`, primarySrv.URL+"/v1", backupSrv.URL+"/v1"))

		srv := New(cfg)
		rec := doJSONPost(t, srv, "/v1/chat/completions",
			`{"model":"a","messages":[{"role":"user","content":"hi"}]}`, nil)
		if rec.Code != 200 {
			t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
		if primaryHits.Load() != 2 {
			t.Fatalf("primaryHits = %d, want 2 (same-target retries first)", primaryHits.Load())
		}
		if backupHits.Load() != 1 {
			t.Fatalf("backupHits = %d, want 1", backupHits.Load())
		}
	})

	t.Run("deadline exhaustion stops fallback", func(t *testing.T) {
		primaryHits.Store(0)
		backupHits.Store(0)
		cfg := loadTestConfig(t, fmt.Sprintf(`
[server]
auth_mode = "none"

[retry]
max_attempts = 1
deadline = 0.04

[providers.p1]
dialect = "openai-chat"
base_url = %q
api_key = "k1"

[providers.p2]
dialect = "openai-chat"
base_url = %q
api_key = "k2"

[[models]]
name = "a"
provider = "p1"
model = "m1"
fallbacks = ["b"]

[[models]]
name = "b"
provider = "p2"
model = "m2"
`, primarySrv.URL+"/v1", backupSrv.URL+"/v1"))

		srv := New(cfg)
		rec := doJSONPost(t, srv, "/v1/chat/completions",
			`{"model":"a","messages":[{"role":"user","content":"hi"}]}`, nil)
		if rec.Code != 504 {
			t.Fatalf("status = %d, want 504; body=%s", rec.Code, rec.Body.String())
		}
		if backupHits.Load() != 0 {
			t.Fatalf("backupHits = %d, want 0 after deadline exhaustion", backupHits.Load())
		}
	})
}

func TestFallbackStickySession(t *testing.T) {
	var failPrimary atomic.Bool
	failPrimary.Store(true)
	var p1Hits, p2Hits atomic.Int32

	p1Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p1Hits.Add(1)
		if failPrimary.Load() {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(429)
			_, _ = w.Write([]byte(`{"error":{"code":"insufficient_quota","message":"exhausted"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(okChatResponse("m1", "from-p1")))
	}))
	defer p1Srv.Close()

	p2Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p2Hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(okChatResponse("m2", "from-p2")))
	}))
	defer p2Srv.Close()

	cfg := loadTestConfig(t, fmt.Sprintf(`
[server]
auth_mode = "none"

[providers.p1]
dialect = "openai-chat"
base_url = %q
api_key = "k1"

[providers.p2]
dialect = "openai-chat"
base_url = %q
api_key = "k2"

[[models]]
name = "a"
provider = "p1"
model = "m1"
fallbacks = ["b"]
sticky_session = true
sticky_session_ttl = 600

[[models]]
name = "b"
provider = "p2"
model = "m2"
`, p1Srv.URL+"/v1", p2Srv.URL+"/v1"))

	srv := New(cfg)

	// Turn 1 (sess-1): primary fails -> falls back to b -> pins (a, sess-1) -> b.
	rec1 := doJSONPost(t, srv, "/v1/chat/completions",
		`{"model":"a","messages":[{"role":"user","content":"turn1"}]}`,
		map[string]string{"X-Session-Id": "sess-1"})
	if rec1.Code != 200 || !strings.Contains(rec1.Body.String(), "from-p2") {
		t.Fatalf("turn 1 failed: %d %s", rec1.Code, rec1.Body.String())
	}
	if p1Hits.Load() != 1 || p2Hits.Load() != 1 {
		t.Fatalf("turn 1 hits p1=%d p2=%d, want 1/1", p1Hits.Load(), p2Hits.Load())
	}

	// Primary recovers, but sess-1 stays sticky on b to keep prompt caches warm.
	failPrimary.Store(false)
	rec2 := doJSONPost(t, srv, "/v1/chat/completions",
		`{"model":"a","messages":[{"role":"user","content":"turn2"}]}`,
		map[string]string{"X-Session-Id": "sess-1"})
	if rec2.Code != 200 || !strings.Contains(rec2.Body.String(), "from-p2") {
		t.Fatalf("turn 2 failed: %d %s", rec2.Code, rec2.Body.String())
	}
	if p1Hits.Load() != 1 || p2Hits.Load() != 2 {
		t.Fatalf("turn 2 hits p1=%d p2=%d, want 1/2 (sticky)", p1Hits.Load(), p2Hits.Load())
	}
	if got := rec2.Header().Get(AttemptsHeaderName); got != "b;status=200;sticky=1" {
		t.Fatalf("turn 2 attempts = %q, want b;status=200;sticky=1", got)
	}

	// A different session (sess-2) starts at primary a and hits p1.
	rec3 := doJSONPost(t, srv, "/v1/chat/completions",
		`{"model":"a","messages":[{"role":"user","content":"other"}]}`,
		map[string]string{"X-Session-Id": "sess-2"})
	if rec3.Code != 200 || !strings.Contains(rec3.Body.String(), "from-p1") {
		t.Fatalf("turn 3 failed: %d %s", rec3.Code, rec3.Body.String())
	}
	if p1Hits.Load() != 2 {
		t.Fatalf("turn 3 p1Hits = %d, want 2", p1Hits.Load())
	}
}

func TestFallbackAllFourIngressDialects(t *testing.T) {
	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(503)
		_, _ = w.Write([]byte(`{"error":{"type":"overloaded_error","message":"down"}}`))
	}))
	defer failSrv.Close()

	okChatSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		_, _ = w.Write([]byte(okChatResponse("chat-backup", "universal-backup-ok")))
	}))
	defer okChatSrv.Close()

	cfg := loadTestConfig(t, fmt.Sprintf(`
[server]
auth_mode = "none"

[providers.p_resp_fail]
dialect = "openai-responses"
base_url = %q
api_key = "k1"

[providers.p_anth_fail]
dialect = "anthropic"
base_url = %q
api_key = "k2"

[providers.p_gem_fail]
dialect = "gemini"
base_url = %q
api_key = "k3"

[providers.p_chat_ok]
dialect = "openai-chat"
base_url = %q
api_key = "k4"
compatibility = "lossy"

[[models]]
name = "resp-primary"
provider = "p_resp_fail"
model = "r1"
fallbacks = ["chat-backup"]

[[models]]
name = "anth-primary"
provider = "p_anth_fail"
model = "a1"
fallbacks = ["chat-backup"]

[[models]]
name = "gem-primary"
provider = "p_gem_fail"
model = "g1"
fallbacks = ["chat-backup"]

[[models]]
name = "chat-backup"
provider = "p_chat_ok"
model = "chat-backup"
`, failSrv.URL+"/v1", failSrv.URL, failSrv.URL+"/v1beta", okChatSrv.URL+"/v1"))

	srv := New(cfg)

	// 1. Responses ingress -> fails native Responses -> falls back to translated Chat.
	r1 := doJSONPost(t, srv, "/v1/responses",
		`{"model":"resp-primary","input":"hello"}`, nil)
	if r1.Code != 200 || !strings.Contains(r1.Body.String(), "universal-backup-ok") {
		t.Fatalf("responses fallback failed: %d %s", r1.Code, r1.Body.String())
	}
	if got := r1.Header().Get(AttemptsHeaderName); got != "resp-primary;status=503;class=overloaded, chat-backup;status=200" {
		t.Fatalf("responses attempts = %q", got)
	}

	// 2. Anthropic ingress -> fails native Anthropic -> falls back to translated Chat.
	r2 := doJSONPost(t, srv, "/v1/messages",
		`{"model":"anth-primary","max_tokens":64,"messages":[{"role":"user","content":"hello"}]}`, nil)
	if r2.Code != 200 || !strings.Contains(r2.Body.String(), "universal-backup-ok") {
		t.Fatalf("anthropic fallback failed: %d %s", r2.Code, r2.Body.String())
	}
	if got := r2.Header().Get(AttemptsHeaderName); got != "anth-primary;status=503;class=overloaded, chat-backup;status=200" {
		t.Fatalf("anthropic attempts = %q", got)
	}

	// 3. Gemini ingress -> fails native Gemini -> falls back to translated Chat.
	r3 := doJSONPost(t, srv, "/v1beta/models/gem-primary:generateContent",
		`{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`, nil)
	if r3.Code != 200 || !strings.Contains(r3.Body.String(), "universal-backup-ok") {
		t.Fatalf("gemini fallback failed: %d %s", r3.Code, r3.Body.String())
	}
	if got := r3.Header().Get(AttemptsHeaderName); got != "gem-primary;status=503;class=overloaded, chat-backup;status=200" {
		t.Fatalf("gemini attempts = %q", got)
	}
}

func TestFallbackTelemetryMetadataAndMigration(t *testing.T) {
	p1Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(429)
		_, _ = w.Write([]byte(`{"error":{"code":"insufficient_quota","message":"RAW_SECRET_MSG"}}`))
	}))
	defer p1Srv.Close()

	p2Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		_, _ = w.Write([]byte(okAnthropicResponse("claude-backup", "ok")))
	}))
	defer p2Srv.Close()

	dbPath := filepath.Join(t.TempDir(), "telemetry.db")
	cfg := loadTestConfig(t, fmt.Sprintf(`
[server]
auth_mode = "none"

[telemetry]
db_path = %q

[providers.p1]
dialect = "openai-chat"
base_url = %q
api_key = "k1"

[providers.p2]
dialect = "anthropic"
base_url = %q
api_key = "k2"

[[models]]
name = "route-a"
provider = "p1"
model = "m-a"
fallbacks = ["route-b"]

[[models]]
name = "route-b"
provider = "p2"
model = "claude-backup"
`, dbPath, p1Srv.URL+"/v1", p2Srv.URL))

	srv := New(cfg)
	defer srv.CloseTelemetry(context.Background())

	rec := doJSONPost(t, srv, "/v1/chat/completions",
		`{"model":"route-a","messages":[{"role":"user","content":"hi"}]}`, nil)
	if rec.Code != 200 {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if err := srv.Telemetry().Flush(context.Background()); err != nil {
		t.Fatalf("flush: %v", err)
	}

	var count int
	if err := srv.Telemetry().Store().DB().QueryRow(`SELECT COUNT(*) FROM requests`).Scan(&count); err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 1 {
		t.Fatalf("expected 1 final telemetry row, got %d", count)
	}
	var model, provider, upstream, fbFrom, fbChain string
	var attempts int
	err := srv.Telemetry().Store().DB().QueryRow(`
		SELECT model, provider, upstream, attempt_count, fallback_from, fallback_chain
		FROM requests LIMIT 1`).Scan(&model, &provider, &upstream, &attempts, &fbFrom, &fbChain)
	if err != nil {
		t.Fatalf("query row: %v", err)
	}
	if model != "claude-backup" || provider != "p2" || upstream != "anthropic" {
		t.Fatalf("got model=%q provider=%q upstream=%q", model, provider, upstream)
	}
	if attempts != 2 || fbFrom != "route-a" {
		t.Fatalf("got attempts=%d fallback_from=%q, want 2 / route-a", attempts, fbFrom)
	}
	wantChain := "route-a;status=429;class=quota_exhausted, route-b;status=200"
	if fbChain != wantChain {
		t.Fatalf("fallback_chain = %q, want %q", fbChain, wantChain)
	}
	if strings.Contains(fbChain, "RAW_SECRET_MSG") {
		t.Fatalf("telemetry leaked raw upstream text: %q", fbChain)
	}

	// Verify legacy SQLite migration adds attempt_count, fallback_from, fallback_chain.
	legacyPath := filepath.Join(t.TempDir(), "legacy.db")
	rawDB, err := sql.Open("sqlite", legacyPath)
	if err != nil {
		t.Fatalf("open legacy: %v", err)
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
		routing_ms INTEGER NOT NULL DEFAULT 0, connect_ms INTEGER NOT NULL DEFAULT 0,
		ttft_ms INTEGER NOT NULL DEFAULT 0, duration_ms INTEGER NOT NULL DEFAULT 0,
		input_tokens INTEGER NOT NULL DEFAULT 0, cache_read_tokens INTEGER NOT NULL DEFAULT 0,
		cache_write_tokens INTEGER NOT NULL DEFAULT 0, output_tokens INTEGER NOT NULL DEFAULT 0,
		reasoning_tokens INTEGER NOT NULL DEFAULT 0, cost_usd REAL NOT NULL DEFAULT 0.0
	)`)
	if err != nil {
		t.Fatalf("create legacy: %v", err)
	}
	_ = rawDB.Close()

	st, err := telemetry.OpenStore(legacyPath)
	if err != nil {
		t.Fatalf("OpenStore migration failed: %v", err)
	}
	defer st.Close()
	var a int
	var f1, f2 string
	if err := st.DB().QueryRow(`SELECT attempt_count, fallback_from, fallback_chain FROM requests LIMIT 0`).Scan(&a, &f1, &f2); err != nil && err != sql.ErrNoRows {
		t.Fatalf("migrated columns missing: %v", err)
	}
}

func TestSingleTargetRouteUnaffected(t *testing.T) {
	var seenBody []byte
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		_, _ = w.Write([]byte(okChatResponse("solo", "hi")))
	}))
	defer up.Close()

	cfg := loadTestConfig(t, fmt.Sprintf(`
[server]
auth_mode = "none"

[providers.p1]
dialect = "openai-chat"
base_url = %q
api_key = "k1"

[[models]]
name = "solo"
provider = "p1"
model = "solo"
`, up.URL+"/v1"))

	srv := New(cfg)
	rawReq := `{"model":"solo","messages":[{"role":"user","content":"exact-bytes"}],"seed":9007199254740993}`
	rec := doJSONPost(t, srv, "/v1/chat/completions", rawReq, nil)
	if rec.Code != 200 {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if !bytes.Equal(seenBody, []byte(rawReq)) {
		t.Fatalf("single-target native body mutated: got %s, want %s", seenBody, rawReq)
	}
	if hdr := rec.Header().Get(AttemptsHeaderName); hdr != "" {
		t.Fatalf("single-target route must not emit %s, got %q", AttemptsHeaderName, hdr)
	}
}
