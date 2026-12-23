package server_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/arhammahajan/router/internal/server"
)

// With passthrough on, CLIProxyAPI gets Gemini requests for Gemini models
// unchanged; other models and passthrough = false keep the Chat translation.
func TestCLIProxyAPINativeGeminiForGeminiModels(t *testing.T) {
	const reply = `{"candidates":[{"content":{"role":"model","parts":[{"text":"native","thoughtSignature":"c2ln"}]},"finishReason":"STOP","index":0}]}`
	const body = `{"contents":[{"role":"user","parts":[{"text":"hi"}]},{"role":"model","parts":[{"text":"a","thoughtSignature":"c2ln"}]},{"role":"user","parts":[{"text":"go"}]}]}`
	var mu sync.Mutex
	var gotPath, gotBody, gotAuth string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		gotPath, gotBody, gotAuth = r.URL.RequestURI(), string(b), r.Header.Get("Authorization")
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, ":streamGenerateContent"):
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data: %s\n\n", reply)
		case strings.Contains(r.URL.Path, ":generateContent"):
			fmt.Fprint(w, reply)
		default:
			fmt.Fprint(w, `{"id":"c","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"chat"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
		}
	}))
	defer up.Close()
	for _, tc := range []struct {
		name, upstream, method, wantPath string
		passthrough                      bool
	}{
		{"gemini", "opencode-go/gemini-4-argon", "generateContent", "/v1beta/models/opencode-go/gemini-4-argon:generateContent", true},
		{"gemini stream", "gemini-4-argon", "streamGenerateContent?alt=sse", "/v1beta/models/gemini-4-argon:streamGenerateContent?alt=sse", true},
		{"other model", "opencode-go/hy4-flash", "generateContent", "/v1/chat/completions", true},
		{"gemini not the model", "gemini-host/hy4", "generateContent", "/v1/chat/completions", true},
		{"passthrough off", "gemini-4-argon", "generateContent", "/v1/chat/completions", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			toml := fmt.Sprintf("[server]\nauth_mode = \"none\"\n[providers.cliproxyapi]\nbase_url = %q\napi_key = \"k\"\ncompatibility = \"lossy\"\npassthrough = %v\n[[models]]\nname = \"pub\"\nprovider = \"cliproxyapi\"\nmodel = %q\n",
				up.URL+"/v1", tc.passthrough, tc.upstream)
			app := server.New(loadTestConfig(t, toml))
			defer app.CloseIdleConnections()
			rt := httptest.NewServer(app.Handler())
			defer rt.Close()
			resp, err := http.Post(rt.URL+"/v1beta/models/pub:"+tc.method, "application/json", strings.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			out, _ := io.ReadAll(resp.Body)
			mu.Lock()
			defer mu.Unlock()
			if resp.StatusCode != 200 || gotPath != tc.wantPath {
				t.Fatalf("status %d path %q, want %q: %s", resp.StatusCode, gotPath, tc.wantPath, out)
			}
			if strings.HasPrefix(tc.wantPath, "/v1beta/") {
				if gotBody != body || gotAuth != "Bearer k" || !strings.Contains(string(out), `"thoughtSignature":"c2ln"`) {
					t.Fatalf("not forwarded unchanged: auth=%q body=%s out=%s", gotAuth, gotBody, out)
				}
			}
		})
	}
}
