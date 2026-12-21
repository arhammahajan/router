package server

import (
	"bytes"
	"context"
	"database/sql"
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
	"github.com/arhammahajan/router/internal/router"
	"github.com/arhammahajan/router/internal/telemetry"
)

type cacheHintCapture struct {
	mu     sync.Mutex
	bodies [][]byte
}

func (c *cacheHintCapture) record(body []byte) {
	c.mu.Lock()
	c.bodies = append(c.bodies, append([]byte(nil), body...))
	c.mu.Unlock()
}

func (c *cacheHintCapture) last() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.bodies) == 0 {
		return nil
	}
	return c.bodies[len(c.bodies)-1]
}

func (c *cacheHintCapture) all() [][]byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([][]byte, len(c.bodies))
	copy(out, c.bodies)
	return out
}

func newCaptureUpstream(t *testing.T, reply string) (*httptest.Server, *cacheHintCapture) {
	t.Helper()
	cap := &cacheHintCapture{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		cap.record(body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(reply))
	}))
	t.Cleanup(ts.Close)
	return ts, cap
}

const (
	pchAnthropicReply = `{"id":"msg_1","type":"message","role":"assistant","model":"up","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":5}}`
	pchChatReply      = `{"id":"chatcmpl-1","object":"chat.completion","created":1,"model":"up","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`
	pchResponsesReply = `{"id":"resp_1","object":"response","status":"completed","model":"up","output":[{"type":"message","id":"msg_1","status":"completed","role":"assistant","content":[{"type":"output_text","text":"ok","annotations":[]}]}],"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15}}`
	pchGeminiReply    = `{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}}`
)

