package server

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

func TestNativeStreamStartEmbeddedErrorAllProtocols(t *testing.T) {
	cases := []struct {
		name           string
		path           string
		reqBody        string
		upstreamSSE    string
		wantStatus     int
		wantExactBody  string
		wantContains   []string
		wantOpenAIWrap bool
	}{
		{
			name:          "chat native embedded 429",
			path:          "/v1/chat/completions",
			reqBody:       `{"model":"chat-model","stream":true,"messages":[{"role":"user","content":"Hi"}]}`,
			upstreamSSE:   "data: {\"error\":{\"message\":\"Rate limit exceeded\",\"type\":\"rate_limit_error\",\"code\":429}}\n\n",
			wantStatus:    http.StatusTooManyRequests,
			wantExactBody: `{"error":{"message":"Rate limit exceeded","type":"rate_limit_error","code":429}}`,
		},
		{
			name:          "responses native embedded error object",
			path:          "/v1/responses",
			reqBody:       `{"model":"resp-model","stream":true,"input":"Hi"}`,
			upstreamSSE:   "data: {\"error\":{\"message\":\"Server failure\",\"type\":\"server_error\"}}\n\n",
			wantStatus:    http.StatusInternalServerError,
			wantExactBody: `{"error":{"message":"Server failure","type":"server_error"}}`,
		},
		{
			name:           "responses native flat type error event",
			path:           "/v1/responses",
			reqBody:        `{"model":"resp-model","stream":true,"input":"Hi"}`,
			upstreamSSE:    "event: error\ndata: {\"type\":\"error\",\"code\":\"rate_limit_exceeded\",\"message\":\"Too many requests\",\"param\":null,\"sequence_number\":0}\n\n",
			wantStatus:     http.StatusTooManyRequests,
			wantContains:   []string{`"Too many requests"`, `"rate_limit_exceeded"`},
			wantOpenAIWrap: true,
		},
		{
			name:          "anthropic native overloaded_error",
			path:          "/v1/messages",
			reqBody:       `{"model":"claude-haiku","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"Hi"}]}`,
			upstreamSSE:   "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"Overloaded\"}}\n\n",
			wantStatus:    http.StatusServiceUnavailable,
			wantExactBody: `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`,
		},
		{
			name:          "gemini alt=sse embedded error",
			path:          "/v1beta/models/gem-flash:streamGenerateContent?alt=sse",
			reqBody:       `{"contents":[{"role":"user","parts":[{"text":"Hi"}]}]}`,
			upstreamSSE:   "data: {\"error\":{\"code\":429,\"message\":\"Quota exceeded\",\"status\":\"RESOURCE_EXHAUSTED\"}}\n\n",
			wantStatus:    http.StatusTooManyRequests,
			wantExactBody: `{"error":{"code":429,"message":"Quota exceeded","status":"RESOURCE_EXHAUSTED"}}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newNativeHarness(t, nativeCfg(t))
			h.handler = func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.Header().Set("Retry-After", "12")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, tc.upstreamSSE)
			}
			status, hdr, data := postNative(t, h.router.URL+tc.path, tc.reqBody, nil)
			if status != tc.wantStatus {
				t.Fatalf("status=%d, want %d (body=%s)", status, tc.wantStatus, data)
			}
			if ct := hdr.Get("Content-Type"); ct != "application/json" {
				t.Fatalf("Content-Type=%q, want application/json", ct)
			}
			if ra := hdr.Get("Retry-After"); ra != "12" {
				t.Fatalf("Retry-After=%q, want 12", ra)
			}
			if tc.wantExactBody != "" && string(data) != tc.wantExactBody {
				t.Fatalf("body=%q, want %q", string(data), tc.wantExactBody)
			}
			for _, sub := range tc.wantContains {
				if !strings.Contains(string(data), sub) {
					t.Fatalf("body %q missing %q", string(data), sub)
				}
			}
			if tc.wantOpenAIWrap {
				var env map[string]map[string]any
				if err := json.Unmarshal(data, &env); err != nil || env["error"] == nil {
					t.Fatalf("expected OpenAI error envelope, got %s", data)
				}
			}
		})
	}
}

func TestNativeStreamStartKeepalivesAndExactByteReplay(t *testing.T) {
	cases := []struct {
		name        string
		path        string
		reqBody     string
		upstreamSSE string
	}{
		{
			name:        "chat keepalives and exact replay",
			path:        "/v1/chat/completions",
			reqBody:     `{"model":"chat-model","stream":true,"messages":[{"role":"user","content":"Hi"}]}`,
			upstreamSSE: ": OPENROUTER PROCESSING\n\n: keepalive\n\ndata: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n\n",
		},
		{
			name:        "responses response.failed stays 200 and replays byte-identically",
			path:        "/v1/responses",
			reqBody:     `{"model":"resp-model","stream":true,"input":"Hi"}`,
			upstreamSSE: ": ping\r\n\r\nevent: response.failed\r\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp_1\",\"status\":\"failed\",\"error\":{\"code\":\"server_error\",\"message\":\"boom\"}}}\r\n\r\n",
		},
		{
			name:        "anthropic CRLF keepalive and message_start",
			path:        "/v1/messages",
			reqBody:     `{"model":"claude-haiku","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"Hi"}]}`,
			upstreamSSE: ": keepalive\r\n\r\nevent: message_start\r\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\"}}\r\n\r\nevent: message_stop\r\ndata: {\"type\":\"message_stop\"}\r\n\r\n",
		},
		{
			name:        "gemini alt=sse keepalive and exact replay",
			path:        "/v1beta/models/gem-flash:streamGenerateContent?alt=sse",
			reqBody:     `{"contents":[{"role":"user","parts":[{"text":"Hi"}]}]}`,
			upstreamSSE: ": proxy-wait\n\ndata: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"hello\"}]}}]}\n\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newNativeHarness(t, nativeCfg(t))
			h.handler = func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, tc.upstreamSSE)
				if fl, ok := w.(http.Flusher); ok {
					fl.Flush()
				}
			}
			status, hdr, data := postNative(t, h.router.URL+tc.path, tc.reqBody, nil)
			if status != http.StatusOK {
				t.Fatalf("status=%d, want 200 (body=%s)", status, data)
			}
			if !strings.Contains(hdr.Get("Content-Type"), "text/event-stream") {
				t.Fatalf("Content-Type=%q, want text/event-stream", hdr.Get("Content-Type"))
			}
			if !bytes.Equal(data, []byte(tc.upstreamSSE)) {
				t.Fatalf("replayed stream not byte-identical:\ngot:  %q\nwant: %q", string(data), tc.upstreamSSE)
			}
		})
	}
}

