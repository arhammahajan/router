package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/arhammahajan/router/internal/config"
)

type countTranslatedHarness struct {
	upstream *httptest.Server
	router   *httptest.Server
	mu       sync.Mutex
	handler  http.HandlerFunc
	calls    int
	lastPath string
	lastBody []byte
	lastHdr  http.Header
}

func newCountTranslatedHarness(t *testing.T, tomlTemplate string) *countTranslatedHarness {
	t.Helper()
	h := &countTranslatedHarness{}
	h.upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		h.mu.Lock()
		h.calls++
		h.lastPath = r.URL.Path
		h.lastBody = body
		h.lastHdr = r.Header.Clone()
		fn := h.handler
		h.mu.Unlock()
		if fn != nil {
			fn(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/responses/input_tokens"):
			_, _ = w.Write([]byte(`{"object":"response.input_tokens","input_tokens":42}`))
		case strings.HasSuffix(r.URL.Path, ":countTokens"):
			_, _ = w.Write([]byte(`{"totalTokens":88}`))
		case strings.HasSuffix(r.URL.Path, "/count_tokens"):
			_, _ = w.Write([]byte(`{"input_tokens":17}`))
		default:
			w.WriteHeader(404)
			_, _ = w.Write([]byte(`{"error":"unexpected path"}`))
		}
	}))
	t.Cleanup(h.upstream.Close)

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "router.toml")
	rendered := strings.ReplaceAll(tomlTemplate, "__UPSTREAM__", h.upstream.URL)
	if err := os.WriteFile(cfgPath, []byte(rendered), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	srv := New(cfg)
	h.router = httptest.NewServer(srv.Handler())
	t.Cleanup(h.router.Close)
	return h
}

func (h *countTranslatedHarness) reset() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = 0
	h.lastPath = ""
	h.lastBody = nil
	h.lastHdr = nil
	h.handler = nil
}

const translatedCountCfgTemplate = `
[server]
auth_mode = "none"
allow_dynamic_routes = false
max_generations = 1

[retry]
max_attempts = 1

[providers.resp_on]
dialect = "openai-responses"
base_url = "__UPSTREAM__/v1"
api_key = "resp-secret"
count_tokens = true
session_header = "x-upstream-session"

[providers.resp_lossy]
dialect = "openai-responses"
base_url = "__UPSTREAM__/v1"
api_key = "resp-lossy-secret"
compatibility = "lossy"
count_tokens = true

[providers.resp_unset]
dialect = "openai-responses"
base_url = "__UPSTREAM__/v1"
api_key = "resp-unset-secret"

[providers.resp_off]
dialect = "openai-responses"
base_url = "__UPSTREAM__/v1"
api_key = "resp-off-secret"
count_tokens = false

[providers.gem_on]
dialect = "gemini"
base_url = "__UPSTREAM__"
api_key = "gem-secret"
count_tokens = true

[providers.gem_lossy]
dialect = "gemini"
base_url = "__UPSTREAM__"
api_key = "gem-lossy-secret"
compatibility = "lossy"
count_tokens = true

[providers.gem_unset]
dialect = "gemini"
base_url = "__UPSTREAM__"
api_key = "gem-unset-secret"

[providers.gem_off]
dialect = "gemini"
base_url = "__UPSTREAM__"
api_key = "gem-off-secret"
count_tokens = false

[providers.anth_on]
dialect = "anthropic"
base_url = "__UPSTREAM__"
api_key = "anth-secret"
count_tokens = true

[providers.anth_fp]
dialect = "anthropic"
base_url = "https://api.anthropic.com"
api_key = "anth-fp-secret"

[providers.chat_only]
dialect = "openai-chat"
base_url = "__UPSTREAM__/v1"
api_key = "chat-secret"

[[models]]
name = "resp-model"
provider = "resp_on"
model = "gpt-5-up"

[[models]]
name = "resp-lossy-model"
provider = "resp_lossy"
model = "gpt-5-lossy"

[[models]]
name = "resp-unset-model"
provider = "resp_unset"
model = "gpt-5-up"

[[models]]
name = "resp-off-model"
provider = "resp_off"
model = "gpt-5-up"

[[models]]
name = "gem-model"
provider = "gem_on"
model = "gemini-2.5-flash"

[[models]]
name = "gem-lossy-model"
provider = "gem_lossy"
model = "gemini-2.5-flash"

[[models]]
name = "gem-unset-model"
provider = "gem_unset"
model = "gemini-2.5-flash"

[[models]]
name = "gem-off-model"
provider = "gem_off"
model = "gemini-2.5-flash"

[[models]]
name = "resp-override-gemini"
provider = "resp_on"
model = "gemini-via-resp"
dialect = "gemini"

[[models]]
name = "gem-override-responses"
provider = "gem_on"
model = "resp-via-gem"
dialect = "openai-responses"

[[models]]
name = "anth-override-responses"
provider = "anth_on"
model = "resp-via-anth"
dialect = "openai-responses"

[[models]]
name = "resp-override-chat"
provider = "resp_on"
model = "chat-via-resp"
dialect = "openai-chat"

[[models]]
name = "gem-override-chat"
provider = "gem_on"
model = "chat-via-gem"
dialect = "openai-chat"

[[models]]
name = "chat-override-responses"
provider = "chat_only"
model = "resp-via-chat"
dialect = "openai-responses"

[[models]]
name = "chat-override-gemini"
provider = "chat_only"
model = "gem-via-chat"
dialect = "gemini"

[[models]]
name = "fp-override-responses"
provider = "anth_fp"
model = "resp-via-fp"
dialect = "openai-responses"
`