func loadServerTOML(t *testing.T, body string) *config.Config {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	p := filepath.Join(t.TempDir(), "router.toml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(p)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	return cfg
}

func postJSONWithHeaders(t *testing.T, srv *Server, path, body string, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func countWireCacheControl(t *testing.T, raw []byte) int {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal upstream body: %v", err)
	}
	n := 0
	if _, ok := m["cache_control"]; ok {
		n++
	}
	if tools, ok := m["tools"].([]any); ok {
		for _, item := range tools {
			if obj, ok := item.(map[string]any); ok {
				if _, has := obj["cache_control"]; has {
					n++
				}
			}
		}
	}
	if sys, ok := m["system"].([]any); ok {
		for _, item := range sys {
			if obj, ok := item.(map[string]any); ok {
				if _, has := obj["cache_control"]; has {
					n++
				}
			}
		}
	}
	if msgs, ok := m["messages"].([]any); ok {
		for _, item := range msgs {
			obj, _ := item.(map[string]any)
			blocks, _ := obj["content"].([]any)
			for _, b := range blocks {
				if bm, ok := b.(map[string]any); ok {
					if _, has := bm["cache_control"]; has {
						n++
					}
				}
			}
		}
	}
	return n
}

func TestPromptCacheHintsAllIngressesToAnthropicAndRouteOverride(t *testing.T) {
	anthUp, anthCap := newCaptureUpstream(t, pchAnthropicReply)
	cfg := loadServerTOML(t, `
[server]
auth_mode = "none"

[providers.anth]
dialect = "anthropic"
base_url = "`+anthUp.URL+`/v1"
api_key = "k"
compatibility = "strict"
prompt_cache_hints = true

[providers.chat_prov]
dialect = "openai-chat"
base_url = "`+anthUp.URL+`/v1"
api_key = "k"
compatibility = "strict"
prompt_cache_hints = true

[[models]]
name = "sonnet"
provider = "anth"
model = "claude-sonnet-4-5"

[[models]]
name = "sonnet-disabled"
provider = "anth"
model = "claude-sonnet-4-5"
prompt_cache_hints = false

[[models]]
name = "haiku-45"
provider = "anth"
model = "claude-haiku-4-5-20251001"

[[models]]
name = "route-dialect-anth"
provider = "chat_prov"
model = "claude-sonnet-4-5"
dialect = "anthropic"
`)
	srv := New(cfg)
	longSys := strings.Repeat("You are an expert software engineer. ", 160) // ~1500 tokens (>=1024, <4096)

	// 1. Chat -> Anthropic (strict mode, no loss header, 3 breakpoints: tool + system + last message before newest user).
	chatBody, _ := json.Marshal(map[string]any{
		"model": "sonnet",
		"tools": []any{map[string]any{
			"type":     "function",
			"function": map[string]any{"name": "search", "parameters": map[string]any{"type": "object"}},
		}},
		"messages": []any{
			map[string]any{"role": "system", "content": longSys},
			map[string]any{"role": "user", "content": "turn 1"},
			map[string]any{"role": "assistant", "content": "reply 1"},
			map[string]any{"role": "user", "content": "turn 2"},
		},
	})
	rec := postJSONWithHeaders(t, srv, "/v1/chat/completions", string(chatBody), nil)
	if rec.Code != 200 {
		t.Fatalf("chat->anth status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-Model-Router-Loss"); got != "" {
		t.Fatalf("prompt cache hints must not emit loss header: %q", got)
	}
	if n := countWireCacheControl(t, anthCap.last()); n != 3 {
		t.Fatalf("chat->anth breakpoints = %d, want 3; body=%s", n, anthCap.last())
	}

	// 2. Responses -> Anthropic.
	respBody, _ := json.Marshal(map[string]any{
		"model":        "sonnet",
		"instructions": longSys,
		"tools":        []any{map[string]any{"type": "function", "name": "search", "strict": false, "parameters": map[string]any{"type": "object"}}},
		"input": []any{
			map[string]any{"role": "user", "content": "turn 1"},
			map[string]any{"role": "assistant", "content": "reply 1"},
			map[string]any{"role": "user", "content": "turn 2"},
		},
	})
	rec = postJSONWithHeaders(t, srv, "/v1/responses", string(respBody), nil)
	if rec.Code != 200 {
		t.Fatalf("responses->anth status=%d body=%s", rec.Code, rec.Body.String())
	}
	if n := countWireCacheControl(t, anthCap.last()); n != 3 {
		t.Fatalf("responses->anth breakpoints = %d, want 3; body=%s", n, anthCap.last())
	}

	// 3. Gemini -> Anthropic.
	gemBody, _ := json.Marshal(map[string]any{
		"systemInstruction": map[string]any{"parts": []any{map[string]any{"text": longSys}}},
		"tools": []any{map[string]any{
			"functionDeclarations": []any{map[string]any{"name": "search", "parametersJsonSchema": map[string]any{"type": "object"}}},
		}},
		"contents": []any{
			map[string]any{"role": "user", "parts": []any{map[string]any{"text": "turn 1"}}},
			map[string]any{"role": "model", "parts": []any{map[string]any{"text": "reply 1"}}},
			map[string]any{"role": "user", "parts": []any{map[string]any{"text": "turn 2"}}},
		},
	})
	rec = postJSONWithHeaders(t, srv, "/v1beta/models/sonnet:generateContent", string(gemBody), nil)
	if rec.Code != 200 {
		t.Fatalf("gemini->anth status=%d body=%s", rec.Code, rec.Body.String())
	}
	if n := countWireCacheControl(t, anthCap.last()); n != 3 {
		t.Fatalf("gemini->anth breakpoints = %d, want 3; body=%s", n, anthCap.last())
	}

	// 4. Route-level dialect = "anthropic" override on an openai-chat provider.
	overrideBody, _ := json.Marshal(map[string]any{
		"model": "route-dialect-anth",
		"messages": []any{
			map[string]any{"role": "system", "content": longSys},
			map[string]any{"role": "user", "content": "turn 1"},
		},
	})
	rec = postJSONWithHeaders(t, srv, "/v1/chat/completions", string(overrideBody), nil)
	if rec.Code != 200 {
		t.Fatalf("route-dialect-anth status=%d body=%s", rec.Code, rec.Body.String())
	}
	if n := countWireCacheControl(t, anthCap.last()); n != 1 {
		t.Fatalf("route-dialect-anth breakpoints = %d, want 1; body=%s", n, anthCap.last())
	}

	// 5. Route-level prompt_cache_hints = false disables hints even when provider is true.
	disBody, _ := json.Marshal(map[string]any{
		"model": "sonnet-disabled",
		"messages": []any{
			map[string]any{"role": "system", "content": longSys},
			map[string]any{"role": "user", "content": "turn 1"},
		},
	})
	rec = postJSONWithHeaders(t, srv, "/v1/chat/completions", string(disBody), nil)
	if rec.Code != 200 {
		t.Fatalf("sonnet-disabled status=%d body=%s", rec.Code, rec.Body.String())
	}
	if n := countWireCacheControl(t, anthCap.last()); n != 0 {
		t.Fatalf("sonnet-disabled expected 0 breakpoints, got %d", n)
	}

	// 6. LiteLLM prompt_cache_min_tokens=4096 on claude-haiku-4-5-20251001 skips ~1500-token prefix.
	haikuBody, _ := json.Marshal(map[string]any{
		"model": "haiku-45",
		"messages": []any{
			map[string]any{"role": "system", "content": longSys},
			map[string]any{"role": "user", "content": "turn 1"},
		},
	})
	rec = postJSONWithHeaders(t, srv, "/v1/chat/completions", string(haikuBody), nil)
	if rec.Code != 200 {
		t.Fatalf("haiku-45 status=%d body=%s", rec.Code, rec.Body.String())
	}
	if n := countWireCacheControl(t, anthCap.last()); n != 0 {
		t.Fatalf("haiku-45 below 4096 min expected 0 breakpoints, got %d", n)
	}
}

func TestPromptCacheHintsOpenAIPrecedenceStabilityAndUnsupported(t *testing.T) {
	chatUp, chatCap := newCaptureUpstream(t, pchChatReply)
	respUp, respCap := newCaptureUpstream(t, pchResponsesReply)
	cfg := loadServerTOML(t, `
[server]
auth_mode = "none"

[providers.chat_a]
dialect = "openai-chat"
base_url = "`+chatUp.URL+`/v1"
api_key = "k"
session_header = "x-session-out"
session_body_prompt_cache_key = true
prompt_cache_hints = true

[providers.chat_b]
dialect = "openai-chat"
base_url = "`+chatUp.URL+`/v1"
api_key = "k"
prompt_cache_hints = true

[providers.resp_a]
dialect = "openai-responses"
base_url = "`+respUp.URL+`/v1"
api_key = "k"
session_header = "x-session-out"
session_body_prompt_cache_key = true
prompt_cache_hints = true

[[models]]
name = "gpt-chat-a"
provider = "chat_a"
model = "gpt-4o"

[[models]]
name = "gpt-chat-b"
provider = "chat_b"
model = "gpt-4o"

[[models]]
name = "gpt-unsup"
provider = "chat_b"
model = "gpt-5-chat-latest"

[[models]]
name = "gpt-resp-a"
provider = "resp_a"
model = "gpt-4o"
`)
	srv := New(cfg)
	longSys := strings.Repeat("Prompt prefix stability marker SECRET_PHRASE. ", 150)

	extractKey := func(raw []byte) string {
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		s, _ := m["prompt_cache_key"].(string)
		return s
	}

	// Precedence 1: client prompt_cache_key wins over session and prefix-hash (Chat -> Responses).
	c2rClient, _ := json.Marshal(map[string]any{
		"model":            "gpt-resp-a",
		"prompt_cache_key": "client-explicit-key",
		"messages": []any{
			map[string]any{"role": "system", "content": longSys},
			map[string]any{"role": "user", "content": "hello"},
		},
	})
	rec := postJSONWithHeaders(t, srv, "/v1/chat/completions", string(c2rClient), map[string]string{"x-session-id": "sess-1"})
	if rec.Code != 200 {
		t.Fatalf("chat->resp client key status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := extractKey(respCap.last()); got != "client-explicit-key" {
		t.Fatalf("client key must win: got %q", got)
	}

	// Precedence 2: session-derived key wins over prefix-hash when no client key.
	c2rSess, _ := json.Marshal(map[string]any{
		"model": "gpt-resp-a",
		"messages": []any{
			map[string]any{"role": "system", "content": longSys},
			map[string]any{"role": "user", "content": "hello"},
		},
	})
	rec = postJSONWithHeaders(t, srv, "/v1/chat/completions", string(c2rSess), map[string]string{"x-session-id": "sess-1"})
	if rec.Code != 200 {
		t.Fatalf("chat->resp session key status=%d body=%s", rec.Code, rec.Body.String())
	}
	wantSess := router.SessionPromptCacheKey(cfg.Providers["resp_a"], router.Session{ID: "sess-1", Has: true})
	if got := extractKey(respCap.last()); got != wantSess || !strings.HasPrefix(got, "rtr-pck-") {
		t.Fatalf("session key must win over prefix-hash: got %q want %q", got, wantSess)
	}

	// Precedence 3: prefix-hash key applies when neither client nor session key is present.
	rec = postJSONWithHeaders(t, srv, "/v1/chat/completions", string(c2rSess), nil)
	if rec.Code != 200 {
		t.Fatalf("chat->resp prefix key status=%d body=%s", rec.Code, rec.Body.String())
	}
	pfxKey := extractKey(respCap.last())
	if !strings.HasPrefix(pfxKey, "rtr-pfx-") || len(pfxKey) > 64 {
		t.Fatalf("unexpected prefix key: %q (len=%d)", pfxKey, len(pfxKey))
	}
	if strings.Contains(pfxKey, "SECRET_PHRASE") {
		t.Fatalf("prefix key leaked prompt text: %q", pfxKey)
	}

	// Multi-turn stability via Anthropic -> Chat, plus changed system prompt -> different key, plus provider namespacing.
	anthTurn1, _ := json.Marshal(map[string]any{
		"model":      "gpt-chat-a",
		"max_tokens": 64,
		"system":     longSys,
		"messages":   []any{map[string]any{"role": "user", "content": "turn 1"}},
	})
	anthTurn2, _ := json.Marshal(map[string]any{
		"model":      "gpt-chat-a",
		"max_tokens": 64,
		"system":     longSys,
		"messages": []any{
			map[string]any{"role": "user", "content": "turn 1"},
			map[string]any{"role": "assistant", "content": "reply 1"},
			map[string]any{"role": "user", "content": "turn 2"},
		},
	})
	anthChanged, _ := json.Marshal(map[string]any{
		"model":      "gpt-chat-a",
		"max_tokens": 64,
		"system":     longSys + " changed!",
		"messages":   []any{map[string]any{"role": "user", "content": "turn 1"}},
	})
	anthProvB, _ := json.Marshal(map[string]any{
		"model":      "gpt-chat-b",
		"max_tokens": 64,
		"system":     longSys,
		"messages":   []any{map[string]any{"role": "user", "content": "turn 1"}},
	})

	for _, body := range [][]byte{anthTurn1, anthTurn2, anthChanged, anthProvB} {
		rec := postJSONWithHeaders(t, srv, "/v1/messages", string(body), nil)
		if rec.Code != 200 {
			t.Fatalf("anth->chat status=%d body=%s", rec.Code, rec.Body.String())
		}
	}
	bodies := chatCap.all()
	k1 := extractKey(bodies[0])
	k2 := extractKey(bodies[1])
	kChanged := extractKey(bodies[2])
	kProvB := extractKey(bodies[3])
	if k1 == "" || k1 != k2 {
		t.Fatalf("expected identical key across turns: k1=%q k2=%q", k1, k2)
	}
	if kChanged == "" || kChanged == k1 {
		t.Fatalf("changed system prompt must change key: k1=%q kChanged=%q", k1, kChanged)
	}
	if kProvB == "" || kProvB == k1 {
		t.Fatalf("different provider must namespace key: k1=%q kProvB=%q", k1, kProvB)
	}

	// Unsupported model (gpt-5-chat-latest has supports_prompt_caching=false in LiteLLM snapshot).
	anthUnsup, _ := json.Marshal(map[string]any{
		"model":      "gpt-unsup",
		"max_tokens": 64,
		"system":     longSys,
		"messages":   []any{map[string]any{"role": "user", "content": "turn 1"}},
	})
	rec = postJSONWithHeaders(t, srv, "/v1/messages", string(anthUnsup), nil)
	if rec.Code != 200 {
		t.Fatalf("anth->chat unsup status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := extractKey(chatCap.last()); got != "" {
		t.Fatalf("unsupported model must not receive prompt_cache_key, got %q", got)
	}

	// Gemini -> Chat and Gemini -> Responses also receive prefix-hash keys.
	gemReq, _ := json.Marshal(map[string]any{
		"systemInstruction": map[string]any{"parts": []any{map[string]any{"text": longSys}}},
		"contents":          []any{map[string]any{"role": "user", "parts": []any{map[string]any{"text": "turn 1"}}}},
	})
	rec = postJSONWithHeaders(t, srv, "/v1beta/models/gpt-chat-b:generateContent", string(gemReq), nil)
	if rec.Code != 200 {
		t.Fatalf("gem->chat status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := extractKey(chatCap.last()); !strings.HasPrefix(got, "rtr-pfx-") {
		t.Fatalf("gem->chat missing prefix key: %q", got)
	}
	rec = postJSONWithHeaders(t, srv, "/v1beta/models/gpt-resp-a:generateContent", string(gemReq), nil)
	if rec.Code != 200 {
		t.Fatalf("gem->resp status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := extractKey(respCap.last()); !strings.HasPrefix(got, "rtr-pfx-") {
		t.Fatalf("gem->resp missing prefix key: %q", got)
	}
}

func TestPromptCacheHintsNativePassthroughByteIdenticalAndGeminiOutOfScope(t *testing.T) {
	anthUp, anthCap := newCaptureUpstream(t, pchAnthropicReply)
	chatUp, chatCap := newCaptureUpstream(t, pchChatReply)
	respUp, respCap := newCaptureUpstream(t, pchResponsesReply)
	gemUp, gemCap := newCaptureUpstream(t, pchGeminiReply)

	cfg := loadServerTOML(t, `
[server]
auth_mode = "none"

[providers.anth]
dialect = "anthropic"
base_url = "`+anthUp.URL+`/v1"
api_key = "k"
prompt_cache_hints = true

[providers.chat]
dialect = "openai-chat"
base_url = "`+chatUp.URL+`/v1"
api_key = "k"
prompt_cache_hints = true

[providers.resp]
dialect = "openai-responses"
base_url = "`+respUp.URL+`/v1"
api_key = "k"
prompt_cache_hints = true

[providers.gem]
dialect = "gemini"
base_url = "`+gemUp.URL+`/v1beta"
api_key = "k"
prompt_cache_hints = true

[[models]]
name = "claude-sonnet-4-5"
provider = "anth"
model = "claude-sonnet-4-5"

[[models]]
name = "gpt-4o"
provider = "chat"
model = "gpt-4o"

[[models]]
name = "gpt-4o-resp"
provider = "resp"
model = "gpt-4o-resp"

[[models]]
name = "gemini-2.5-pro"
provider = "gem"
model = "gemini-2.5-pro"
`)
	srv := New(cfg)
	longSys := strings.Repeat("Native passthrough must stay byte-identical. ", 150)

	// Native Anthropic: non-canonical whitespace & key order preserved byte-identically.
	rawAnth := `{"model":  "claude-sonnet-4-5" , "max_tokens": 64, "system": "` + longSys + `", "messages": [{"role":"user","content":"hi"}]}`
	rec := postJSONWithHeaders(t, srv, "/v1/messages", rawAnth, nil)
	if rec.Code != 200 {
		t.Fatalf("native anth status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !bytes.Equal(anthCap.last(), []byte(rawAnth)) {
		t.Fatalf("native Anthropic body mutated:\n got: %s\nwant: %s", anthCap.last(), rawAnth)
	}

	// Native Chat: byte-identical.
	rawChat := `{"model": "gpt-4o",  "messages": [{"role":"system","content":"` + longSys + `"},{"role":"user","content":"hi"}]}`
	rec = postJSONWithHeaders(t, srv, "/v1/chat/completions", rawChat, nil)
	if rec.Code != 200 {
		t.Fatalf("native chat status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !bytes.Equal(chatCap.last(), []byte(rawChat)) {
		t.Fatalf("native Chat body mutated:\n got: %s\nwant: %s", chatCap.last(), rawChat)
	}

	// Native Responses: byte-identical.
	rawResp := `{"model": "gpt-4o-resp",  "instructions": "` + longSys + `", "input": "hi"}`
	rec = postJSONWithHeaders(t, srv, "/v1/responses", rawResp, nil)
	if rec.Code != 200 {
		t.Fatalf("native resp status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !bytes.Equal(respCap.last(), []byte(rawResp)) {
		t.Fatalf("native Responses body mutated:\n got: %s\nwant: %s", respCap.last(), rawResp)
	}

	// Native Gemini: byte-identical.
	rawGem := `{"systemInstruction":  {"parts":[{"text":"` + longSys + `"}]}, "contents":[{"role":"user","parts":[{"text":"hi"}]}]}`
	rec = postJSONWithHeaders(t, srv, "/v1beta/models/gemini-2.5-pro:generateContent", rawGem, nil)
	if rec.Code != 200 {
		t.Fatalf("native gem status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !bytes.Equal(gemCap.last(), []byte(rawGem)) {
		t.Fatalf("native Gemini body mutated:\n got: %s\nwant: %s", gemCap.last(), rawGem)
	}

	// Translated Chat -> Gemini: Gemini destination is out of scope (no cachedContent or cache_control injected).
	chatToGem, _ := json.Marshal(map[string]any{
		"model": "gemini-2.5-pro",
		"messages": []any{
			map[string]any{"role": "system", "content": longSys},
			map[string]any{"role": "user", "content": "hi"},
		},
	})
	rec = postJSONWithHeaders(t, srv, "/v1/chat/completions", string(chatToGem), nil)
	if rec.Code != 200 {
		t.Fatalf("chat->gem status=%d body=%s", rec.Code, rec.Body.String())
	}
	if bytes.Contains(gemCap.last(), []byte("cache_control")) || bytes.Contains(gemCap.last(), []byte("cachedContent")) || bytes.Contains(gemCap.last(), []byte("prompt_cache_key")) {
		t.Fatalf("Gemini destination must not receive cache hints: %s", gemCap.last())
	}
}

func TestPromptCacheHintsTelemetryAndMigration(t *testing.T) {
	anthUp, _ := newCaptureUpstream(t, pchAnthropicReply)
	chatUp, _ := newCaptureUpstream(t, pchChatReply)
	dbPath := filepath.Join(t.TempDir(), "telemetry.db")

	cfg := loadServerTOML(t, `
[server]
auth_mode = "none"

[telemetry]
db_path = "`+dbPath+`"

[providers.anth]
dialect = "anthropic"
base_url = "`+anthUp.URL+`/v1"
api_key = "k"
prompt_cache_hints = true

[providers.chat]
dialect = "openai-chat"
base_url = "`+chatUp.URL+`/v1"
api_key = "k"
prompt_cache_hints = true

[[models]]
name = "sonnet"
provider = "anth"
model = "claude-sonnet-4-5"

[[models]]
name = "gpt-4o"
provider = "chat"
model = "gpt-4o"
`)
	srv := New(cfg)
	defer srv.CloseTelemetry(context.Background())

	longSys := strings.Repeat("Telemetry test system prompt DO_NOT_STORE. ", 150)

	// 1. Chat -> Anthropic (translated, hints applied -> "anthropic_breakpoints")
	b1, _ := json.Marshal(map[string]any{
		"model": "sonnet",
		"messages": []any{
			map[string]any{"role": "system", "content": longSys},
			map[string]any{"role": "user", "content": "hi"},
		},
	})
	if rec := postJSONWithHeaders(t, srv, "/v1/chat/completions", string(b1), nil); rec.Code != 200 {
		t.Fatalf("chat->anth status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 2. Anthropic -> Chat (translated, hints applied -> "openai_prefix_key")
	b2, _ := json.Marshal(map[string]any{
		"model":      "gpt-4o",
		"max_tokens": 64,
		"system":     longSys,
		"messages":   []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if rec := postJSONWithHeaders(t, srv, "/v1/messages", string(b2), nil); rec.Code != 200 {
		t.Fatalf("anth->chat status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 3. Native Chat (passthrough -> "")
	b3, _ := json.Marshal(map[string]any{
		"model": "gpt-4o",
		"messages": []any{
			map[string]any{"role": "system", "content": longSys},
			map[string]any{"role": "user", "content": "hi"},
		},
	})
	if rec := postJSONWithHeaders(t, srv, "/v1/chat/completions", string(b3), nil); rec.Code != 200 {
		t.Fatalf("native chat status=%d body=%s", rec.Code, rec.Body.String())
	}

	if err := srv.Telemetry().Flush(context.Background()); err != nil {
		t.Fatalf("flush: %v", err)
	}

	rows, err := srv.Telemetry().Store().DB().Query(`SELECT ingress, upstream, prompt_cache_hint FROM requests ORDER BY rowid ASC`)
	if err != nil {
		t.Fatalf("query telemetry: %v", err)
	}
	defer rows.Close()
	type row struct{ ingress, upstream, hint string }
	var got []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.ingress, &r.upstream, &r.hint); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(r.hint, "DO_NOT_STORE") || strings.Contains(r.hint, "rtr-pfx-") {
			t.Fatalf("telemetry prompt_cache_hint leaked raw text or hash: %q", r.hint)
		}
		got = append(got, r)
	}
	want := []row{
		{"openai-chat", "anthropic", "anthropic_breakpoints"},
		{"anthropic", "openai-chat", "openai_prefix_key"},
		{"openai-chat", "openai-chat", ""},
	}
	if len(got) != len(want) {
		t.Fatalf("rows = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("row[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}

	// Verify OpenStore migrates a pre-existing DB lacking prompt_cache_hint via ensureColumn.
	legacyPath := filepath.Join(t.TempDir(), "legacy.db")
	rawDB, err := sql.Open("sqlite", legacyPath)
	if err != nil {
		t.Fatal(err)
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
		params_applied TEXT NOT NULL DEFAULT '',
		routing_ms INTEGER NOT NULL DEFAULT 0, connect_ms INTEGER NOT NULL DEFAULT 0,
		ttft_ms INTEGER NOT NULL DEFAULT 0, duration_ms INTEGER NOT NULL DEFAULT 0,
		input_tokens INTEGER NOT NULL DEFAULT 0, cache_read_tokens INTEGER NOT NULL DEFAULT 0,
		cache_write_tokens INTEGER NOT NULL DEFAULT 0, output_tokens INTEGER NOT NULL DEFAULT 0,
		reasoning_tokens INTEGER NOT NULL DEFAULT 0, cost_usd REAL NOT NULL DEFAULT 0.0
	)`)
	if err != nil {
		t.Fatal(err)
	}
	_ = rawDB.Close()

	st, err := telemetry.OpenStore(legacyPath)
	if err != nil {
		t.Fatalf("OpenStore on legacy DB: %v", err)
	}
	defer st.Close()
	var dummy string
	if err := st.DB().QueryRow(`SELECT prompt_cache_hint FROM requests LIMIT 0`).Scan(&dummy); err != nil && err != sql.ErrNoRows {
		t.Fatalf("prompt_cache_hint column missing after migration: %v", err)
	}
}
