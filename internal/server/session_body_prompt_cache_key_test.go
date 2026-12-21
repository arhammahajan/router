package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/router"
)

func bodyCacheKeyCfg(t *testing.T, extraServer string) *config.Config {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	dir := t.TempDir()
	p := filepath.Join(dir, "router.toml")
	body := `
[server]
auth_mode = "none"
allow_dynamic_routes = false
max_generations = 8
` + extraServer + `

[retry]
max_attempts = 1

[providers.resp_on]
dialect = "openai-responses"
base_url = "http://127.0.0.1:9"
api_key = "resp-secret"
session_header = "session_id"
session_body_prompt_cache_key = true

[providers.resp_off]
dialect = "openai-responses"
base_url = "http://127.0.0.1:9"
api_key = "resp-secret"
session_header = "session_id"

[providers.resp_fallback_on]
dialect = "openai-responses"
base_url = "http://127.0.0.1:9"
api_key = "resp-secret"
session_header = "x-session-out"
session_prompt_cache_key = true
session_body_prompt_cache_key = true

[providers.resp_fallback_only]
dialect = "openai-responses"
base_url = "http://127.0.0.1:9"
api_key = "resp-secret"
session_header = "x-session-out"
session_prompt_cache_key = true

[providers.chat_on]
dialect = "openai-chat"
base_url = "http://127.0.0.1:9"
api_key = "chat-secret"
session_header = "x-session-out"
session_body_prompt_cache_key = true

[providers.chat_off]
dialect = "openai-chat"
base_url = "http://127.0.0.1:9"
api_key = "chat-secret"
session_header = "x-session-out"

[providers.anth_on]
dialect = "anthropic"
base_url = "http://127.0.0.1:9"
api_key = "anth-secret"
session_header = "x-session-out"
session_body_prompt_cache_key = true

[providers.gem_on]
dialect = "gemini"
base_url = "http://127.0.0.1:9"
api_key = "gem-secret"
session_header = "x-session-out"
session_body_prompt_cache_key = true

[[models]]
name = "resp-on"
provider = "resp_on"
model = "resp-on"

[[models]]
name = "resp-off"
provider = "resp_off"
model = "resp-off"

[[models]]
name = "resp-fb-on"
provider = "resp_fallback_on"
model = "resp-fb-on"

[[models]]
name = "resp-fb-only"
provider = "resp_fallback_only"
model = "resp-fb-only"

[[models]]
name = "chat-on"
provider = "chat_on"
model = "chat-on"

[[models]]
name = "chat-off"
provider = "chat_off"
model = "chat-off"

[[models]]
name = "anth-on"
provider = "anth_on"
model = "anth-on"

[[models]]
name = "anth-override-resp"
provider = "anth_on"
model = "anth-override-resp"
dialect = "openai-responses"

[[models]]
name = "gem-on"
provider = "gem_on"
model = "gem-on"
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

func mockResponsesOK(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"id":"resp_1","object":"response","status":"completed","model":"up","output":[{"type":"message","id":"msg_1","status":"completed","role":"assistant","content":[{"type":"output_text","text":"ok","annotations":[]}]}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`))
}

func mockChatOK(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"id":"chatcmpl-1","object":"chat.completion","created":1,"model":"up","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
}

