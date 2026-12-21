package transport

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/upstreamerr"
)

func TestStreamStartEmbeddedErrors(t *testing.T) {
	tests := []struct {
		name           string
		contentType    string
		body           string
		wantStatus     int
		wantContains   []string
		wantExactBody  string
		wantWrappedErr bool
	}{
		{
			name:          "openai chat embedded numeric 429",
			contentType:   "text/event-stream",
			body:          "data: {\"error\":{\"message\":\"Rate limit exceeded\",\"type\":\"rate_limit_error\",\"code\":429}}\n\n",
			wantStatus:    http.StatusTooManyRequests,
			wantExactBody: `{"error":{"message":"Rate limit exceeded","type":"rate_limit_error","code":429}}`,
		},
		{
			name:          "openai chat embedded string numeric 503",
			contentType:   "text/event-stream; charset=utf-8",
			body:          "data: {\"error\":{\"message\":\"upstream down\",\"code\":\"503\"}}\n\n",
			wantStatus:    http.StatusServiceUnavailable,
			wantExactBody: `{"error":{"message":"upstream down","code":"503"}}`,
		},
		{
			name:          "openai chat embedded symbolic rate_limit_exceeded",
			contentType:   "text/event-stream",
			body:          "data: {\"error\":{\"message\":\"Too many requests\",\"type\":\"tokens\",\"code\":\"rate_limit_exceeded\"}}\n\n",
			wantStatus:    http.StatusTooManyRequests,
			wantExactBody: `{"error":{"message":"Too many requests","type":"tokens","code":"rate_limit_exceeded"}}`,
		},
		{
			name:           "openai responses flat type error event",
			contentType:    "text/event-stream",
			body:           "event: error\ndata: {\"type\":\"error\",\"code\":\"rate_limit_exceeded\",\"message\":\"Rate limit reached\",\"param\":null,\"sequence_number\":0}\n\n",
			wantStatus:     http.StatusTooManyRequests,
			wantContains:   []string{`"Rate limit reached"`, `"rate_limit_exceeded"`, `"rate_limit_error"`},
			wantWrappedErr: true,
		},
		{
			name:          "openai responses nested error object server_error",
			contentType:   "text/event-stream",
			body:          "data: {\"error\":{\"message\":\"Internal failure\",\"type\":\"server_error\"}}\n\n",
			wantStatus:    http.StatusInternalServerError,
			wantExactBody: `{"error":{"message":"Internal failure","type":"server_error"}}`,
		},
		{
			name:          "anthropic overloaded_error maps to 503",
			contentType:   "text/event-stream",
			body:          "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"Overloaded\"}}\n\n",
			wantStatus:    http.StatusServiceUnavailable,
			wantExactBody: `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`,
		},
		{
			name:          "anthropic authentication_error maps to 401",
			contentType:   "text/event-stream",
			body:          "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"authentication_error\",\"message\":\"Invalid key\"}}\n\n",
			wantStatus:    http.StatusUnauthorized,
			wantExactBody: `{"type":"error","error":{"type":"authentication_error","message":"Invalid key"}}`,
		},
		{
			name:          "anthropic permission_error maps to 403",
			contentType:   "text/event-stream",
			body:          "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"permission_error\",\"message\":\"Forbidden\"}}\n\n",
			wantStatus:    http.StatusForbidden,
			wantExactBody: `{"type":"error","error":{"type":"permission_error","message":"Forbidden"}}`,
		},
		{
			name:          "anthropic invalid_request_error maps to 400",
			contentType:   "text/event-stream",
			body:          "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"invalid_request_error\",\"message\":\"Bad input\"}}\n\n",
			wantStatus:    http.StatusBadRequest,
			wantExactBody: `{"type":"error","error":{"type":"invalid_request_error","message":"Bad input"}}`,
		},
		{
			name:          "anthropic not_found_error maps to 404",
			contentType:   "text/event-stream",
			body:          "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"not_found_error\",\"message\":\"Missing\"}}\n\n",
			wantStatus:    http.StatusNotFound,
			wantExactBody: `{"type":"error","error":{"type":"not_found_error","message":"Missing"}}`,
		},
		{
			name:          "anthropic api_error maps to 500",
			contentType:   "text/event-stream",
			body:          "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"api_error\",\"message\":\"Internal error\"}}\n\n",
			wantStatus:    http.StatusInternalServerError,
			wantExactBody: `{"type":"error","error":{"type":"api_error","message":"Internal error"}}`,
		},
		{
			name:          "gemini alt=sse embedded error",
			contentType:   "text/event-stream",
			body:          "data: {\"error\":{\"code\":429,\"message\":\"Resource exhausted\",\"status\":\"RESOURCE_EXHAUSTED\"}}\n\n",
			wantStatus:    http.StatusTooManyRequests,
			wantExactBody: `{"error":{"code":429,"message":"Resource exhausted","status":"RESOURCE_EXHAUSTED"}}`,
		},
		{
			name:          "unknown error type falls back to 502",
			contentType:   "text/event-stream",
			body:          "data: {\"error\":{\"message\":\"mystery\",\"type\":\"unrecognized_error\"}}\n\n",
			wantStatus:    http.StatusBadGateway,
			wantExactBody: `{"error":{"message":"mystery","type":"unrecognized_error"}}`,
		},
		{
			name:          "out-of-range numeric code falls back to 502",
			contentType:   "text/event-stream",
			body:          "data: {\"error\":{\"message\":\"bad status\",\"code\":200}}\n\n",
			wantStatus:    http.StatusBadGateway,
			wantExactBody: `{"error":{"message":"bad status","code":200}}`,
		},
		{
			name:          "embedded error after keepalive comment and event line",
			contentType:   "text/event-stream",
			body:          ": OPENROUTER PROCESSING\n\nevent: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"rate_limit_error\",\"message\":\"Slow down\"}}\n\n",
			wantStatus:    http.StatusTooManyRequests,
			wantExactBody: `{"type":"error","error":{"type":"rate_limit_error","message":"Slow down"}}`,
		},
		{
			name:          "embedded error at EOF without trailing blank line",
			contentType:   "text/event-stream",
			body:          "data: {\"error\":{\"message\":\"eof err\",\"code\":503}}",
			wantStatus:    http.StatusServiceUnavailable,
			wantExactBody: `{"error":{"message":"eof err","code":503}}`,
		},
		{
			name:          "embedded error after keepalives beyond 64 KiB limit",
			contentType:   "text/event-stream",
			body:          strings.Repeat(": keep-alive\n\n", maxStreamStartBytes/14+20) + "data: {\"error\":{\"message\":\"slow down\",\"code\":429}}\n\n",
			wantStatus:    http.StatusTooManyRequests,
			wantExactBody: `{"error":{"message":"slow down","code":429}}`,
		},
		{
			name:          "embedded error right across 64 KiB keepalive boundary with event line",
			contentType:   "text/event-stream",
			body:          strings.Repeat(": k\n", (maxStreamStartBytes-20)/4) + "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"Busy\"}}\n\n",
			wantStatus:    http.StatusServiceUnavailable,
			wantExactBody: `{"type":"error","error":{"type":"overloaded_error","message":"Busy"}}`,
		},
		{
			name:        "multi-line data payload error",
			contentType: "text/event-stream",
			body:        "event: error\ndata: {\ndata: \"type\":\"error\",\ndata: \"error\":{\"type\":\"rate_limit_error\",\"message\":\"multi\"}\ndata: }\n\n",
			wantStatus:  http.StatusTooManyRequests,
			wantContains: []string{
				`"rate_limit_error"`,
				`"multi"`,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tt.contentType)
				w.Header().Set("X-Request-Id", "req_test")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, tt.body)
			}))
			defer up.Close()

			c := NewClient()
			p := testProvider(config.DialectOpenAIChat, up.URL)
			res, rerr := c.Do(context.Background(), p, testRetry(), up.URL, map[string]string{}, []byte(`{}`), true, 1<<20)
			if rerr == nil || res == nil || !res.Failed {
				t.Fatalf("expected Failed error result, got res=%+v rerr=%+v", res, rerr)
			}
			if res.Status != tt.wantStatus || rerr.Status != tt.wantStatus {
				t.Fatalf("status=%d rerr.Status=%d, want %d (body=%s)", res.Status, rerr.Status, tt.wantStatus, res.Body)
			}
			if gotCT := res.Header.Get("Content-Type"); gotCT != "application/json" {
				t.Fatalf("error Content-Type=%q, want application/json", gotCT)
			}
			if gotReqID := res.Header.Get("X-Request-Id"); gotReqID != "req_test" {
				t.Fatalf("upstream header lost: X-Request-Id=%q", gotReqID)
			}
			if tt.wantExactBody != "" && string(res.Body) != tt.wantExactBody {
				t.Fatalf("body=%q, want %q", string(res.Body), tt.wantExactBody)
			}
			for _, sub := range tt.wantContains {
				if !strings.Contains(string(res.Body), sub) {
					t.Fatalf("body %q missing %q", string(res.Body), sub)
				}
			}
			if tt.wantWrappedErr {
				var env map[string]map[string]any
				if err := json.Unmarshal(res.Body, &env); err != nil || env["error"] == nil {
					t.Fatalf("expected OpenAI error envelope, got %s", res.Body)
				}
			}
		})
	}
}

