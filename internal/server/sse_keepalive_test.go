package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/arhammahajan/router/internal/config"
)

func keepaliveTestConfig(upURL, ingressDialect, upstreamDialect, dbPath string, keepaliveSec, writeTimeoutSec float64) *config.Config {
	if writeTimeoutSec <= 0 {
		writeTimeoutSec = 5
	}
	cfg := &config.Config{
		Server: config.Server{
			Host:                    "127.0.0.1",
			Port:                    4000,
			AuthMode:                "none",
			MaxBodyBytes:            1 << 20,
			MaxConnections:          32,
			MaxGenerations:          32,
			HeaderReadTimeout:       5,
			BodyReadTimeout:         5,
			WriteTimeout:            writeTimeoutSec,
			StreamKeepaliveInterval: keepaliveSec,
		},
		Retry: config.Retry{
			MaxAttempts:   1,
			Statuses:      []int{429, 503},
			ConnectErrors: false,
			BackoffBase:   0.01,
			BackoffMax:    0.02,
			Deadline:      10,
		},
		Providers: map[string]*config.Provider{
			"up": {
				Name:           "up",
				Kind:           "generic",
				DefaultDialect: upstreamDialect,
				BaseURL:        upURL,
				APIKey:         "up-key",
				Timeout:        10,
			},
		},
		Models: []config.Model{
			{Name: "test-model", Provider: "up", Upstream: "test-model", Dialect: upstreamDialect},
		},
	}
	_ = ingressDialect
	if dbPath != "" {
		cfg.Telemetry = &config.TelemetryConfig{
			DBPath:                  dbPath,
			RetentionDays:           90,
			SnapshotIntervalSeconds: 300,
			Currency:                "USD",
		}
	}
	return cfg
}

func TestSSEKeepaliveDisabledZeroOverhead(t *testing.T) {
	ev1 := "data: {\"id\":\"1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hi\"}}]}\n\n"
	ev2 := "data: {\"id\":\"1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\" there\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		_, _ = w.Write([]byte(ev1))
		w.(http.Flusher).Flush()
		time.Sleep(80 * time.Millisecond)
		_, _ = w.Write([]byte(ev2))
		w.(http.Flusher).Flush()
	}))
	defer up.Close()

	srv := New(keepaliveTestConfig(up.URL+"/v1", config.DialectOpenAIChat, config.DialectOpenAIChat, "", 0, 5))
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	status, _, body := post(t, ts.URL+"/v1/chat/completions",
		`{"model":"test-model","stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if status != 200 {
		t.Fatalf("status = %d, want 200; body=%s", status, body)
	}
	want := ev1 + ev2
	if string(body) != want {
		t.Fatalf("disabled keepalive altered native SSE bytes:\ngot:  %q\nwant: %q", string(body), want)
	}
}

func TestSSEKeepaliveNativeStreams(t *testing.T) {
	cases := []struct {
		name      string
		dialect   string
		path      string
		reqBody   string
		ev1       string
		ev2       string
		upBaseSuf string
	}{
		{
			name:      "chat",
			dialect:   config.DialectOpenAIChat,
			path:      "/v1/chat/completions",
			reqBody:   `{"model":"test-model","stream":true,"messages":[{"role":"user","content":"hi"}]}`,
			ev1:       "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hello\"}}]}\n\n",
			ev2:       "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\" world\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n",
			upBaseSuf: "/v1",
		},
		{
			name:    "anthropic",
			dialect: config.DialectAnthropic,
			path:    "/v1/messages",
			reqBody: `{"model":"test-model","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`,
			ev1: "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"test-model\",\"content\":[],\"usage\":{\"input_tokens\":10,\"output_tokens\":1}}}\n\n" +
				"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n",
			ev2: "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"done\"}}\n\n" +
				"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
			upBaseSuf: "",
		},
		{
			name:      "responses",
			dialect:   config.DialectOpenAIResponses,
			path:      "/v1/responses",
			reqBody:   `{"model":"test-model","stream":true,"input":"hi"}`,
			ev1:       "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"status\":\"in_progress\"}}\n\n",
			ev2:       "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"status\":\"completed\",\"output\":[]}}\n\n",
			upBaseSuf: "/v1",
		},
		{
			name:      "gemini_sse",
			dialect:   config.DialectGemini,
			path:      "/v1beta/models/test-model:streamGenerateContent?alt=sse",
			reqBody:   `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`,
			ev1:       "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"part1\"}]}}]}\n\n",
			ev2:       "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"part2\"}]},\"finishReason\":\"STOP\"}]}\n\n",
			upBaseSuf: "/v1beta",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
				w.WriteHeader(200)
				_, _ = w.Write([]byte(tc.ev1))
				w.(http.Flusher).Flush()
				time.Sleep(110 * time.Millisecond)
				_, _ = w.Write([]byte(tc.ev2))
				w.(http.Flusher).Flush()
			}))
			defer up.Close()

			srv := New(keepaliveTestConfig(up.URL+tc.upBaseSuf, tc.dialect, tc.dialect, "", 0.03, 5))
			ts := httptest.NewServer(srv.Handler())
			defer ts.Close()

			status, hdr, body := post(t, ts.URL+tc.path, tc.reqBody, nil)
			if status != 200 {
				t.Fatalf("status = %d, want 200; body=%s", status, body)
			}
			if !strings.HasPrefix(strings.ToLower(hdr.Get("Content-Type")), "text/event-stream") {
				t.Fatalf("Content-Type = %q, want text/event-stream", hdr.Get("Content-Type"))
			}
			got := string(body)
			kaCount := strings.Count(got, ": keepalive\n\n")
			if kaCount < 1 {
				t.Fatalf("expected >= 1 keepalive comment during pause, got %d; body=%q", kaCount, got)
			}
			// Stripping keepalive comments must yield the exact original native events.
			stripped := strings.ReplaceAll(got, ": keepalive\n\n", "")
			if stripped != tc.ev1+tc.ev2 {
				t.Fatalf("stream after stripping keepalives mismatch:\ngot:  %q\nwant: %q", stripped, tc.ev1+tc.ev2)
			}
			// Keepalives must appear between ev1 and ev2 (not before ev1).
			if !strings.HasPrefix(got, tc.ev1+": keepalive\n\n") {
				t.Fatalf("expected keepalive after ev1, got %q", got)
			}
		})
	}
}

