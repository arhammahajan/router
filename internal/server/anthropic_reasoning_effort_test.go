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

func anthReasoningCfg(t *testing.T) *config.Config {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "router.toml")
	body := `
[server]
auth_mode = "none"
allow_dynamic_routes = false
max_generations = 8

[retry]
max_attempts = 1

[providers.anthstrict]
dialect = "anthropic"
base_url = "http://127.0.0.1:9"
api_key = "anth-secret"

[providers.anthlossy]
dialect = "anthropic"
base_url = "http://127.0.0.1:9"
api_key = "anth-secret"
compatibility = "lossy"

[[models]]
name = "anth-unknown"
provider = "anthstrict"
model = "claude-sonnet-4-5"

[[models]]
name = "anth-unknown-lossy"
provider = "anthlossy"
model = "claude-sonnet-4-5"

[[models]]
name = "anth-adaptive"
provider = "anthstrict"
model = "claude-opus-4-6"

[[models]]
name = "anth-adaptive-lossy"
provider = "anthlossy"
model = "claude-opus-4-6"

[[models]]
name = "anth-alwayson"
provider = "anthstrict"
model = "claude-thinking-always"

[[models]]
name = "anth-alwayson-lossy"
provider = "anthlossy"
model = "claude-thinking-always"

[[models]]
name = "anth-noreason"
provider = "anthstrict"
model = "claude-haiku-3"

[[models]]
name = "claude-native-exact"
provider = "anthstrict"
model = "claude-native-exact"

[capabilities.overrides.anth-adaptive.reasoning]
supported = true
[capabilities.overrides.anth-adaptive.reasoning.toggle]
supported = true
[capabilities.overrides.anth-adaptive.reasoning.effort]
supported = true
values = ["low", "medium", "high", "max"]
[capabilities.overrides.anth-adaptive.reasoning.effort.native_parameter]
protocol = "anthropic"
path = "output_config.effort"

[capabilities.overrides.anth-adaptive-lossy.reasoning]
supported = true
[capabilities.overrides.anth-adaptive-lossy.reasoning.toggle]
supported = true
[capabilities.overrides.anth-adaptive-lossy.reasoning.effort]
supported = true
values = ["low", "medium", "high", "max"]
[capabilities.overrides.anth-adaptive-lossy.reasoning.effort.native_parameter]
protocol = "anthropic"
path = "output_config.effort"

[capabilities.overrides.anth-alwayson.reasoning]
supported = true
[capabilities.overrides.anth-alwayson.reasoning.toggle]
supported = false

[capabilities.overrides.anth-alwayson-lossy.reasoning]
supported = true
[capabilities.overrides.anth-alwayson-lossy.reasoning.toggle]
supported = false

[capabilities.overrides.anth-noreason.reasoning]
supported = false
`
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(p)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

type anthReasoningHarness struct {
	upstream *httptest.Server
	router   *httptest.Server
	mu       sync.Mutex
	lastBody []byte
	calls    int
	// respond, when non-nil, overrides the default Anthropic response.
	respond func(w http.ResponseWriter, reqBody []byte)
}

func newAnthReasoningHarness(t *testing.T, cfg *config.Config) *anthReasoningHarness {
	t.Helper()
	h := &anthReasoningHarness{}
	h.upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		h.mu.Lock()
		h.lastBody = body
		h.calls++
		fn := h.respond
		h.mu.Unlock()
		if fn != nil {
			fn(w, body)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-4-5","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":5,"output_tokens":2}}`))
	}))
	t.Cleanup(h.upstream.Close)
	for _, prov := range cfg.Providers {
		prov.BaseURL = h.upstream.URL
	}
	srv := New(cfg)
	h.router = httptest.NewServer(srv.Handler())
	t.Cleanup(h.router.Close)
	return h
}

func (h *anthReasoningHarness) post(t *testing.T, path, body string) (int, http.Header, []byte) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, h.router.URL+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, data
}

func (h *anthReasoningHarness) wire(t *testing.T) map[string]any {
	t.Helper()
	h.mu.Lock()
	raw := append([]byte(nil), h.lastBody...)
	h.mu.Unlock()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal upstream body: %v (%s)", err, raw)
	}
	return m
}

