package server

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/arhammahajan/router/internal/capability"
	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/requestparams"
	"github.com/arhammahajan/router/internal/router"
	"github.com/arhammahajan/router/internal/telemetry"
)

func rpStr(s string) *string     { return &s }
func rpInt(n int) *int           { return &n }
func rpFloat(f float64) *float64 { return &f }

type capturedUpstream struct {
	mu     sync.Mutex
	bodies [][]byte
	paths  []string
	calls  int
}

func (c *capturedUpstream) record(path string, body []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	c.paths = append(c.paths, path)
	c.bodies = append(c.bodies, append([]byte(nil), body...))
}

func (c *capturedUpstream) lastBody() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.bodies) == 0 {
		return nil
	}
	return c.bodies[len(c.bodies)-1]
}

func (c *capturedUpstream) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

func newEchoUpstream(t *testing.T, replyJSON string) (*httptest.Server, *capturedUpstream) {
	t.Helper()
	cap := &capturedUpstream{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		cap.record(r.URL.Path, body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(replyJSON))
	}))
	t.Cleanup(ts.Close)
	return ts, cap
}

const (
	chatOKReply = `{"id":"chatcmpl-1","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`
	respOKReply = `{"id":"resp-1","object":"response","status":"completed","model":"m","output":[{"type":"message","id":"msg-1","status":"completed","role":"assistant","content":[{"type":"output_text","text":"ok","annotations":[]}]}],"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15}}`
	anthOKReply = `{"id":"msg-1","type":"message","role":"assistant","model":"m","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":5}}`
	gemOKReply  = `{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}}`
)

func baseRPConfig(providers map[string]*config.Provider, models []config.Model, overrides map[string]capability.Overrides) *config.Config {
	return &config.Config{
		Server: config.Server{
			Host: "127.0.0.1", Port: 4000, AuthMode: "none",
			AllowDynamicRoutes: true,
			MaxBodyBytes:       1 << 20, MaxConnections: 16, MaxGenerations: 16,
			HeaderReadTimeout: 5, BodyReadTimeout: 5, WriteTimeout: 5,
		},
		Retry: config.Retry{
			MaxAttempts: 1, Statuses: []int{429, 503},
			BackoffBase: 0.01, BackoffMax: 0.05, Deadline: 10,
		},
		Providers:           providers,
		Models:              models,
		CapabilityOverrides: overrides,
	}
}

func rpPostJSON(t *testing.T, srv *Server, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func decodeJSONMap(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("decode JSON %q: %v", string(raw), err)
	}
	return m
}

