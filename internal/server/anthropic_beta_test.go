package server_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/discovery"
	"github.com/arhammahajan/router/internal/server"
)

type capturedUpstream struct {
	mu      sync.Mutex
	path    string
	headers http.Header
	body    []byte
}

func (c *capturedUpstream) snapshot() (string, http.Header, []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.path, c.headers.Clone(), append([]byte(nil), c.body...)
}

func newAnthropicMockUpstream(t *testing.T, cap *capturedUpstream) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		cap.mu.Lock()
		cap.path = r.URL.Path
		cap.headers = r.Header.Clone()
		cap.body = body
		cap.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/models":
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"claude-test","object":"model"}]}`))
		case "/v1/messages/count_tokens":
			_, _ = w.Write([]byte(`{"input_tokens":42}`))
		case "/v1/messages", "/anthropic/v1/messages":
			_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","model":"claude-test","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":5,"output_tokens":2}}`))
		default:
			t.Errorf("unexpected upstream path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

func loadTestConfig(t *testing.T, toml string) *config.Config {
	t.Helper()
	path := filepath.Join(t.TempDir(), "router.toml")
	if err := os.WriteFile(path, []byte(toml), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadWithOptions(path, config.LoadOptions{NoDefaultEnv: true})
	if err != nil {
		t.Fatalf("Load config: %v", err)
	}
	return cfg
}

func postWithBetas(t *testing.T, url, body string, betas []string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, io.NopCloser(stringReader(body)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	for _, b := range betas {
		req.Header.Add("Anthropic-Beta", b)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, respBody
}

type strReader struct {
	s string
	i int
}

func stringReader(s string) io.Reader { return &strReader{s: s} }
func (r *strReader) Read(p []byte) (int, error) {
	if r.i >= len(r.s) {
		return 0, io.EOF
	}
	n := copy(p, r.s[r.i:])
	r.i += n
	return n, nil
}

func TestAnthropicBetaFilteringNativeTranslatedCountTokensAndRouteOverride(t *testing.T) {
	cap := &capturedUpstream{}
	up := newAnthropicMockUpstream(t, cap)
	defer up.Close()

	toml := fmt.Sprintf(`
[server]
auth_mode = "none"

[providers.anth_default]
dialect = "anthropic"
base_url = %q
count_tokens = true

[providers.anth_drop]
dialect = "anthropic"
base_url = %q
count_tokens = true
anthropic_beta = "drop"

[providers.anth_allow]
dialect = "anthropic"
base_url = %q
count_tokens = true
anthropic_beta = "allowlist"
anthropic_beta_allow = ["prompt-caching-2024-07-31", "interleaved-thinking-2025-05-14"]

[providers.chat_override_drop]
dialect = "openai-chat"
base_url = %q
anthropic_beta = "drop"

[providers.chat_override_allow]
dialect = "openai-chat"
base_url = %q
anthropic_beta = "allowlist"
anthropic_beta_allow = ["prompt-caching-2024-07-31"]

[[models]]
name = "m-default"
provider = "anth_default"
model = "m-default"

[[models]]
name = "m-drop"
provider = "anth_drop"
model = "m-drop"

[[models]]
name = "m-allow"
provider = "anth_allow"
model = "m-allow"

[[models]]
name = "m-override-drop"
provider = "chat_override_drop"
model = "m-override-drop"
dialect = "anthropic"

[[models]]
name = "m-override-allow"
provider = "chat_override_allow"
model = "m-override-allow"
dialect = "anthropic"
`, up.URL, up.URL, up.URL, up.URL, up.URL)

	cfg := loadTestConfig(t, toml)
	app := server.New(cfg)
	defer app.CloseIdleConnections()
	rt := httptest.NewServer(app.Handler())
	defer rt.Close()

	const inboundBeta = "claude-code-20250219 , prompt-caching-2024-07-31 , prompt-caching-2024-07-31 , interleaved-thinking-2025-05-14 , unknown-beta"

	// 1. Native Anthropic passthrough (/v1/messages): body stays byte-identical on all modes.
	nativeCases := []struct {
		name     string
		model    string
		betas    []string
		wantBeta string
		wantHas  bool
	}{
		{"default passthrough unchanged", "m-default", []string{inboundBeta}, inboundBeta, true},
		{"drop removes header", "m-drop", []string{inboundBeta}, "", false},
		{"allowlist filters whitespace and dupes", "m-allow", []string{inboundBeta}, "prompt-caching-2024-07-31,interleaved-thinking-2025-05-14", true},
		{"allowlist zero match omits header", "m-allow", []string{"claude-code-20250219, unknown-beta"}, "", false},
		{"route dialect override drop", "m-override-drop", []string{inboundBeta}, "", false},
		{"route dialect override allowlist", "m-override-allow", []string{inboundBeta}, "prompt-caching-2024-07-31", true},
	}
	for _, tc := range nativeCases {
		t.Run("native/"+tc.name, func(t *testing.T) {
			// Include distinctive whitespace/key ordering to prove byte-identical body forwarding.
			rawBody := fmt.Sprintf(`{ "max_tokens": 16 , "model": %q , "messages": [ { "role": "user" , "content": "hi" } ] }`, tc.model)
			status, respBody := postWithBetas(t, rt.URL+"/v1/messages", rawBody, tc.betas)
			if status != http.StatusOK {
				t.Fatalf("status=%d body=%s", status, respBody)
			}
			_, hdr, gotBody := cap.snapshot()
			if string(gotBody) != rawBody {
				t.Fatalf("native passthrough body mutated:\ngot:  %s\nwant: %s", gotBody, rawBody)
			}
			gotVals, has := hdr["Anthropic-Beta"]
			if has != tc.wantHas {
				t.Fatalf("Anthropic-Beta present=%v (%v), want %v", has, gotVals, tc.wantHas)
			}
			if tc.wantHas && hdr.Get("Anthropic-Beta") != tc.wantBeta {
				t.Fatalf("Anthropic-Beta = %q, want %q", hdr.Get("Anthropic-Beta"), tc.wantBeta)
			}
		})
	}

	// 2. Translated paths targeting Anthropic: Chat, Responses, Gemini, plus route dialect override.
	translatedCases := []struct {
		name     string
		endpoint string
		body     string
		betas    []string
		wantBeta string
		wantHas  bool
	}{
		{
			name:     "chat to anthropic default",
			endpoint: "/v1/chat/completions",
			body:     `{"model":"m-default","messages":[{"role":"user","content":"hi"}]}`,
			betas:    []string{inboundBeta},
			wantBeta: inboundBeta,
			wantHas:  true,
		},
		{
			name:     "chat to anthropic drop",
			endpoint: "/v1/chat/completions",
			body:     `{"model":"m-drop","messages":[{"role":"user","content":"hi"}]}`,
			betas:    []string{inboundBeta},
			wantHas:  false,
		},
		{
			name:     "chat to anthropic allowlist",
			endpoint: "/v1/chat/completions",
			body:     `{"model":"m-allow","messages":[{"role":"user","content":"hi"}]}`,
			betas:    []string{inboundBeta},
			wantBeta: "prompt-caching-2024-07-31,interleaved-thinking-2025-05-14",
			wantHas:  true,
		},
		{
			name:     "responses to anthropic drop",
			endpoint: "/v1/responses",
			body:     `{"model":"m-drop","input":"hi"}`,
			betas:    []string{inboundBeta},
			wantHas:  false,
		},
		{
			name:     "responses to anthropic allowlist",
			endpoint: "/v1/responses",
			body:     `{"model":"m-allow","input":"hi"}`,
			betas:    []string{"claude-code-20250219", "interleaved-thinking-2025-05-14, claude-code-20250219"},
			wantBeta: "interleaved-thinking-2025-05-14",
			wantHas:  true,
		},
		{
			name:     "gemini to anthropic drop",
			endpoint: "/v1beta/models/m-drop:generateContent",
			body:     `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`,
			betas:    []string{inboundBeta},
			wantHas:  false,
		},
		{
			name:     "gemini to anthropic allowlist",
			endpoint: "/v1beta/models/m-allow:generateContent",
			body:     `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`,
			betas:    []string{inboundBeta},
			wantBeta: "prompt-caching-2024-07-31,interleaved-thinking-2025-05-14",
			wantHas:  true,
		},
		{
			name:     "chat route dialect override drop",
			endpoint: "/v1/chat/completions",
			body:     `{"model":"m-override-drop","messages":[{"role":"user","content":"hi"}]}`,
			betas:    []string{inboundBeta},
			wantHas:  false,
		},
		{
			name:     "chat route dialect override allowlist",
			endpoint: "/v1/chat/completions",
			body:     `{"model":"m-override-allow","messages":[{"role":"user","content":"hi"}]}`,
			betas:    []string{inboundBeta},
			wantBeta: "prompt-caching-2024-07-31",
			wantHas:  true,
		},
	}
	for _, tc := range translatedCases {
		t.Run("translated/"+tc.name, func(t *testing.T) {
			status, respBody := postWithBetas(t, rt.URL+tc.endpoint, tc.body, tc.betas)
			if status != http.StatusOK {
				t.Fatalf("status=%d body=%s", status, respBody)
			}
			_, hdr, _ := cap.snapshot()
			gotVals, has := hdr["Anthropic-Beta"]
			if has != tc.wantHas {
				t.Fatalf("Anthropic-Beta present=%v (%v), want %v", has, gotVals, tc.wantHas)
			}
			if tc.wantHas && hdr.Get("Anthropic-Beta") != tc.wantBeta {
				t.Fatalf("Anthropic-Beta = %q, want %q", hdr.Get("Anthropic-Beta"), tc.wantBeta)
			}
		})
	}

	// 3. count_tokens path (/v1/messages/count_tokens).
	countCases := []struct {
		name     string
		model    string
		betas    []string
		wantBeta string
		wantHas  bool
	}{
		{"default passthrough unchanged", "m-default", []string{inboundBeta}, inboundBeta, true},
		{"drop removes header", "m-drop", []string{inboundBeta}, "", false},
		{"allowlist filters tokens", "m-allow", []string{inboundBeta}, "prompt-caching-2024-07-31,interleaved-thinking-2025-05-14", true},
		{"allowlist zero match omits header", "m-allow", []string{"unknown-beta"}, "", false},
	}
	for _, tc := range countCases {
		t.Run("count_tokens/"+tc.name, func(t *testing.T) {
			rawBody := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hi"}]}`, tc.model)
			status, respBody := postWithBetas(t, rt.URL+"/v1/messages/count_tokens", rawBody, tc.betas)
			if status != http.StatusOK {
				t.Fatalf("status=%d body=%s", status, respBody)
			}
			path, hdr, gotBody := cap.snapshot()
			if path != "/v1/messages/count_tokens" {
				t.Fatalf("unexpected upstream path %q", path)
			}
			if string(gotBody) != rawBody {
				t.Fatalf("count_tokens body mutated:\ngot:  %s\nwant: %s", gotBody, rawBody)
			}
			gotVals, has := hdr["Anthropic-Beta"]
			if has != tc.wantHas {
				t.Fatalf("Anthropic-Beta present=%v (%v), want %v", has, gotVals, tc.wantHas)
			}
			if tc.wantHas && hdr.Get("Anthropic-Beta") != tc.wantBeta {
				t.Fatalf("Anthropic-Beta = %q, want %q", hdr.Get("Anthropic-Beta"), tc.wantBeta)
			}
		})
	}
}

func TestAnthropicBetaFilteringCLIProxyAPIAndBifrostPassthrough(t *testing.T) {
	cases := []struct {
		name       string
		table      string
		wantPath   string
		policyTOML string
		betas      []string
		wantBeta   string
		wantHas    bool
	}{
		{
			name:       "cliproxyapi passthrough drop",
			table:      "cliproxyapi",
			wantPath:   "/v1/messages",
			policyTOML: `anthropic_beta = "drop"`,
			betas:      []string{"claude-code-20250219, prompt-caching-2024-07-31"},
			wantHas:    false,
		},
		{
			name:       "cliproxyapi passthrough allowlist",
			table:      "cliproxyapi",
			wantPath:   "/v1/messages",
			policyTOML: "anthropic_beta = \"allowlist\"\nanthropic_beta_allow = [\"prompt-caching-2024-07-31\"]",
			betas:      []string{" claude-code-20250219 , prompt-caching-2024-07-31 , unknown "},
			wantBeta:   "prompt-caching-2024-07-31",
			wantHas:    true,
		},
		{
			name:       "bifrost passthrough drop",
			table:      "bifrost",
			wantPath:   "/anthropic/v1/messages",
			policyTOML: `anthropic_beta = "drop"`,
			betas:      []string{"claude-code-20250219, prompt-caching-2024-07-31"},
			wantHas:    false,
		},
		{
			name:       "bifrost passthrough allowlist",
			table:      "bifrost",
			wantPath:   "/anthropic/v1/messages",
			policyTOML: "anthropic_beta = \"allowlist\"\nanthropic_beta_allow = [\"interleaved-thinking-2025-05-14\"]",
			betas:      []string{"claude-code-20250219, interleaved-thinking-2025-05-14, interleaved-thinking-2025-05-14"},
			wantBeta:   "interleaved-thinking-2025-05-14",
			wantHas:    true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cap := &capturedUpstream{}
			up := newAnthropicMockUpstream(t, cap)
			defer up.Close()

			toml := fmt.Sprintf(`
[server]
auth_mode = "none"
allow_dynamic_routes = false

[providers.%s]
base_url = %q
api_key = "proxy-key"
passthrough = true
%s
`, tc.table, up.URL+"/v1", tc.policyTOML)

			cfg := loadTestConfig(t, toml)
			app := server.New(cfg)
			defer app.CloseIdleConnections()
			worker := discovery.NewCatalogWorker(cfg.Catalog, cfg.Providers, app.Registry())
			defer worker.CloseIdleConnections()
			worker.RefreshOnce(context.Background())

			rt := httptest.NewServer(app.Handler())
			defer rt.Close()

			rawBody := `{ "model": "claude-test" , "max_tokens": 16 , "messages": [{"role":"user","content":"hi"}] }`
			status, respBody := postWithBetas(t, rt.URL+"/v1/messages", rawBody, tc.betas)
			if status != http.StatusOK {
				t.Fatalf("status=%d body=%s", status, respBody)
			}
			path, hdr, gotBody := cap.snapshot()
			if path != tc.wantPath {
				t.Fatalf("upstream path = %q, want %q", path, tc.wantPath)
			}
			if string(gotBody) != rawBody {
				t.Fatalf("%s passthrough body mutated:\ngot:  %s\nwant: %s", tc.table, gotBody, rawBody)
			}
			gotVals, has := hdr["Anthropic-Beta"]
			if has != tc.wantHas {
				t.Fatalf("Anthropic-Beta present=%v (%v), want %v", has, gotVals, tc.wantHas)
			}
			if tc.wantHas && hdr.Get("Anthropic-Beta") != tc.wantBeta {
				t.Fatalf("Anthropic-Beta = %q, want %q", hdr.Get("Anthropic-Beta"), tc.wantBeta)
			}
		})
	}
}