func mockAnthropicOK(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","model":"up","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`))
}

func decodeBodyMap(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil {
		t.Fatalf("unmarshal upstream body %q: %v", body, err)
	}
	return obj
}

func TestSessionBodyPromptCacheKeyAnthropicToResponses(t *testing.T) {
	cfg := bodyCacheKeyCfg(t, "")
	h := newSessHarness(t, cfg)
	h.handler = mockResponsesOK

	sessID := "cc-session-abc-123"
	wantKey := router.SessionPromptCacheKey(cfg.Providers["resp_on"], router.Session{ID: sessID, Has: true})
	if wantKey == "" || len(wantKey) > 64 || strings.Contains(wantKey, sessID) {
		t.Fatalf("unexpected derived key %q", wantKey)
	}

	// Enabled: emits both session_id header and hashed prompt_cache_key in body.
	status, data := doReq(t, http.MethodPost, h.router.URL+"/v1/messages",
		`{"model":"resp-on","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`,
		http.Header{"X-Claude-Code-Session-Id": {sessID}})
	if status != 200 {
		t.Fatalf("enabled status=%d body=%s", status, data)
	}
	if got := h.lastHdr.Get("Session_id"); got != sessID {
		t.Fatalf("session_id header = %q, want %q", got, sessID)
	}
	obj := decodeBodyMap(t, h.lastBody)
	if got := obj["prompt_cache_key"]; got != wantKey {
		t.Fatalf("prompt_cache_key = %v, want %q (body=%s)", got, wantKey, h.lastBody)
	}

	// Second turn with the same session produces the identical prompt_cache_key.
	status, data = doReq(t, http.MethodPost, h.router.URL+"/v1/messages",
		`{"model":"resp-on","max_tokens":16,"messages":[{"role":"user","content":"turn 2"}]}`,
		http.Header{"X-Claude-Code-Session-Id": {sessID}})
	if status != 200 {
		t.Fatalf("turn2 status=%d body=%s", status, data)
	}
	if got := decodeBodyMap(t, h.lastBody)["prompt_cache_key"]; got != wantKey {
		t.Fatalf("turn2 prompt_cache_key = %v, want %q", got, wantKey)
	}

	// Disabled: emits header only, no prompt_cache_key in body.
	status, data = doReq(t, http.MethodPost, h.router.URL+"/v1/messages",
		`{"model":"resp-off","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`,
		http.Header{"X-Claude-Code-Session-Id": {sessID}})
	if status != 200 {
		t.Fatalf("disabled status=%d body=%s", status, data)
	}
	if got := h.lastHdr.Get("Session_id"); got != sessID {
		t.Fatalf("disabled header = %q, want %q", got, sessID)
	}
	if _, ok := decodeBodyMap(t, h.lastBody)["prompt_cache_key"]; ok {
		t.Fatalf("disabled must not emit prompt_cache_key: %s", h.lastBody)
	}

	// No session selected (omit): no prompt_cache_key in body.
	status, data = doReq(t, http.MethodPost, h.router.URL+"/v1/messages",
		`{"model":"resp-on","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if status != 200 {
		t.Fatalf("no-session status=%d body=%s", status, data)
	}
	if _, ok := decodeBodyMap(t, h.lastBody)["prompt_cache_key"]; ok {
		t.Fatalf("no session must not emit prompt_cache_key: %s", h.lastBody)
	}
}

func TestSessionBodyPromptCacheKeyAnthropicToChat(t *testing.T) {
	cfg := bodyCacheKeyCfg(t, "")
	h := newSessHarness(t, cfg)
	h.handler = mockChatOK

	sessID := "cc-chat-sess-9"
	wantKey := router.SessionPromptCacheKey(cfg.Providers["chat_on"], router.Session{ID: sessID, Has: true})

	// Enabled -> prompt_cache_key set in Chat body.
	status, data := doReq(t, http.MethodPost, h.router.URL+"/v1/messages",
		`{"model":"chat-on","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`,
		http.Header{"X-Claude-Code-Session-Id": {sessID}})
	if status != 200 {
		t.Fatalf("enabled status=%d body=%s", status, data)
	}
	if got := h.lastHdr.Get("X-Session-Out"); got != sessID {
		t.Fatalf("header = %q, want %q", got, sessID)
	}
	if got := decodeBodyMap(t, h.lastBody)["prompt_cache_key"]; got != wantKey {
		t.Fatalf("prompt_cache_key = %v, want %q", got, wantKey)
	}

	// Disabled -> no prompt_cache_key.
	status, data = doReq(t, http.MethodPost, h.router.URL+"/v1/messages",
		`{"model":"chat-off","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`,
		http.Header{"X-Claude-Code-Session-Id": {sessID}})
	if status != 200 {
		t.Fatalf("disabled status=%d body=%s", status, data)
	}
	if _, ok := decodeBodyMap(t, h.lastBody)["prompt_cache_key"]; ok {
		t.Fatalf("disabled must not emit prompt_cache_key: %s", h.lastBody)
	}
}

func TestSessionBodyPromptCacheKeyClientWinsChatAndResponses(t *testing.T) {
	cfg := bodyCacheKeyCfg(t, "")
	h := newSessHarness(t, cfg)

	// 1) Chat -> Responses: no client key -> derived key; client key -> client key wins.
	h.handler = mockResponsesOK
	wantRespKey := router.SessionPromptCacheKey(cfg.Providers["resp_on"], router.Session{ID: "s-chat", Has: true})

	status, data := doReq(t, http.MethodPost, h.router.URL+"/v1/chat/completions",
		`{"model":"resp-on","messages":[{"role":"user","content":"hi"}]}`,
		http.Header{"Session-Id": {"s-chat"}})
	if status != 200 {
		t.Fatalf("chat->resp derived status=%d body=%s", status, data)
	}
	if got := decodeBodyMap(t, h.lastBody)["prompt_cache_key"]; got != wantRespKey {
		t.Fatalf("chat->resp derived prompt_cache_key = %v, want %q", got, wantRespKey)
	}

	status, data = doReq(t, http.MethodPost, h.router.URL+"/v1/chat/completions",
		`{"model":"resp-on","messages":[{"role":"user","content":"hi"}],"prompt_cache_key":"client-explicit-key"}`,
		http.Header{"Session-Id": {"s-chat"}})
	if status != 200 {
		t.Fatalf("chat->resp client wins status=%d body=%s", status, data)
	}
	if got := decodeBodyMap(t, h.lastBody)["prompt_cache_key"]; got != "client-explicit-key" {
		t.Fatalf("existing client prompt_cache_key must win on Chat->Responses, got %v", got)
	}
	if got := h.lastHdr.Get("Session_id"); got != "s-chat" {
		t.Fatalf("session header still emitted: %q", got)
	}

	// 2) Responses -> Chat: no client key -> derived key; client key -> client key wins.
	h.handler = mockChatOK
	wantChatKey := router.SessionPromptCacheKey(cfg.Providers["chat_on"], router.Session{ID: "s-resp", Has: true})

	status, data = doReq(t, http.MethodPost, h.router.URL+"/v1/responses",
		`{"model":"chat-on","input":"hi"}`,
		http.Header{"Session-Id": {"s-resp"}})
	if status != 200 {
		t.Fatalf("resp->chat derived status=%d body=%s", status, data)
	}
	if got := decodeBodyMap(t, h.lastBody)["prompt_cache_key"]; got != wantChatKey {
		t.Fatalf("resp->chat derived prompt_cache_key = %v, want %q", got, wantChatKey)
	}

	status, data = doReq(t, http.MethodPost, h.router.URL+"/v1/responses",
		`{"model":"chat-on","input":"hi","prompt_cache_key":"client-resp-key"}`,
		http.Header{"Session-Id": {"s-resp"}})
	if status != 200 {
		t.Fatalf("resp->chat client wins status=%d body=%s", status, data)
	}
	if got := decodeBodyMap(t, h.lastBody)["prompt_cache_key"]; got != "client-resp-key" {
		t.Fatalf("existing client prompt_cache_key must win on Responses->Chat, got %v", got)
	}
	if got := h.lastHdr.Get("X-Session-Out"); got != "s-resp" {
		t.Fatalf("session header still emitted: %q", got)
	}
}

func TestSessionBodyPromptCacheKeyWithBodyFallbackConsumption(t *testing.T) {
	cfg := bodyCacheKeyCfg(t, "")
	h := newSessHarness(t, cfg)
	h.handler = mockResponsesOK

	// session_prompt_cache_key=true, session_body_prompt_cache_key=false:
	// translated body consumes prompt_cache_key and does NOT emit it back.
	status, data := doReq(t, http.MethodPost, h.router.URL+"/v1/chat/completions",
		`{"model":"resp-fb-only","messages":[{"role":"user","content":"hi"}],"prompt_cache_key":"fb-sess-1"}`, nil)
	if status != 200 {
		t.Fatalf("fallback-only status=%d body=%s", status, data)
	}
	if got := h.lastHdr.Get("X-Session-Out"); got != "fb-sess-1" {
		t.Fatalf("fallback-only header = %q, want fb-sess-1", got)
	}
	if _, ok := decodeBodyMap(t, h.lastBody)["prompt_cache_key"]; ok {
		t.Fatalf("fallback-only must consume prompt_cache_key without emitting: %s", h.lastBody)
	}

	// session_prompt_cache_key=true, session_body_prompt_cache_key=true:
	// translated body consumes inbound prompt_cache_key as session source and
	// emits the derived key from the selected session.
	wantKey := router.SessionPromptCacheKey(cfg.Providers["resp_fallback_on"], router.Session{ID: "fb-sess-2", Has: true})
	status, data = doReq(t, http.MethodPost, h.router.URL+"/v1/messages",
		`{"model":"resp-fb-on","max_tokens":16,"messages":[{"role":"user","content":"hi"}],"prompt_cache_key":"fb-sess-2"}`, nil)
	if status != 200 {
		t.Fatalf("fallback+body status=%d body=%s", status, data)
	}
	if got := h.lastHdr.Get("X-Session-Out"); got != "fb-sess-2" {
		t.Fatalf("fallback+body header = %q, want fb-sess-2", got)
	}
	if got := decodeBodyMap(t, h.lastBody)["prompt_cache_key"]; got != wantKey {
		t.Fatalf("fallback+body prompt_cache_key = %v, want %q", got, wantKey)
	}
}

func TestSessionBodyPromptCacheKeyGeminiIngressAndCompatHash(t *testing.T) {
	cfg := bodyCacheKeyCfg(t, "bearer_session_compat = true")
	h := newSessHarness(t, cfg)

	// Gemini -> Responses with bearer_session_compat sessionId (72-char agy-acp-* hash):
	// derived prompt_cache_key stays <= 64 chars.
	h.handler = mockResponsesOK
	status, data := doReq(t, http.MethodPost, h.router.URL+"/v1beta/models/resp-on:generateContent",
		`{"sessionId":"gemini-long-conversation-id","contents":[{"role":"user","parts":[{"text":"hi"}]}]}`, nil)
	if status != 200 {
		t.Fatalf("gemini->resp status=%d body=%s", status, data)
	}
	hdrSess := h.lastHdr.Get("Session_id")
	if !strings.HasPrefix(hdrSess, "agy-acp-") || len(hdrSess) != 72 {
		t.Fatalf("expected 72-char agy-acp-* session header, got %q (len %d)", hdrSess, len(hdrSess))
	}
	wantRespKey := router.SessionPromptCacheKey(cfg.Providers["resp_on"], router.Session{ID: hdrSess, Has: true})
	gotKey, _ := decodeBodyMap(t, h.lastBody)["prompt_cache_key"].(string)
	if gotKey != wantRespKey || len(gotKey) > 64 {
		t.Fatalf("gemini->resp prompt_cache_key = %q (len %d), want %q", gotKey, len(gotKey), wantRespKey)
	}

	// Gemini -> Chat with header session.
	h.handler = mockChatOK
	wantChatKey := router.SessionPromptCacheKey(cfg.Providers["chat_on"], router.Session{ID: "gem-s1", Has: true})
	status, data = doReq(t, http.MethodPost, h.router.URL+"/v1beta/models/chat-on:generateContent",
		`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`,
		http.Header{"Session-Id": {"gem-s1"}})
	if status != 200 {
		t.Fatalf("gemini->chat status=%d body=%s", status, data)
	}
	if got := decodeBodyMap(t, h.lastBody)["prompt_cache_key"]; got != wantChatKey {
		t.Fatalf("gemini->chat prompt_cache_key = %v, want %q", got, wantChatKey)
	}
}

func TestSessionBodyPromptCacheKeyNonOpenAIDestinationAndOverride(t *testing.T) {
	cfg := bodyCacheKeyCfg(t, "")
	h := newSessHarness(t, cfg)

	// Chat -> Anthropic with session_body_prompt_cache_key=true: Anthropic does not
	// support prompt_cache_key, so the field must not be added.
	h.handler = mockAnthropicOK
	status, data := doReq(t, http.MethodPost, h.router.URL+"/v1/chat/completions",
		`{"model":"anth-on","messages":[{"role":"user","content":"hi"}]}`,
		http.Header{"Session-Id": {"s-anth"}})
	if status != 200 {
		t.Fatalf("chat->anth status=%d body=%s", status, data)
	}
	if _, ok := decodeBodyMap(t, h.lastBody)["prompt_cache_key"]; ok {
		t.Fatalf("anthropic destination must not receive prompt_cache_key: %s", h.lastBody)
	}

	// Route dialect override on the same Anthropic provider -> openai-responses:
	// translated Anthropic -> Responses route DOES emit prompt_cache_key.
	h.handler = mockResponsesOK
	wantKey := router.SessionPromptCacheKey(cfg.Providers["anth_on"], router.Session{ID: "s-override", Has: true})
	status, data = doReq(t, http.MethodPost, h.router.URL+"/v1/messages",
		`{"model":"anth-override-resp","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`,
		http.Header{"X-Claude-Code-Session-Id": {"s-override"}})
	if status != 200 {
		t.Fatalf("override status=%d body=%s", status, data)
	}
	if got := decodeBodyMap(t, h.lastBody)["prompt_cache_key"]; got != wantKey {
		t.Fatalf("override prompt_cache_key = %v, want %q", got, wantKey)
	}
}

func TestSessionBodyPromptCacheKeyNativeByteIdentical(t *testing.T) {
	cfg := bodyCacheKeyCfg(t, "")
	h := newSessHarness(t, cfg)

	cases := []struct {
		name string
		path string
		body string
	}{
		{
			name: "native-chat",
			path: "/v1/chat/completions",
			body: `{  "model" : "chat-on" , "messages":[{"role":"user","content":"hi"}], "mystery": {"big": 9007199254740993} }`,
		},
		{
			name: "native-responses",
			path: "/v1/responses",
			body: `{  "model" : "resp-on" , "input": "hi", "mystery": {"big": 9007199254740993} }`,
		},
		{
			name: "native-anthropic",
			path: "/v1/messages",
			body: `{  "model" : "anth-on" , "max_tokens": 8, "messages":[{"role":"user","content":"hi"}], "mystery": {"big": 9007199254740993} }`,
		},
		{
			name: "native-gemini",
			path: "/v1beta/models/gem-on:generateContent",
			body: `{  "contents": [{"parts":[{"text":"hi"}]}], "mystery": {"big": 9007199254740993} }`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, data := doReq(t, http.MethodPost, h.router.URL+tc.path, tc.body,
				http.Header{"X-Claude-Code-Session-Id": {"native-sess-1"}})
			if status != 200 {
				t.Fatalf("%s status=%d body=%s", tc.name, status, data)
			}
			if !bytes.Equal(h.lastBody, []byte(tc.body)) {
				t.Fatalf("%s native body mutated:\n got: %q\nwant: %q", tc.name, h.lastBody, tc.body)
			}
		})
	}
}