func TestRequestParamsNativeAllFourDialectsAndByteIdentical(t *testing.T) {
	chatUp, chatCap := newEchoUpstream(t, chatOKReply)
	respUp, respCap := newEchoUpstream(t, respOKReply)
	anthUp, anthCap := newEchoUpstream(t, anthOKReply)
	gemUp, gemCap := newEchoUpstream(t, gemOKReply)

	anthEffVals, _ := capability.StringListValue([]string{"low", "medium", "high"})
	anthNP, _ := capability.NewNativeParam(config.DialectAnthropic, "output_config.effort", nil)

	cfg := baseRPConfig(
		map[string]*config.Provider{
			"pchat": {Name: "pchat", Kind: "generic", DefaultDialect: config.DialectOpenAIChat, BaseURL: chatUp.URL + "/v1", APIKey: "k", Timeout: 10},
			"presp": {Name: "presp", Kind: "generic", DefaultDialect: config.DialectOpenAIResponses, BaseURL: respUp.URL + "/v1", APIKey: "k", Timeout: 10},
			"panth": {Name: "panth", Kind: "generic", DefaultDialect: config.DialectAnthropic, BaseURL: anthUp.URL, APIKey: "k", Timeout: 10},
			"pgem":  {Name: "pgem", Kind: "generic", DefaultDialect: config.DialectGemini, BaseURL: gemUp.URL + "/v1beta", APIKey: "k", Timeout: 10},
		},
		[]config.Model{
			{
				Name: "m-chat", Provider: "pchat", Upstream: "m-chat",
				RequestParams: requestparams.Config{
					Defaults: requestparams.Params{ReasoningEffort: rpStr("low"), MaxTokens: rpInt(1000)},
					Force:    requestparams.Params{Temperature: rpFloat(0.2)},
				},
			},
			{
				Name: "m-chat-defonly", Provider: "pchat", Upstream: "m-chat-defonly",
				RequestParams: requestparams.Config{
					Defaults: requestparams.Params{ReasoningEffort: rpStr("low"), Temperature: rpFloat(0.5)},
				},
			},
			{
				Name: "m-resp", Provider: "presp", Upstream: "m-resp",
				RequestParams: requestparams.Config{
					Defaults: requestparams.Params{ReasoningEffort: rpStr("low"), MaxTokens: rpInt(512)},
					Force:    requestparams.Params{TopP: rpFloat(0.85)},
				},
			},
			{
				Name: "m-anth", Provider: "panth", Upstream: "m-anth",
				RequestParams: requestparams.Config{
					Defaults: requestparams.Params{ReasoningEffort: rpStr("medium")},
					Force:    requestparams.Params{MaxTokens: rpInt(777), Temperature: rpFloat(0.3)},
				},
			},
			{
				Name: "m-gem", Provider: "pgem", Upstream: "m-gem",
				RequestParams: requestparams.Config{
					Defaults: requestparams.Params{ReasoningEffort: rpStr("high"), MaxTokens: rpInt(600)},
					Force:    requestparams.Params{Temperature: rpFloat(0.4)},
				},
			},
		},
		map[string]capability.Overrides{
			"m-anth": {
				"reasoning.supported":               capability.BoolValue(true),
				"reasoning.effort.supported":        capability.BoolValue(true),
				"reasoning.effort.values":           anthEffVals,
				"reasoning.effort.native_parameter": capability.NativeValue(anthNP),
			},
		},
	)
	srv := New(cfg)

	// 1. Native Chat byte-identical when defaults don't apply (all fields present + unusual formatting + bigint).
	rawIdentical := `{   "z": 9007199254740993, "model": "m-chat-defonly", "reasoning_effort": "high", "temperature": 0.9, "messages": [{"role":"user","content":"hi"}]  }`
	rec := rpPostJSON(t, srv, "/v1/chat/completions", rawIdentical)
	if rec.Code != 200 {
		t.Fatalf("chat identical status=%d body=%s", rec.Code, rec.Body.String())
	}
	if string(chatCap.lastBody()) != rawIdentical {
		t.Fatalf("native chat not byte-identical when nothing applied:\ngot:  %s\nwant: %s", chatCap.lastBody(), rawIdentical)
	}

	// 2. Native Chat applies defaults when absent and forces temperature, preserving bigint.
	rec = rpPostJSON(t, srv, "/v1/chat/completions", `{"model":"m-chat","seed":9007199254740993,"temperature":1.5,"messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != 200 {
		t.Fatalf("chat mutate status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !bytes.Contains(chatCap.lastBody(), []byte("9007199254740993")) {
		t.Fatalf("chat native mutation lost bigint: %s", chatCap.lastBody())
	}
	gotChat := decodeJSONMap(t, chatCap.lastBody())
	if gotChat["reasoning_effort"] != "low" || gotChat["max_tokens"] != float64(1000) || gotChat["temperature"] != 0.2 {
		t.Fatalf("chat native params = %+v", gotChat)
	}

	// 3. Native Responses: default reasoning.effort + max_output_tokens, force top_p.
	rec = rpPostJSON(t, srv, "/v1/responses", `{"model":"m-resp","input":"hi","top_p":0.99,"reasoning":{"summary":"auto"}}`)
	if rec.Code != 200 {
		t.Fatalf("responses mutate status=%d body=%s", rec.Code, rec.Body.String())
	}
	gotResp := decodeJSONMap(t, respCap.lastBody())
	rm, _ := gotResp["reasoning"].(map[string]any)
	if rm["effort"] != "low" || rm["summary"] != "auto" || gotResp["max_output_tokens"] != float64(512) || gotResp["top_p"] != 0.85 {
		t.Fatalf("responses native params = %+v", gotResp)
	}

	// 4. Native Anthropic: default reasoning_effort -> thinking.adaptive + output_config.effort, force max_tokens + temperature.
	rec = rpPostJSON(t, srv, "/v1/messages", `{"model":"m-anth","max_tokens":4096,"temperature":0.9,"messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != 200 {
		t.Fatalf("anthropic mutate status=%d body=%s", rec.Code, rec.Body.String())
	}
	gotAnth := decodeJSONMap(t, anthCap.lastBody())
	think, _ := gotAnth["thinking"].(map[string]any)
	oc, _ := gotAnth["output_config"].(map[string]any)
	if think["type"] != "adaptive" || oc["effort"] != "medium" || gotAnth["max_tokens"] != float64(777) || gotAnth["temperature"] != 0.3 {
		t.Fatalf("anthropic native params = %+v", gotAnth)
	}

	// 5. Native Gemini: default thinkingConfig.thinkingLevel=HIGH + maxOutputTokens, force temperature.
	rec = rpPostJSON(t, srv, "/v1beta/models/m-gem:generateContent", `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"temperature":1.8}}`)
	if rec.Code != 200 {
		t.Fatalf("gemini mutate status=%d body=%s", rec.Code, rec.Body.String())
	}
	gotGem := decodeJSONMap(t, gemCap.lastBody())
	gc, _ := gotGem["generationConfig"].(map[string]any)
	tc, _ := gc["thinkingConfig"].(map[string]any)
	if tc["thinkingLevel"] != "HIGH" || gc["maxOutputTokens"] != float64(600) || gc["temperature"] != 0.4 {
		t.Fatalf("gemini native params = %+v", gotGem)
	}
}

func TestRequestParamsTranslatedEveryIngressDialect(t *testing.T) {
	chatUp, chatCap := newEchoUpstream(t, chatOKReply)
	respUp, respCap := newEchoUpstream(t, respOKReply)
	anthUp, anthCap := newEchoUpstream(t, anthOKReply)
	gemUp, gemCap := newEchoUpstream(t, gemOKReply)

	gemEffVals, _ := capability.StringListValue([]string{"minimal", "low", "medium", "high"})
	gemNP, _ := capability.NewNativeParam(config.DialectGemini, "generationConfig.thinkingConfig.thinkingLevel", nil)

	cfg := baseRPConfig(
		map[string]*config.Provider{
			"pchat": {Name: "pchat", Kind: "generic", DefaultDialect: config.DialectOpenAIChat, BaseURL: chatUp.URL + "/v1", APIKey: "k", Timeout: 10},
			"presp": {Name: "presp", Kind: "generic", DefaultDialect: config.DialectOpenAIResponses, BaseURL: respUp.URL + "/v1", APIKey: "k", Timeout: 10},
			"panth": {Name: "panth", Kind: "generic", DefaultDialect: config.DialectAnthropic, BaseURL: anthUp.URL, APIKey: "k", Timeout: 10},
			"pgem":  {Name: "pgem", Kind: "generic", DefaultDialect: config.DialectGemini, BaseURL: gemUp.URL + "/v1beta", APIKey: "k", Timeout: 10},
		},
		[]config.Model{
			// Chat/Anthropic/Gemini -> Responses
			{
				Name: "to-resp", Provider: "presp", Upstream: "up-resp",
				RequestParams: requestparams.Config{
					Defaults: requestparams.Params{ReasoningEffort: rpStr("low"), MaxTokens: rpInt(1024), Temperature: rpFloat(0.6)},
					Force:    requestparams.Params{TopP: rpFloat(0.9)},
				},
			},
			// Responses/Anthropic/Gemini -> Chat
			{
				Name: "to-chat", Provider: "pchat", Upstream: "up-chat",
				RequestParams: requestparams.Config{
					Defaults: requestparams.Params{ReasoningEffort: rpStr("medium"), MaxTokens: rpInt(2048)},
					Force:    requestparams.Params{Temperature: rpFloat(0.25)},
				},
			},
			// Chat/Responses/Gemini -> Anthropic (max_tokens + temperature)
			{
				Name: "to-anth", Provider: "panth", Upstream: "up-anth",
				RequestParams: requestparams.Config{
					Defaults: requestparams.Params{MaxTokens: rpInt(1500)},
					Force:    requestparams.Params{Temperature: rpFloat(0.35), TopP: rpFloat(0.8)},
				},
			},
			// Chat/Responses/Anthropic -> Gemini (with capability contract enabling thinkingLevel)
			{
				Name: "to-gem", Provider: "pgem", Upstream: "up-gem",
				RequestParams: requestparams.Config{
					Defaults: requestparams.Params{ReasoningEffort: rpStr("low"), MaxTokens: rpInt(800)},
					Force:    requestparams.Params{Temperature: rpFloat(0.45)},
				},
			},
		},
		map[string]capability.Overrides{
			"to-gem": {
				"reasoning.supported":               capability.BoolValue(true),
				"reasoning.effort.supported":        capability.BoolValue(true),
				"reasoning.effort.values":           gemEffVals,
				"reasoning.effort.native_parameter": capability.NativeValue(gemNP),
			},
		},
	)
	srv := New(cfg)

	// 1. Chat ingress -> Responses upstream
	rec := rpPostJSON(t, srv, "/v1/chat/completions", `{"model":"to-resp","top_p":0.1,"messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != 200 {
		t.Fatalf("chat->resp status=%d body=%s", rec.Code, rec.Body.String())
	}
	m := decodeJSONMap(t, respCap.lastBody())
	rm, _ := m["reasoning"].(map[string]any)
	if rm["effort"] != "low" || m["max_output_tokens"] != float64(1024) || m["temperature"] != 0.6 || m["top_p"] != 0.9 {
		t.Fatalf("chat->resp upstream = %+v", m)
	}

	// 2. Responses ingress -> Chat upstream
	rec = rpPostJSON(t, srv, "/v1/responses", `{"model":"to-chat","temperature":1.7,"input":"hi"}`)
	if rec.Code != 200 {
		t.Fatalf("resp->chat status=%d body=%s", rec.Code, rec.Body.String())
	}
	m = decodeJSONMap(t, chatCap.lastBody())
	if m["reasoning_effort"] != "medium" || m["max_tokens"] != float64(2048) || m["temperature"] != 0.25 {
		t.Fatalf("resp->chat upstream = %+v", m)
	}

	// 3. Anthropic ingress -> Chat upstream (client max_tokens kept since default; force temperature replaces; default effort injected)
	rec = rpPostJSON(t, srv, "/v1/messages", `{"model":"to-chat","max_tokens":333,"temperature":0.9,"messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != 200 {
		t.Fatalf("anth->chat status=%d body=%s", rec.Code, rec.Body.String())
	}
	m = decodeJSONMap(t, chatCap.lastBody())
	if m["reasoning_effort"] != "medium" || m["max_tokens"] != float64(333) || m["temperature"] != 0.25 {
		t.Fatalf("anth->chat upstream = %+v", m)
	}

	// 4. Gemini ingress -> Responses upstream
	rec = rpPostJSON(t, srv, "/v1beta/models/to-resp:generateContent", `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)
	if rec.Code != 200 {
		t.Fatalf("gem->resp status=%d body=%s", rec.Code, rec.Body.String())
	}
	m = decodeJSONMap(t, respCap.lastBody())
	rm, _ = m["reasoning"].(map[string]any)
	if rm["effort"] != "low" || m["max_output_tokens"] != float64(1024) || m["top_p"] != 0.9 {
		t.Fatalf("gem->resp upstream = %+v", m)
	}

	// 5. Chat ingress -> Anthropic upstream (default max_tokens overrides 4096 fallback; force temperature + top_p)
	rec = rpPostJSON(t, srv, "/v1/chat/completions", `{"model":"to-anth","temperature":0.9,"messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != 200 {
		t.Fatalf("chat->anth status=%d body=%s", rec.Code, rec.Body.String())
	}
	m = decodeJSONMap(t, anthCap.lastBody())
	if m["max_tokens"] != float64(1500) || m["temperature"] != 0.35 || m["top_p"] != 0.8 {
		t.Fatalf("chat->anth upstream = %+v", m)
	}

	// 6. Responses ingress -> Anthropic upstream (client temp 1.8 replaced by forced 0.35 cleanly in strict mode!)
	rec = rpPostJSON(t, srv, "/v1/responses", `{"model":"to-anth","temperature":1.8,"input":"hi"}`)
	if rec.Code != 200 {
		t.Fatalf("resp->anth status=%d body=%s", rec.Code, rec.Body.String())
	}
	m = decodeJSONMap(t, anthCap.lastBody())
	if m["max_tokens"] != float64(1500) || m["temperature"] != 0.35 {
		t.Fatalf("resp->anth upstream = %+v", m)
	}

	// 7. Chat ingress -> Gemini upstream (default effort -> thinkingConfig.thinkingLevel=LOW)
	rec = rpPostJSON(t, srv, "/v1/chat/completions", `{"model":"to-gem","messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != 200 {
		t.Fatalf("chat->gem status=%d body=%s", rec.Code, rec.Body.String())
	}
	m = decodeJSONMap(t, gemCap.lastBody())
	gc, _ := m["generationConfig"].(map[string]any)
	tc, _ := gc["thinkingConfig"].(map[string]any)
	if tc["thinkingLevel"] != "LOW" || gc["maxOutputTokens"] != float64(800) || gc["temperature"] != 0.45 {
		t.Fatalf("chat->gem upstream = %+v", m)
	}

	// 8. Anthropic ingress -> Gemini upstream
	rec = rpPostJSON(t, srv, "/v1/messages", `{"model":"to-gem","max_tokens":200,"messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != 200 {
		t.Fatalf("anth->gem status=%d body=%s", rec.Code, rec.Body.String())
	}
	m = decodeJSONMap(t, gemCap.lastBody())
	gc, _ = m["generationConfig"].(map[string]any)
	tc, _ = gc["thinkingConfig"].(map[string]any)
	if tc["thinkingLevel"] != "LOW" || gc["maxOutputTokens"] != float64(200) || gc["temperature"] != 0.45 {
		t.Fatalf("anth->gem upstream = %+v", m)
	}

	// 9. Gemini ingress -> Anthropic upstream
	rec = rpPostJSON(t, srv, "/v1beta/models/to-anth:generateContent", `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)
	if rec.Code != 200 {
		t.Fatalf("gem->anth status=%d body=%s", rec.Code, rec.Body.String())
	}
	m = decodeJSONMap(t, anthCap.lastBody())
	if m["max_tokens"] != float64(1500) || m["temperature"] != 0.35 || m["top_p"] != 0.8 {
		t.Fatalf("gem->anth upstream = %+v", m)
	}

	// 10. Anthropic ingress -> Responses upstream
	rec = rpPostJSON(t, srv, "/v1/messages", `{"model":"to-resp","max_tokens":300,"messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != 200 {
		t.Fatalf("anth->resp status=%d body=%s", rec.Code, rec.Body.String())
	}
	m = decodeJSONMap(t, respCap.lastBody())
	rm, _ = m["reasoning"].(map[string]any)
	if rm["effort"] != "low" || m["max_output_tokens"] != float64(300) || m["temperature"] != 0.6 || m["top_p"] != 0.9 {
		t.Fatalf("anth->resp upstream = %+v", m)
	}

	// 11. Responses ingress -> Gemini upstream
	rec = rpPostJSON(t, srv, "/v1/responses", `{"model":"to-gem","input":"hi"}`)
	if rec.Code != 200 {
		t.Fatalf("resp->gem status=%d body=%s", rec.Code, rec.Body.String())
	}
	m = decodeJSONMap(t, gemCap.lastBody())
	gc, _ = m["generationConfig"].(map[string]any)
	tc, _ = gc["thinkingConfig"].(map[string]any)
	if tc["thinkingLevel"] != "LOW" || gc["maxOutputTokens"] != float64(800) || gc["temperature"] != 0.45 {
		t.Fatalf("resp->gem upstream = %+v", m)
	}

	// 12. Gemini ingress -> Chat upstream
	rec = rpPostJSON(t, srv, "/v1beta/models/to-chat:generateContent", `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)
	if rec.Code != 200 {
		t.Fatalf("gem->chat status=%d body=%s", rec.Code, rec.Body.String())
	}
	m = decodeJSONMap(t, chatCap.lastBody())
	if m["reasoning_effort"] != "medium" || m["max_tokens"] != float64(2048) || m["temperature"] != 0.25 {
		t.Fatalf("gem->chat upstream = %+v", m)
	}
}

func TestRequestParamsTranslatedEffortOnAnthropicRouteStrictVsLossy(t *testing.T) {
	anthUp, anthCap := newEchoUpstream(t, anthOKReply)
	makeSrv := func(lossy bool) *Server {
		return New(baseRPConfig(
			map[string]*config.Provider{
				"panth": {Name: "panth", Kind: "generic", DefaultDialect: config.DialectAnthropic, BaseURL: anthUp.URL, APIKey: "k", Timeout: 10, Lossy: lossy},
			},
			[]config.Model{
				{
					Name: "claude-effort", Provider: "panth", Upstream: "claude-effort",
					RequestParams: requestparams.Config{
						Defaults: requestparams.Params{ReasoningEffort: rpStr("low")},
					},
				},
			},
			nil,
		))
	}

	// Strict: enabling Anthropic thinking on a strict translated route is
	// refused before I/O (thinking blocks would fail the strict decoder).
	rec := rpPostJSON(t, makeSrv(false), "/v1/chat/completions", `{"model":"claude-effort","messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "translation_loss") {
		t.Fatalf("strict chat->anth default effort = %d %s, want 400 translation_loss", rec.Code, rec.Body.String())
	}
	if anthCap.count() != 0 {
		t.Fatalf("strict refusal must not call upstream")
	}

	// Lossy: the route default maps through the shared Anthropic planner to
	// an enabled thinking budget with no loss.
	rec = rpPostJSON(t, makeSrv(true), "/v1/chat/completions", `{"model":"claude-effort","messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != 200 {
		t.Fatalf("lossy chat->anth default effort status=%d body=%s", rec.Code, rec.Body.String())
	}
	if h := rec.Header().Get("X-Model-Router-Loss"); h != "" {
		t.Fatalf("unexpected loss header %q", h)
	}
	got := decodeJSONMap(t, anthCap.lastBody())
	think, _ := got["thinking"].(map[string]any)
	if think["type"] != "enabled" || think["budget_tokens"] != float64(1024) {
		t.Fatalf("lossy chat->anth default effort thinking = %v, want enabled/1024", got["thinking"])
	}
	if mt, _ := got["max_tokens"].(float64); mt <= 1024 {
		t.Fatalf("max_tokens %v must exceed the thinking budget", got["max_tokens"])
	}
}

func TestRequestParamsNativeLlamaCppEffort(t *testing.T) {
	llamaUp, llamaCap := newEchoUpstream(t, chatOKReply)
	cfg := baseRPConfig(
		map[string]*config.Provider{
			"llama-local": {
				Name: "llama-local", Kind: "llama_cpp", DefaultDialect: config.DialectOpenAIChat,
				BaseURL: llamaUp.URL + "/v1", APIKey: "k", Timeout: 10,
				RequestParams: requestparams.Config{
					Defaults: requestparams.Params{ReasoningEffort: rpStr("low")},
				},
			},
		},
		[]config.Model{
			{Name: "qwen-default", Provider: "llama-local", Upstream: "qwen"},
			{
				Name: "qwen-force-off", Provider: "llama-local", Upstream: "qwen",
				RequestParams: requestparams.Config{
					Force: requestparams.Params{ReasoningEffort: rpStr("none")},
				},
			},
		},
		nil,
	)
	srv := New(cfg)

	// Default effort "low" on confirmed llama_cpp native Chat maps to thinking_budget_tokens: 2048.
	rec := rpPostJSON(t, srv, "/v1/chat/completions", `{"model":"qwen-default","messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != 200 {
		t.Fatalf("llama default status=%d body=%s", rec.Code, rec.Body.String())
	}
	m := decodeJSONMap(t, llamaCap.lastBody())
	if m["thinking_budget_tokens"] != float64(2048) {
		t.Fatalf("expected llama thinking_budget_tokens=2048, got %+v", m)
	}
	if _, has := m["reasoning_effort"]; has {
		t.Fatalf("llama native must not forward raw reasoning_effort: %+v", m)
	}

	// Client-supplied thinking_budget_tokens is respected when only default is configured.
	rec = rpPostJSON(t, srv, "/v1/chat/completions", `{"model":"qwen-default","thinking_budget_tokens":999,"messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != 200 {
		t.Fatalf("llama client budget status=%d body=%s", rec.Code, rec.Body.String())
	}
	m = decodeJSONMap(t, llamaCap.lastBody())
	if m["thinking_budget_tokens"] != float64(999) {
		t.Fatalf("client thinking_budget_tokens overwritten by default: %+v", m)
	}

	// Force "none" on confirmed llama_cpp strips thinking_budget_tokens and sets chat_template_kwargs.enable_thinking = false.
	rec = rpPostJSON(t, srv, "/v1/chat/completions", `{"model":"qwen-force-off","thinking_budget_tokens":999,"messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != 200 {
		t.Fatalf("llama force off status=%d body=%s", rec.Code, rec.Body.String())
	}
	m = decodeJSONMap(t, llamaCap.lastBody())
	if _, has := m["thinking_budget_tokens"]; has {
		t.Fatalf("force none must strip thinking_budget_tokens: %+v", m)
	}
	kw, _ := m["chat_template_kwargs"].(map[string]any)
	if kw["enable_thinking"] != false {
		t.Fatalf("expected chat_template_kwargs.enable_thinking=false, got %+v", m)
	}
}

func TestRequestParamsProviderVsRoutePrecedenceAndCatalogRoutes(t *testing.T) {
	chatUp, chatCap := newEchoUpstream(t, chatOKReply)
	cfg := baseRPConfig(
		map[string]*config.Provider{
			"opencode": {
				Name: "opencode", Kind: "generic", DefaultDialect: config.DialectOpenAIChat,
				BaseURL: chatUp.URL + "/v1", APIKey: "k", Timeout: 10,
				RequestParams: requestparams.Config{
					Defaults: requestparams.Params{ReasoningEffort: rpStr("low"), MaxTokens: rpInt(4096)},
					Force:    requestparams.Params{Temperature: rpFloat(0.2)},
				},
			},
		},
		[]config.Model{
			{
				Name: "opencode/override", Provider: "opencode", Upstream: "override-up",
				RequestParams: requestparams.Config{
					// Route default overrides provider force for temperature!
					Defaults: requestparams.Params{Temperature: rpFloat(0.7)},
					// Route force overrides provider default for reasoning_effort!
					Force: requestparams.Params{ReasoningEffort: rpStr("high")},
				},
			},
		},
		nil,
	)
	reg := router.NewRegistry(cfg)
	// Publish a catalog-discovered route without any [[models]] entry.
	if err := reg.CommitCatalog(router.CatalogAttempt{
		Success: &router.CatalogSuccess{
			Entries: []router.CatalogEntry{{Name: "opencode/catalog-model", Provider: "opencode", Upstream: "catalog-model"}},
			Wall:    1000,
		},
	}); err != nil {
		t.Fatalf("CommitCatalog: %v", err)
	}
	srv := NewWithRegistry(cfg, reg)

	// 1. Catalog-discovered route inherits provider defaults & force.
	rec := rpPostJSON(t, srv, "/v1/chat/completions", `{"model":"opencode/catalog-model","temperature":1.1,"messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != 200 {
		t.Fatalf("catalog route status=%d body=%s", rec.Code, rec.Body.String())
	}
	m := decodeJSONMap(t, chatCap.lastBody())
	if m["reasoning_effort"] != "low" || m["max_tokens"] != float64(4096) || m["temperature"] != 0.2 {
		t.Fatalf("catalog route upstream = %+v", m)
	}

	// 2. Route-level overrides provider-level across sets; client temperature wins because route downgraded temperature to default!
	rec = rpPostJSON(t, srv, "/v1/chat/completions", `{"model":"opencode/override","temperature":0.95,"reasoning_effort":"minimal","messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != 200 {
		t.Fatalf("override route status=%d body=%s", rec.Code, rec.Body.String())
	}
	m = decodeJSONMap(t, chatCap.lastBody())
	if m["reasoning_effort"] != "high" {
		t.Fatalf("route force reasoning_effort did not win: %+v", m)
	}
	if m["temperature"] != 0.95 {
		t.Fatalf("route default temperature should allow client value (overriding provider force): %+v", m)
	}
	if m["max_tokens"] != float64(4096) {
		t.Fatalf("unspecified max_tokens should inherit provider default 4096: %+v", m)
	}
}

func TestRequestParamsCapabilityUnsupportedStrictVsLossy(t *testing.T) {
	chatUp, chatCap := newEchoUpstream(t, chatOKReply)
	respUp, respCap := newEchoUpstream(t, respOKReply)

	onlyHigh, _ := capability.StringListValue([]string{"high"})

	makeServer := func(lossy bool) *Server {
		return New(baseRPConfig(
			map[string]*config.Provider{
				"pchat": {Name: "pchat", Kind: "generic", DefaultDialect: config.DialectOpenAIChat, BaseURL: chatUp.URL + "/v1", APIKey: "k", Timeout: 10, Lossy: lossy},
				"presp": {Name: "presp", Kind: "generic", DefaultDialect: config.DialectOpenAIResponses, BaseURL: respUp.URL + "/v1", APIKey: "k", Timeout: 10, Lossy: lossy},
			},
			[]config.Model{
				{
					Name: "no-temp-no-reason", Provider: "pchat", Upstream: "no-temp-no-reason",
					RequestParams: requestparams.Config{
						Defaults: requestparams.Params{ReasoningEffort: rpStr("low"), Temperature: rpFloat(0.5)},
					},
				},
				{
					Name: "only-high-effort", Provider: "presp", Upstream: "only-high-effort",
					RequestParams: requestparams.Config{
						Defaults: requestparams.Params{ReasoningEffort: rpStr("low")},
					},
				},
				{
					Name: "strip-none-clean", Provider: "pchat", Upstream: "strip-none-clean",
					RequestParams: requestparams.Config{
						Defaults: requestparams.Params{ReasoningEffort: rpStr("none")},
					},
				},
			},
			map[string]capability.Overrides{
				"no-temp-no-reason": {
					"reasoning.supported":            capability.BoolValue(false),
					"sampling.temperature.supported": capability.BoolValue(false),
				},
				"only-high-effort": {
					"reasoning.supported":        capability.BoolValue(true),
					"reasoning.effort.supported": capability.BoolValue(true),
					"reasoning.effort.values":    onlyHigh,
				},
				"strip-none-clean": {
					"reasoning.supported": capability.BoolValue(false),
				},
			},
		))
	}

	// Strict mode: native Chat refuses pre-I/O with 400 translation_loss.
	strictSrv := makeServer(false)
	beforeCalls := chatCap.count()
	rec := rpPostJSON(t, strictSrv, "/v1/chat/completions", `{"model":"no-temp-no-reason","messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "translation_loss") {
		t.Fatalf("strict native unsupported = %d %s, want 400 translation_loss", rec.Code, rec.Body.String())
	}
	if chatCap.count() != beforeCalls {
		t.Fatalf("strict refusal must not perform upstream I/O")
	}

	// Strict mode: translated Chat->Responses with excluded effort level refuses pre-I/O.
	beforeResp := respCap.count()
	rec = rpPostJSON(t, strictSrv, "/v1/chat/completions", `{"model":"only-high-effort","messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "translation_loss") {
		t.Fatalf("strict translated unsupported = %d %s, want 400 translation_loss", rec.Code, rec.Body.String())
	}
	if respCap.count() != beforeResp {
		t.Fatalf("strict translated refusal must not perform upstream I/O")
	}

	// Strict mode: reasoning.supported=false with default "none" strips cleanly with NO loss and stays byte-identical!
	rawClean := `{"model":"strip-none-clean","messages":[{"role":"user","content":"hi"}]}`
	rec = rpPostJSON(t, strictSrv, "/v1/chat/completions", rawClean)
	if rec.Code != 200 {
		t.Fatalf("strip-none-clean status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-Model-Router-Loss") != "" {
		t.Fatalf("expected no loss header for clean none strip, got %q", rec.Header().Get("X-Model-Router-Loss"))
	}
	if string(chatCap.lastBody()) != rawClean {
		t.Fatalf("clean none strip should stay byte-identical: got %s", chatCap.lastBody())
	}

	// Lossy mode: native Chat drops unsupported temperature + reasoning_effort and emits X-Model-Router-Loss!
	lossySrv := makeServer(true)
	rec = rpPostJSON(t, lossySrv, "/v1/chat/completions", `{"model":"no-temp-no-reason","messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != 200 {
		t.Fatalf("lossy native unsupported status=%d body=%s", rec.Code, rec.Body.String())
	}
	lossHdr := rec.Header().Get("X-Model-Router-Loss")
	if !strings.Contains(lossHdr, `"field":"temperature"`) || !strings.Contains(lossHdr, `"field":"reasoning_effort"`) {
		t.Fatalf("expected loss header for temperature and reasoning_effort, got %q", lossHdr)
	}
	m := decodeJSONMap(t, chatCap.lastBody())
	if _, has := m["temperature"]; has {
		t.Fatalf("unsupported temperature must not be sent upstream: %+v", m)
	}
	if _, has := m["reasoning_effort"]; has {
		t.Fatalf("unsupported reasoning_effort must not be sent upstream: %+v", m)
	}

	// Lossy mode: translated Chat->Responses drops excluded effort and emits X-Model-Router-Loss.
	rec = rpPostJSON(t, lossySrv, "/v1/chat/completions", `{"model":"only-high-effort","messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != 200 {
		t.Fatalf("lossy translated unsupported status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Header().Get("X-Model-Router-Loss"), `"field":"reasoning_effort"`) {
		t.Fatalf("expected reasoning_effort loss header, got %q", rec.Header().Get("X-Model-Router-Loss"))
	}
	m = decodeJSONMap(t, respCap.lastBody())
	if _, has := m["reasoning"]; has {
		t.Fatalf("dropped effort must not emit reasoning upstream: %+v", m)
	}
}

func TestRequestParamsTelemetryMetadataOnly(t *testing.T) {
	chatUp, _ := newEchoUpstream(t, chatOKReply)
	dbPath := filepath.Join(t.TempDir(), "telemetry.db")

	cfg := baseRPConfig(
		map[string]*config.Provider{
			"up": {Name: "up", Kind: "generic", DefaultDialect: config.DialectOpenAIChat, BaseURL: chatUp.URL + "/v1", APIKey: "k", Timeout: 10},
		},
		[]config.Model{
			{
				Name: "m-tel", Provider: "up", Upstream: "m-tel",
				RequestParams: requestparams.Config{
					Defaults: requestparams.Params{ReasoningEffort: rpStr("low")},
					Force:    requestparams.Params{Temperature: rpFloat(0.12345), MaxTokens: rpInt(987)},
				},
			},
		},
		nil,
	)
	cfg.Telemetry = &config.TelemetryConfig{
		DBPath: dbPath, RetentionDays: 90, SnapshotIntervalSeconds: 300, Currency: "USD",
	}
	srv := New(cfg)
	defer srv.CloseTelemetry(context.Background())

	rec := rpPostJSON(t, srv, "/v1/chat/completions", `{"model":"m-tel","messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != 200 {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if err := srv.Telemetry().Flush(context.Background()); err != nil {
		t.Fatalf("flush: %v", err)
	}

	var effort, paramsApplied string
	err := srv.Telemetry().Store().DB().QueryRow(`SELECT effort, params_applied FROM requests LIMIT 1`).Scan(&effort, &paramsApplied)
	if err != nil {
		t.Fatalf("query telemetry: %v", err)
	}
	if effort != "low" {
		t.Fatalf("telemetry effort = %q, want low", effort)
	}
	wantApplied := "default:reasoning_effort,force:max_tokens,force:temperature"
	if paramsApplied != wantApplied {
		t.Fatalf("telemetry params_applied = %q, want %q", paramsApplied, wantApplied)
	}
	// Privacy invariant: numeric values must never appear in params_applied.
	if strings.Contains(paramsApplied, "0.12345") || strings.Contains(paramsApplied, "987") {
		t.Fatalf("telemetry params_applied leaked numeric values: %q", paramsApplied)
	}

	// Verify existing SQLite schema migration adds params_applied cleanly.
	legacyDBPath := filepath.Join(t.TempDir(), "legacy.db")
	rawDB, err := sql.Open("sqlite", legacyDBPath)
	if err != nil {
		t.Fatalf("open legacy db: %v", err)
	}
	_, err = rawDB.Exec(`CREATE TABLE requests (
		id TEXT PRIMARY KEY, ts INTEGER NOT NULL, model TEXT NOT NULL,
		requested_model TEXT NOT NULL DEFAULT '', provider TEXT NOT NULL,
		provider_kind TEXT NOT NULL DEFAULT '', account_id TEXT NOT NULL DEFAULT '',
		ingress TEXT NOT NULL, upstream TEXT NOT NULL, endpoint TEXT NOT NULL DEFAULT '',
		transport TEXT NOT NULL DEFAULT 'http', stream INTEGER NOT NULL DEFAULT 0,
		status INTEGER NOT NULL, error_class TEXT NOT NULL DEFAULT '',
		error_detail TEXT NOT NULL DEFAULT '', retries INTEGER NOT NULL DEFAULT 0,
		retried_on TEXT NOT NULL DEFAULT '', api_key_id TEXT NOT NULL DEFAULT '',
		api_key_label TEXT NOT NULL DEFAULT '', client_name TEXT NOT NULL DEFAULT '',
		effort TEXT NOT NULL DEFAULT '', service_tier TEXT NOT NULL DEFAULT '',
		routing_ms INTEGER NOT NULL DEFAULT 0, connect_ms INTEGER NOT NULL DEFAULT 0,
		ttft_ms INTEGER NOT NULL DEFAULT 0, duration_ms INTEGER NOT NULL DEFAULT 0,
		input_tokens INTEGER NOT NULL DEFAULT 0, cache_read_tokens INTEGER NOT NULL DEFAULT 0,
		cache_write_tokens INTEGER NOT NULL DEFAULT 0, output_tokens INTEGER NOT NULL DEFAULT 0,
		reasoning_tokens INTEGER NOT NULL DEFAULT 0, cost_usd REAL NOT NULL DEFAULT 0.0
	)`)
	if err != nil {
		t.Fatalf("create legacy table: %v", err)
	}
	_ = rawDB.Close()

	st, err := telemetry.OpenStore(legacyDBPath)
	if err != nil {
		t.Fatalf("OpenStore on legacy DB failed: %v", err)
	}
	defer st.Close()
	var dummy string
	if err := st.DB().QueryRow(`SELECT params_applied FROM requests LIMIT 0`).Scan(&dummy); err != nil && err != sql.ErrNoRows {
		t.Fatalf("params_applied column missing after migration: %v", err)
	}
}
