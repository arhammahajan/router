package server_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/arhammahajan/router/internal/bifrost"
	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/discovery"
	"github.com/arhammahajan/router/internal/server"
)

func TestBifrostDiscoveryAndTranslation(t *testing.T) {
	const model = "openai/gpt-4o"
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer bifrost-key" {
			t.Errorf("bifrost did not receive its configured access key")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Header.Get("X-Api-Key") != "" {
			t.Error("client API key reached bifrost")
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/models":
			fmt.Fprintf(w, `{"object":"list","data":[{"id":%q,"object":"model"}]}`, model)
		case "/v1/chat/completions":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if body["model"] != model {
				t.Errorf("bifrost model = %v, want opaque ID %q", body["model"], model)
			}
			if _, ok := body["messages"].([]any); !ok {
				t.Error("request was not translated into Chat messages")
			}
			if body["stream"] == true {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintf(w, "data: {\"id\":\"chatcmpl-bf\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":%q,\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello\"},\"finish_reason\":null}]}\n\n", model)
				fmt.Fprintf(w, "data: {\"id\":\"chatcmpl-bf\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":%q,\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":7,\"completion_tokens\":3,\"total_tokens\":10}}\n\ndata: [DONE]\n\n", model)
				return
			}
			fmt.Fprintf(w, `{"id":"chatcmpl-bf","object":"chat.completion","created":1,"model":%q,"choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10}}`, model)
		default:
			t.Errorf("unexpected bifrost path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer proxy.Close()
	path := filepath.Join(t.TempDir(), "router.toml")
	raw := fmt.Sprintf(`[server]
api_keys = ["client-key"]
allow_dynamic_routes = false
[providers.bifrost]
base_url = %q
api_key = "bifrost-key"
`, proxy.URL+"/v1")
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadWithOptions(path, config.LoadOptions{NoDefaultEnv: true})
	if err != nil {
		t.Fatal(err)
	}
	app := server.New(cfg)
	defer app.CloseIdleConnections()
	worker := discovery.NewCatalogWorker(cfg.Catalog, cfg.Providers, app.Registry())
	defer worker.CloseIdleConnections()
	worker.RefreshOnce(context.Background())
	rt := httptest.NewServer(app.Handler())
	defer rt.Close()
	cases := []struct{ name, path, body, want string }{
		{"models", "/v1/models", "", model},
		{"chat", "/v1/chat/completions", `{"model":"openai/gpt-4o","messages":[{"role":"user","content":"Hi"}]}`, `"content":"hello"`},
		{"responses", "/v1/responses", `{"model":"openai/gpt-4o","input":"Hi"}`, `"output_text"`},
		{"anthropic", "/v1/messages", `{"model":"openai/gpt-4o","max_tokens":16,"messages":[{"role":"user","content":"Hi"}]}`, `"text":"hello"`},
		{"chat stream", "/v1/chat/completions", `{"model":"openai/gpt-4o","messages":[{"role":"user","content":"Hi"}],"stream":true}`, "data: [DONE]"},
		{"responses stream", "/v1/responses", `{"model":"openai/gpt-4o","input":"Hi","stream":true}`, "response.completed"},
		{"gemini", "/v1beta/models/openai/gpt-4o:generateContent", `{"contents":[{"role":"user","parts":[{"text":"Hi"}]}]}`, `"text":"hello"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			method := http.MethodPost
			if tc.body == "" {
				method = http.MethodGet
			}
			req, err := http.NewRequest(method, rt.URL+tc.path, strings.NewReader(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer client-key")
			req.Header.Set("Content-Type", "application/json")
			resp, err := rt.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), tc.want) {
				t.Fatalf("status=%d body=%s, want %s", resp.StatusCode, body, tc.want)
			}
		})
	}
}

func TestBifrostPassthrough(t *testing.T) {
	const model = "anthropic/claude-sonnet-4-5"
	const bfKey = "bifrost-secret"
	var seenPaths []string
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/anthropic/v1/messages" {
			if got := r.Header.Get("x-api-key"); got != bfKey {
				t.Errorf("%s: x-api-key = %q, want %q", r.URL.Path, got, bfKey)
			}
			if got := r.Header.Get("Authorization"); got != "" {
				t.Errorf("%s: unexpected Authorization = %q", r.URL.Path, got)
			}
		} else {
			if got := r.Header.Get("Authorization"); got != "Bearer "+bfKey {
				t.Errorf("%s: Authorization = %q, want %q", r.URL.Path, got, "Bearer "+bfKey)
			}
			if got := r.Header.Get("x-api-key"); got != "" {
				t.Errorf("%s: unexpected x-api-key = %q", r.URL.Path, got)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/models":
			fmt.Fprintf(w, `{"object":"list","data":[{"id":%q,"object":"model"}]}`, model)
		case "/v1/chat/completions":
			seenPaths = append(seenPaths, r.URL.Path)
			fmt.Fprintf(w, `{"id":"chatcmpl-1","object":"chat.completion","created":1,"model":%q,"choices":[{"index":0,"message":{"role":"assistant","content":"chat-ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`, model)
		case "/v1/responses":
			seenPaths = append(seenPaths, r.URL.Path)
			fmt.Fprintf(w, `{"id":"resp_1","object":"response","created_at":1,"status":"completed","model":%q,"output":[{"id":"msg_1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"resp-ok","annotations":[]}]}]}`, model)
		case "/anthropic/v1/messages":
			seenPaths = append(seenPaths, r.URL.Path)
			fmt.Fprintf(w, `{"id":"msg_1","type":"message","role":"assistant","model":%q,"content":[{"type":"text","text":"anth-ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`, model)
		default:
			t.Errorf("unexpected bifrost path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer proxy.Close()
	path := filepath.Join(t.TempDir(), "router.toml")
	raw := fmt.Sprintf("[server]\nallow_dynamic_routes = false\n[providers.bifrost]\nbase_url = %q\napi_key = %q\npassthrough = true\n", proxy.URL+"/v1", bfKey)
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadWithOptions(path, config.LoadOptions{NoDefaultEnv: true})
	if err != nil {
		t.Fatal(err)
	}
	app := server.New(cfg)
	defer app.CloseIdleConnections()
	worker := discovery.NewCatalogWorker(cfg.Catalog, cfg.Providers, app.Registry())
	defer worker.CloseIdleConnections()
	worker.RefreshOnce(context.Background())
	rt := httptest.NewServer(app.Handler())
	defer rt.Close()

	for _, tc := range []struct{ path, body, want string }{
		{"/v1/chat/completions", `{"model":"anthropic/claude-sonnet-4-5","messages":[{"role":"user","content":"Hi"}]}`, "chat-ok"},
		{"/v1/responses", `{"model":"anthropic/claude-sonnet-4-5","input":[{"role":"developer","content":"x"},{"role":"user","content":"Hi"}],"prompt_cache_key":"k"}`, "resp-ok"},
		{"/v1/messages", `{"model":"anthropic/claude-sonnet-4-5","max_tokens":16,"messages":[{"role":"user","content":"Hi"}]}`, "anth-ok"},
	} {
		resp, err := rt.Client().Post(rt.URL+tc.path, "application/json", strings.NewReader(tc.body))
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(b), tc.want) {
			t.Fatalf("%s: status=%d body=%s", tc.path, resp.StatusCode, b)
		}
	}
	got := strings.Join(seenPaths, ",")
	want := "/v1/chat/completions,/v1/responses,/anthropic/v1/messages"
	if got != want {
		t.Fatalf("bifrost paths = %q, want %q", got, want)
	}
}

func TestBifrostPassthroughExplicitBearerAuth(t *testing.T) {
	const model = "anthropic/claude-sonnet-4-5"
	const bfKey = "bifrost-secret"
	var seenMessages bool
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer "+bfKey {
			t.Errorf("%s: Authorization = %q, want %q", r.URL.Path, got, "Bearer "+bfKey)
		}
		if got := r.Header.Get("x-api-key"); got != "" {
			t.Errorf("%s: unexpected x-api-key = %q", r.URL.Path, got)
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/models":
			fmt.Fprintf(w, `{"object":"list","data":[{"id":%q,"object":"model"}]}`, model)
		case "/anthropic/v1/messages":
			seenMessages = true
			fmt.Fprintf(w, `{"id":"msg_1","type":"message","role":"assistant","model":%q,"content":[{"type":"text","text":"anth-bearer-ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`, model)
		default:
			t.Errorf("unexpected bifrost path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer proxy.Close()
	path := filepath.Join(t.TempDir(), "router.toml")
	raw := fmt.Sprintf("[server]\nallow_dynamic_routes = false\n[providers.bifrost]\nbase_url = %q\napi_key = %q\npassthrough = true\nauth_header = \"bearer\"\n", proxy.URL+"/v1", bfKey)
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadWithOptions(path, config.LoadOptions{NoDefaultEnv: true})
	if err != nil {
		t.Fatal(err)
	}
	app := server.New(cfg)
	defer app.CloseIdleConnections()
	worker := discovery.NewCatalogWorker(cfg.Catalog, cfg.Providers, app.Registry())
	defer worker.CloseIdleConnections()
	worker.RefreshOnce(context.Background())
	rt := httptest.NewServer(app.Handler())
	defer rt.Close()

	resp, err := rt.Client().Post(rt.URL+"/v1/messages", "application/json",
		strings.NewReader(`{"model":"anthropic/claude-sonnet-4-5","max_tokens":16,"messages":[{"role":"user","content":"Hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(b), "anth-bearer-ok") {
		t.Fatalf("/v1/messages: status=%d body=%s", resp.StatusCode, b)
	}
	if !seenMessages {
		t.Fatal("expected /anthropic/v1/messages to reach bifrost")
	}
}

func TestBifrostEmbeddedSDKIntegration(t *testing.T) {
	// Fake OpenAI upstream behind the embedded Bifrost Go SDK.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer upstream-openai-secret" {
			t.Errorf("upstream auth = %q", r.Header.Get("Authorization"))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/models":
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"gpt-4o","object":"model","created":1,"owned_by":"openai"}]}`))
		case "/v1/chat/completions":
			var req map[string]any
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if req["stream"] == true {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte("data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"embedded-stream\"},\"finish_reason\":null}]}\n\n"))
				_, _ = w.Write([]byte("data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":2,\"total_tokens\":7}}\n\ndata: [DONE]\n\n"))
				return
			}
			_, _ = w.Write([]byte(`{"id":"chatcmpl-1","object":"chat.completion","created":1,"model":"gpt-4o","choices":[{"index":0,"message":{"role":"assistant","content":"embedded-chat-ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":3,"total_tokens":8}}`))
		case "/v1/responses":
			_, _ = w.Write([]byte(`{"id":"resp_1","object":"response","created_at":1,"status":"completed","model":"gpt-4o","output":[{"id":"msg_1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"embedded-resp-ok","annotations":[]}]}],"usage":{"input_tokens":5,"output_tokens":3,"total_tokens":8}}`))
		default:
			t.Errorf("unexpected upstream path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	t.Setenv("TEST_BIFROST_UPSTREAM_KEY", "upstream-openai-secret")

	tmp := t.TempDir()
	bfConfigPath := filepath.Join(tmp, "bifrost.json")
	bfConfig := fmt.Sprintf(`{
  "providers": {
    "openai": {
      "keys": [
        {
          "id": "openai-1",
          "name": "openai-1",
          "value": "env.TEST_BIFROST_UPSTREAM_KEY",
          "models": ["*"],
          "weight": 1.0
        }
      ],
      "network_config": {
        "base_url": %q,
        "default_request_timeout_in_seconds": 30
      }
    }
  }
}`, upstream.URL)
	if err := os.WriteFile(bfConfigPath, []byte(bfConfig), 0o600); err != nil {
		t.Fatal(err)
	}

	bfBaseURL := fmt.Sprintf("http://127.0.0.1:%d/v1", port)
	routerConfigPath := filepath.Join(tmp, "router.toml")
	routerTOML := fmt.Sprintf(`[server]
api_keys = ["router-client-key"]
allow_dynamic_routes = false

[providers.bifrost]
base_url = %q
api_key = "local-bifrost-key"
config_path = %q
passthrough = true
`, bfBaseURL, bfConfigPath)
	if err := os.WriteFile(routerConfigPath, []byte(routerTOML), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.LoadWithOptions(routerConfigPath, config.LoadOptions{NoDefaultEnv: true})
	if err != nil {
		t.Fatalf("config.LoadWithOptions: %v", err)
	}

	mgr := bifrost.New(
		bifrost.FromFields(cfg.Bifrost.BaseURL, cfg.Bifrost.APIKey, cfg.Bifrost.ConfigPath),
		bifrost.WithStartupGrace(10*time.Second),
	)
	if err := mgr.Start(context.Background()); err != nil {
		t.Fatalf("bifrost manager Start: %v", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := mgr.Shutdown(ctx); err != nil {
			t.Errorf("bifrost manager Shutdown: %v", err)
		}
	}()

	app := server.New(cfg)
	defer app.CloseIdleConnections()
	worker := discovery.NewCatalogWorker(cfg.Catalog, cfg.Providers, app.Registry())
	defer worker.CloseIdleConnections()
	worker.RefreshOnce(context.Background())

	rt := httptest.NewServer(app.Handler())
	defer rt.Close()

	cases := []struct{ name, method, path, body, want string }{
		{"models", http.MethodGet, "/v1/models", "", "openai/gpt-4o"},
		{"chat", http.MethodPost, "/v1/chat/completions", `{"model":"openai/gpt-4o","messages":[{"role":"user","content":"Hi"}]}`, "embedded-chat-ok"},
		{"chat stream", http.MethodPost, "/v1/chat/completions", `{"model":"openai/gpt-4o","messages":[{"role":"user","content":"Hi"}],"stream":true}`, "embedded-stream"},
		{"responses", http.MethodPost, "/v1/responses", `{"model":"openai/gpt-4o","input":"Hi"}`, "embedded-resp-ok"},
		{"anthropic passthrough", http.MethodPost, "/v1/messages", `{"model":"openai/gpt-4o","max_tokens":16,"messages":[{"role":"user","content":"Hi"}]}`, "embedded-resp-ok"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var bodyReader io.Reader
			if tc.body != "" {
				bodyReader = strings.NewReader(tc.body)
			}
			req, err := http.NewRequest(tc.method, rt.URL+tc.path, bodyReader)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer router-client-key")
			if tc.body != "" {
				req.Header.Set("Content-Type", "application/json")
			}
			resp, err := rt.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			got, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != http.StatusOK || !strings.Contains(string(got), tc.want) {
				t.Fatalf("status=%d body=%s, want %s", resp.StatusCode, got, tc.want)
			}
		})
	}
}