func TestStreamStartEmptyStreams(t *testing.T) {
	tests := []struct {
		name        string
		contentType string
		body        string
	}{
		{name: "empty SSE body", contentType: "text/event-stream", body: ""},
		{name: "empty non-SSE body", contentType: "application/json", body: ""},
		{name: "empty body without content type", contentType: "", body: ""},
		{name: "SSE only comments and blank lines", contentType: "text/event-stream", body: ": ping\n\n: keepalive\n\n"},
		{name: "SSE comments beyond 64 KiB then EOF", contentType: "text/event-stream", body: strings.Repeat(": keep-alive\n\n", maxStreamStartBytes/14+20)},
		{name: "SSE comment lines without blank lines beyond 64 KiB then EOF", contentType: "text/event-stream", body: strings.Repeat(": pad\n", maxStreamStartBytes/6+20)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int32
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if tt.contentType != "" {
					w.Header().Set("Content-Type", tt.contentType)
				}
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, tt.body)
			}))
			defer up.Close()

			c := NewClient()
			p := testProvider(config.DialectOpenAIChat, up.URL)
			retry := testRetry()
			retry.MaxAttempts = 3
			retry.Statuses = []int{429, 503} // 502 not configured
			res, rerr := c.Do(context.Background(), p, retry, up.URL, map[string]string{}, []byte(`{}`), true, 1<<20)
			if res != nil {
				t.Fatalf("empty stream must not return a Result, got %+v", res)
			}
			if rerr == nil || rerr.Status != http.StatusBadGateway {
				t.Fatalf("want 502 RouterError, got %+v", rerr)
			}
			if rerr.Msg != emptyStreamMessage {
				t.Fatalf("msg=%q, want %q", rerr.Msg, emptyStreamMessage)
			}
			if calls.Load() != 1 {
				t.Fatalf("empty stream must not retry when 502 is unconfigured, got %d calls", calls.Load())
			}
		})
	}
}