func (h *anthReasoningHarness) callCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.calls
}

// Regression test for KB-3: POST /v1/responses with reasoning: {effort: "none"}
// to an Anthropic-dialect route must succeed in both strict and lossy modes and
// emit thinking: {type: "disabled"} with no loss header.
func TestKB3ResponsesNoneToAnthropic(t *testing.T) {
	h := newAnthReasoningHarness(t, anthReasoningCfg(t))
	for _, model := range []string{"anth-unknown", "anth-unknown-lossy", "anth-adaptive"} {
		status, hdr, data := h.post(t, "/v1/responses",
			`{"model":"`+model+`","input":"Say hi","max_output_tokens":32,"reasoning":{"effort":"none"}}`)
		if status != 200 {
			t.Fatalf("KB-3 %s: status=%d body=%s", model, status, data)
		}
		if loss := hdr.Get("X-Model-Router-Loss"); loss != "" {
			t.Fatalf("KB-3 %s must emit no loss header, got %q", model, loss)
		}
		wire := h.wire(t)
		thinking, ok := wire["thinking"].(map[string]any)
		if !ok || thinking["type"] != "disabled" {
			t.Fatalf("KB-3 %s expected thinking.type=disabled, got %v", model, wire)
		}
		if int(wire["max_tokens"].(float64)) != 32 {
			t.Fatalf("KB-3 %s max_tokens=%v want 32", model, wire["max_tokens"])
		}
	}
}

