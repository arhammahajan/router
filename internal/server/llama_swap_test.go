package server

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/arhammahajan/router/internal/capability"
	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/provider"
	"github.com/arhammahajan/router/internal/router"
)

func newLlamaSwapTestServer(t *testing.T, upstreamURL string, lossy bool, loadTimeout float64) *Server {
	t.Helper()
	compat := "strict"
	if lossy {
		compat = "lossy"
	}
	cfg := &config.Config{
		Server: config.Server{
			AllowDynamicRoutes: true,
			AuthMode:           "none",
			MaxBodyBytes:       config.DefaultMaxBodyBytes,
			MaxConnections:     config.DefaultMaxConnections,
			MaxGenerations:     config.DefaultMaxGenerations,
			WriteTimeout:       30,
		},
		Retry: config.Retry{
			MaxAttempts: 1,
			Deadline:    30,
			BackoffBase: 0.1,
			BackoffMax:  1,
		},
		Providers: map[string]*config.Provider{},
		Models:    []config.Model{},
		Llama: &config.LlamaConfig{
			Servers: []config.LlamaServer{{
				URL:              upstreamURL,
				BaseURL:          upstreamURL + "/v1",
				Name:             "swap-local",
				Kind:             provider.KindLlamaSwap,
				Timeout:          30,
				FirstByteTimeout: loadTimeout,
				Lossy:            lossy,
				CompatibilityRaw: compat,
				ProbeTimeout:     2,
				ProbeLoadedProps: true,
				ExposeAliases:    true,
			}},
			ProbeTimeout:  2,
			ExposeAliases: true,
			Compatibility: compat,
		},
	}
	reg := router.NewRegistry(cfg)
	obs := capability.ExtractLlamaSwapObs(map[string]any{
		"id":             "qwen-7b",
		"context_window": json.Number("32768"),
		"status":         map[string]any{"value": "unloaded"},
	}, nil, "", nil)
	layer := router.LlamaLayer{Servers: map[string]router.LlamaServerSnapshot{
		"swap-local": {
			State:   router.LlamaReachable,
			Runtime: capability.RuntimeLlamaCpp,
			Entries: []router.LlamaEntry{{
				Name:     "swap/qwen-7b",
				Upstream: "qwen-7b",
				Aliases:  []string{"swap/qwen"},
				Obs:      obs,
			}},
		},
	}}
	if err := reg.CommitLlama(router.LlamaAttempt{Layer: layer, AtWall: router.Wall(1000)}); err != nil {
		t.Fatal(err)
	}
	return NewWithRegistry(cfg, reg)
}