func TestNativeStreamStartEmptyStreamAllProtocols(t *testing.T) {
	cases := []struct {
		name        string
		path        string
		reqBody     string
		contentType string
		upstream    string
		checkBody   func(t *testing.T, data []byte)
	}{
		{
			name:        "chat empty SSE",
			path:        "/v1/chat/completions",
			reqBody:     `{"model":"chat-model","stream":true,"messages":[{"role":"user","content":"Hi"}]}`,
			contentType: "text/event-stream",
			upstream:    "",
			checkBody: func(t *testing.T, data []byte) {
				var env map[string]map[string]any
				if err := json.Unmarshal(data, &env); err != nil || env["error"] == nil {
					t.Fatalf("expected OpenAI error envelope, got %s", data)
				}
			},
		},
		{
			name:        "responses comments-only SSE",
			path:        "/v1/responses",
			reqBody:     `{"model":"resp-model","stream":true,"input":"Hi"}`,
			contentType: "text/event-stream",
			upstream:    ": keepalive\n\n: keepalive\n\n",
			checkBody: func(t *testing.T, data []byte) {
				var env map[string]map[string]any
				if err := json.Unmarshal(data, &env); err != nil || env["error"] == nil {
					t.Fatalf("expected OpenAI error envelope, got %s", data)
				}
			},
		},
		{
			name:        "anthropic empty SSE",
			path:        "/v1/messages",
			reqBody:     `{"model":"claude-haiku","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"Hi"}]}`,
			contentType: "text/event-stream",
			upstream:    ": ping\n\n",
			checkBody: func(t *testing.T, data []byte) {
				var env map[string]any
				if err := json.Unmarshal(data, &env); err != nil || env["type"] != "error" {
					t.Fatalf("expected Anthropic error envelope, got %s", data)
				}
			},
		},
		{
			name:        "gemini alt=sse empty SSE",
			path:        "/v1beta/models/gem-flash:streamGenerateContent?alt=sse",
			reqBody:     `{"contents":[{"role":"user","parts":[{"text":"Hi"}]}]}`,
			contentType: "text/event-stream",
			upstream:    ": wait\n\n",
			checkBody: func(t *testing.T, data []byte) {
				var env map[string]map[string]any
				if err := json.Unmarshal(data, &env); err != nil || env["error"] == nil || env["error"]["status"] != "UNAVAILABLE" {
					t.Fatalf("expected Gemini google.rpc UNAVAILABLE envelope, got %s", data)
				}
			},
		},
		{
			name:        "gemini JSON-array empty body",
			path:        "/v1beta/models/gem-flash:streamGenerateContent",
			reqBody:     `{"contents":[{"role":"user","parts":[{"text":"Hi"}]}]}`,
			contentType: "application/json",
			upstream:    "",
			checkBody: func(t *testing.T, data []byte) {
				var env map[string]map[string]any
				if err := json.Unmarshal(data, &env); err != nil || env["error"] == nil || env["error"]["status"] != "UNAVAILABLE" {
					t.Fatalf("expected Gemini google.rpc UNAVAILABLE envelope, got %s", data)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newNativeHarness(t, nativeCfg(t))
			h.handler = func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tc.contentType)
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, tc.upstream)
			}
			status, _, data := postNative(t, h.router.URL+tc.path, tc.reqBody, nil)
			if status != http.StatusBadGateway {
				t.Fatalf("status=%d, want 502 (body=%s)", status, data)
			}
			if !strings.Contains(string(data), "upstream returned an empty stream") {
				t.Fatalf("missing empty stream message: %s", data)
			}
			tc.checkBody(t, data)
		})
	}
}