// Regression test for KB-4 and KB-14: Chat reasoning_effort and Gemini
// thinkingConfig toward an Anthropic upstream translate cleanly with no loss
// header for reviewed mappings in both strict and lossy modes.
func TestKB4ChatAndGeminiToAnthropic(t *testing.T) {
	h := newAnthReasoningHarness(t, anthReasoningCfg(t))

	// Chat disable with short max_tokens (strict mode).
	status, hdr, data := h.post(t, "/v1/chat/completions",
		`{"model":"anth-unknown","messages":[{"role":"user","content":"Hi"}],"max_tokens":16,"reasoning_effort":"none"}`)
	if status != 200 || hdr.Get("X-Model-Router-Loss") != "" {
		t.Fatalf("KB-4 chat none: status=%d loss=%q body=%s", status, hdr.Get("X-Model-Router-Loss"), data)
	}
	if wire := h.wire(t); wire["thinking"].(map[string]any)["type"] != "disabled" || int(wire["max_tokens"].(float64)) != 16 {
		t.Fatalf("KB-4 chat none wire=%v", wire)
	}

	// Strict route allows exact enabled thinking mappings with no loss header (KB-14).
	for _, tc := range []struct {
		name       string
		path       string
		body       string
		wantType   string
		wantBudget int64
		wantEffort string
	}{
		{"chat-low", "/v1/chat/completions", `{"model":"anth-unknown","messages":[{"role":"user","content":"Hi"}],"reasoning_effort":"low"}`, "enabled", 1024, ""},
		{"responses-medium", "/v1/responses", `{"model":"anth-adaptive","input":"Hi","reasoning":{"effort":"medium"}}`, "adaptive", 0, "medium"},
		{"gemini-budget", "/v1beta/models/anth-unknown:generateContent", `{"contents":[{"role":"user","parts":[{"text":"Hi"}]}],"generationConfig":{"thinkingConfig":{"thinkingBudget":2048}}}`, "enabled", 2048, ""},
		{"gemini-level", "/v1beta/models/anth-unknown:generateContent", `{"contents":[{"role":"user","parts":[{"text":"Hi"}]}],"generationConfig":{"thinkingConfig":{"thinkingLevel":"LOW"}}}`, "enabled", 1024, ""},
	} {
		status, hdr, data = h.post(t, tc.path, tc.body)
		if status != 200 || hdr.Get("X-Model-Router-Loss") != "" {
			t.Fatalf("strict %s must succeed with no loss header: status=%d loss=%q body=%s", tc.name, status, hdr.Get("X-Model-Router-Loss"), data)
		}
		wire := h.wire(t)
		th := wire["thinking"].(map[string]any)
		if th["type"] != tc.wantType {
			t.Fatalf("strict %s thinking.type=%v want %q", tc.name, th["type"], tc.wantType)
		}
		if tc.wantBudget > 0 && int64(th["budget_tokens"].(float64)) != tc.wantBudget {
			t.Fatalf("strict %s budget_tokens=%v want %d", tc.name, th["budget_tokens"], tc.wantBudget)
		}
		if tc.wantEffort != "" {
			if oc, ok := wire["output_config"].(map[string]any); !ok || oc["effort"] != tc.wantEffort {
				t.Fatalf("strict %s output_config=%v want effort=%q", tc.name, wire["output_config"], tc.wantEffort)
			}
		}
	}

	// Chat named efforts across all 6 levels on lossy budget route (no loss header).
	for _, tc := range []struct {
		level      string
		budget     int64
		wantMaxTok int
	}{
		{"minimal", 1024, 4096},
		{"low", 1024, 4096},
		{"medium", 2048, 4096},
		{"high", 4096, 8192},
		{"xhigh", 8192, 12288},
		{"max", 16384, 20480},
	} {
		status, hdr, data = h.post(t, "/v1/chat/completions",
			`{"model":"anth-unknown-lossy","messages":[{"role":"user","content":"Hi"}],"reasoning_effort":"`+tc.level+`"}`)
		if status != 200 || hdr.Get("X-Model-Router-Loss") != "" {
			t.Fatalf("chat %s: status=%d loss=%q body=%s", tc.level, status, hdr.Get("X-Model-Router-Loss"), data)
		}
		wire := h.wire(t)
		th := wire["thinking"].(map[string]any)
		if th["type"] != "enabled" || int64(th["budget_tokens"].(float64)) != tc.budget || int(wire["max_tokens"].(float64)) != tc.wantMaxTok {
			t.Fatalf("chat %s wire=%v", tc.level, wire)
		}
	}

	// Gemini thinkingBudget: 0 (disable) with short maxOutputTokens (strict mode).
	status, hdr, data = h.post(t, "/v1beta/models/anth-unknown:generateContent",
		`{"contents":[{"role":"user","parts":[{"text":"Hi"}]}],"generationConfig":{"maxOutputTokens":16,"thinkingConfig":{"thinkingBudget":0}}}`)
	if status != 200 || hdr.Get("X-Model-Router-Loss") != "" {
		t.Fatalf("KB-4 gemini budget=0: status=%d loss=%q body=%s", status, hdr.Get("X-Model-Router-Loss"), data)
	}
	if wire := h.wire(t); wire["thinking"].(map[string]any)["type"] != "disabled" {
		t.Fatalf("KB-4 gemini budget=0 wire=%v", wire)
	}

	// Gemini explicit positive thinkingBudget -> budget_tokens directly (lossy mode, no loss header).
	status, hdr, data = h.post(t, "/v1beta/models/anth-unknown-lossy:generateContent",
		`{"contents":[{"role":"user","parts":[{"text":"Hi"}]}],"generationConfig":{"thinkingConfig":{"thinkingBudget":3000}}}`)
	if status != 200 || hdr.Get("X-Model-Router-Loss") != "" {
		t.Fatalf("KB-4 gemini budget=3000: status=%d loss=%q body=%s", status, hdr.Get("X-Model-Router-Loss"), data)
	}
	if wire := h.wire(t); int64(wire["thinking"].(map[string]any)["budget_tokens"].(float64)) != 3000 {
		t.Fatalf("KB-4 gemini budget=3000 wire=%v", wire)
	}

	// Gemini thinkingLevel -> budget table on lossy unknown route (no loss header).
	for _, tc := range []struct {
		level  string
		budget int64
	}{
		{"MINIMAL", 1024},
		{"LOW", 1024},
		{"MEDIUM", 2048},
		{"HIGH", 4096},
	} {
		status, hdr, data = h.post(t, "/v1beta/models/anth-unknown-lossy:generateContent",
			`{"contents":[{"role":"user","parts":[{"text":"Hi"}]}],"generationConfig":{"thinkingConfig":{"thinkingLevel":"`+tc.level+`"}}}`)
		if status != 200 || hdr.Get("X-Model-Router-Loss") != "" {
			t.Fatalf("gemini level %s: status=%d loss=%q body=%s", tc.level, status, hdr.Get("X-Model-Router-Loss"), data)
		}
		wire := h.wire(t)
		th := wire["thinking"].(map[string]any)
		if th["type"] != "enabled" || int64(th["budget_tokens"].(float64)) != tc.budget {
			t.Fatalf("gemini level %s wire=%v", tc.level, wire)
		}
	}
}