func TestLlamaSwapNativeChatAndAnthropicRouting(t *testing.T) {
	var mu sync.Mutex
	var gotPath string
	var gotBody []byte

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		gotPath = r.URL.Path
		gotBody = body
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/chat/completions":
			_, _ = w.Write([]byte(`{"id":"chatcmpl-1","object":"chat.completion","created":1,"model":"qwen-7b","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
		case "/v1/messages":
			_, _ = w.Write([]byte(`{"id":"msg-1","type":"message","role":"assistant","model":"qwen-7b","content":[{"type":"text","text":"hello"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	srv := newLlamaSwapTestServer(t, upstream.URL, false, 10)

	// 1. Native Chat passthrough (matching alias rewrites model only; body otherwise preserved).
	chatReq := `{"model":"swap/qwen","messages":[{"role":"user","content":"hi"}]}`
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(chatReq)))
	if rec.Code != http.StatusOK {
		t.Fatalf("native chat status = %d, body = %s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	if gotPath != "/v1/chat/completions" {
		t.Fatalf("native chat path = %q", gotPath)
	}
	if !strings.Contains(string(gotBody), `"model":"qwen-7b"`) {
		t.Fatalf("expected rewritten upstream model id, got %s", gotBody)
	}
	mu.Unlock()

	// 2. Native Chat with reasoning_effort applies llama.cpp effort mapping.
	effortReq := `{"model":"swap/qwen-7b","reasoning_effort":"low","messages":[{"role":"user","content":"hi"}]}`
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(effortReq)))
	if rec.Code != http.StatusOK {
		t.Fatalf("native chat effort status = %d, body = %s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	if !strings.Contains(string(gotBody), `"thinking_budget_tokens":2048`) || strings.Contains(string(gotBody), `"reasoning_effort"`) {
		t.Fatalf("expected llama.cpp thinking_budget_tokens mapping, got %s", gotBody)
	}
	mu.Unlock()

	// 3. Native Anthropic Messages passthrough goes directly to llama-swap /v1/messages.
	anthReq := `{"model":"swap/qwen-7b","max_tokens":64,"messages":[{"role":"user","content":"hello"}]}`
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(anthReq))
	req.Header.Set("anthropic-version", "2023-06-01")
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("native anthropic status = %d, body = %s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	if gotPath != "/v1/messages" {
		t.Fatalf("native anthropic path = %q, want /v1/messages", gotPath)
	}
	if !strings.Contains(string(gotBody), `"model":"qwen-7b"`) {
		t.Fatalf("native anthropic upstream body = %s", gotBody)
	}
	mu.Unlock()
}

func TestLlamaSwapSendLoadingStateNativeVsTranslated(t *testing.T) {
	loadingAndRealStream := strings.Join([]string{
		`data: {"object":"chat.completion.chunk","choices":[{"index":0,"delta":{"reasoning_content":"━━━━━"},"finish_reason":null}]}`,
		``,
		`data: {"object":"chat.completion.chunk","choices":[{"index":0,"delta":{"reasoning_content":"llama-swap loading model: qwen-7b"},"finish_reason":null}]}`,
		``,
		`data: {"object":"chat.completion.chunk","choices":[{"index":0,"delta":{"reasoning_content":"Done! (1.20s)"},"finish_reason":null}]}`,
		``,
		`data: {"id":"chatcmpl-real","object":"chat.completion.chunk","created":1700000000,"model":"qwen-7b","choices":[{"index":0,"delta":{"role":"assistant","content":"Hello world"},"finish_reason":null}]}`,
		``,
		`data: {"id":"chatcmpl-real","object":"chat.completion.chunk","created":1700000000,"model":"qwen-7b","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}`,
		``,
		`data: [DONE]`,
		``,
		``,
	}, "\n")

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(loadingAndRealStream))
	}))
	defer upstream.Close()

	// Use strict compatibility to prove loading-state stripping works even in strict mode.
	srv := newLlamaSwapTestServer(t, upstream.URL, false, 10)

	// 1. Native Chat passthrough stays byte-identical (includes loading-state chunks verbatim).
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"swap/qwen-7b","stream":true,"messages":[{"role":"user","content":"hi"}]}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("native stream status = %d", rec.Code)
	}
	if rec.Body.String() != loadingAndRealStream {
		t.Fatalf("native stream must stay byte-identical;\ngot:\n%s\nwant:\n%s", rec.Body.String(), loadingAndRealStream)
	}

	// 2. Translated Responses -> Chat strips loading-state chunks and emits only real model output.
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/responses",
		strings.NewReader(`{"model":"swap/qwen-7b","stream":true,"input":"hi"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("translated responses status = %d, body = %s", rec.Code, rec.Body.String())
	}
	respBody := rec.Body.String()
	if strings.Contains(respBody, "llama-swap loading") || strings.Contains(respBody, "Done! (1.20s)") || strings.Contains(respBody, "━━━━━") {
		t.Fatalf("loading state leaked into translated Responses output: %s", respBody)
	}
	if !strings.Contains(respBody, "Hello world") || !strings.Contains(respBody, "response.completed") {
		t.Fatalf("expected real model output in translated Responses stream: %s", respBody)
	}

	// 3. Translated Gemini -> Chat (SSE) also strips loading-state chunks.
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1beta/models/swap%2Fqwen-7b:streamGenerateContent?alt=sse",
		strings.NewReader(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("translated gemini status = %d, body = %s", rec.Code, rec.Body.String())
	}
	gemBody := rec.Body.String()
	if strings.Contains(gemBody, "llama-swap loading") || strings.Contains(gemBody, "━━━━━") {
		t.Fatalf("loading state leaked into translated Gemini output: %s", gemBody)
	}
	if !strings.Contains(gemBody, "Hello world") {
		t.Fatalf("expected real model output in translated Gemini stream: %s", gemBody)
	}
}

func TestLlamaSwapSendLoadingStateFailurePreCommitAndStrictReasoningAfterStart(t *testing.T) {
	cases := []struct {
		name       string
		streamBody string
		wantStatus int
	}{
		{
			name: "loading error fails pre-commit",
			streamBody: strings.Join([]string{
				`data: {"object":"chat.completion.chunk","choices":[{"index":0,"delta":{"reasoning_content":"llama-swap loading model: qwen-7b"},"finish_reason":null}]}`,
				``,
				`data: {"error":{"message":"process failed to start","type":"server_error","code":500}}`,
				``,
				`data: [DONE]`,
				``,
				``,
			}, "\n"),
			wantStatus: http.StatusBadGateway,
		},
		{
			name: "loading chunks only with DONE fails pre-commit",
			streamBody: strings.Join([]string{
				`data: {"object":"chat.completion.chunk","choices":[{"index":0,"delta":{"reasoning_content":"llama-swap loading model: qwen-7b"},"finish_reason":null}]}`,
				``,
				`data: [DONE]`,
				``,
				``,
			}, "\n"),
			wantStatus: http.StatusBadGateway,
		},
		{
			name: "real reasoning_content after stream start still fails strict",
			streamBody: strings.Join([]string{
				`data: {"object":"chat.completion.chunk","choices":[{"index":0,"delta":{"reasoning_content":"llama-swap loading model: qwen-7b"},"finish_reason":null}]}`,
				``,
				`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"qwen-7b","choices":[{"index":0,"delta":{"reasoning_content":"secret model thought"},"finish_reason":null}]}`,
				``,
				`data: [DONE]`,
				``,
				``,
			}, "\n"),
			wantStatus: http.StatusBadGateway,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(tc.streamBody))
			}))
			defer upstream.Close()

			srv := newLlamaSwapTestServer(t, upstream.URL, false, 10)
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/responses",
				strings.NewReader(`{"model":"swap/qwen-7b","stream":true,"input":"hi"}`)))
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body = %s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if bytes.Contains(rec.Body.Bytes(), []byte("response.completed")) {
				t.Fatalf("must never emit synthetic response.completed: %s", rec.Body.String())
			}
		})
	}
}

func TestLlamaSwapColdStartLoadTimeout(t *testing.T) {
	release := make(chan struct{})
	defer close(release)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(300 * time.Millisecond):
		case <-release:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"qwen-7b\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1,\"total_tokens\":2}}\n\ndata: [DONE]\n\n"))
	}))
	defer upstream.Close()

	// Short load_timeout (0.05s) trips pre-commit 504 upstream_stream_stalled on slow cold start.
	srvShort := newLlamaSwapTestServer(t, upstream.URL, false, 0.05)
	rec := httptest.NewRecorder()
	srvShort.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"swap/qwen-7b","stream":true,"messages":[{"role":"user","content":"hi"}]}`)))
	if rec.Code != http.StatusGatewayTimeout || !strings.Contains(rec.Body.String(), "upstream_stream_stalled") {
		t.Fatalf("short load_timeout = (%d, %s), want 504 upstream_stream_stalled", rec.Code, rec.Body.String())
	}

	// Generous load_timeout (2s) waits out the 300ms cold start and succeeds.
	srvLong := newLlamaSwapTestServer(t, upstream.URL, false, 2.0)
	rec = httptest.NewRecorder()
	srvLong.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"swap/qwen-7b","stream":true,"messages":[{"role":"user","content":"hi"}]}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("generous load_timeout = (%d, %s), want 200", rec.Code, rec.Body.String())
	}
}
