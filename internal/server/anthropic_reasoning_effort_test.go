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
}

func newAnthReasoningHarness(t *testing.T, cfg *config.Config) *anthReasoningHarness {
	t.Helper()
	h := &anthReasoningHarness{}
	h.upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		h.mu.Lock()
		h.lastBody = body
		h.calls++
		h.mu.Unlock()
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

// Regression test for KB-4: Chat reasoning_effort and Gemini thinkingConfig
// toward an Anthropic upstream must translate cleanly with no loss header for
// reviewed mappings (including disable with short max_tokens).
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

	// Chat named efforts across all 6 levels on budget route (strict mode, no loss).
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
			`{"model":"anth-unknown","messages":[{"role":"user","content":"Hi"}],"reasoning_effort":"`+tc.level+`"}`)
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

	// Gemini explicit positive thinkingBudget -> budget_tokens directly (strict mode).
	status, hdr, data = h.post(t, "/v1beta/models/anth-unknown:generateContent",
		`{"contents":[{"role":"user","parts":[{"text":"Hi"}]}],"generationConfig":{"thinkingConfig":{"thinkingBudget":3000}}}`)
	if status != 200 || hdr.Get("X-Model-Router-Loss") != "" {
		t.Fatalf("KB-4 gemini budget=3000: status=%d loss=%q body=%s", status, hdr.Get("X-Model-Router-Loss"), data)
	}
	if wire := h.wire(t); int64(wire["thinking"].(map[string]any)["budget_tokens"].(float64)) != 3000 {
		t.Fatalf("KB-4 gemini budget=3000 wire=%v", wire)
	}

	// Gemini thinkingLevel -> budget table on unknown route (strict mode).
	for _, tc := range []struct {
		level  string
		budget int64
	}{
		{"MINIMAL", 1024},
		{"LOW", 1024},
		{"MEDIUM", 2048},
		{"HIGH", 4096},
	} {
		status, hdr, data = h.post(t, "/v1beta/models/anth-unknown:generateContent",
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

	// Exact listed level across all 3 ingresses -> thinking: adaptive + output_config.effort, no loss.
	exactCases := []struct {
		name string
		path string
		body string
		want string
	}{
		{"chat-high", "/v1/chat/completions", `{"model":"anth-adaptive","messages":[{"role":"user","content":"Hi"}],"reasoning_effort":"high"}`, "high"},
		{"responses-max", "/v1/responses", `{"model":"anth-adaptive","input":"Hi","reasoning":{"effort":"max"}}`, "max"},
		{"gemini-medium", "/v1beta/models/anth-adaptive:generateContent", `{"contents":[{"role":"user","parts":[{"text":"Hi"}]}],"generationConfig":{"thinkingConfig":{"thinkingLevel":"MEDIUM"}}}`, "medium"},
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

	// Unlisted level (minimal / xhigh): strict refuses pre-I/O; lossy approximates with loss header.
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