func TestAnthropicReasoningAdaptiveAllIngresses(t *testing.T) {
	h := newAnthReasoningHarness(t, anthReasoningCfg(t))

	// Exact listed level across all 3 ingresses on lossy adaptive route ->
	// thinking: adaptive + output_config.effort, no loss header.
	exactCases := []struct {
		name string
		path string
		body string
		want string
	}{
		{"chat-high", "/v1/chat/completions", `{"model":"anth-adaptive-lossy","messages":[{"role":"user","content":"Hi"}],"reasoning_effort":"high"}`, "high"},
		{"responses-max", "/v1/responses", `{"model":"anth-adaptive-lossy","input":"Hi","reasoning":{"effort":"max"}}`, "max"},
		{"gemini-medium", "/v1beta/models/anth-adaptive-lossy:generateContent", `{"contents":[{"role":"user","parts":[{"text":"Hi"}]}],"generationConfig":{"thinkingConfig":{"thinkingLevel":"MEDIUM"}}}`, "medium"},
	}
	for _, tc := range exactCases {
		status, hdr, data := h.post(t, tc.path, tc.body)
		if status != 200 || hdr.Get("X-Model-Router-Loss") != "" {
			t.Fatalf("%s: status=%d loss=%q body=%s", tc.name, status, hdr.Get("X-Model-Router-Loss"), data)
		}
		wire := h.wire(t)
		th := wire["thinking"].(map[string]any)
		oc := wire["output_config"].(map[string]any)
		if th["type"] != "adaptive" || oc["effort"] != tc.want {
			t.Fatalf("%s wire=%v", tc.name, wire)
		}
	}

	// Unlisted level (xhigh): strict refuses pre-I/O; lossy approximates with loss header.
	callsBefore := h.callCount()
	status, _, data := h.post(t, "/v1/responses", `{"model":"anth-adaptive","input":"Hi","reasoning":{"effort":"xhigh"}}`)
	if status != 400 || !strings.Contains(string(data), "translation_loss") {
		t.Fatalf("strict unlisted adaptive must 400 translation_loss: %d %s", status, data)
	}
	if h.callCount() != callsBefore {
		t.Fatalf("strict refusal must happen before upstream I/O")
	}

	status, hdr, data := h.post(t, "/v1/responses", `{"model":"anth-adaptive-lossy","input":"Hi","reasoning":{"effort":"xhigh"}}`)
	if status != 200 {
		t.Fatalf("lossy unlisted adaptive: %d %s", status, data)
	}
	var losses []map[string]any
	if err := json.Unmarshal([]byte(hdr.Get("X-Model-Router-Loss")), &losses); err != nil || len(losses) != 1 || losses[0]["action"] != "approximated" || losses[0]["field"] != "reasoning.effort" {
		t.Fatalf("lossy adaptive loss header=%q", hdr.Get("X-Model-Router-Loss"))
	}
	wire := h.wire(t)
	if wire["thinking"].(map[string]any)["type"] != "adaptive" || wire["output_config"].(map[string]any)["effort"] != "high" {
		t.Fatalf("lossy adaptive wire=%v", wire)
	}
}