func TestSSEKeepaliveTranslatedStreams(t *testing.T) {
	t.Run("anthropic_to_chat", func(t *testing.T) {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			_, _ = io.WriteString(w,
				"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"test-model\",\"content\":[],\"usage\":{\"input_tokens\":12,\"output_tokens\":0}}}\n\n"+
					"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n"+
					"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hello\"}}\n\n")
			w.(http.Flusher).Flush()
			time.Sleep(110 * time.Millisecond)
			_, _ = io.WriteString(w,
				"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\" world\"}}\n\n"+
					"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n"+
					"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":5}}\n\n"+
					"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			w.(http.Flusher).Flush()
		}))
		defer up.Close()

		srv := New(keepaliveTestConfig(up.URL, config.DialectOpenAIChat, config.DialectAnthropic, "", 0.03, 5))
		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		status, _, body := post(t, ts.URL+"/v1/chat/completions",
			`{"model":"test-model","stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
		if status != 200 {
			t.Fatalf("status = %d, want 200; body=%s", status, body)
		}
		got := string(body)
		if !strings.Contains(got, ": keepalive\n\n") {
			t.Fatalf("expected keepalive comment in translated stream, got %q", got)
		}
		if !strings.Contains(got, `"hello"`) || !strings.Contains(got, `" world"`) || !strings.Contains(got, "data: [DONE]\n\n") {
			t.Fatalf("translated Chat stream incomplete: %q", got)
		}
	})

	t.Run("chat_to_anthropic", func(t *testing.T) {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			_, _ = io.WriteString(w,
				"data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"model\":\"test-model\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hi\"}}]}\n\n")
			w.(http.Flusher).Flush()
			time.Sleep(110 * time.Millisecond)
			_, _ = io.WriteString(w,
				"data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"model\":\"test-model\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\" there\"},\"finish_reason\":\"stop\"}]}\n\n"+
					"data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"model\":\"test-model\",\"choices\":[],\"usage\":{\"prompt_tokens\":8,\"completion_tokens\":3,\"total_tokens\":11}}\n\n"+
					"data: [DONE]\n\n")
			w.(http.Flusher).Flush()
		}))
		defer up.Close()

		srv := New(keepaliveTestConfig(up.URL+"/v1", config.DialectAnthropic, config.DialectOpenAIChat, "", 0.03, 5))
		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		status, _, body := post(t, ts.URL+"/v1/messages",
			`{"model":"test-model","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
		if status != 200 {
			t.Fatalf("status = %d, want 200; body=%s", status, body)
		}
		got := string(body)
		if !strings.Contains(got, ": keepalive\n\n") {
			t.Fatalf("expected keepalive comment in translated Anthropic stream, got %q", got)
		}
		if !strings.Contains(got, "event: message_start") || !strings.Contains(got, "event: message_stop") {
			t.Fatalf("translated Anthropic stream incomplete: %q", got)
		}
	})
}

