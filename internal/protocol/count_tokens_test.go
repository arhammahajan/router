package protocol

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestDecodeAnthropicCountTokensOptionalMaxTokensAndStreamGate(t *testing.T) {
	lim := DefaultLimits()

	// Without max_tokens: valid for both Responses and Gemini count_tokens.
	raw := []byte(`{"model":"m","system":"Be brief.","messages":[{"role":"user","content":"Hello"}]}`)
	genR, lossesR, rerr := DecodeAnthropicCountTokensForResponses(raw, lim)
	if rerr != nil {
		t.Fatalf("responses decode without max_tokens failed: %v", rerr)
	}
	if genR.MaxTokens != nil || len(lossesR) != 0 {
		t.Fatalf("unexpected max_tokens=%v losses=%v", genR.MaxTokens, lossesR)
	}
	genG, lossesG, rerr := DecodeAnthropicCountTokensForGemini(raw, lim)
	if rerr != nil {
		t.Fatalf("gemini decode without max_tokens failed: %v", rerr)
	}
	if genG.MaxTokens != nil || len(lossesG) != 0 {
		t.Fatalf("unexpected max_tokens=%v losses=%v", genG.MaxTokens, lossesG)
	}

	// Messages generation still requires max_tokens.
	if _, _, rerr := DecodeAnthropicForResponses(raw, lim); rerr == nil || rerr.Status != 400 {
		t.Fatalf("generation decode must still require max_tokens, got %v", rerr)
	}
	if _, _, rerr := DecodeAnthropicForGemini(raw, lim); rerr == nil || rerr.Status != 400 {
		t.Fatalf("generation decode must still require max_tokens, got %v", rerr)
	}

	// Explicit null or valid positive max_tokens are accepted on count_tokens.
	for _, body := range []string{
		`{"model":"m","max_tokens":null,"messages":[{"role":"user","content":"Hi"}]}`,
		`{"model":"m","max_tokens":256,"messages":[{"role":"user","content":"Hi"}]}`,
		`{"model":"m","stream":false,"messages":[{"role":"user","content":"Hi"}]}`,
	} {
		if _, _, rerr := DecodeAnthropicCountTokensForResponses([]byte(body), lim); rerr != nil {
			t.Fatalf("responses count_tokens rejected valid body %s: %v", body, rerr)
		}
		if _, _, rerr := DecodeAnthropicCountTokensForGemini([]byte(body), lim); rerr != nil {
			t.Fatalf("gemini count_tokens rejected valid body %s: %v", body, rerr)
		}
	}

	// Invalid max_tokens or stream:true are rejected with 400.
	for _, body := range []string{
		`{"model":"m","max_tokens":0,"messages":[{"role":"user","content":"Hi"}]}`,
		`{"model":"m","max_tokens":-5,"messages":[{"role":"user","content":"Hi"}]}`,
		`{"model":"m","max_tokens":"10","messages":[{"role":"user","content":"Hi"}]}`,
		`{"model":"m","stream":true,"messages":[{"role":"user","content":"Hi"}]}`,
	} {
		if _, _, rerr := DecodeAnthropicCountTokensForResponses([]byte(body), lim); rerr == nil || rerr.Status != 400 {
			t.Fatalf("responses count_tokens must reject %s with 400, got %v", body, rerr)
		}
		if _, _, rerr := DecodeAnthropicCountTokensForGemini([]byte(body), lim); rerr == nil || rerr.Status != 400 {
			t.Fatalf("gemini count_tokens must reject %s with 400, got %v", body, rerr)
		}
	}
}