// End-to-end HTTP test verifying that when an Anthropic upstream returns
// thinking + redacted_thinking blocks (JSON and SSE), Chat, Responses, and
// Gemini ingresses validate & drop private reasoning cleanly in both strict
// and lossy modes (KB-14) while preserving text, tool_use, indices, and usage
// (including thinking_tokens). Malformed private reasoning blocks still fail
// closed with HTTP 502.
func TestAnthropicThinkingResponseDropEndToEndHTTP(t *testing.T) {
	h := newAnthReasoningHarness(t, anthReasoningCfg(t))
	h.respond = func(w http.ResponseWriter, reqBody []byte) {
		var req map[string]any
		_ = json.Unmarshal(reqBody, &req)
		if stream, _ := req["stream"].(bool); stream {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(strings.Join([]string{
				`event: message_start`,
				`data: {"type":"message_start","message":{"id":"msg_e2e_s","type":"message","role":"assistant","model":"claude-sonnet-4-5","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":12,"output_tokens":1}}}`,
				``,
				`event: content_block_start`,
				`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
				``,
				`event: content_block_delta`,
				`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"hidden thoughts"}}`,
				``,
				`event: content_block_delta`,
				`data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig_xyz"}}`,
				``,
				`event: content_block_stop`,
				`data: {"type":"content_block_stop","index":0}`,
				``,
				`event: content_block_start`,
				`data: {"type":"content_block_start","index":1,"content_block":{"type":"redacted_thinking","data":"redacted_xyz"}}`,
				``,
				`event: content_block_stop`,
				`data: {"type":"content_block_stop","index":1}`,
				``,
				`event: content_block_start`,
				`data: {"type":"content_block_start","index":2,"content_block":{"type":"text","text":""}}`,
				``,
				`event: content_block_delta`,
				`data: {"type":"content_block_delta","index":2,"delta":{"type":"text_delta","text":"visible reply"}}`,
				``,
				`event: content_block_stop`,
				`data: {"type":"content_block_stop","index":2}`,
				``,
				`event: message_delta`,
				`data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":30,"output_tokens_details":{"thinking_tokens":20}}}`,
				``,
				`event: message_stop`,
				`data: {"type":"message_stop"}`,
				``,
				``,
			}, "\n")))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"msg_e2e_1","type":"message","role":"assistant","model":"claude-sonnet-4-5",
			"content":[
				{"type":"thinking","thinking":"hidden thoughts","signature":"sig_xyz"},
				{"type":"redacted_thinking","data":"redacted_xyz"},
				{"type":"text","text":"visible reply"}
			],
			"stop_reason":"end_turn","stop_sequence":null,
			"usage":{"input_tokens":12,"output_tokens":30,"output_tokens_details":{"thinking_tokens":20}}
		}`))
	}

	// Both strict and lossy JSON + SSE + JSON-array succeed across all 3
	// ingresses with no loss header and no leaked thoughts (KB-14).
	cases := []struct {
		name string
		path string
		body string
		want string
	}{
		{"lossy-chat-json", "/v1/chat/completions", `{"model":"anth-unknown-lossy","messages":[{"role":"user","content":"Hi"}],"reasoning_effort":"low"}`, `"reasoning_tokens":20`},
		{"lossy-chat-sse", "/v1/chat/completions", `{"model":"anth-unknown-lossy","messages":[{"role":"user","content":"Hi"}],"reasoning_effort":"low","stream":true,"stream_options":{"include_usage":true}}`, `"reasoning_tokens":20`},
		{"lossy-resp-json", "/v1/responses", `{"model":"anth-adaptive-lossy","input":"Hi","reasoning":{"effort":"low"}}`, `"reasoning_tokens":20`},
		{"lossy-resp-sse", "/v1/responses", `{"model":"anth-adaptive-lossy","input":"Hi","reasoning":{"effort":"low"},"stream":true}`, `"reasoning_tokens":20`},
		{"lossy-gem-json", "/v1beta/models/anth-unknown-lossy:generateContent", `{"contents":[{"role":"user","parts":[{"text":"Hi"}]}],"generationConfig":{"thinkingConfig":{"thinkingLevel":"LOW"}}}`, `"thoughtsTokenCount":20`},
		{"lossy-gem-sse", "/v1beta/models/anth-unknown-lossy:streamGenerateContent?alt=sse", `{"contents":[{"role":"user","parts":[{"text":"Hi"}]}],"generationConfig":{"thinkingConfig":{"thinkingLevel":"LOW"}}}`, `"thoughtsTokenCount":20`},
		{"lossy-gem-arr", "/v1beta/models/anth-unknown-lossy:streamGenerateContent", `{"contents":[{"role":"user","parts":[{"text":"Hi"}]}],"generationConfig":{"thinkingConfig":{"thinkingLevel":"LOW"}}}`, `"thoughtsTokenCount":20`},
		{"strict-chat-json", "/v1/chat/completions", `{"model":"anth-unknown","messages":[{"role":"user","content":"Hi"}],"reasoning_effort":"low"}`, `"reasoning_tokens":20`},
		{"strict-chat-sse", "/v1/chat/completions", `{"model":"anth-unknown","messages":[{"role":"user","content":"Hi"}],"reasoning_effort":"low","stream":true,"stream_options":{"include_usage":true}}`, `"reasoning_tokens":20`},
		{"strict-resp-json", "/v1/responses", `{"model":"anth-adaptive","input":"Hi","reasoning":{"effort":"low"}}`, `"reasoning_tokens":20`},
		{"strict-resp-sse", "/v1/responses", `{"model":"anth-adaptive","input":"Hi","reasoning":{"effort":"low"},"stream":true}`, `"reasoning_tokens":20`},
		{"strict-gem-json", "/v1beta/models/anth-unknown:generateContent", `{"contents":[{"role":"user","parts":[{"text":"Hi"}]}],"generationConfig":{"thinkingConfig":{"thinkingLevel":"LOW"}}}`, `"thoughtsTokenCount":20`},
		{"strict-gem-sse", "/v1beta/models/anth-unknown:streamGenerateContent?alt=sse", `{"contents":[{"role":"user","parts":[{"text":"Hi"}]}],"generationConfig":{"thinkingConfig":{"thinkingLevel":"LOW"}}}`, `"thoughtsTokenCount":20`},
		{"strict-gem-arr", "/v1beta/models/anth-unknown:streamGenerateContent", `{"contents":[{"role":"user","parts":[{"text":"Hi"}]}],"generationConfig":{"thinkingConfig":{"thinkingLevel":"LOW"}}}`, `"thoughtsTokenCount":20`},
	}
	for _, tc := range cases {
		status, hdr, data := h.post(t, tc.path, tc.body)
		if status != 200 {
			t.Fatalf("%s: status=%d body=%s", tc.name, status, data)
		}
		if loss := hdr.Get("X-Model-Router-Loss"); loss != "" {
			t.Fatalf("%s must have empty loss header, got %q", tc.name, loss)
		}
		s := string(data)
		if !strings.Contains(s, "visible reply") || !strings.Contains(s, tc.want) {
			t.Fatalf("%s missing visible text or usage %s: %s", tc.name, tc.want, s)
		}
		if strings.Contains(s, "hidden thoughts") || strings.Contains(s, "sig_xyz") || strings.Contains(s, "redacted_xyz") {
			t.Fatalf("%s leaked private reasoning: %s", tc.name, s)
		}
	}

	// Malformed private reasoning blocks still fail closed 502 even with drop enabled.
	h.respond = func(w http.ResponseWriter, reqBody []byte) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"msg_bad_think","type":"message","role":"assistant","model":"claude-sonnet-4-5",
			"content":[{"type":"redacted_thinking","data":""},{"type":"text","text":"visible reply"}],
			"stop_reason":"end_turn","stop_sequence":null,
			"usage":{"input_tokens":12,"output_tokens":30}
		}`))
	}
	for _, tc := range []struct {
		name string
		path string
		body string
	}{
		{"strict-bad-chat-json", "/v1/chat/completions", `{"model":"anth-unknown","messages":[{"role":"user","content":"Hi"}]}`},
		{"strict-bad-resp-json", "/v1/responses", `{"model":"anth-unknown","input":"Hi"}`},
		{"strict-bad-gem-json", "/v1beta/models/anth-unknown:generateContent", `{"contents":[{"role":"user","parts":[{"text":"Hi"}]}]}`},
	} {
		status, _, data := h.post(t, tc.path, tc.body)
		if status != 502 {
			t.Fatalf("%s must fail closed 502 on malformed redacted_thinking, got %d %s", tc.name, status, data)
		}
	}
}