func TestSSEKeepalivePreCommitSilenceAndFallback(t *testing.T) {
	t.Run("delayed_headers_then_502", func(t *testing.T) {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			time.Sleep(100 * time.Millisecond)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(502)
			_, _ = io.WriteString(w, `{"error":{"message":"bad gateway"}}`)
		}))
		defer up.Close()

		srv := New(keepaliveTestConfig(up.URL+"/v1", config.DialectOpenAIChat, config.DialectOpenAIChat, "", 0.02, 5))
		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		status, _, body := post(t, ts.URL+"/v1/chat/completions",
			`{"model":"test-model","stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
		if status != 502 {
			t.Fatalf("status = %d, want 502 (must never commit 200 early); body=%q", status, body)
		}
		if strings.Contains(string(body), ": keepalive") {
			t.Fatalf("keepalive leaked into pre-commit 502: %q", body)
		}
	})

	t.Run("delayed_first_event_then_inband_429", func(t *testing.T) {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			w.(http.Flusher).Flush()
			// Delay longer than keepalive interval BEFORE sending first event.
			time.Sleep(100 * time.Millisecond)
			_, _ = io.WriteString(w, "data: {\"error\":{\"type\":\"rate_limit_error\",\"message\":\"rate limited\"}}\n\n")
			w.(http.Flusher).Flush()
		}))
		defer up.Close()

		srv := New(keepaliveTestConfig(up.URL+"/v1", config.DialectOpenAIChat, config.DialectOpenAIChat, "", 0.02, 5))
		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		status, _, body := post(t, ts.URL+"/v1/chat/completions",
			`{"model":"test-model","stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
		if status != 429 {
			t.Fatalf("status = %d, want 429 from pre-commit first-event inspection; body=%q", status, body)
		}
		if strings.Contains(string(body), ": keepalive") {
			t.Fatalf("keepalive leaked into pre-commit 429: %q", body)
		}
	})

	t.Run("pre_commit_delay_then_fallback", func(t *testing.T) {
		primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			time.Sleep(90 * time.Millisecond)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(429)
			_, _ = io.WriteString(w, `{"error":{"type":"insufficient_quota","code":"insufficient_quota","message":"quota exceeded"}}`)
		}))
		defer primary.Close()

		ev1 := "data: {\"id\":\"fb1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"from-fb\"}}]}\n\n"
		ev2 := "data: {\"id\":\"fb1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"
		secondary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			_, _ = io.WriteString(w, ev1)
			w.(http.Flusher).Flush()
			time.Sleep(100 * time.Millisecond)
			_, _ = io.WriteString(w, ev2)
			w.(http.Flusher).Flush()
		}))
		defer secondary.Close()

		cfg := keepaliveTestConfig(primary.URL+"/v1", config.DialectOpenAIChat, config.DialectOpenAIChat, "", 0.025, 5)
		cfg.Providers["fb"] = &config.Provider{
			Name:           "fb",
			Kind:           "generic",
			DefaultDialect: config.DialectOpenAIChat,
			BaseURL:        secondary.URL + "/v1",
			APIKey:         "fb-key",
			Timeout:        10,
		}
		cfg.Models = []config.Model{
			{Name: "primary-route", Provider: "up", Upstream: "m1", Fallbacks: []string{"fb-route"}},
			{Name: "fb-route", Provider: "fb", Upstream: "m2"},
		}
		srv := New(cfg)
		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		status, hdr, body := post(t, ts.URL+"/v1/chat/completions",
			`{"model":"primary-route","stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
		if status != 200 {
			t.Fatalf("status = %d, want 200 after fallback; body=%q", status, body)
		}
		attempts := hdr.Get(AttemptsHeaderName)
		if !strings.Contains(attempts, "primary-route;status=429") || !strings.Contains(attempts, "fb-route;status=200") {
			t.Fatalf("unexpected %s = %q", AttemptsHeaderName, attempts)
		}
		got := string(body)
		if !strings.Contains(got, ": keepalive\n\n") {
			t.Fatalf("expected keepalive after fallback committed, got %q", got)
		}
		if strings.ReplaceAll(got, ": keepalive\n\n", "") != ev1+ev2 {
			t.Fatalf("fallback stream corrupted: %q", got)
		}
	})
}

func TestSSEKeepaliveNonSSENeverEmits(t *testing.T) {
	t.Run("gemini_non_sse_json_array_stream", func(t *testing.T) {
		part1 := `[{"candidates":[{"content":{"role":"model","parts":[{"text":"a"}]}}]},`
		part2 := `{"candidates":[{"content":{"role":"model","parts":[{"text":"b"}]},"finishReason":"STOP"}]}]`
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "application/json; charset=UTF-8")
			w.WriteHeader(200)
			_, _ = io.WriteString(w, part1)
			w.(http.Flusher).Flush()
			time.Sleep(100 * time.Millisecond)
			_, _ = io.WriteString(w, part2)
			w.(http.Flusher).Flush()
		}))
		defer up.Close()

		srv := New(keepaliveTestConfig(up.URL+"/v1beta", config.DialectGemini, config.DialectGemini, "", 0.02, 5))
		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		status, _, body := post(t, ts.URL+"/v1beta/models/test-model:streamGenerateContent",
			`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`, nil)
		if status != 200 {
			t.Fatalf("status = %d, want 200; body=%s", status, body)
		}
		if strings.Contains(string(body), ": keepalive") {
			t.Fatalf("non-SSE Gemini JSON array received keepalive: %q", body)
		}
		var decoded []map[string]any
		if err := json.Unmarshal(body, &decoded); err != nil {
			t.Fatalf("Gemini JSON array corrupted: %v (%s)", err, body)
		}
		if len(decoded) != 2 {
			t.Fatalf("got %d items, want 2", len(decoded))
		}
	})

	t.Run("non_streaming_json_and_errors", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			status int
			ct     string
			body   string
		}{
			{"200_json", 200, "application/json", `{"ok":true}`},
			{"400_json", 400, "application/json", `{"error":"bad"}`},
			{"500_sse_ct", 500, "text/event-stream", `error body`},
			{"400_sse_ct", 400, "text/event-stream", `bad req`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rec := httptest.NewRecorder()
				ka := newSSEKeepaliveWriter(rec, 15*time.Millisecond, time.Second)
				ka.Header().Set("Content-Type", tc.ct)
				ka.WriteHeader(tc.status)
				_, _ = ka.Write([]byte(tc.body))
				time.Sleep(60 * time.Millisecond)
				ka.Close()
				if rec.Body.String() != tc.body {
					t.Fatalf("non-SSE/non-2xx received unexpected bytes: got %q want %q", rec.Body.String(), tc.body)
				}
			})
		}
	})
}

func TestSSEKeepaliveMidFrameBoundarySafety(t *testing.T) {
	t.Run("native_mid_line_pause_not_corrupted", func(t *testing.T) {
		ev1 := "data: {\"id\":\"1\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"a\"}}]}\n\n"
		partA := "data: {\"id\":\"1\",\"choices\":[{\"index\":0,\"delta\":{\"con"
		partB := "tent\":\"b\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"

		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			_, _ = io.WriteString(w, ev1+partA)
			w.(http.Flusher).Flush()
			// Pause while mid-line (no trailing \n\n).
			time.Sleep(100 * time.Millisecond)
			_, _ = io.WriteString(w, partB)
			w.(http.Flusher).Flush()
		}))
		defer up.Close()

		srv := New(keepaliveTestConfig(up.URL+"/v1", config.DialectOpenAIChat, config.DialectOpenAIChat, "", 0.02, 5))
		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		status, _, body := post(t, ts.URL+"/v1/chat/completions",
			`{"model":"test-model","stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
		if status != 200 {
			t.Fatalf("status = %d, want 200; body=%s", status, body)
		}
		got := string(body)
		wantLine := partA + partB
		if !strings.Contains(got, wantLine) {
			t.Fatalf("mid-line chunk was corrupted by keepalive:\ngot:  %q\nwant substring: %q", got, wantLine)
		}
		if strings.Contains(got, ": keepalive") {
			t.Fatalf("keepalive must not fire during mid-line pause: %q", got)
		}
	})

	t.Run("mid_event_between_event_and_data_not_split", func(t *testing.T) {
		rec := httptest.NewRecorder()
		ka := newSSEKeepaliveWriter(rec, 15*time.Millisecond, time.Second)
		ka.Header().Set("Content-Type", "text/event-stream")
		ka.WriteHeader(200)
		_, _ = ka.Write([]byte("event: content_block_delta\n"))
		time.Sleep(60 * time.Millisecond)
		_, _ = ka.Write([]byte("data: {\"text\":\"ok\"}\n\n"))
		// Now at a clean boundary -> keepalive SHOULD fire during this pause.
		time.Sleep(60 * time.Millisecond)
		ka.Close()

		got := rec.Body.String()
		wantPrefix := "event: content_block_delta\ndata: {\"text\":\"ok\"}\n\n: keepalive\n\n"
		if !strings.HasPrefix(got, wantPrefix) {
			t.Fatalf("mid-event boundary handling wrong:\ngot:  %q\nwant prefix: %q", got, wantPrefix)
		}
	})

	t.Run("crlf_split_across_writes", func(t *testing.T) {
		rec := httptest.NewRecorder()
		ka := newSSEKeepaliveWriter(rec, 15*time.Millisecond, time.Second)
		ka.Header().Set("Content-Type", "text/event-stream")
		ka.WriteHeader(200)
		_, _ = ka.Write([]byte("data: hello\r\n"))
		time.Sleep(50 * time.Millisecond)
		if strings.Contains(rec.Body.String(), ": keepalive") {
			t.Fatalf("keepalive fired after single CRLF: %q", rec.Body.String())
		}
		_, _ = ka.Write([]byte("\r\n"))
		time.Sleep(50 * time.Millisecond)
		ka.Close()
		if !strings.HasPrefix(rec.Body.String(), "data: hello\r\n\r\n: keepalive\n\n") {
			t.Fatalf("keepalive did not fire after split CRLFCRLF boundary: %q", rec.Body.String())
		}
	})
}

