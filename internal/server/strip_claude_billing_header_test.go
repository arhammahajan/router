package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestStripClaudeBillingHeaderTranslatedAndNativePassthrough(t *testing.T) {
	chatUp, chatCap := newCaptureUpstream(t, pchChatReply)
	respUp, respCap := newCaptureUpstream(t, pchResponsesReply)
	gemUp, gemCap := newCaptureUpstream(t, pchGeminiReply)
	anthUp, anthCap := newCaptureUpstream(t, pchAnthropicReply)

	cfg := loadServerTOML(t, `
[server]
auth_mode = "none"

[providers.chat_strict]
dialect = "openai-chat"
base_url = "`+chatUp.URL+`/v1"
api_key = "k"
compatibility = "strict"

[providers.chat_lossy]
dialect = "openai-chat"
base_url = "`+chatUp.URL+`/v1"
api_key = "k"
compatibility = "lossy"

[providers.chat_keep]
dialect = "openai-chat"
base_url = "`+chatUp.URL+`/v1"
api_key = "k"
strip_claude_billing_header = false

[providers.resp_strict]
dialect = "openai-responses"
base_url = "`+respUp.URL+`/v1"
api_key = "k"
compatibility = "strict"

[providers.gem_strict]
dialect = "gemini"
base_url = "`+gemUp.URL+`/v1beta"
api_key = "k"
compatibility = "strict"

[providers.anth_native]
dialect = "anthropic"
base_url = "`+anthUp.URL+`/v1"
api_key = "k"
strip_claude_billing_header = true

[[models]]
name = "to-chat-strict"
provider = "chat_strict"
model = "up-chat"

[[models]]
name = "to-chat-lossy"
provider = "chat_lossy"
model = "up-chat"

[[models]]
name = "to-chat-route-off"
provider = "chat_strict"
model = "up-chat"
strip_claude_billing_header = false

[[models]]
name = "to-chat-prov-off"
provider = "chat_keep"
model = "up-chat"

[[models]]
name = "to-chat-route-on"
provider = "chat_keep"
model = "up-chat"
strip_claude_billing_header = true

[[models]]
name = "to-resp-strict"
provider = "resp_strict"
model = "up-resp"

[[models]]
name = "to-gem-strict"
provider = "gem_strict"
model = "up-gem"

[[models]]
name = "native-anth"
provider = "anth_native"
model = "native-anth"
`)
	srv := New(cfg)

	const billing = "x-anthropic-billing-header: cc_version=2.1.353.7ba; cc_entrypoint=sdk-cli;"
	const sysPrompt = "You are a concise engineering assistant."

	mkMulti := func(model string) string {
		return `{"model":"` + model + `","max_tokens":64,"system":[{"type":"text","text":"` + billing + `"},{"type":"text","text":"` + sysPrompt + `"}],"messages":[{"role":"user","content":"hello"}]}`
	}
	mkSingle := func(model string) string {
		return `{"model":"` + model + `","max_tokens":64,"system":[{"type":"text","text":"` + billing + `"}],"messages":[{"role":"user","content":"hello"}]}`
	}

	// 1. Anthropic -> Chat (strict & lossy) strips system[0] with no loss header.
	for _, route := range []string{"to-chat-strict", "to-chat-lossy", "to-chat-route-on"} {
		rec := postJSONWithHeaders(t, srv, "/v1/messages", mkMulti(route), nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status=%d body=%s", route, rec.Code, rec.Body.String())
		}
		if lh := rec.Header().Get("X-Model-Router-Loss"); lh != "" {
			t.Fatalf("%s unexpected loss header %q", route, lh)
		}
		var up struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(chatCap.last(), &up); err != nil {
			t.Fatal(err)
		}
		if len(up.Messages) != 2 || up.Messages[0].Role != "system" || up.Messages[0].Content != sysPrompt {
			t.Fatalf("%s upstream chat messages = %+v, want system=%q", route, up.Messages, sysPrompt)
		}
	}

	// 2. Single-block billing header -> Chat omits system message completely.
	rec := postJSONWithHeaders(t, srv, "/v1/messages", mkSingle("to-chat-strict"), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("single chat status=%d body=%s", rec.Code, rec.Body.String())
	}
	var chatSingle struct {
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(chatCap.last(), &chatSingle); err != nil {
		t.Fatal(err)
	}
	if len(chatSingle.Messages) != 1 || chatSingle.Messages[0].Role != "user" {
		t.Fatalf("single billing header should omit system message, got %+v", chatSingle.Messages)
	}

	// 3. Provider=false and route=false preserve system[0] verbatim.
	for _, route := range []string{"to-chat-prov-off", "to-chat-route-off"} {
		rec := postJSONWithHeaders(t, srv, "/v1/messages", mkMulti(route), nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status=%d body=%s", route, rec.Code, rec.Body.String())
		}
		var up struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(chatCap.last(), &up); err != nil {
			t.Fatal(err)
		}
		want := billing + sysPrompt
		if len(up.Messages) != 2 || up.Messages[0].Role != "system" || up.Messages[0].Content != want {
			t.Fatalf("%s should preserve billing header verbatim, got %+v", route, up.Messages)
		}
	}

	// 4. Anthropic -> Responses strips multi-block and omits single-block.
	rec = postJSONWithHeaders(t, srv, "/v1/messages", mkMulti("to-resp-strict"), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("resp multi status=%d body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(string(respCap.last()), "x-anthropic-billing-header") {
		t.Fatalf("responses multi body leaked billing header: %s", respCap.last())
	}
	if !strings.Contains(string(respCap.last()), sysPrompt) {
		t.Fatalf("responses multi body missing real system prompt: %s", respCap.last())
	}
	rec = postJSONWithHeaders(t, srv, "/v1/messages", mkSingle("to-resp-strict"), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("resp single status=%d body=%s", rec.Code, rec.Body.String())
	}
	var respSingle map[string]any
	if err := json.Unmarshal(respCap.last(), &respSingle); err != nil {
		t.Fatal(err)
	}
	if _, hasInst := respSingle["instructions"]; hasInst {
		t.Fatalf("responses single billing header must omit instructions, got %s", respCap.last())
	}
	if items, _ := respSingle["input"].([]any); len(items) != 1 {
		t.Fatalf("responses single billing header must omit system input item, got %s", respCap.last())
	}
	if strings.Contains(string(respCap.last()), "x-anthropic-billing-header") {
		t.Fatalf("responses single leaked billing header: %s", respCap.last())
	}

	// 5. Anthropic -> Gemini strips multi-block and omits single-block.
	rec = postJSONWithHeaders(t, srv, "/v1/messages", mkMulti("to-gem-strict"), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("gemini multi status=%d body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(string(gemCap.last()), "x-anthropic-billing-header") {
		t.Fatalf("gemini multi body leaked billing header: %s", gemCap.last())
	}
	if !strings.Contains(string(gemCap.last()), sysPrompt) {
		t.Fatalf("gemini multi body missing real system prompt: %s", gemCap.last())
	}
	rec = postJSONWithHeaders(t, srv, "/v1/messages", mkSingle("to-gem-strict"), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("gemini single status=%d body=%s", rec.Code, rec.Body.String())
	}
	var gemSingle map[string]any
	if err := json.Unmarshal(gemCap.last(), &gemSingle); err != nil {
		t.Fatal(err)
	}
	if _, hasSI := gemSingle["systemInstruction"]; hasSI {
		t.Fatalf("gemini single billing header must omit systemInstruction, got %s", gemCap.last())
	}

	// 6. Native Anthropic -> Anthropic passthrough MUST stay 100% byte-identical.
	nativeReq := mkMulti("native-anth")
	rec = postJSONWithHeaders(t, srv, "/v1/messages", nativeReq, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("native anthropic status=%d body=%s", rec.Code, rec.Body.String())
	}
	if string(anthCap.last()) != nativeReq {
		t.Fatalf("native Anthropic passthrough was modified:\ngot:  %s\nwant: %s", anthCap.last(), nativeReq)
	}
}

func TestStripClaudeBillingHeaderPreservesSubagentRoutingRule(t *testing.T) {
	mainUp, mainCap := newCaptureUpstream(t, pchChatReply)
	subUp, subCap := newCaptureUpstream(t, pchChatReply)

	cfg := loadServerTOML(t, `
[server]
auth_mode = "none"

[providers.main_chat]
dialect = "openai-chat"
base_url = "`+mainUp.URL+`/v1"
api_key = "k"

[providers.sub_chat]
dialect = "openai-chat"
base_url = "`+subUp.URL+`/v1"
api_key = "k"

[[models]]
name = "claude-sonnet-4-5"
provider = "main_chat"
model = "main-model"

[[models]]
name = "subagent-fast"
provider = "sub_chat"
model = "fast-model"

[[routing.rules]]
name = "route-cc-subagent"
models = ["claude-sonnet-4-5"]
target = "subagent-fast"
[routing.rules.match]
claude_code_subagent = true
`)
	srv := New(cfg)

	subagentBody := `{"model":"claude-sonnet-4-5","max_tokens":64,"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.353.d7b; cc_entrypoint=sdk-cli; cc_is_subagent=true;"},{"type":"text","text":"You are a subagent."}],"messages":[{"role":"user","content":"find files"}]}`
	rec := postJSONWithHeaders(t, srv, "/v1/messages", subagentBody, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("subagent status=%d body=%s", rec.Code, rec.Body.String())
	}
	if len(mainCap.all()) != 0 {
		t.Fatalf("expected subagent rule to route away from main_chat, got %d requests", len(mainCap.all()))
	}
	if len(subCap.all()) != 1 {
		t.Fatalf("expected sub_chat to receive 1 request, got %d", len(subCap.all()))
	}
	if got := rec.Header().Get("X-Model-Router-Route"); got != "route-cc-subagent" {
		t.Fatalf("X-Model-Router-Route = %q, want route-cc-subagent", got)
	}
	var up struct {
		Model    string `json:"model"`
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(subCap.last(), &up); err != nil {
		t.Fatal(err)
	}
	if up.Model != "fast-model" {
		t.Fatalf("upstream model = %q, want fast-model", up.Model)
	}
	if len(up.Messages) != 2 || up.Messages[0].Role != "system" || up.Messages[0].Content != "You are a subagent." {
		t.Fatalf("subagent upstream should have billing header stripped after routing, got %+v", up.Messages)
	}
}

func TestStripClaudeBillingHeaderStabilizesOpenAIPromptCacheKey(t *testing.T) {
	chatUp, chatCap := newCaptureUpstream(t, pchChatReply)
	respUp, respCap := newCaptureUpstream(t, pchResponsesReply)

	cfg := loadServerTOML(t, `
[server]
auth_mode = "none"

[providers.chat_strip]
dialect = "openai-chat"
base_url = "`+chatUp.URL+`/v1"
api_key = "k"
prompt_cache_hints = true

[providers.chat_keep]
dialect = "openai-chat"
base_url = "`+chatUp.URL+`/v1"
api_key = "k"
prompt_cache_hints = true
strip_claude_billing_header = false

[providers.resp_strip]
dialect = "openai-responses"
base_url = "`+respUp.URL+`/v1"
api_key = "k"
prompt_cache_hints = true

[[models]]
name = "chat-strip"
provider = "chat_strip"
model = "gpt-4o"

[[models]]
name = "chat-keep"
provider = "chat_keep"
model = "gpt-4o"

[[models]]
name = "resp-strip"
provider = "resp_strip"
model = "gpt-5"
`)
	srv := New(cfg)

	// >1024 tokens (~5200 bytes) so ApplyOpenAIPromptCacheHint activates.
	longSystem := strings.Repeat("You are an expert systems programmer working on a router codebase. ", 80)

	turn1 := func(model string) string {
		return `{"model":"` + model + `","max_tokens":64,"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.353.7ba; cc_turn_index=1; cch=aaa;"},{"type":"text","text":"` + longSystem + `"}],"messages":[{"role":"user","content":"Question one"}]}`
	}
	turn2 := func(model string) string {
		return `{"model":"` + model + `","max_tokens":64,"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.353.e71; cc_turn_index=2; cch=bbb;"},{"type":"text","text":"` + longSystem + `"}],"messages":[{"role":"user","content":"Question one"},{"role":"assistant","content":"Answer one"},{"role":"user","content":"Follow-up two"}]}`
	}

	extractChatKeyAndSys := func(raw []byte) (string, string) {
		var body struct {
			PromptCacheKey string `json:"prompt_cache_key"`
			Messages       []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatal(err)
		}
		sys := ""
		if len(body.Messages) > 0 && body.Messages[0].Role == "system" {
			sys = body.Messages[0].Content
		}
		return body.PromptCacheKey, sys
	}

	// Anthropic -> Chat (strip enabled): identical system prompt & identical prompt_cache_key.
	if rec := postJSONWithHeaders(t, srv, "/v1/messages", turn1("chat-strip"), nil); rec.Code != 200 {
		t.Fatalf("chat turn1 status=%d body=%s", rec.Code, rec.Body.String())
	}
	k1, s1 := extractChatKeyAndSys(chatCap.last())
	if rec := postJSONWithHeaders(t, srv, "/v1/messages", turn2("chat-strip"), nil); rec.Code != 200 {
		t.Fatalf("chat turn2 status=%d body=%s", rec.Code, rec.Body.String())
	}
	k2, s2 := extractChatKeyAndSys(chatCap.last())

	if !strings.HasPrefix(k1, "rtr-pfx-") {
		t.Fatalf("expected prefix-hash prompt_cache_key, got %q", k1)
	}
	if s1 != longSystem || s2 != longSystem {
		t.Fatalf("stripped system prompt mismatch: len(s1)=%d len(s2)=%d want=%d", len(s1), len(s2), len(longSystem))
	}
	if k1 != k2 {
		t.Fatalf("prompt_cache_key changed across turns despite stripping: turn1=%q turn2=%q", k1, k2)
	}

	// Control check: when strip_claude_billing_header = false, the mutating header breaks the key.
	if rec := postJSONWithHeaders(t, srv, "/v1/messages", turn1("chat-keep"), nil); rec.Code != 200 {
		t.Fatalf("chat-keep turn1 status=%d body=%s", rec.Code, rec.Body.String())
	}
	kk1, _ := extractChatKeyAndSys(chatCap.last())
	if rec := postJSONWithHeaders(t, srv, "/v1/messages", turn2("chat-keep"), nil); rec.Code != 200 {
		t.Fatalf("chat-keep turn2 status=%d body=%s", rec.Code, rec.Body.String())
	}
	kk2, _ := extractChatKeyAndSys(chatCap.last())
	if !strings.HasPrefix(kk1, "rtr-pfx-") || !strings.HasPrefix(kk2, "rtr-pfx-") {
		t.Fatalf("expected prefix-hash keys for chat-keep, got %q / %q", kk1, kk2)
	}
	if kk1 == kk2 {
		t.Fatalf("expected mutating unstripped billing header to change prompt_cache_key, both=%q", kk1)
	}

	// Anthropic -> Responses (strip enabled): identical system prompt & identical prompt_cache_key.
	if rec := postJSONWithHeaders(t, srv, "/v1/messages", turn1("resp-strip"), nil); rec.Code != 200 {
		t.Fatalf("resp turn1 status=%d body=%s", rec.Code, rec.Body.String())
	}
	var r1 map[string]any
	if err := json.Unmarshal(respCap.last(), &r1); err != nil {
		t.Fatal(err)
	}
	if rec := postJSONWithHeaders(t, srv, "/v1/messages", turn2("resp-strip"), nil); rec.Code != 200 {
		t.Fatalf("resp turn2 status=%d body=%s", rec.Code, rec.Body.String())
	}
	var r2 map[string]any
	if err := json.Unmarshal(respCap.last(), &r2); err != nil {
		t.Fatal(err)
	}
	rk1, _ := r1["prompt_cache_key"].(string)
	rk2, _ := r2["prompt_cache_key"].(string)
	if !strings.HasPrefix(rk1, "rtr-pfx-") || rk1 != rk2 {
		t.Fatalf("responses prompt_cache_key unstable: turn1=%q turn2=%q", rk1, rk2)
	}
	extractRespSystem := func(m map[string]any) string {
		if s, ok := m["instructions"].(string); ok && s != "" {
			return s
		}
		if items, ok := m["input"].([]any); ok && len(items) > 0 {
			if first, ok := items[0].(map[string]any); ok && first["role"] == "system" {
				switch c := first["content"].(type) {
				case string:
					return c
				case []any:
					var sb strings.Builder
					for _, rawPart := range c {
						pm, _ := rawPart.(map[string]any)
						if s, ok := pm["text"].(string); ok {
							sb.WriteString(s)
						}
					}
					return sb.String()
				}
			}
		}
		return ""
	}
	if extractRespSystem(r1) != longSystem || extractRespSystem(r2) != longSystem {
		t.Fatalf("responses system prompt mismatch after stripping:\nr1=%v\nr2=%v", r1["input"], r2["input"])
	}
}

func TestStripClaudeBillingHeaderCountTokensTranslatedAndNative(t *testing.T) {
	respCountUp, respCountCap := newCaptureUpstream(t, `{"object":"response.input_tokens","input_tokens":42}`)
	gemCountUp, gemCountCap := newCaptureUpstream(t, `{"totalTokens":37}`)
	anthCountUp, anthCountCap := newCaptureUpstream(t, `{"input_tokens":99}`)

	cfg := loadServerTOML(t, `
[server]
auth_mode = "none"

[providers.resp_strip]
dialect = "openai-responses"
base_url = "`+respCountUp.URL+`/v1"
api_key = "k"
count_tokens = true

[providers.resp_keep]
dialect = "openai-responses"
base_url = "`+respCountUp.URL+`/v1"
api_key = "k"
count_tokens = true
strip_claude_billing_header = false

[providers.gem_strip]
dialect = "gemini"
base_url = "`+gemCountUp.URL+`/v1beta"
api_key = "k"
count_tokens = true

[providers.anth_native]
dialect = "anthropic"
base_url = "`+anthCountUp.URL+`/v1"
api_key = "k"
count_tokens = true
strip_claude_billing_header = true

[[models]]
name = "resp-count"
provider = "resp_strip"
model = "gpt-5"

[[models]]
name = "resp-count-keep"
provider = "resp_keep"
model = "gpt-5"

[[models]]
name = "gem-count"
provider = "gem_strip"
model = "gemini-2.5-pro"

[[models]]
name = "anth-count"
provider = "anth_native"
model = "anth-count"
`)
	srv := New(cfg)

	const billing = "x-anthropic-billing-header: cc_version=2.1.353.7ba; cc_entrypoint=sdk-cli;"
	const prompt = "Count these tokens."

	mkMulti := func(model string) string {
		return `{"model":"` + model + `","system":[{"type":"text","text":"` + billing + `"},{"type":"text","text":"` + prompt + `"}],"messages":[{"role":"user","content":"hi"}]}`
	}
	mkSingle := func(model string) string {
		return `{"model":"` + model + `","system":[{"type":"text","text":"` + billing + `"}],"messages":[{"role":"user","content":"hi"}]}`
	}

	// Responses count_tokens strips by default (multi & single).
	rec := postJSONWithHeaders(t, srv, "/v1/messages/count_tokens", mkMulti("resp-count"), nil)
	if rec.Code != 200 {
		t.Fatalf("resp-count status=%d body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(string(respCountCap.last()), "x-anthropic-billing-header") || !strings.Contains(string(respCountCap.last()), prompt) {
		t.Fatalf("resp-count multi body unexpected: %s", respCountCap.last())
	}
	rec = postJSONWithHeaders(t, srv, "/v1/messages/count_tokens", mkSingle("resp-count"), nil)
	if rec.Code != 200 {
		t.Fatalf("resp-count single status=%d body=%s", rec.Code, rec.Body.String())
	}
	var rcSingle map[string]any
	if err := json.Unmarshal(respCountCap.last(), &rcSingle); err != nil {
		t.Fatal(err)
	}
	if _, hasInst := rcSingle["instructions"]; hasInst {
		t.Fatalf("resp-count single must omit instructions, got %s", respCountCap.last())
	}
	if items, _ := rcSingle["input"].([]any); len(items) != 1 {
		t.Fatalf("resp-count single must omit system input item, got %s", respCountCap.last())
	}

	// Responses count_tokens with strip=false preserves billing header.
	rec = postJSONWithHeaders(t, srv, "/v1/messages/count_tokens", mkMulti("resp-count-keep"), nil)
	if rec.Code != 200 {
		t.Fatalf("resp-count-keep status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(string(respCountCap.last()), billing) {
		t.Fatalf("resp-count-keep must preserve billing header, got %s", respCountCap.last())
	}

	// Gemini count_tokens strips by default (multi & single).
	rec = postJSONWithHeaders(t, srv, "/v1/messages/count_tokens", mkMulti("gem-count"), nil)
	if rec.Code != 200 {
		t.Fatalf("gem-count status=%d body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(string(gemCountCap.last()), "x-anthropic-billing-header") || !strings.Contains(string(gemCountCap.last()), prompt) {
		t.Fatalf("gem-count multi body unexpected: %s", gemCountCap.last())
	}
	rec = postJSONWithHeaders(t, srv, "/v1/messages/count_tokens", mkSingle("gem-count"), nil)
	if rec.Code != 200 {
		t.Fatalf("gem-count single status=%d body=%s", rec.Code, rec.Body.String())
	}
	var gcSingle struct {
		GCR map[string]any `json:"generateContentRequest"`
	}
	if err := json.Unmarshal(gemCountCap.last(), &gcSingle); err != nil {
		t.Fatal(err)
	}
	if _, hasSI := gcSingle.GCR["systemInstruction"]; hasSI {
		t.Fatalf("gem-count single must omit systemInstruction, got %s", gemCountCap.last())
	}

	// Native Anthropic count_tokens remains 100% byte-identical.
	nativeBody := mkMulti("anth-count")
	rec = postJSONWithHeaders(t, srv, "/v1/messages/count_tokens", nativeBody, nil)
	if rec.Code != 200 {
		t.Fatalf("anth-count status=%d body=%s", rec.Code, rec.Body.String())
	}
	if string(anthCountCap.last()) != nativeBody {
		t.Fatalf("native count_tokens body modified:\ngot:  %s\nwant: %s", anthCountCap.last(), nativeBody)
	}
}