func TestAnthropicReasoningMaxTokensAndAlwaysOnHTTP(t *testing.T) {
	h := newAnthReasoningHarness(t, anthReasoningCfg(t))

	// Explicit max_tokens too small for derived budget: strict 400, lossy clamps.
	callsBefore := h.callCount()
	status, _, data := h.post(t, "/v1/chat/completions",
		`{"model":"anth-unknown","messages":[{"role":"user","content":"Hi"}],"max_tokens":2000,"reasoning_effort":"high"}`)
	if status != 400 || !strings.Contains(string(data), "translation_loss") || h.callCount() != callsBefore {
		t.Fatalf("strict clamp must 400 pre-I/O: %d %s", status, data)
	}
	status, hdr, data := h.post(t, "/v1/chat/completions",
		`{"model":"anth-unknown-lossy","messages":[{"role":"user","content":"Hi"}],"max_tokens":2000,"reasoning_effort":"high"}`)
	if status != 200 {
		t.Fatalf("lossy clamp: %d %s", status, data)
	}
	if !strings.Contains(hdr.Get("X-Model-Router-Loss"), `"action":"approximated"`) {
		t.Fatalf("lossy clamp header=%q", hdr.Get("X-Model-Router-Loss"))
	}
	wire := h.wire(t)
	if int(wire["max_tokens"].(float64)) != 2000 || int64(wire["thinking"].(map[string]any)["budget_tokens"].(float64)) != 1999 {
		t.Fatalf("lossy clamp wire=%v", wire)
	}

	// Explicit max_tokens <= 1024: strict 400, lossy drops thinking.
	callsBefore = h.callCount()
	status, _, data = h.post(t, "/v1beta/models/anth-unknown:generateContent",
		`{"contents":[{"role":"user","parts":[{"text":"Hi"}]}],"generationConfig":{"maxOutputTokens":512,"thinkingConfig":{"thinkingBudget":2048}}}`)
	if status != 400 || h.callCount() != callsBefore {
		t.Fatalf("strict too-small max_tokens must 400 pre-I/O: %d %s", status, data)
	}
	status, hdr, data = h.post(t, "/v1beta/models/anth-unknown-lossy:generateContent",
		`{"contents":[{"role":"user","parts":[{"text":"Hi"}]}],"generationConfig":{"maxOutputTokens":512,"thinkingConfig":{"thinkingBudget":2048}}}`)
	if status != 200 || !strings.Contains(hdr.Get("X-Model-Router-Loss"), `"action":"dropped"`) {
		t.Fatalf("lossy too-small max_tokens: %d loss=%q %s", status, hdr.Get("X-Model-Router-Loss"), data)
	}
	if wire := h.wire(t); wire["thinking"] != nil {
		t.Fatalf("lossy dropped thinking must omit thinking: %v", wire)
	}

	// Chat temperature > 1 toward Anthropic: strict 400 pre-I/O, lossy drops temperature + reports header.
	callsBefore = h.callCount()
	status, _, data = h.post(t, "/v1/chat/completions",
		`{"model":"anth-unknown","messages":[{"role":"user","content":"Hi"}],"temperature":1.5}`)
	if status != 400 || !strings.Contains(string(data), "translation_loss") || h.callCount() != callsBefore {
		t.Fatalf("strict chat temp>1 must 400 pre-I/O: %d %s", status, data)
	}
	status, hdr, data = h.post(t, "/v1/chat/completions",
		`{"model":"anth-unknown-lossy","messages":[{"role":"user","content":"Hi"}],"temperature":1.5}`)
	if status != 200 || !strings.Contains(hdr.Get("X-Model-Router-Loss"), `"field":"temperature"`) {
		t.Fatalf("lossy chat temp>1: %d loss=%q %s", status, hdr.Get("X-Model-Router-Loss"), data)
	}
	if wire := h.wire(t); wire["temperature"] != nil {
		t.Fatalf("lossy chat temp>1 must omit temperature: %v", wire)
	}

	// Always-on thinking refusal across all 3 ingresses: strict 400 pre-I/O, lossy drops.
	alwaysOnCases := []struct {
		name      string
		strictURL string
		lossyURL  string
		strictReq string
		lossyReq  string
	}{
		{
			"chat", "/v1/chat/completions", "/v1/chat/completions",
			`{"model":"anth-alwayson","messages":[{"role":"user","content":"Hi"}],"reasoning_effort":"none"}`,
			`{"model":"anth-alwayson-lossy","messages":[{"role":"user","content":"Hi"}],"reasoning_effort":"none"}`,
		},
		{
			"responses", "/v1/responses", "/v1/responses",
			`{"model":"anth-alwayson","input":"Hi","reasoning":{"effort":"none"}}`,
			`{"model":"anth-alwayson-lossy","input":"Hi","reasoning":{"effort":"none"}}`,
		},
		{
			"gemini", "/v1beta/models/anth-alwayson:generateContent", "/v1beta/models/anth-alwayson-lossy:generateContent",
			`{"contents":[{"role":"user","parts":[{"text":"Hi"}]}],"generationConfig":{"thinkingConfig":{"thinkingBudget":0}}}`,
			`{"contents":[{"role":"user","parts":[{"text":"Hi"}]}],"generationConfig":{"thinkingConfig":{"thinkingBudget":0}}}`,
		},
	}
	for _, tc := range alwaysOnCases {
		callsBefore = h.callCount()
		status, _, data = h.post(t, tc.strictURL, tc.strictReq)
		if status != 400 || h.callCount() != callsBefore {
			t.Fatalf("%s always-on strict must 400 pre-I/O: %d %s", tc.name, status, data)
		}
		status, hdr, data = h.post(t, tc.lossyURL, tc.lossyReq)
		if status != 200 || !strings.Contains(hdr.Get("X-Model-Router-Loss"), `"action":"dropped"`) {
			t.Fatalf("%s always-on lossy: %d loss=%q %s", tc.name, status, hdr.Get("X-Model-Router-Loss"), data)
		}
		if wire := h.wire(t); wire["thinking"] != nil {
			t.Fatalf("%s always-on lossy must omit thinking: %v", tc.name, wire)
		}
	}

	// reasoning.supported = false: disable strips cleanly in strict mode, no thinking on wire, no loss.
	status, hdr, data = h.post(t, "/v1/responses",
		`{"model":"anth-noreason","input":"Hi","reasoning":{"effort":"none"}}`)
	if status != 200 || hdr.Get("X-Model-Router-Loss") != "" {
		t.Fatalf("supported=false disable must strip cleanly: %d loss=%q %s", status, hdr.Get("X-Model-Router-Loss"), data)
	}
	if wire := h.wire(t); wire["thinking"] != nil {
		t.Fatalf("supported=false disable must omit thinking: %v", wire)
	}

	// Native Anthropic passthrough remains byte-identical.
	nativeBody := `{"model":"claude-native-exact","max_tokens":1024,"thinking":{"type":"adaptive"},"output_config":{"effort":"max"},"messages":[{"role":"user","content":"Hi"}]}`
	status, hdr, data = h.post(t, "/v1/messages", nativeBody)
	if status != 200 || hdr.Get("X-Model-Router-Loss") != "" {
		t.Fatalf("native anthropic passthrough: %d loss=%q %s", status, hdr.Get("X-Model-Router-Loss"), data)
	}
	h.mu.Lock()
	gotRaw := string(h.lastBody)
	h.mu.Unlock()
	if gotRaw != nativeBody {
		t.Fatalf("native anthropic passthrough must be byte-identical:\ngot:  %s\nwant: %s", gotRaw, nativeBody)
	}
}