func TestStreamStartEmptyStreamRetriesWhen502Configured(t *testing.T) {
	var calls atomic.Int32
	want := "data: {\"id\":\"c1\",\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n"
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, ": ping\n\n")
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, want)
	}))
	defer up.Close()

	c := NewClient()
	p := testProvider(config.DialectOpenAIChat, up.URL)
	retry := testRetry()
	retry.MaxAttempts = 2
	retry.Statuses = []int{502}
	res, rerr := c.Do(context.Background(), p, retry, up.URL, map[string]string{}, []byte(`{}`), true, 1<<20)
	if rerr != nil || res == nil {
		t.Fatalf("expected retry to succeed: res=%+v rerr=%+v", res, rerr)
	}
	defer res.Stream.Close()
	got, err := io.ReadAll(res.Stream)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Fatalf("got %q, want %q", string(got), want)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected 2 attempts, got %d", calls.Load())
	}
}

func TestStreamStartReplaysHealthyStreamsByteIdentically(t *testing.T) {
	tests := []struct {
		name        string
		contentType string
		body        string
	}{
		{
			name:        "chat SSE chunks",
			contentType: "text/event-stream",
			body:        "data: {\"id\":\"c1\",\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n\n",
		},
		{
			name:        "keepalive comments and blank lines before first event",
			contentType: "text/event-stream",
			body:        ": OPENROUTER PROCESSING\n\n: keepalive 2\n\ndata: {\"id\":\"c1\",\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n\n",
		},
		{
			name:        "CRLF named anthropic events",
			contentType: "text/event-stream; charset=utf-8",
			body:        "event: message_start\r\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\"}}\r\n\r\nevent: message_stop\r\ndata: {\"type\":\"message_stop\"}\r\n\r\n",
		},
		{
			name:        "chunk mentioning error in text content",
			contentType: "text/event-stream",
			body:        "data: {\"id\":\"c1\",\"choices\":[{\"delta\":{\"content\":\"{\\\"error\\\":1}\"}}]}\n\n",
		},
		{
			name:        "responses response.failed passes through untouched",
			contentType: "text/event-stream",
			body:        "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp_1\",\"status\":\"failed\",\"error\":{\"code\":\"server_error\",\"message\":\"boom\"}}}\n\n",
		},
		{
			name:        "responses response.incomplete passes through untouched",
			contentType: "text/event-stream",
			body:        "event: response.incomplete\ndata: {\"type\":\"response.incomplete\",\"response\":{\"id\":\"resp_1\",\"status\":\"incomplete\"}}\n\n",
		},
		{
			name:        "single data line longer than peek buffer",
			contentType: "text/event-stream",
			body:        "data: {\"id\":\"c1\",\"choices\":[{\"delta\":{\"content\":\"" + strings.Repeat("a", 4*streamStartPeekBytes) + "\"}}]}\n\n",
		},
		{
			name:        "single data line longer than 64 KiB limit",
			contentType: "text/event-stream",
			body:        "data: {\"id\":\"c1\",\"choices\":[{\"delta\":{\"content\":\"" + strings.Repeat("b", maxStreamStartBytes+2048) + "\"}}]}\n\ndata: [DONE]\n\n",
		},
		{
			name:        "event preamble longer than 64 KiB limit",
			contentType: "text/event-stream",
			body:        strings.Repeat("id: 1\n", maxStreamStartBytes/6+20) + "data: {\"id\":\"c1\",\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\n",
		},
		{
			name:        "multi-line data event longer than 64 KiB limit",
			contentType: "text/event-stream",
			body:        strings.Repeat("data: "+strings.Repeat("x", 4000)+"\n", 20) + "\ndata: [DONE]\n\n",
		},
		{
			name:        "non-SSE Gemini JSON-array stream",
			contentType: "application/json",
			body:        `[{"candidates":[{"content":{"parts":[{"text":"a"}]}}]},{"candidates":[{"content":{"parts":[{"text":"b"}]}}]}]`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tt.contentType)
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, tt.body)
			}))
			defer up.Close()

			c := NewClient()
			p := testProvider(config.DialectOpenAIChat, up.URL)
			res, rerr := c.Do(context.Background(), p, testRetry(), up.URL, map[string]string{}, []byte(`{}`), true, 1<<20)
			if rerr != nil || res == nil {
				t.Fatalf("unexpected error: res=%+v rerr=%+v", res, rerr)
			}
			defer res.Stream.Close()

			got, err := io.ReadAll(res.Stream)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, []byte(tt.body)) {
				t.Fatalf("replayed bytes differ: got len=%d, want len=%d", len(got), len(tt.body))
			}
		})
	}
}

