package server

import (
	"bytes"
	"context"
	"encoding/json"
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
	"github.com/arhammahajan/router/internal/telemetry"
	"github.com/arhammahajan/router/internal/transport"
)

func stallTestConfig(t *testing.T, upURL, dialect, dbPath string, idleTimeout, firstByteTimeout float64) *config.Config {
	t.Helper()
	cfg := &config.Config{
		Server: config.Server{
			Host: "127.0.0.1", Port: 4000, AuthMode: "none",
			MaxBodyBytes:   1 << 20,
			MaxConnections: 16, MaxGenerations: 16,
			HeaderReadTimeout: 5, BodyReadTimeout: 5, WriteTimeout: 5,
		},
		Retry: config.Retry{
			MaxAttempts: 3, Statuses: []int{429, 503}, ConnectErrors: true,
			BackoffBase: 0.01, BackoffMax: 0.02, Deadline: 10,
		},
		Providers: map[string]*config.Provider{
			"up": {
				Name:              "up",
				Kind:              "generic",
				DefaultDialect:    dialect,
				BaseURL:           upURL,
				APIKey:            "up-key",
				Timeout:           10,
				StreamIdleTimeout: idleTimeout,
				FirstByteTimeout:  firstByteTimeout,
			},
		},
		Models: []config.Model{
			{Name: "test-model", Provider: "up", Upstream: "test-model", Dialect: dialect},
		},
	}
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

func TestStreamStallNativeChatPreCommitFirstByte(t *testing.T) {
	cases := []struct {
		name        string
		sendHeaders bool
	}{
		{"hang_before_headers", false},
		{"hang_after_headers_before_first_byte", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			upCanceled := make(chan struct{})
			var once sync.Once
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				calls.Add(1)
				if tc.sendHeaders {
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(200)
					w.(http.Flusher).Flush()
				}
				select {
				case <-r.Context().Done():
					once.Do(func() { close(upCanceled) })
				case <-time.After(5 * time.Second):
				}
			}))
			defer up.Close()

			dbPath := filepath.Join(t.TempDir(), "telemetry.db")
			srv := New(stallTestConfig(t, up.URL+"/v1", config.DialectOpenAIChat, dbPath, 0, 0.07))
			defer srv.CloseTelemetry(context.Background())
			ts := httptest.NewServer(srv.Handler())
			defer ts.Close()

			status, _, body := post(t, ts.URL+"/v1/chat/completions",
				`{"model":"test-model","stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
			if status != 504 {
				t.Fatalf("status = %d, want 504; body=%s", status, body)
			}
			var payload struct {
				Error struct {
					Code    string `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if err := json.Unmarshal(body, &payload); err != nil {
				t.Fatalf("invalid error JSON: %v (%s)", err, body)
			}
			if payload.Error.Code != transport.CodeUpstreamStreamStalled {
				t.Fatalf("error code = %q, want %q", payload.Error.Code, transport.CodeUpstreamStreamStalled)
			}
			if payload.Error.Message != transport.MsgUpstreamStreamStalled {
				t.Fatalf("error message = %q, want %q", payload.Error.Message, transport.MsgUpstreamStreamStalled)
			}
			if calls.Load() != 1 {
				t.Fatalf("stalled stream must never retry, got %d calls", calls.Load())
			}
			select {
			case <-upCanceled:
			case <-time.After(2 * time.Second):
				t.Fatal("upstream was not canceled promptly")
			}
			if err := srv.Telemetry().Flush(context.Background()); err != nil {
				t.Fatalf("flush telemetry: %v", err)
			}
			rows := queryAllRequests(t, srv.Telemetry().Store().DB())
			if len(rows) != 1 || rows[0].ErrorClass != telemetry.ErrClassStreamStalled || rows[0].Status != 504 {
				t.Fatalf("telemetry wrong: %+v", rows)
			}
		})
	}
}