func TestCountTokensTranslateToResponsesSuccessAndHeaders(t *testing.T) {
	h := newCountTranslatedHarness(t, translatedCountCfgTemplate)
	reqBody := `{
		"model":"resp-model",
		"system":"Be concise.",
		"messages":[{"role":"user","content":"Hello world"}],
		"tools":[{
			"name":"lookup",
			"description":"Lookup key",
			"input_schema":{"type":"object","properties":{"k":{"type":"string"}},"required":["k"]}
		}],
		"tool_choice":{"type":"auto"}
	}`
	hdrs := map[string]string{
		"X-Api-Key":                "client-secret-must-drop",
		"Anthropic-Version":        "2023-06-01",
		"Anthropic-Beta":           "prompt-caching-2024-07-31",
		"Openai-Beta":              "responses-v1",
		"X-Claude-Code-Session-Id": "session-must-not-forward",
		"X-Custom-Client":          "drop-me",
	}
	for _, path := range []string{"/v1/messages/count_tokens", "/messages/count_tokens"} {
		h.reset()
		status, respHdr, data := postNative(t, h.router.URL+path, reqBody, hdrs)
		if status != 200 {
			t.Fatalf("%s: status=%d body=%s", path, status, data)
		}
		if string(data) != `{"input_tokens":42}` {
			t.Fatalf("%s: body=%s, want {\"input_tokens\":42}", path, data)
		}
		if respHdr.Get("X-Model-Router-Loss") != "" {
			t.Fatalf("unexpected loss header: %q", respHdr.Get("X-Model-Router-Loss"))
		}

		h.mu.Lock()
		gotPath := h.lastPath
		gotBody := h.lastBody
		gotHdr := h.lastHdr
		calls := h.calls
		h.mu.Unlock()

		if calls != 1 || gotPath != "/v1/responses/input_tokens" {
			t.Fatalf("calls=%d path=%q", calls, gotPath)
		}
		if gotHdr.Get("Authorization") != "Bearer resp-secret" {
			t.Fatalf("Authorization=%q, want Bearer resp-secret", gotHdr.Get("Authorization"))
		}
		if gotHdr.Get("X-Api-Key") != "" {
			t.Fatalf("client X-Api-Key leaked: %q", gotHdr.Get("X-Api-Key"))
		}
		if gotHdr.Get("Anthropic-Version") != "" || gotHdr.Get("Anthropic-Beta") != "" {
			t.Fatalf("anthropic headers leaked to responses: %v", gotHdr)
		}
		if gotHdr.Get("Openai-Beta") != "responses-v1" {
			t.Fatalf("expected openai-beta opt-in forwarded, got %q", gotHdr.Get("Openai-Beta"))
		}
		if gotHdr.Get("X-Upstream-Session") != "" || gotHdr.Get("X-Claude-Code-Session-Id") != "" {
			t.Fatalf("session headers must not be forwarded on count_tokens: %v", gotHdr)
		}
		if gotHdr.Get("X-Custom-Client") != "" {
			t.Fatalf("unreviewed client header leaked: %q", gotHdr.Get("X-Custom-Client"))
		}
		var sent map[string]any
		if err := json.Unmarshal(gotBody, &sent); err != nil {
			t.Fatalf("upstream body not JSON: %v", err)
		}
		if sent["model"] != "gpt-5-up" {
			t.Fatalf("upstream model=%v, want gpt-5-up", sent["model"])
		}
		for _, forbidden := range []string{"store", "stream", "max_output_tokens", "temperature", "top_p"} {
			if _, ok := sent[forbidden]; ok {
				t.Fatalf("forbidden key %q sent to /responses/input_tokens: %s", forbidden, gotBody)
			}
		}
	}
}