func TestStreamStartDropsKeepalivesBeyondLimitBeforeHealthyEvent(t *testing.T) {
	events := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\"}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	body := strings.Repeat(": keep-alive\n\n", maxStreamStartBytes/14+20) + events
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, body)
	}))
	defer up.Close()

	c := NewClient()
	p := testProvider(config.DialectAnthropic, up.URL)
	res, rerr := c.Do(context.Background(), p, testRetry(), up.URL, map[string]string{}, []byte(`{}`), true, 1<<20)
	if rerr != nil || res == nil {
		t.Fatalf("unexpected error: res=%+v rerr=%+v", res, rerr)
	}
	defer res.Stream.Close()

	got, err := io.ReadAll(res.Stream)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(string(got), events) {
		t.Fatalf("first event not preserved at tail of replay: %q", string(got))
	}
	if len(got) >= len(body) {
		t.Fatalf("expected excess keepalives to be dropped: got len=%d, original=%d", len(got), len(body))
	}
}

func TestStreamStartRetryEmbedded429(t *testing.T) {
	t.Run("retries when 429 configured", func(t *testing.T) {
		var calls atomic.Int32
		want := "data: {\"id\":\"c1\",\"choices\":[{\"delta\":{\"content\":\"recovered\"}}]}\n\ndata: [DONE]\n\n"
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			if calls.Add(1) == 1 {
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, "data: {\"error\":{\"message\":\"Rate limit\",\"code\":429}}\n\n")
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, want)
		}))
		defer up.Close()

		c := NewClient()
		p := testProvider(config.DialectOpenAIChat, up.URL)
		retry := testRetry()
		retry.MaxAttempts = 3
		retry.Statuses = []int{429}
		res, rerr := c.Do(context.Background(), p, retry, up.URL, map[string]string{}, []byte(`{}`), true, 1<<20)
		if rerr != nil || res == nil {
			t.Fatalf("expected retry to succeed: res=%+v rerr=%+v", res, rerr)
		}
		defer res.Stream.Close()
		got, err := io.ReadAll(res.Stream)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != want {
			t.Fatalf("got %q, want %q", string(got), want)
		}
		if calls.Load() != 2 {
			t.Fatalf("expected 2 attempts, got %d", calls.Load())
		}
	})

	t.Run("does not retry when 429 not configured", func(t *testing.T) {
		var calls atomic.Int32
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "data: {\"error\":{\"message\":\"Rate limit\",\"code\":429}}\n\n")
		}))
		defer up.Close()

		c := NewClient()
		p := testProvider(config.DialectOpenAIChat, up.URL)
		retry := testRetry()
		retry.MaxAttempts = 3
		retry.Statuses = []int{503}
		res, rerr := c.Do(context.Background(), p, retry, up.URL, map[string]string{}, []byte(`{}`), true, 1<<20)
		if rerr == nil || res == nil || !res.Failed || res.Status != http.StatusTooManyRequests {
			t.Fatalf("expected Failed 429, got res=%+v rerr=%+v", res, rerr)
		}
		if calls.Load() != 1 {
			t.Fatalf("must not retry unconfigured 429, got %d calls", calls.Load())
		}
	})

	t.Run("unaffordable Retry-After on embedded 429 is 504 without retry", func(t *testing.T) {
		var calls atomic.Int32
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Retry-After", "3600")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "data: {\"error\":{\"message\":\"Rate limit\",\"code\":429}}\n\n")
		}))
		defer up.Close()

		c := NewClient()
		p := testProvider(config.DialectOpenAIChat, up.URL)
		retry := testRetry()
		retry.MaxAttempts = 3
		retry.Statuses = []int{429}
		retry.Deadline = 1
		res, rerr := c.Do(context.Background(), p, retry, up.URL, map[string]string{}, []byte(`{}`), true, 1<<20)
		if rerr == nil || rerr.Status != http.StatusGatewayTimeout {
			t.Fatalf("expected 504 on unaffordable Retry-After, got res=%+v rerr=%+v", res, rerr)
		}
		if calls.Load() != 1 {
			t.Fatalf("must not retry unaffordable wait, got %d calls", calls.Load())
		}
	})
}