func TestStreamStallNativeChatPostCommitIdle(t *testing.T) {
	var calls atomic.Int32
	upCanceled := make(chan struct{})
	var once sync.Once
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		_, _ = w.Write([]byte("data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hello\"}}]}\n\n"))
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
			once.Do(func() { close(upCanceled) })
		case <-time.After(5 * time.Second):
		}
	}))
	defer up.Close()

	dbPath := filepath.Join(t.TempDir(), "telemetry.db")
	srv := New(stallTestConfig(t, up.URL+"/v1", config.DialectOpenAIChat, dbPath, 0.07, 0))
	defer srv.CloseTelemetry(context.Background())
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	status, _, body := post(t, ts.URL+"/v1/chat/completions",
		`{"model":"test-model","stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if status != 200 {
		t.Fatalf("post-commit stall keeps status 200, got %d body=%s", status, body)
	}
	if !strings.Contains(string(body), `"content":"hello"`) {
		t.Fatalf("missing first chunk: %s", body)
	}
	if strings.Contains(string(body), "[DONE]") || strings.Contains(string(body), `"finish_reason":"stop"`) {
		t.Fatalf("post-commit stall must not emit synthetic success markers: %s", body)
	}
	if calls.Load() != 1 {
		t.Fatalf("post-commit stall must never retry, got %d calls", calls.Load())
	}
	select {
	case <-upCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream was not canceled promptly after idle stall")
	}
	if err := srv.Telemetry().Flush(context.Background()); err != nil {
		t.Fatalf("flush telemetry: %v", err)
	}
	rows := queryAllRequests(t, srv.Telemetry().Store().DB())
	if len(rows) != 1 || rows[0].ErrorClass != telemetry.ErrClassStreamStalled || rows[0].Status != 200 {
		t.Fatalf("telemetry wrong: %+v", rows)
	}
}

func TestStreamStallLongReasoningBeforeFirstByteDoesNotTripIdle(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		// Wait longer than stream_idle_timeout before producing the first byte.
		time.Sleep(150 * time.Millisecond)
		_, _ = w.Write([]byte("data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"done\"}}]}\n\n"))
		w.(http.Flusher).Flush()
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
		w.(http.Flusher).Flush()
	}))
	defer up.Close()

	srv := New(stallTestConfig(t, up.URL+"/v1", config.DialectOpenAIChat, "", 0.05, 0))
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	status, _, body := post(t, ts.URL+"/v1/chat/completions",
		`{"model":"test-model","stream":true,"messages":[{"role":"user","content":"think hard"}]}`, nil)
	if status != 200 {
		t.Fatalf("status = %d, want 200; body=%s", status, body)
	}
	if !strings.Contains(string(body), `"content":"done"`) || !strings.Contains(string(body), "[DONE]") {
		t.Fatalf("expected full stream after pre-first-byte pause, got: %s", body)
	}
}

// slowResponseWriter simulates a downstream client that takes longer than
// stream_idle_timeout to consume each written chunk.
type slowResponseWriter struct {
	header http.Header
	status int
	buf    bytes.Buffer
	delay  time.Duration
}

func (s *slowResponseWriter) Header() http.Header {
	if s.header == nil {
		s.header = http.Header{}
	}
	return s.header
}

func (s *slowResponseWriter) WriteHeader(code int) {
	if s.status == 0 {
		s.status = code
	}
}

func (s *slowResponseWriter) Write(p []byte) (int, error) {
	if s.status == 0 {
		s.status = 200
	}
	time.Sleep(s.delay)
	return s.buf.Write(p)
}

func (s *slowResponseWriter) Flush() {}

func TestStreamStallSlowDownstreamConsumerDoesNotTripIdle(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		fl := w.(http.Flusher)
		for _, chunk := range []string{
			"data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"one \"}}]}\n\n",
			"data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"two\"}}]}\n\n",
			"data: [DONE]\n\n",
		} {
			_, _ = w.Write([]byte(chunk))
			fl.Flush()
		}
	}))
	defer up.Close()

	dbPath := filepath.Join(t.TempDir(), "telemetry.db")
	srv := New(stallTestConfig(t, up.URL+"/v1", config.DialectOpenAIChat, dbPath, 0.05, 0))
	defer srv.CloseTelemetry(context.Background())

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"test-model","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	sw := &slowResponseWriter{delay: 110 * time.Millisecond} // >2x stream_idle_timeout
	srv.Handler().ServeHTTP(sw, req)

	if sw.status != 200 {
		t.Fatalf("slow consumer status = %d, want 200; body=%s", sw.status, sw.buf.String())
	}
	if !strings.Contains(sw.buf.String(), "one ") || !strings.Contains(sw.buf.String(), "two") || !strings.Contains(sw.buf.String(), "[DONE]") {
		t.Fatalf("slow consumer truncated stream: %s", sw.buf.String())
	}
	if err := srv.Telemetry().Flush(context.Background()); err != nil {
		t.Fatalf("flush telemetry: %v", err)
	}
	rows := queryAllRequests(t, srv.Telemetry().Store().DB())
	if len(rows) != 1 || rows[0].ErrorClass != telemetry.ErrClassNone {
		t.Fatalf("slow consumer must not be classified as stalled: %+v", rows)
	}
}

func TestStreamStallNativeGeminiPreAndPostCommit(t *testing.T) {
	t.Run("pre_commit_first_byte_504", func(t *testing.T) {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
		}))
		defer up.Close()

		srv := New(stallTestConfig(t, up.URL, config.DialectGemini, "", 0, 0.06))
		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		status, _, body := post(t, ts.URL+"/v1beta/models/test-model:streamGenerateContent?alt=sse",
			`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`, nil)
		if status != 504 {
			t.Fatalf("status = %d, want 504; body=%s", status, body)
		}
		if !strings.Contains(string(body), "DEADLINE_EXCEEDED") || !strings.Contains(string(body), "UPSTREAM_STREAM_STALLED") {
			t.Fatalf("expected google.rpc 504 with UPSTREAM_STREAM_STALLED, got: %s", body)
		}
	})

	t.Run("post_commit_idle", func(t *testing.T) {
		upCanceled := make(chan struct{})
		var once sync.Once
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			_, _ = w.Write([]byte("data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"hi\"}]}}]}\n\n"))
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				once.Do(func() { close(upCanceled) })
			case <-time.After(5 * time.Second):
			}
		}))
		defer up.Close()

		srv := New(stallTestConfig(t, up.URL, config.DialectGemini, "", 0.06, 0))
		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		status, _, body := post(t, ts.URL+"/v1beta/models/test-model:streamGenerateContent?alt=sse",
			`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`, nil)
		if status != 200 {
			t.Fatalf("post-commit status = %d, want 200", status)
		}
		if !strings.Contains(string(body), `"text":"hi"`) {
			t.Fatalf("missing first chunk: %s", body)
		}
		select {
		case <-upCanceled:
		case <-time.After(2 * time.Second):
			t.Fatal("gemini upstream not canceled promptly")
		}
	})
}

func TestStreamStallTranslatedResponsesFromChat(t *testing.T) {
	t.Run("pre_commit_first_byte_504", func(t *testing.T) {
		var calls atomic.Int32
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			calls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
		}))
		defer up.Close()

		dbPath := filepath.Join(t.TempDir(), "telemetry.db")
		srv := New(stallTestConfig(t, up.URL+"/v1", config.DialectOpenAIChat, dbPath, 0, 0.07))
		defer srv.CloseTelemetry(context.Background())
		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		status, _, body := post(t, ts.URL+"/v1/responses",
			`{"model":"test-model","stream":true,"input":"hi"}`, nil)
		if status != 504 {
			t.Fatalf("status = %d, want 504; body=%s", status, body)
		}
		if !strings.Contains(string(body), transport.CodeUpstreamStreamStalled) {
			t.Fatalf("expected %s, got: %s", transport.CodeUpstreamStreamStalled, body)
		}
		if calls.Load() != 1 {
			t.Fatalf("must not retry stalled stream, got %d calls", calls.Load())
		}
		if err := srv.Telemetry().Flush(context.Background()); err != nil {
			t.Fatalf("flush telemetry: %v", err)
		}
		rows := queryAllRequests(t, srv.Telemetry().Store().DB())
		if len(rows) != 1 || rows[0].ErrorClass != telemetry.ErrClassStreamStalled {
			t.Fatalf("telemetry wrong: %+v", rows)
		}
	})

	t.Run("pre_commit_idle_after_sse_comment_504", func(t *testing.T) {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			// First byte arrives (arms stream_idle_timeout), but no event commits downstream.
			_, _ = w.Write([]byte(": keepalive\n\n"))
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
		}))
		defer up.Close()

		srv := New(stallTestConfig(t, up.URL+"/v1", config.DialectOpenAIChat, "", 0.07, 0))
		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		status, _, body := post(t, ts.URL+"/v1/responses",
			`{"model":"test-model","stream":true,"input":"hi"}`, nil)
		if status != 504 {
			t.Fatalf("pre-commit idle stall status = %d, want 504; body=%s", status, body)
		}
		if !strings.Contains(string(body), transport.CodeUpstreamStreamStalled) {
			t.Fatalf("expected %s, got: %s", transport.CodeUpstreamStreamStalled, body)
		}
	})

	t.Run("post_commit_idle_emits_response_failed", func(t *testing.T) {
		var calls atomic.Int32
		upCanceled := make(chan struct{})
		var once sync.Once
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			calls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			_, _ = w.Write([]byte("data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"test-model\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hello\"},\"finish_reason\":null}]}\n\n"))
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				once.Do(func() { close(upCanceled) })
			case <-time.After(5 * time.Second):
			}
		}))
		defer up.Close()

		dbPath := filepath.Join(t.TempDir(), "telemetry.db")
		srv := New(stallTestConfig(t, up.URL+"/v1", config.DialectOpenAIChat, dbPath, 0.07, 0))
		defer srv.CloseTelemetry(context.Background())
		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		status, _, body := post(t, ts.URL+"/v1/responses",
			`{"model":"test-model","stream":true,"input":"hi"}`, nil)
		if status != 200 {
			t.Fatalf("post-commit status = %d, want 200; body=%s", status, body)
		}
		text := string(body)
		if strings.Count(text, "event: response.failed") != 1 {
			t.Fatalf("expected exactly one response.failed event, got:\n%s", text)
		}
		if strings.Contains(text, "event: response.completed") || strings.Contains(text, "data: [DONE]") {
			t.Fatalf("post-commit stall must not emit synthetic completion:\n%s", text)
		}
		if calls.Load() != 1 {
			t.Fatalf("must not retry, got %d calls", calls.Load())
		}
		select {
		case <-upCanceled:
		case <-time.After(2 * time.Second):
			t.Fatal("upstream not canceled promptly")
		}
		if err := srv.Telemetry().Flush(context.Background()); err != nil {
			t.Fatalf("flush telemetry: %v", err)
		}
		rows := queryAllRequests(t, srv.Telemetry().Store().DB())
		if len(rows) != 1 || rows[0].ErrorClass != telemetry.ErrClassStreamStalled || rows[0].Status != 200 {
			t.Fatalf("telemetry wrong: %+v", rows)
		}
	})
}

func TestStreamStallTranslatedAnthropicFromChat(t *testing.T) {
	t.Run("pre_commit_first_byte_504", func(t *testing.T) {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
		}))
		defer up.Close()

		srv := New(stallTestConfig(t, up.URL+"/v1", config.DialectOpenAIChat, "", 0, 0.07))
		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		status, _, body := post(t, ts.URL+"/v1/messages",
			`{"model":"test-model","max_tokens":32,"stream":true,"messages":[{"role":"user","content":"hi"}]}`,
			map[string]string{"anthropic-version": "2023-06-01"})
		if status != 504 {
			t.Fatalf("status = %d, want 504; body=%s", status, body)
		}
		var env struct {
			Type  string `json:"type"`
			Error struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(body, &env); err != nil {
			t.Fatalf("invalid anthropic error JSON: %v (%s)", err, body)
		}
		if env.Type != "error" || env.Error.Message != transport.MsgUpstreamStreamStalled {
			t.Fatalf("unexpected anthropic 504 envelope: %s", body)
		}
	})

	t.Run("post_commit_idle_emits_error_no_message_stop", func(t *testing.T) {
		upCanceled := make(chan struct{})
		var once sync.Once
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			_, _ = w.Write([]byte("data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"test-model\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hi\"},\"finish_reason\":null}]}\n\n"))
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				once.Do(func() { close(upCanceled) })
			case <-time.After(5 * time.Second):
			}
		}))
		defer up.Close()

		dbPath := filepath.Join(t.TempDir(), "telemetry.db")
		srv := New(stallTestConfig(t, up.URL+"/v1", config.DialectOpenAIChat, dbPath, 0.07, 0))
		defer srv.CloseTelemetry(context.Background())
		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		status, _, body := post(t, ts.URL+"/v1/messages",
			`{"model":"test-model","max_tokens":32,"stream":true,"messages":[{"role":"user","content":"hi"}]}`,
			map[string]string{"anthropic-version": "2023-06-01"})
		if status != 200 {
			t.Fatalf("post-commit status = %d, want 200; body=%s", status, body)
		}
		text := string(body)
		if !strings.Contains(text, "event: message_start") {
			t.Fatalf("expected committed message_start:\n%s", text)
		}
		if strings.Count(text, "event: error") != 1 {
			t.Fatalf("expected exactly one Anthropic error event:\n%s", text)
		}
		if strings.Contains(text, "event: message_stop") {
			t.Fatalf("post-commit stall must not emit message_stop:\n%s", text)
		}
		select {
		case <-upCanceled:
		case <-time.After(2 * time.Second):
			t.Fatal("upstream not canceled promptly")
		}
		if err := srv.Telemetry().Flush(context.Background()); err != nil {
			t.Fatalf("flush telemetry: %v", err)
		}
		rows := queryAllRequests(t, srv.Telemetry().Store().DB())
		if len(rows) != 1 || rows[0].ErrorClass != telemetry.ErrClassStreamStalled {
			t.Fatalf("telemetry wrong: %+v", rows)
		}
	})
}

func TestStreamStallTranslatedChatFromAnthropic(t *testing.T) {
	t.Run("pre_commit_first_byte_504", func(t *testing.T) {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
		}))
		defer up.Close()

		srv := New(stallTestConfig(t, up.URL, config.DialectAnthropic, "", 0, 0.07))
		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		status, _, body := post(t, ts.URL+"/v1/chat/completions",
			`{"model":"test-model","stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
		if status != 504 {
			t.Fatalf("status = %d, want 504; body=%s", status, body)
		}
		if !strings.Contains(string(body), transport.CodeUpstreamStreamStalled) {
			t.Fatalf("expected %s, got: %s", transport.CodeUpstreamStreamStalled, body)
		}
	})

	t.Run("post_commit_idle_silent_termination", func(t *testing.T) {
		upCanceled := make(chan struct{})
		var once sync.Once
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			_, _ = w.Write([]byte("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"usage\":{\"input_tokens\":5}}}\n\n"))
			_, _ = w.Write([]byte("event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n"))
			_, _ = w.Write([]byte("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hey\"}}\n\n"))
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				once.Do(func() { close(upCanceled) })
			case <-time.After(5 * time.Second):
			}
		}))
		defer up.Close()

		dbPath := filepath.Join(t.TempDir(), "telemetry.db")
		srv := New(stallTestConfig(t, up.URL, config.DialectAnthropic, dbPath, 0.07, 0))
		defer srv.CloseTelemetry(context.Background())
		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/chat/completions",
			strings.NewReader(`{"model":"test-model","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != 200 {
			t.Fatalf("post-commit status = %d, want 200; body=%s", resp.StatusCode, body)
		}
		text := string(body)
		if !strings.Contains(text, `"content":"hey"`) {
			t.Fatalf("missing translated delta:\n%s", text)
		}
		if strings.Contains(text, "[DONE]") || strings.Contains(text, `"finish_reason":"stop"`) {
			t.Fatalf("post-commit stall must terminate silently without success markers:\n%s", text)
		}
		select {
		case <-upCanceled:
		case <-time.After(2 * time.Second):
			t.Fatal("upstream not canceled promptly")
		}
		if err := srv.Telemetry().Flush(context.Background()); err != nil {
			t.Fatalf("flush telemetry: %v", err)
		}
		rows := queryAllRequests(t, srv.Telemetry().Store().DB())
		if len(rows) != 1 || rows[0].ErrorClass != telemetry.ErrClassStreamStalled || rows[0].Status != 200 {
			t.Fatalf("telemetry wrong: %+v", rows)
		}
	})
}