func TestCountTokensTranslateToGeminiSuccessAndHeaders(t *testing.T) {
	h := newCountTranslatedHarness(t, translatedCountCfgTemplate)
	reqBody := `{
		"model":"gem-model",
		"system":"Be concise.",
		"messages":[{"role":"user","content":"Hello Gemini"}],
		"tools":[{
			"name":"lookup",
			"description":"Lookup key",
			"input_schema":{"type":"object","properties":{"k":{"type":"string"}},"required":["k"]}
		}]
	}`
	hdrs := map[string]string{
		"X-Api-Key":         "client-secret-must-drop",
		"Anthropic-Version": "2023-06-01",
		"Anthropic-Beta":    "prompt-caching-2024-07-31",
		"Openai-Beta":       "drop-on-gemini",
	}
	status, _, data := postNative(t, h.router.URL+"/v1/messages/count_tokens", reqBody, hdrs)
	if status != 200 {
		t.Fatalf("status=%d body=%s", status, data)
	}
	if string(data) != `{"input_tokens":88}` {
		t.Fatalf("body=%s, want {\"input_tokens\":88}", data)
	}

	h.mu.Lock()
	gotPath := h.lastPath
	gotBody := h.lastBody
	gotHdr := h.lastHdr
	calls := h.calls
	h.mu.Unlock()

	if calls != 1 || gotPath != "/v1beta/models/gemini-2.5-flash:countTokens" {
		t.Fatalf("calls=%d path=%q", calls, gotPath)
	}
	if gotHdr.Get("X-Goog-Api-Key") != "gem-secret" {
		t.Fatalf("X-Goog-Api-Key=%q, want gem-secret", gotHdr.Get("X-Goog-Api-Key"))
	}
	if gotHdr.Get("Authorization") != "" || gotHdr.Get("X-Api-Key") != "" {
		t.Fatalf("unexpected auth headers on gemini: %v", gotHdr)
	}
	if gotHdr.Get("Anthropic-Version") != "" || gotHdr.Get("Anthropic-Beta") != "" || gotHdr.Get("Openai-Beta") != "" {
		t.Fatalf("opt-in headers leaked to gemini: %v", gotHdr)
	}
	var sent map[string]any
	if err := json.Unmarshal(gotBody, &sent); err != nil {
		t.Fatalf("upstream body not JSON: %v", err)
	}
	gcr, ok := sent["generateContentRequest"].(map[string]any)
	if !ok {
		t.Fatalf("expected generateContentRequest wrapper, got %s", gotBody)
	}
	if gcr["model"] != "models/gemini-2.5-flash" {
		t.Fatalf("generateContentRequest.model=%v", gcr["model"])
	}
	if _, ok := gcr["contents"]; !ok {
		t.Fatalf("missing contents: %s", gotBody)
	}
	if _, ok := gcr["systemInstruction"]; !ok {
		t.Fatalf("missing systemInstruction: %s", gotBody)
	}
	if _, ok := gcr["tools"]; !ok {
		t.Fatalf("missing tools: %s", gotBody)
	}
}