func TestNativeStreamStartLineOver64KiBPassesThroughUntouched(t *testing.T) {
	h := newNativeHarness(t, nativeCfg(t))
	bigLine := "data: {\"id\":\"chatcmpl-big\",\"choices\":[{\"delta\":{\"content\":\"" + strings.Repeat("Z", 64*1024+4096) + "\"}}]}\n\ndata: [DONE]\n\n"
	h.handler = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, bigLine)
	}
	status, _, data := postNative(t, h.router.URL+"/v1/chat/completions",
		`{"model":"chat-model","stream":true,"messages":[{"role":"user","content":"Hi"}]}`, nil)
	if status != http.StatusOK {
		t.Fatalf("status=%d, want 200", status)
	}
	if !bytes.Equal(data, []byte(bigLine)) {
		t.Fatalf("oversized line not passed through byte-identically: got len=%d, want len=%d", len(data), len(bigLine))
	}
}

func TestNativeStreamStartRetryOnEmbedded429(t *testing.T) {
	t.Run("retries when 429 configured", func(t *testing.T) {
		cfg := nativeCfg(t)
		cfg.Retry.MaxAttempts = 3
		cfg.Retry.Statuses = []int{429}
		cfg.Retry.BackoffBase = 0.001
		cfg.Retry.BackoffMax = 0.002

		wantStream := "data: {\"id\":\"chatcmpl-ok\",\"choices\":[{\"delta\":{\"content\":\"success\"}}]}\n\ndata: [DONE]\n\n"
		var calls atomic.Int32
		h := newNativeHarness(t, cfg)
		h.handler = func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			if calls.Add(1) == 1 {
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, "data: {\"error\":{\"message\":\"Rate limit exceeded\",\"type\":\"rate_limit_error\",\"code\":429}}\n\n")
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, wantStream)
		}

		status, _, data := postNative(t, h.router.URL+"/v1/chat/completions",
			`{"model":"chat-model","stream":true,"messages":[{"role":"user","content":"Hi"}]}`, nil)
		if status != http.StatusOK {
			t.Fatalf("status=%d, want 200 (body=%s)", status, data)
		}
		if string(data) != wantStream {
			t.Fatalf("body=%q, want %q", string(data), wantStream)
		}
		if got := calls.Load(); got != 2 {
			t.Fatalf("expected 2 upstream attempts, got %d", got)
		}
	})

	t.Run("no retry when 429 not configured", func(t *testing.T) {
		cfg := nativeCfg(t)
		cfg.Retry.MaxAttempts = 3
		cfg.Retry.Statuses = []int{503}
		cfg.Retry.BackoffBase = 0.001
		cfg.Retry.BackoffMax = 0.002

		errPayload := `{"error":{"message":"Rate limit exceeded","type":"rate_limit_error","code":429}}`
		var calls atomic.Int32
		h := newNativeHarness(t, cfg)
		h.handler = func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "data: "+errPayload+"\n\n")
		}

		status, hdr, data := postNative(t, h.router.URL+"/v1/chat/completions",
			`{"model":"chat-model","stream":true,"messages":[{"role":"user","content":"Hi"}]}`, nil)
		if status != http.StatusTooManyRequests {
			t.Fatalf("status=%d, want 429 (body=%s)", status, data)
		}
		if hdr.Get("Content-Type") != "application/json" {
			t.Fatalf("Content-Type=%q, want application/json", hdr.Get("Content-Type"))
		}
		if string(data) != errPayload {
			t.Fatalf("body=%q, want %q", string(data), errPayload)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("expected 1 upstream attempt without 429 retry, got %d", got)
		}
	})
}

func TestTranslatedStreamEmbeddedErrorNeverLeaksRawBody(t *testing.T) {
	h := newNativeHarness(t, nativeCfg(t))
	h.handler = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"rate_limit_error\",\"message\":\"sk-secret prompt text\"}}\n\n")
	}
	// Chat ingress -> Anthropic upstream (claude-haiku is anthropic provider).
	status, hdr, data := postNative(t, h.router.URL+"/v1/chat/completions",
		`{"model":"claude-haiku","stream":true,"messages":[{"role":"user","content":"Hi"}]}`, nil)
	if status != http.StatusTooManyRequests {
		t.Fatalf("status=%d, want 429 (body=%s)", status, data)
	}
	if hdr.Get("Retry-After") != "7" {
		t.Fatalf("Retry-After=%q, want 7", hdr.Get("Retry-After"))
	}
	if strings.Contains(string(data), "sk-secret") {
		t.Fatalf("translated error leaked raw upstream body: %s", data)
	}
}