func TestSessionBodyPromptCacheKeyRetryStable(t *testing.T) {
	cfg := bodyCacheKeyCfg(t, "")
	cfg.Retry.MaxAttempts = 2
	cfg.Retry.Statuses = []int{503}
	h := newSessHarness(t, cfg)

	var seenBodies [][]byte
	first := true
	h.handler = func(w http.ResponseWriter, r *http.Request) {
		seenBodies = append(seenBodies, append([]byte(nil), h.lastBody...))
		if first {
			first = false
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(503)
			_, _ = w.Write([]byte(`{}`))
			return
		}
		mockResponsesOK(w, r)
	}

	wantKey := router.SessionPromptCacheKey(cfg.Providers["resp_on"], router.Session{ID: "retry-sess-1", Has: true})
	status, data := doReq(t, http.MethodPost, h.router.URL+"/v1/messages",
		`{"model":"resp-on","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`,
		http.Header{"X-Claude-Code-Session-Id": {"retry-sess-1"}})
	if status != 200 {
		t.Fatalf("retry status=%d body=%s", status, data)
	}
	if len(seenBodies) != 2 {
		t.Fatalf("want 2 attempts, got %d", len(seenBodies))
	}
	for i, b := range seenBodies {
		if got := decodeBodyMap(t, b)["prompt_cache_key"]; got != wantKey {
			t.Fatalf("attempt %d prompt_cache_key = %v, want %q", i, got, wantKey)
		}
	}
}