func TestCountTokensDisabledRefusedWithoutUpstreamIO(t *testing.T) {
	h := newCountTranslatedHarness(t, translatedCountCfgTemplate)
	for _, model := range []string{"resp-unset-model", "resp-off-model", "gem-unset-model", "gem-off-model"} {
		t.Run(model, func(t *testing.T) {
			h.reset()
			status, _, data := postNative(t, h.router.URL+"/v1/messages/count_tokens",
				`{"model":"`+model+`","messages":[{"role":"user","content":"Hi"}]}`, nil)
			if status != 400 {
				t.Fatalf("model=%s: got status %d body %s, want 400", model, status, data)
			}
			var payload map[string]any
			if err := json.Unmarshal(data, &payload); err != nil || payload["type"] != "error" {
				t.Fatalf("expected anthropic error envelope, got %s", data)
			}
			h.mu.Lock()
			calls := h.calls
			h.mu.Unlock()
			if calls != 0 {
				t.Fatalf("disabled route must not dial upstream, got %d calls", calls)
			}
		})
	}
}

func TestCountTokensStrictVsLossyPolicy(t *testing.T) {
	h := newCountTranslatedHarness(t, translatedCountCfgTemplate)

	// Responses strict refuses stop_sequences (diagnosed loss) with 0 upstream I/O.
	h.reset()
	status, _, data := postNative(t, h.router.URL+"/v1/messages/count_tokens",
		`{"model":"resp-model","messages":[{"role":"user","content":"Hi"}],"stop_sequences":["END"]}`, nil)
	if status != 400 {
		t.Fatalf("responses strict stop_sequences: status=%d body=%s, want 400", status, data)
	}
	h.mu.Lock()
	if h.calls != 0 {
		h.mu.Unlock()
		t.Fatalf("strict refusal must not dial upstream, got %d calls", h.calls)
	}
	h.mu.Unlock()

	// Responses strict refuses enabled thinking (hard refusal, same as generation).
	h.reset()
	status, _, data = postNative(t, h.router.URL+"/v1/messages/count_tokens",
		`{"model":"resp-model","messages":[{"role":"user","content":"Hi"}],"thinking":{"type":"enabled","budget_tokens":1024}}`, nil)
	if status != 400 {
		t.Fatalf("responses enabled thinking: status=%d body=%s, want 400", status, data)
	}
	h.mu.Lock()
	if h.calls != 0 {
		h.mu.Unlock()
		t.Fatalf("thinking refusal must not dial upstream, got %d calls", h.calls)
	}
	h.mu.Unlock()

	// Responses lossy drops stop_sequences, calls upstream, and reports X-Model-Router-Loss.
	h.reset()
	status, hdr, data := postNative(t, h.router.URL+"/v1/messages/count_tokens",
		`{"model":"resp-lossy-model","messages":[{"role":"user","content":"Hi"}],"stop_sequences":["END"]}`, nil)
	if status != 200 || string(data) != `{"input_tokens":42}` {
		t.Fatalf("responses lossy: status=%d body=%s", status, data)
	}
	if !strings.Contains(hdr.Get("X-Model-Router-Loss"), "stop_sequences") {
		t.Fatalf("expected stop_sequences in X-Model-Router-Loss, got %q", hdr.Get("X-Model-Router-Loss"))
	}

	// Gemini strict refuses top_k (diagnosed loss) and tool.strict=true with 0 upstream I/O.
	for _, body := range []string{
		`{"model":"gem-model","messages":[{"role":"user","content":"Hi"}],"top_k":5}`,
		`{"model":"gem-model","messages":[{"role":"user","content":"Hi"}],"tools":[{"name":"fn","strict":true,"input_schema":{"type":"object"}}]}`,
	} {
		h.reset()
		status, _, data = postNative(t, h.router.URL+"/v1/messages/count_tokens", body, nil)
		if status != 400 {
			t.Fatalf("gemini strict %s: status=%d body=%s, want 400", body, status, data)
		}
		h.mu.Lock()
		calls := h.calls
		h.mu.Unlock()
		if calls != 0 {
			t.Fatalf("gemini strict refusal must not dial upstream, got %d calls", calls)
		}
	}

	// Gemini lossy drops top_k, calls upstream, and reports X-Model-Router-Loss.
	h.reset()
	status, hdr, data = postNative(t, h.router.URL+"/v1/messages/count_tokens",
		`{"model":"gem-lossy-model","messages":[{"role":"user","content":"Hi"}],"top_k":5}`, nil)
	if status != 200 || string(data) != `{"input_tokens":88}` {
		t.Fatalf("gemini lossy: status=%d body=%s", status, data)
	}
	if !strings.Contains(hdr.Get("X-Model-Router-Loss"), "top_k") {
		t.Fatalf("expected top_k in X-Model-Router-Loss, got %q", hdr.Get("X-Model-Router-Loss"))
	}
}