func TestEncodeResponsesCountTokensRequest(t *testing.T) {
	lim := DefaultLimits()
	raw := []byte(`{
		"model":"claude-alias",
		"max_tokens":1024,
		"temperature":0.5,
		"top_p":0.9,
		"system":"You are helpful.",
		"messages":[{"role":"user","content":"Check weather in NYC"}],
		"tools":[{
			"name":"get_weather",
			"description":"Fetch weather",
			"input_schema":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}
		}],
		"tool_choice":{"type":"auto","disable_parallel_tool_use":true}
	}`)
	gen, losses, rerr := DecodeAnthropicCountTokensForResponses(raw, lim)
	if rerr != nil {
		t.Fatalf("decode failed: %v", rerr)
	}
	if len(losses) != 0 {
		t.Fatalf("unexpected losses: %v", losses)
	}
	out, rerr := EncodeResponsesCountTokensRequest(gen, NamedEffortTarget("low"), "gpt-5-upstream")
	if rerr != nil {
		t.Fatalf("encode failed: %v", rerr)
	}
	var obj map[string]any
	if err := json.Unmarshal(out, &obj); err != nil {
		t.Fatalf("invalid json: %v (%s)", err, out)
	}
	if obj["model"] != "gpt-5-upstream" {
		t.Fatalf("model=%v, want gpt-5-upstream", obj["model"])
	}
	for _, forbidden := range []string{"store", "stream", "max_output_tokens", "temperature", "top_p", "prompt_cache_key"} {
		if _, present := obj[forbidden]; present {
			t.Fatalf("responses input_tokens payload must omit %q: %s", forbidden, out)
		}
	}
	if _, ok := obj["input"]; !ok {
		t.Fatalf("missing input: %s", out)
	}
	if _, ok := obj["tools"]; !ok {
		t.Fatalf("missing tools: %s", out)
	}
	if obj["tool_choice"] != "auto" {
		t.Fatalf("tool_choice=%v, want auto", obj["tool_choice"])
	}
	if obj["parallel_tool_calls"] != false {
		t.Fatalf("parallel_tool_calls=%v, want false", obj["parallel_tool_calls"])
	}
	if !strings.Contains(string(out), `"reasoning":{"effort":"low"}`) {
		t.Fatalf("missing planned reasoning effort: %s", out)
	}
}