func TestStreamStartReadTimeoutDuringInspectionIs504NoRetry(t *testing.T) {
	var calls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, ": keepalive\n\n")
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	defer up.Close()

	c := NewClient()
	p := testProvider(config.DialectOpenAIChat, up.URL)
	p.Timeout = 0.05
	retry := testRetry()
	retry.MaxAttempts = 3
	retry.Statuses = []int{502, 503, 504}
	res, rerr := c.Do(context.Background(), p, retry, up.URL, map[string]string{}, []byte(`{}`), true, 1<<20)
	if res != nil {
		t.Fatalf("timeout must not return a Result, got %+v", res)
	}
	if rerr == nil || rerr.Status != http.StatusGatewayTimeout {
		t.Fatalf("timeout during inspection must be 504, got %+v", rerr)
	}
	if calls.Load() != 1 {
		t.Fatalf("timeout during inspection must never retry, got %d calls", calls.Load())
	}
}

func TestStreamStartTruncatedReadDuringInspectionIs502NoRetry(t *testing.T) {
	var calls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Error("hijack unsupported")
			return
		}
		conn, rw, err := hj.Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		// Write a chunked 200 SSE response with a keepalive comment and
		// drop the socket before the terminating 0-length chunk.
		_, _ = rw.WriteString("HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nTransfer-Encoding: chunked\r\n\r\n8\r\n: ping\n\n\r\n")
		_ = rw.Flush()
		_ = conn.Close()
	}))
	defer up.Close()

	c := NewClient()
	p := testProvider(config.DialectOpenAIChat, up.URL)
	retry := testRetry()
	retry.MaxAttempts = 3
	retry.Statuses = []int{502}
	res, rerr := c.Do(context.Background(), p, retry, up.URL, map[string]string{}, []byte(`{}`), true, 1<<20)
	if res != nil {
		t.Fatalf("truncated read must not return Result, got %+v", res)
	}
	if rerr == nil || rerr.Status != http.StatusBadGateway {
		t.Fatalf("truncated read during inspection must be 502, got %+v", rerr)
	}
	if calls.Load() != 1 {
		t.Fatalf("truncated read during inspection must never retry, got %d calls", calls.Load())
	}
}