func TestCountTokensTranslatedUpstreamErrorSanitization(t *testing.T) {
	h := newCountTranslatedHarness(t, translatedCountCfgTemplate)
	for _, tc := range []struct {
		name       string
		model      string
		upStatus   int
		wantErrTyp string
	}{
		{"responses 429", "resp-model", 429, "rate_limit_error"},
		{"responses 400", "resp-model", 400, "invalid_request_error"},
		{"responses 500", "resp-model", 500, "api_error"},
		{"gemini 429", "gem-model", 429, "rate_limit_error"},
		{"gemini 400", "gem-model", 400, "invalid_request_error"},
		{"gemini 503", "gem-model", 503, "api_error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h.reset()
			h.mu.Lock()
			h.handler = func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Retry-After", "9")
				w.Header().Set("X-Ratelimit-Remaining-Requests", "0")
				w.Header().Set("X-Upstream-Private", "do-not-forward")
				w.WriteHeader(tc.upStatus)
				_, _ = w.Write([]byte(`{"error":{"message":"RAW_SECRET_LEAK_TOKEN_999"}}`))
			}
			h.mu.Unlock()

			status, hdr, data := postNative(t, h.router.URL+"/v1/messages/count_tokens",
				`{"model":"`+tc.model+`","messages":[{"role":"user","content":"Hi"}]}`, nil)
			if status != tc.upStatus {
				t.Fatalf("status=%d, want %d (body=%s)", status, tc.upStatus, data)
			}
			if strings.Contains(string(data), "RAW_SECRET_LEAK_TOKEN_999") {
				t.Fatalf("raw upstream error leaked into translated error: %s", data)
			}
			if hdr.Get("Retry-After") != "9" {
				t.Fatalf("Retry-After=%q, want 9", hdr.Get("Retry-After"))
			}
			if hdr.Get("X-Ratelimit-Remaining-Requests") != "0" {
				t.Fatalf("X-Ratelimit-Remaining-Requests=%q, want 0", hdr.Get("X-Ratelimit-Remaining-Requests"))
			}
			if hdr.Get("X-Upstream-Private") != "" {
				t.Fatalf("non-retry upstream header leaked: %q", hdr.Get("X-Upstream-Private"))
			}
			var payload struct {
				Type  string `json:"type"`
				Error struct {
					Type    string `json:"type"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if err := json.Unmarshal(data, &payload); err != nil {
				t.Fatalf("invalid error JSON: %s", data)
			}
			if payload.Type != "error" || payload.Error.Type != tc.wantErrTyp {
				t.Fatalf("unexpected error envelope: %+v", payload)
			}
		})
	}
}

func TestCountTokensTranslatedBadUpstreamPayloadReturns502(t *testing.T) {
	h := newCountTranslatedHarness(t, translatedCountCfgTemplate)
	for _, tc := range []struct {
		name, model, upBody string
	}{
		{"responses wrong object", "resp-model", `{"object":"wrong","input_tokens":5}`},
		{"responses negative", "resp-model", `{"object":"response.input_tokens","input_tokens":-1}`},
		{"responses float", "resp-model", `{"object":"response.input_tokens","input_tokens":1.5}`},
		{"responses oversize", "resp-model", `{"object":"response.input_tokens","input_tokens":1,"pad":"` + strings.Repeat("a", 64*1024) + `"}`},
		{"gemini missing field", "gem-model", `{"input_tokens":5}`},
		{"gemini negative", "gem-model", `{"totalTokens":-2}`},
		{"gemini not json", "gem-model", `oops`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h.reset()
			body := tc.upBody
			h.mu.Lock()
			h.handler = func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(body))
			}
			h.mu.Unlock()
			status, _, data := postNative(t, h.router.URL+"/v1/messages/count_tokens",
				`{"model":"`+tc.model+`","messages":[{"role":"user","content":"Hi"}]}`, nil)
			if status != 502 {
				t.Fatalf("%s: got %d body %s, want 502", tc.name, status, data)
			}
		})
	}
}

func TestCountTokensRouteDialectOverrides(t *testing.T) {
	h := newCountTranslatedHarness(t, translatedCountCfgTemplate)

	// 1. Responses provider (count_tokens=true) overriding to Gemini -> translates to Gemini :countTokens.
	// Single-dialect generic provider auth follows provider default dialect (Bearer).
	h.reset()
	status, _, data := postNative(t, h.router.URL+"/v1/messages/count_tokens",
		`{"model":"resp-override-gemini","messages":[{"role":"user","content":"Hi"}]}`, nil)
	if status != 200 || string(data) != `{"input_tokens":88}` {
		t.Fatalf("resp->gemini override: status=%d body=%s", status, data)
	}
	h.mu.Lock()
	if h.lastPath != "/v1/models/gemini-via-resp:countTokens" {
		t.Fatalf("resp->gemini path=%q", h.lastPath)
	}
	if h.lastHdr.Get("Authorization") != "Bearer resp-secret" {
		t.Fatalf("resp->gemini auth=%q", h.lastHdr.Get("Authorization"))
	}
	h.mu.Unlock()

	// 2. Gemini provider (count_tokens=true) overriding to Responses -> translates to /responses/input_tokens.
	h.reset()
	status, _, data = postNative(t, h.router.URL+"/v1/messages/count_tokens",
		`{"model":"gem-override-responses","messages":[{"role":"user","content":"Hi"}]}`, nil)
	if status != 200 || string(data) != `{"input_tokens":42}` {
		t.Fatalf("gem->responses override: status=%d body=%s", status, data)
	}
	h.mu.Lock()
	if h.lastPath != "/responses/input_tokens" {
		t.Fatalf("gem->responses path=%q", h.lastPath)
	}
	if h.lastHdr.Get("X-Goog-Api-Key") != "gem-secret" {
		t.Fatalf("gem->responses auth=%q", h.lastHdr.Get("X-Goog-Api-Key"))
	}
	h.mu.Unlock()

	// 3. Anthropic provider (count_tokens=true) overriding to Responses -> translates to /responses/input_tokens.
	h.reset()
	status, _, data = postNative(t, h.router.URL+"/v1/messages/count_tokens",
		`{"model":"anth-override-responses","messages":[{"role":"user","content":"Hi"}]}`, nil)
	if status != 200 || string(data) != `{"input_tokens":42}` {
		t.Fatalf("anth->responses override: status=%d body=%s", status, data)
	}
	h.mu.Lock()
	if h.lastPath != "/responses/input_tokens" {
		t.Fatalf("anth->responses path=%q", h.lastPath)
	}
	if h.lastHdr.Get("X-Api-Key") != "anth-secret" {
		t.Fatalf("anth->responses auth=%q", h.lastHdr.Get("X-Api-Key"))
	}
	h.mu.Unlock()

	// 4. Overrides that must be refused with 0 upstream I/O:
	//    - count-enabled responses/gemini overriding to openai-chat
	//    - openai-chat provider overriding to responses/gemini
	//    - first-party anthropic (count_tokens omitted) overriding to responses
	for _, model := range []string{
		"resp-override-chat",
		"gem-override-chat",
		"chat-override-responses",
		"chat-override-gemini",
		"fp-override-responses",
	} {
		t.Run("refused/"+model, func(t *testing.T) {
			h.reset()
			status, _, data := postNative(t, h.router.URL+"/v1/messages/count_tokens",
				`{"model":"`+model+`","messages":[{"role":"user","content":"Hi"}]}`, nil)
			if status != 400 {
				t.Fatalf("%s: status=%d body=%s, want 400", model, status, data)
			}
			h.mu.Lock()
			calls := h.calls
			h.mu.Unlock()
			if calls != 0 {
				t.Fatalf("%s: refused override must have 0 upstream calls, got %d", model, calls)
			}
		})
	}
}