func TestEncodeGeminiCountTokensRequest(t *testing.T) {
	lim := DefaultLimits()
	raw := []byte(`{
		"model":"claude-alias",
		"system":"You are helpful.",
		"messages":[{"role":"user","content":"Check weather in NYC"}],
		"tools":[{
			"name":"get_weather",
			"description":"Fetch weather",
			"input_schema":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}
		}],
		"tool_choice":{"type":"any"}
	}`)
	gen, losses, rerr := DecodeAnthropicCountTokensForGemini(raw, lim)
	if rerr != nil {
		t.Fatalf("decode failed: %v", rerr)
	}
	if len(losses) != 0 {
		t.Fatalf("unexpected losses: %v", losses)
	}
	out, rerr := EncodeGeminiCountTokensRequest(gen, AbsentEffort(), "gemini-2.5-flash")
	if rerr != nil {
		t.Fatalf("encode failed: %v", rerr)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(out, &top); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	if len(top) != 1 {
		t.Fatalf("expected only generateContentRequest at top level, got %s", out)
	}
	var gcr map[string]any
	if err := json.Unmarshal(top["generateContentRequest"], &gcr); err != nil {
		t.Fatalf("invalid generateContentRequest: %v", err)
	}
	if gcr["model"] != "models/gemini-2.5-flash" {
		t.Fatalf("model=%v, want models/gemini-2.5-flash", gcr["model"])
	}
	for _, required := range []string{"contents", "systemInstruction", "tools", "toolConfig"} {
		if _, ok := gcr[required]; !ok {
			t.Fatalf("missing %q in generateContentRequest: %s", required, out)
		}
	}
	// Already-prefixed models/ and tunedModels/ are not double-prefixed.
	for _, tc := range []struct{ in, want string }{
		{"models/gemini-2.5-pro", "models/gemini-2.5-pro"},
		{"tunedModels/my-tuned", "tunedModels/my-tuned"},
	} {
		out2, rerr := EncodeGeminiCountTokensRequest(gen, AbsentEffort(), tc.in)
		if rerr != nil {
			t.Fatalf("encode %s: %v", tc.in, rerr)
		}
		if !strings.Contains(string(out2), `"model":"`+tc.want+`"`) {
			t.Fatalf("want model %q in %s", tc.want, out2)
		}
	}
}

func countAsAnthropic(via Dialect, raw []byte) ([]byte, *RouterError) {
	n, rerr := CodecFor(via).ParseTokenCount(raw)
	if rerr != nil {
		return nil, rerr
	}
	return CodecFor(DialectAnthropic).RenderTokenCount(n), nil
}

func TestTranslateResponsesCountTokensJSON(t *testing.T) {
	good := []struct {
		in, want string
	}{
		{`{"object":"response.input_tokens","input_tokens":0}`, `{"input_tokens":0}`},
		{`{"object":"response.input_tokens","input_tokens":42}`, `{"input_tokens":42}`},
		{`{"input_tokens":19}`, `{"input_tokens":19}`},
	}
	for _, tc := range good {
		got, rerr := countAsAnthropic(DialectResponses, []byte(tc.in))
		if rerr != nil || string(got) != tc.want {
			t.Fatalf("TranslateResponsesCountTokensJSON(%s) = (%s, %v), want %s", tc.in, got, rerr, tc.want)
		}
	}

	bad := []string{
		`{"object":"response","input_tokens":42}`,
		`{"object":null,"input_tokens":42}`,
		`{"object":123,"input_tokens":42}`,
		`{"object":"response.input_tokens"}`,
		`{"object":"response.input_tokens","input_tokens":-1}`,
		`{"object":"response.input_tokens","input_tokens":1.5}`,
		`{"object":"response.input_tokens","input_tokens":1.0}`,
		`{"object":"response.input_tokens","input_tokens":"42"}`,
		`{"object":"response.input_tokens","input_tokens":true}`,
		`{"object":"response.input_tokens","input_tokens":null}`,
		`{"object":"response.input_tokens","input_tokens":01}`,
		`[]`,
		`null`,
		`not json`,
	}
	for _, in := range bad {
		if got, rerr := countAsAnthropic(DialectResponses, []byte(in)); rerr == nil || rerr.Status != 502 {
			t.Fatalf("TranslateResponsesCountTokensJSON(%s) = (%s, %v), want 502", in, got, rerr)
		}
	}
}

func TestTranslateGeminiCountTokensJSON(t *testing.T) {
	good := []struct {
		in, want string
	}{
		{`{"totalTokens":0}`, `{"input_tokens":0}`},
		{`{"totalTokens":137}`, `{"input_tokens":137}`},
		{`{"totalTokens":250,"cachedContentTokenCount":100,"promptTokensDetails":[{"modality":"TEXT","tokenCount":250}]}`, `{"input_tokens":250}`},
	}
	for _, tc := range good {
		got, rerr := countAsAnthropic(DialectGemini, []byte(tc.in))
		if rerr != nil || string(got) != tc.want {
			t.Fatalf("TranslateGeminiCountTokensJSON(%s) = (%s, %v), want %s", tc.in, got, rerr, tc.want)
		}
	}

	bad := []string{
		`{}`,
		`{"input_tokens":42}`,
		`{"totalTokens":-1}`,
		`{"totalTokens":1.5}`,
		`{"totalTokens":1.0}`,
		`{"totalTokens":"137"}`,
		`{"totalTokens":true}`,
		`{"totalTokens":null}`,
		`{"totalTokens":01}`,
		`[]`,
		`null`,
		`not json`,
	}
	for _, in := range bad {
		if got, rerr := countAsAnthropic(DialectGemini, []byte(in)); rerr == nil || rerr.Status != 502 {
			t.Fatalf("TranslateGeminiCountTokensJSON(%s) = (%s, %v), want 502", in, got, rerr)
		}
	}
}