func TestSSEKeepaliveWriteDeadlineRefreshed(t *testing.T) {
	ev1 := "data: {\"id\":\"1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"start\"}}]}\n\n"
	ev2 := "data: {\"id\":\"1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\" end\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		_, _ = io.WriteString(w, ev1)
		w.(http.Flusher).Flush()
		// Pause > 3x write_timeout while keepalive fires every 25ms.
		time.Sleep(240 * time.Millisecond)
		_, _ = io.WriteString(w, ev2)
		w.(http.Flusher).Flush()
	}))
	defer up.Close()

	// WriteTimeout = 70ms, StreamKeepaliveInterval = 25ms.
	srv := New(keepaliveTestConfig(up.URL+"/v1", config.DialectOpenAIChat, config.DialectOpenAIChat, "", 0.025, 0.07))
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	status, _, body := post(t, ts.URL+"/v1/chat/completions",
		`{"model":"test-model","stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if status != 200 {
		t.Fatalf("status = %d, want 200; body=%s", status, body)
	}
	got := string(body)
	if !strings.Contains(got, ": keepalive\n\n") {
		t.Fatalf("expected keepalives during long pause, got %q", got)
	}
	if strings.ReplaceAll(got, ": keepalive\n\n", "") != ev1+ev2 {
		t.Fatalf("stream truncated or corrupted despite keepalives: %q", got)
	}
}

func TestSSEKeepaliveTelemetryCleanliness(t *testing.T) {
	t.Run("ttft_and_capture_isolated_from_keepalive", func(t *testing.T) {
		raw := httptest.NewRecorder()
		start := time.Now()
		ka := newSSEKeepaliveWriter(raw, 15*time.Millisecond, time.Second)
		capture := &responseCapture{
			ResponseWriter: ka,
			start:          start,
			wantStream:     true,
		}
		capture.Header().Set("Content-Type", "text/event-stream")
		capture.WriteHeader(200)
		// Wait long enough for keepalives to fire BEFORE any real payload hits capture.Write.
		time.Sleep(65 * time.Millisecond)
		realPayload := []byte("data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5}}\n\n")
		_, _ = capture.Write(realPayload)
		ka.Close()

		if !strings.Contains(raw.Body.String(), ": keepalive\n\n") {
			t.Fatalf("expected keepalive in raw writer, got %q", raw.Body.String())
		}
		if bytes.Contains(capture.head, []byte("keepalive")) || bytes.Contains(capture.tail, []byte("keepalive")) {
			t.Fatalf("keepalive polluted responseCapture buffers: head=%q tail=%q", capture.head, capture.tail)
		}
		if ttft := capture.ttftMS(); ttft < 50 {
			t.Fatalf("TTFT = %dms, want >= 50ms (keepalive must not trigger TTFT)", ttft)
		}
		usage := capture.usageFor(config.DialectOpenAIChat)
		if usage.Input != 10 || usage.Output != 5 {
			t.Fatalf("usage = %+v, want input=10 output=5", usage)
		}
	})

	t.Run("end_to_end_anthropic_telemetry", func(t *testing.T) {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			// Pre-commit thinking pause: must count toward TTFT and must not emit keepalives.
			time.Sleep(60 * time.Millisecond)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			_, _ = io.WriteString(w,
				"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"test-model\",\"content\":[],\"usage\":{\"input_tokens\":120,\"cache_read_input_tokens\":30,\"output_tokens\":1}}}\n\n")
			w.(http.Flusher).Flush()
			// Post-commit pause: emits keepalives, must not corrupt telemetry usage.
			time.Sleep(90 * time.Millisecond)
			_, _ = io.WriteString(w,
				"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hello\"}}\n\n"+
					"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":42}}\n\n"+
					"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			w.(http.Flusher).Flush()
		}))
		defer up.Close()

		dbPath := filepath.Join(t.TempDir(), "telemetry.db")
		srv := New(keepaliveTestConfig(up.URL, config.DialectAnthropic, config.DialectAnthropic, dbPath, 0.02, 5))
		defer srv.CloseTelemetry(context.Background())
		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		status, _, body := post(t, ts.URL+"/v1/messages",
			`{"model":"test-model","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
		if status != 200 {
			t.Fatalf("status = %d, want 200; body=%s", status, body)
		}
		if !strings.Contains(string(body), ": keepalive\n\n") {
			t.Fatalf("expected keepalives on Anthropic SSE stream, got %q", body)
		}
		if err := srv.Telemetry().Flush(context.Background()); err != nil {
			t.Fatalf("telemetry flush: %v", err)
		}
		recs := queryAllRequests(t, srv.Telemetry().Store().DB())
		if len(recs) != 1 {
			t.Fatalf("got %d telemetry records, want 1", len(recs))
		}
		r := recs[0]
		if r.Status != 200 || r.InputTokens != 150 || r.CacheReadTokens != 30 || r.OutputTokens != 42 {
			t.Fatalf("unexpected telemetry record: %+v", r)
		}
		if r.TTFTMS < 50 {
			t.Fatalf("TTFTMS = %d, want >= 50", r.TTFTMS)
		}
	})
}