func TestStreamStartEmbeddedErrorClosesOpenUpstreamImmediately(t *testing.T) {
	closed := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "data: {\"error\":{\"message\":\"busy\",\"code\":429}}\n\n")
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		select {
		case <-r.Context().Done():
			close(closed)
		case <-time.After(5 * time.Second):
		}
	}))
	defer up.Close()

	c := NewClient()
	p := testProvider(config.DialectOpenAIChat, up.URL)
	res, rerr := c.Do(context.Background(), p, testRetry(), up.URL, map[string]string{}, []byte(`{}`), true, 1<<20)
	if rerr == nil || res == nil || !res.Failed || res.Status != http.StatusTooManyRequests {
		t.Fatalf("expected Failed 429, got res=%+v rerr=%+v", res, rerr)
	}
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("embedded error must close upstream stream promptly")
	}
}

func TestStreamStartClosePropagatesToUpstream(t *testing.T) {
	for _, tc := range []struct {
		name        string
		contentType string
		firstChunk  string
	}{
		{"SSE", "text/event-stream", "data: {\"id\":\"c1\",\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"},
		{"non-SSE", "application/json", `[{"candidates":[]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			closed := make(chan struct{})
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tc.contentType)
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, tc.firstChunk)
				if fl, ok := w.(http.Flusher); ok {
					fl.Flush()
				}
				select {
				case <-r.Context().Done():
					close(closed)
				case <-time.After(5 * time.Second):
				}
			}))
			defer up.Close()

			c := NewClient()
			p := testProvider(config.DialectOpenAIChat, up.URL)
			res, rerr := c.Do(context.Background(), p, testRetry(), up.URL, map[string]string{}, []byte(`{}`), true, 1<<20)
			if rerr != nil || res == nil {
				t.Fatalf("unexpected error: res=%+v rerr=%+v", res, rerr)
			}
			if err := res.Stream.Close(); err != nil {
				t.Fatalf("close error: %v", err)
			}
			select {
			case <-closed:
			case <-time.After(2 * time.Second):
				t.Fatal("closing inspected stream did not cancel/close upstream")
			}
		})
	}
}

func TestStreamStartEmbeddedErrorIsClassified(t *testing.T) {
	var calls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "data: {\"error\":{\"message\":\"You exceeded your current quota.\",\"type\":\"insufficient_quota\",\"code\":\"insufficient_quota\"}}\n\n")
	}))
	defer up.Close()

	c := NewClient()
	p := testProvider(config.DialectOpenAIChat, up.URL)
	retry := testRetry()
	retry.MaxAttempts = 3
	retry.Statuses = []int{429}
	res, rerr := c.Do(context.Background(), p, retry, up.URL, map[string]string{}, []byte(`{}`), true, 1<<20)
	if rerr == nil || res == nil || !res.Failed || res.Status != http.StatusTooManyRequests {
		t.Fatalf("expected Failed 429, got res=%+v rerr=%+v", res, rerr)
	}
	if res.Classification.Class != upstreamerr.ClassQuotaExhausted || !res.Classification.NonRetryable {
		t.Fatalf("expected non-retryable quota_exhausted classification, got %+v", res.Classification)
	}
	if calls.Load() != 1 {
		t.Fatalf("quota exhaustion must not be retried, got %d calls", calls.Load())
	}
}

func TestStreamStartInspectCapReleasesKeepaliveStream(t *testing.T) {
	origCap := defaultStreamStartInspectCap
	defaultStreamStartInspectCap = 50 * time.Millisecond
	t.Cleanup(func() { defaultStreamStartInspectCap = origCap })

	releaseData := make(chan struct{})
	wantPrefix := ": keepalive 1\n\n: keepalive 2\n\n"
	wantTail := "data: {\"id\":\"c1\",\"choices\":[{\"delta\":{\"content\":\"late\"}}]}\n\ndata: [DONE]\n\n"

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, ": keepalive 1\n\n")
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		select {
		case <-time.After(15 * time.Millisecond):
		case <-r.Context().Done():
			return
		}
		_, _ = io.WriteString(w, ": keepalive 2\n\n")
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		select {
		case <-releaseData:
		case <-r.Context().Done():
			return
		}
		_, _ = io.WriteString(w, wantTail)
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
	}))
	defer up.Close()

	c := NewClient()
	p := testProvider(config.DialectOpenAIChat, up.URL)
	p.Timeout = 5
	p.FirstByteTimeout = 0
	p.StreamIdleTimeout = 0

	start := time.Now()
	res, rerr := c.Do(context.Background(), p, testRetry(), up.URL, map[string]string{}, []byte(`{}`), true, 1<<20)
	elapsed := time.Since(start)
	if rerr != nil || res == nil {
		close(releaseData)
		t.Fatalf("expected cap to release stream instead of failing: res=%+v rerr=%+v", res, rerr)
	}
	defer res.Stream.Close()
	if elapsed > time.Second {
		close(releaseData)
		t.Fatalf("expected inspection cap to release promptly, took %v", elapsed)
	}

	// Held keepalives must be readable immediately before upstream sends data:.
	gotPrefix := make([]byte, len(wantPrefix))
	if _, err := io.ReadFull(res.Stream, gotPrefix); err != nil {
		close(releaseData)
		t.Fatalf("read held keepalive prefix: %v", err)
	}
	if string(gotPrefix) != wantPrefix {
		close(releaseData)
		t.Fatalf("prefix = %q, want %q", string(gotPrefix), wantPrefix)
	}

	// Release the real data: events and verify byte-identical continuation.
	close(releaseData)
	gotTail, err := io.ReadAll(res.Stream)
	if err != nil {
		t.Fatalf("read stream tail after cap: %v", err)
	}
	if string(gotTail) != wantTail {
		t.Fatalf("tail = %q, want %q", string(gotTail), wantTail)
	}
}

func TestStreamStartInspectCapNotUsedWhenStallTimeoutConfigured(t *testing.T) {
	origCap := defaultStreamStartInspectCap
	defaultStreamStartInspectCap = 25 * time.Millisecond
	t.Cleanup(func() { defaultStreamStartInspectCap = origCap })

	t.Run("stream_idle_timeout still fails on silence after keepalive", func(t *testing.T) {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, ": keepalive\n\n")
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
		}))
		defer up.Close()

		c := NewClient()
		p := testProvider(config.DialectOpenAIChat, up.URL)
		p.Timeout = 5
		p.StreamIdleTimeout = 0.08

		res, rerr := c.Do(context.Background(), p, testRetry(), up.URL, map[string]string{}, []byte(`{}`), true, 1<<20)
		if res != nil {
			_ = res.Stream.Close()
			t.Fatalf("expected stream_idle_timeout failure, got open stream")
		}
		if rerr == nil || rerr.Status != http.StatusGatewayTimeout || rerr.Code != CodeUpstreamStreamStalled {
			t.Fatalf("expected 504 %s, got %+v", CodeUpstreamStreamStalled, rerr)
		}
	})

	t.Run("first_byte_timeout alone disables default cap", func(t *testing.T) {
		releaseData := make(chan struct{})
		want := ": keepalive\n\ndata: {\"error\":{\"message\":\"busy\",\"code\":429}}\n\n"
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, ": keepalive\n\n")
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			select {
			case <-releaseData:
			case <-r.Context().Done():
				return
			}
			_, _ = io.WriteString(w, "data: {\"error\":{\"message\":\"busy\",\"code\":429}}\n\n")
		}))
		defer up.Close()
		go func() {
			time.Sleep(60 * time.Millisecond)
			close(releaseData)
		}()

		c := NewClient()
		p := testProvider(config.DialectOpenAIChat, up.URL)
		p.Timeout = 5
		p.FirstByteTimeout = 0.5
		p.StreamIdleTimeout = 0

		res, rerr := c.Do(context.Background(), p, testRetry(), up.URL, map[string]string{}, []byte(`{}`), true, 1<<20)
		if rerr == nil || res == nil || !res.Failed || res.Status != http.StatusTooManyRequests {
			t.Fatalf("expected embedded 429 to still be inspected when first_byte_timeout is set (want body after %q), got res=%+v rerr=%+v", want, res, rerr)
		}
	})
}

func TestStreamStartInspectCapPartialLinePreserved(t *testing.T) {
	origCap := defaultStreamStartInspectCap
	defaultStreamStartInspectCap = 40 * time.Millisecond
	t.Cleanup(func() { defaultStreamStartInspectCap = origCap })

	releaseRest := make(chan struct{})
	part1 := "data: {\"id\":\"c1\",\"choices\":"
	part2 := "[{\"delta\":{\"content\":\"split\"}}]}\n\ndata: [DONE]\n\n"

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, part1)
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		select {
		case <-releaseRest:
		case <-r.Context().Done():
			return
		}
		_, _ = io.WriteString(w, part2)
	}))
	defer up.Close()

	c := NewClient()
	p := testProvider(config.DialectOpenAIChat, up.URL)
	p.Timeout = 5

	res, rerr := c.Do(context.Background(), p, testRetry(), up.URL, map[string]string{}, []byte(`{}`), true, 1<<20)
	if rerr != nil || res == nil {
		close(releaseRest)
		t.Fatalf("expected partial line stream released after cap, got res=%+v rerr=%+v", res, rerr)
	}
	defer res.Stream.Close()
	close(releaseRest)

	got, err := io.ReadAll(res.Stream)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if string(got) != part1+part2 {
		t.Fatalf("got %q, want %q", string(got), part1+part2)
	}
}

func TestStreamStartInspectCapMultiEventSamePacketAndEOF(t *testing.T) {
	origCap := defaultStreamStartInspectCap
	defaultStreamStartInspectCap = 50 * time.Millisecond
	t.Cleanup(func() { defaultStreamStartInspectCap = origCap })

	t.Run("multiple events in initial buffer replayed byte-identically", func(t *testing.T) {
		body := "data: {\"id\":\"c1\",\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\ndata: {\"id\":\"c2\",\"choices\":[{\"delta\":{\"content\":\"b\"}}]}\n\ndata: [DONE]\n\n"
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, body)
		}))
		defer up.Close()

		c := NewClient()
		p := testProvider(config.DialectOpenAIChat, up.URL)
		res, rerr := c.Do(context.Background(), p, testRetry(), up.URL, map[string]string{}, []byte(`{}`), true, 1<<20)
		if rerr != nil || res == nil {
			t.Fatalf("unexpected error: res=%+v rerr=%+v", res, rerr)
		}
		defer res.Stream.Close()
		got, err := io.ReadAll(res.Stream)
		if err != nil || string(got) != body {
			t.Fatalf("got (%q, %v), want %q", string(got), err, body)
		}
	})

	t.Run("EOF after keepalive before cap still fails 502 empty stream", func(t *testing.T) {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, ": ping\n\n")
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			time.Sleep(10 * time.Millisecond)
		}))
		defer up.Close()

		c := NewClient()
		p := testProvider(config.DialectOpenAIChat, up.URL)
		res, rerr := c.Do(context.Background(), p, testRetry(), up.URL, map[string]string{}, []byte(`{}`), true, 1<<20)
		if res != nil || rerr == nil || rerr.Status != http.StatusBadGateway || rerr.Msg != emptyStreamMessage {
			t.Fatalf("expected 502 empty stream, got res=%+v rerr=%+v", res, rerr)
		}
	})
}
