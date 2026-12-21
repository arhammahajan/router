package protocol

import (
	"encoding/json"
	"testing"
)

func TestPromptCacheKeyChatResponsesBridge(t *testing.T) {
	lim := DefaultLimits()

	// Chat -> Responses preserves non-empty prompt_cache_key with zero losses.
	chatReq := []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}],"prompt_cache_key":"client-k-1"}`)
	gen, losses, rerr := DecodeChatForResponses(chatReq, lim)
	if rerr != nil {
		t.Fatalf("DecodeChatForResponses: %+v", rerr)
	}
	if len(losses) != 0 {
		t.Fatalf("expected no losses for Chat->Responses prompt_cache_key, got %+v", losses)
	}
	if gen.PromptCacheKey != "client-k-1" {
		t.Fatalf("want client-k-1, got %q", gen.PromptCacheKey)
	}
	wireResp, rerr := EncodeResponsesRequest(gen, AbsentEffort(), "up-resp")
	if rerr != nil {
		t.Fatalf("EncodeResponsesRequest: %+v", rerr)
	}
	var respObj map[string]any
	if err := json.Unmarshal(wireResp, &respObj); err != nil {
		t.Fatal(err)
	}
	if respObj["prompt_cache_key"] != "client-k-1" {
		t.Fatalf("encoded Responses body missing prompt_cache_key: %s", wireResp)
	}

	// Explicit null is treated as absent; empty string and non-string fail 400.
	genNull, lossesNull, rerr := DecodeChatForResponses([]byte(`{"model":"m","messages":[{"role":"user","content":"hi"}],"prompt_cache_key":null}`), lim)
	if rerr != nil || len(lossesNull) != 0 || genNull.PromptCacheKey != "" {
		t.Fatalf("null prompt_cache_key should be absent: gen=%+v losses=%+v err=%+v", genNull, lossesNull, rerr)
	}
	for _, bad := range []string{
		`{"model":"m","messages":[{"role":"user","content":"hi"}],"prompt_cache_key":""}`,
		`{"model":"m","messages":[{"role":"user","content":"hi"}],"prompt_cache_key":123}`,
	} {
		if _, _, rerr := DecodeChatForResponses([]byte(bad), lim); rerr == nil || rerr.Status != 400 {
			t.Fatalf("expected 400 for %s, got %+v", bad, rerr)
		}
	}

	// Chat -> Anthropic and Chat -> Gemini still diagnose prompt_cache_key as a loss.
	for name, fn := range map[string]func([]byte, Limits) (*Generation, []Loss, *RouterError){
		"chat->anthropic": DecodeChatRequest,
		"chat->gemini":    DecodeChatForGemini,
	} {
		_, l, err := fn(chatReq, lim)
		if err != nil {
			t.Fatalf("%s decode: %+v", name, err)
		}
		if len(l) != 1 || l[0].Field != "prompt_cache_key" {
			t.Fatalf("%s must still diagnose prompt_cache_key as loss: %+v", name, l)
		}
	}

	// Responses -> Chat preserves non-empty prompt_cache_key with zero losses.
	respReq := []byte(`{"model":"m","input":"hi","prompt_cache_key":"client-k-2"}`)
	gen2, losses2, rerr := DecodeResponsesRequest(respReq, lim)
	if rerr != nil {
		t.Fatalf("DecodeResponsesRequest: %+v", rerr)
	}
	if len(losses2) != 0 {
		t.Fatalf("expected no losses for Responses->Chat prompt_cache_key, got %+v", losses2)
	}
	if gen2.PromptCacheKey != "client-k-2" {
		t.Fatalf("want client-k-2, got %q", gen2.PromptCacheKey)
	}
	wireChat, rerr := EncodeChatRequest(gen2, AbsentEffort(), "up-chat")
	if rerr != nil {
		t.Fatalf("EncodeChatRequest: %+v", rerr)
	}
	var chatObj map[string]any
	if err := json.Unmarshal(wireChat, &chatObj); err != nil {
		t.Fatal(err)
	}
	if chatObj["prompt_cache_key"] != "client-k-2" {
		t.Fatalf("encoded Chat body missing prompt_cache_key: %s", wireChat)
	}

	// Explicit null is absent; empty and non-string fail 400.
	gen2Null, losses2Null, rerr := DecodeResponsesRequest([]byte(`{"model":"m","input":"hi","prompt_cache_key":null}`), lim)
	if rerr != nil || len(losses2Null) != 0 || gen2Null.PromptCacheKey != "" {
		t.Fatalf("null prompt_cache_key should be absent: gen=%+v losses=%+v err=%+v", gen2Null, losses2Null, rerr)
	}
	for _, bad := range []string{
		`{"model":"m","input":"hi","prompt_cache_key":""}`,
		`{"model":"m","input":"hi","prompt_cache_key":true}`,
	} {
		if _, _, rerr := DecodeResponsesRequest([]byte(bad), lim); rerr == nil || rerr.Status != 400 {
			t.Fatalf("expected 400 for %s, got %+v", bad, rerr)
		}
	}

	// Responses -> Anthropic and Responses -> Gemini still diagnose prompt_cache_key as a loss.
	for name, fn := range map[string]func([]byte, Limits) (*Generation, []Loss, *RouterError){
		"responses->anthropic": DecodeResponsesForAnthropic,
		"responses->gemini":    DecodeResponsesForGemini,
	} {
		_, l, err := fn(respReq, lim)
		if err != nil {
			t.Fatalf("%s decode: %+v", name, err)
		}
		if len(l) != 1 || l[0].Field != "prompt_cache_key" {
			t.Fatalf("%s must still diagnose prompt_cache_key as loss: %+v", name, l)
		}
	}

	// Empty PromptCacheKey omits the wire field on both encoders.
	genEmpty := &Generation{Messages: []Message{{Role: RoleUser, Texts: []TextContent{{Text: "hi"}}}}}
	if b, err := EncodeChatRequest(genEmpty, AbsentEffort(), "up"); err != nil {
		t.Fatal(err)
	} else {
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		if _, ok := m["prompt_cache_key"]; ok {
			t.Fatalf("empty PromptCacheKey must be omitted in Chat: %s", b)
		}
	}
	if b, err := EncodeResponsesRequest(genEmpty, AbsentEffort(), "up"); err != nil {
		t.Fatal(err)
	} else {
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		if _, ok := m["prompt_cache_key"]; ok {
			t.Fatalf("empty PromptCacheKey must be omitted in Responses: %s", b)
		}
	}
}