type failingKeepaliveInner struct {
	mu           sync.Mutex
	hdr          http.Header
	failAfter    int
	writeCount   int
	flushCount   int
	deadlineSets int
	failFlush    bool
	buf          bytes.Buffer
}

func (f *failingKeepaliveInner) Header() http.Header {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.hdr == nil {
		f.hdr = make(http.Header)
	}
	return f.hdr
}

func (f *failingKeepaliveInner) WriteHeader(int) {}

func (f *failingKeepaliveInner) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writeCount++
	if f.failAfter > 0 && f.writeCount > f.failAfter {
		return 0, errors.New("broken pipe")
	}
	return f.buf.Write(p)
}

func (f *failingKeepaliveInner) FlushError() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.flushCount++
	if f.failFlush {
		return errors.New("flush broken pipe")
	}
	return nil
}

func (f *failingKeepaliveInner) SetWriteDeadline(time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deadlineSets++
	return nil
}

func TestSSEKeepaliveNoUnwrapAndRaceSafety(t *testing.T) {
	t.Run("does_not_expose_unwrap", func(t *testing.T) {
		rec := httptest.NewRecorder()
		ka := newSSEKeepaliveWriter(rec, 20*time.Millisecond, time.Second)
		defer ka.Close()
		if _, ok := any(ka).(interface{ Unwrap() http.ResponseWriter }); ok {
			t.Fatalf("sseKeepaliveWriter must NOT expose Unwrap()")
		}
	})

	t.Run("keepalive_failure_stops_further_keepalives", func(t *testing.T) {
		inner := &failingKeepaliveInner{failAfter: 1}
		ka := newSSEKeepaliveWriter(inner, 10*time.Millisecond, time.Second)
		ka.Header().Set("Content-Type", "text/event-stream")
		ka.WriteHeader(200)
		// First write succeeds; first keepalive write fails.
		if _, err := ka.Write([]byte("data: 1\n\n")); err != nil {
			t.Fatalf("first write failed: %v", err)
		}
		time.Sleep(70 * time.Millisecond)
		ka.Close()

		inner.mu.Lock()
		writes := inner.writeCount
		inner.mu.Unlock()
		// 1 initial write + 1 failed keepalive write = 2 total (never retries keepalive after failure).
		if writes != 2 {
			t.Fatalf("writeCount = %d, want 2 (1 real + 1 failed keepalive)", writes)
		}
	})

	t.Run("concurrent_writes_flushes_deadlines_and_close", func(t *testing.T) {
		for iter := 0; iter < 25; iter++ {
			inner := &failingKeepaliveInner{}
			ka := newSSEKeepaliveWriter(inner, 2*time.Millisecond, 50*time.Millisecond)
			ka.Header().Set("Content-Type", "text/event-stream")
			ka.WriteHeader(200)
			rc := http.NewResponseController(ka)
			for i := 0; i < 10; i++ {
				_, _ = ka.Write([]byte("data: chunk\n\n"))
				_ = rc.Flush()
				_ = rc.SetWriteDeadline(time.Now().Add(50 * time.Millisecond))
				time.Sleep(time.Millisecond)
			}
			ka.Close()
			ka.Close() // idempotent
		}
	})

	t.Run("rapid_client_disconnects_under_race", func(t *testing.T) {
		var activeUp atomic.Int32
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			activeUp.Add(1)
			defer activeUp.Add(-1)
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			_, _ = io.WriteString(w, "data: {\"id\":\"1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\n")
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
		}))
		defer up.Close()

		srv := New(keepaliveTestConfig(up.URL+"/v1", config.DialectOpenAIChat, config.DialectOpenAIChat, "", 0.005, 5))
		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ctx, cancel := context.WithTimeout(context.Background(), 35*time.Millisecond)
				defer cancel()
				req, err := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/v1/chat/completions",
					strings.NewReader(`{"model":"test-model","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
				if err != nil {
					return
				}
				req.Header.Set("Content-Type", "application/json")
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					return
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
			}()
		}
		wg.Wait()
	})
}
