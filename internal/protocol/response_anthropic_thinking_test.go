package protocol

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestAnthropicCompletePrivateReasoningDropAcrossTargets(t *testing.T) {
	// Complete response with thinking + signature + redacted_thinking before
	// text and tool_use, plus scalar thinking_tokens in usage.
	raw := []byte(`{
		"id":"msg_think_1",
		"type":"message",
		"role":"assistant",
		"model":"claude-sonnet-4-5",
		"content":[
			{"type":"thinking","thinking":"internal reasoning secret","signature":"sig_opaque_123"},
			{"type":"redacted_thinking","data":"EmwKAhgB_redacted_opaque"},
			{"type":"text","text":"Let me check."},
			{"type":"tool_use","id":"toolu_1","name":"lookup","input":{"q":"go"}},
			{"type":"tool_use","id":"toolu_2","name":"calc","input":{"n":42}}
		],
		"stop_reason":"tool_use",
		"stop_sequence":null,
		"usage":{
			"input_tokens":20,
			"output_tokens":50,
			"output_tokens_details":{"thinking_tokens":30}
		}
	}`)

	// Strict fails closed (both default and gateway-billing-only policy).
	if _, rerr := DecodeAnthropicResponse(raw, DefaultLimits()); rerr == nil || rerr.Status != 502 {
		t.Fatalf("strict must fail on thinking block: %v", rerr)
	}
	if _, rerr := DecodeAnthropicResponseWithPolicy(raw, DefaultLimits(), true); rerr == nil || rerr.Status != 502 {
		t.Fatalf("gateway-only policy must still fail on thinking block: %v", rerr)
	}

	lossy := AnthropicResponsePolicy{AllowPrivateReasoningDrop: true}

	// Chat target: text + two tool calls in order, reasoning_tokens preserved, no leaked thinking.
	chatOut, rerr := TranslateAnthropicJSONWithOptions(raw, "pub-claude", DefaultLimits(), lossy)
	if rerr != nil {
		t.Fatalf("chat lossy translate: %v", rerr)
	}
	if strings.Contains(string(chatOut), "internal reasoning") || strings.Contains(string(chatOut), "sig_opaque") || strings.Contains(string(chatOut), "redacted_opaque") {
		t.Fatalf("chat leaked private reasoning: %s", chatOut)
	}
	var chat map[string]any
	if err := json.Unmarshal(chatOut, &chat); err != nil {
		t.Fatal(err)
	}
	choice := chat["choices"].([]any)[0].(map[string]any)
	msg := choice["message"].(map[string]any)
	if msg["content"] != "Let me check." {
		t.Fatalf("chat content=%v", msg["content"])
	}
	tcs := msg["tool_calls"].([]any)
	if len(tcs) != 2 || tcs[0].(map[string]any)["id"] != "toolu_1" || tcs[1].(map[string]any)["id"] != "toolu_2" {
		t.Fatalf("chat tool_calls order/ids wrong: %v", tcs)
	}
	chatUsage := chat["usage"].(map[string]any)
	if int(chatUsage["prompt_tokens"].(float64)) != 20 || int(chatUsage["completion_tokens"].(float64)) != 50 ||
		int(chatUsage["completion_tokens_details"].(map[string]any)["reasoning_tokens"].(float64)) != 30 {
		t.Fatalf("chat usage wrong: %v", chatUsage)
	}

	// Responses target: message + 2 function_calls in order, output_tokens_details.reasoning_tokens=30.
	respOut, rerr := TranslateAnthropicJSONToResponsesWithOptions(raw, "pub-claude", DefaultLimits(), lossy)
	if rerr != nil {
		t.Fatalf("responses lossy translate: %v", rerr)
	}
	if strings.Contains(string(respOut), "internal reasoning") || strings.Contains(string(respOut), "redacted_opaque") {
		t.Fatalf("responses leaked private reasoning: %s", respOut)
	}
	var resp map[string]any
	if err := json.Unmarshal(respOut, &resp); err != nil {
		t.Fatal(err)
	}
	outItems := resp["output"].([]any)
	if len(outItems) != 3 || outItems[0].(map[string]any)["type"] != "message" ||
		outItems[1].(map[string]any)["call_id"] != "toolu_1" || outItems[2].(map[string]any)["call_id"] != "toolu_2" {
		t.Fatalf("responses output items wrong: %v", outItems)
	}
	respUsage := resp["usage"].(map[string]any)
	if int(respUsage["input_tokens"].(float64)) != 20 || int(respUsage["output_tokens"].(float64)) != 50 ||
		int(respUsage["output_tokens_details"].(map[string]any)["reasoning_tokens"].(float64)) != 30 {
		t.Fatalf("responses usage wrong: %v", respUsage)
	}

	// Gemini target: text + 2 functionCall parts in order, thoughtsTokenCount=30, candidates=20, total=70.
	gemOut, rerr := TranslateAnthropicJSONToGeminiWithOptions(raw, "pub-claude", DefaultLimits(), lossy)
	if rerr != nil {
		t.Fatalf("gemini lossy translate: %v", rerr)
	}
	if strings.Contains(string(gemOut), "internal reasoning") || strings.Contains(string(gemOut), "redacted_opaque") {
		t.Fatalf("gemini leaked private reasoning: %s", gemOut)
	}
	var gem map[string]any
	if err := json.Unmarshal(gemOut, &gem); err != nil {
		t.Fatal(err)
	}
	parts := gem["candidates"].([]any)[0].(map[string]any)["content"].(map[string]any)["parts"].([]any)
	if len(parts) != 3 || parts[0].(map[string]any)["text"] != "Let me check." ||
		parts[1].(map[string]any)["functionCall"].(map[string]any)["id"] != "toolu_1" ||
		parts[2].(map[string]any)["functionCall"].(map[string]any)["id"] != "toolu_2" {
		t.Fatalf("gemini parts wrong: %v", parts)
	}
	gemUsage := gem["usageMetadata"].(map[string]any)
	if int(gemUsage["promptTokenCount"].(float64)) != 20 || int(gemUsage["thoughtsTokenCount"].(float64)) != 30 ||
		int(gemUsage["candidatesTokenCount"].(float64)) != 20 || int(gemUsage["totalTokenCount"].(float64)) != 70 {
		t.Fatalf("gemini usage wrong: %v", gemUsage)
	}
}

func TestAnthropicStreamPrivateReasoningDropAcrossTargets(t *testing.T) {
	sse := strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"id":"msg_s1","type":"message","role":"assistant","model":"claude-sonnet-4-5","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":15,"output_tokens":1}}}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"secret step 1"}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"EqQBCgIYAhIM_sig"}}`,
		``,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":0}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":1,"content_block":{"type":"redacted_thinking","data":"EmwKAhgB_redacted"}}`,
		``,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":1}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":2,"content_block":{"type":"text","text":""}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":2,"delta":{"type":"text_delta","text":"Answer: "}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":2,"delta":{"type":"text_delta","text":"42"}}`,
		``,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":2}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":3,"content_block":{"type":"tool_use","id":"toolu_a","name":"echo","input":{}}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":3,"delta":{"type":"input_json_delta","partial_json":"{\"x\":1}"}}`,
		``,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":3}`,
		``,
		`event: message_delta`,
		`data: {"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":40,"output_tokens_details":{"thinking_tokens":25}}}`,
		``,
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
		``,
		``,
	}, "\n")

	// Strict fails on all stream translators.
	var strictBuf bytes.Buffer
	if rerr := (&SSETranslator{PublicModel: "pub", IncludeUsage: true, Limits: DefaultLimits()}).Translate(strings.NewReader(sse), &strictBuf, func() {}); rerr == nil || rerr.Status != 502 {
		t.Fatalf("strict Chat SSE must 502: %v", rerr)
	}
	if rerr := (&AnthropicToResponsesSSETranslator{PublicModel: "pub", Limits: DefaultLimits()}).Translate(strings.NewReader(sse), &strictBuf, func() {}); rerr == nil || rerr.Status != 502 {
		t.Fatalf("strict Responses SSE must 502: %v", rerr)
	}
	if rerr := (&AnthropicToGeminiSSETranslator{PublicModel: "pub", Limits: DefaultLimits()}).Translate(strings.NewReader(sse), &strictBuf, func() {}); rerr == nil || rerr.Status != 502 {
		t.Fatalf("strict Gemini SSE must 502: %v", rerr)
	}
	if rerr := (&AnthropicToGeminiJSONArrayTranslator{PublicModel: "pub", Limits: DefaultLimits()}).Translate(strings.NewReader(sse), &strictBuf, func() {}); rerr == nil || rerr.Status != 502 {
		t.Fatalf("strict Gemini JSON array must 502: %v", rerr)
	}

	// Lossy Chat SSE succeeds, preserves tool index 0, text, and reasoning_tokens=25, leaks nothing.
	var chatBuf bytes.Buffer
	if rerr := (&SSETranslator{PublicModel: "pub", IncludeUsage: true, Limits: DefaultLimits(), AllowPrivateReasoningDrop: true}).Translate(strings.NewReader(sse), &chatBuf, func() {}); rerr != nil {
		t.Fatalf("lossy Chat SSE: %v", rerr)
	}
	chatS := chatBuf.String()
	if strings.Contains(chatS, "secret step") || strings.Contains(chatS, "EqQBCg") || strings.Contains(chatS, "redacted") {
		t.Fatalf("Chat SSE leaked private reasoning: %s", chatS)
	}
	if !strings.Contains(chatS, `"Answer: "`) || !strings.Contains(chatS, `"toolu_a"`) ||
		!strings.Contains(chatS, `"index":0`) || !strings.Contains(chatS, `"reasoning_tokens":25`) {
		t.Fatalf("Chat SSE missing text/tool/usage: %s", chatS)
	}

	// Lossy Responses SSE succeeds, emits output_index 0 (message) then 1 (function_call), reasoning_tokens=25.
	var respBuf bytes.Buffer
	if rerr := (&AnthropicToResponsesSSETranslator{PublicModel: "pub", Limits: DefaultLimits(), AllowPrivateReasoningDrop: true}).Translate(strings.NewReader(sse), &respBuf, func() {}); rerr != nil {
		t.Fatalf("lossy Responses SSE: %v", rerr)
	}
	respS := respBuf.String()
	if strings.Contains(respS, "secret step") || strings.Contains(respS, "redacted") {
		t.Fatalf("Responses SSE leaked private reasoning: %s", respS)
	}
	if !strings.Contains(respS, `"output_index":0`) || !strings.Contains(respS, `"output_index":1`) ||
		!strings.Contains(respS, `"toolu_a"`) || !strings.Contains(respS, `"reasoning_tokens":25`) {
		t.Fatalf("Responses SSE missing expected output_index/tool/usage: %s", respS)
	}

	// Lossy Gemini SSE succeeds, preserves text then functionCall and thoughtsTokenCount=25.
	var gemSSEBuf bytes.Buffer
	if rerr := (&AnthropicToGeminiSSETranslator{PublicModel: "pub", Limits: DefaultLimits(), AllowPrivateReasoningDrop: true}).Translate(strings.NewReader(sse), &gemSSEBuf, func() {}); rerr != nil {
		t.Fatalf("lossy Gemini SSE: %v", rerr)
	}
	gemSSES := gemSSEBuf.String()
	if strings.Contains(gemSSES, "secret step") || strings.Contains(gemSSES, "redacted") {
		t.Fatalf("Gemini SSE leaked private reasoning: %s", gemSSES)
	}
	if !strings.Contains(gemSSES, `"Answer: "`) || !strings.Contains(gemSSES, `"toolu_a"`) ||
		!strings.Contains(gemSSES, `"thoughtsTokenCount":25`) || !strings.Contains(gemSSES, `"candidatesTokenCount":15`) {
		t.Fatalf("Gemini SSE missing text/tool/usage: %s", gemSSES)
	}

	// Lossy Gemini JSON array succeeds as valid JSON array with text, tool call, and usage.
	var gemArrBuf bytes.Buffer
	if rerr := (&AnthropicToGeminiJSONArrayTranslator{PublicModel: "pub", Limits: DefaultLimits(), AllowPrivateReasoningDrop: true}).Translate(strings.NewReader(sse), &gemArrBuf, func() {}); rerr != nil {
		t.Fatalf("lossy Gemini array: %v", rerr)
	}
	var chunks []map[string]any
	if err := json.Unmarshal(gemArrBuf.Bytes(), &chunks); err != nil || len(chunks) == 0 {
		t.Fatalf("Gemini JSON array invalid: %v (%s)", err, gemArrBuf.String())
	}
	if strings.Contains(gemArrBuf.String(), "secret step") || strings.Contains(gemArrBuf.String(), "redacted") {
		t.Fatalf("Gemini array leaked private reasoning: %s", gemArrBuf.String())
	}
}

func TestAnthropicPrivateReasoningMalformedFailsClosedEvenLossy(t *testing.T) {
	lossy := AnthropicResponsePolicy{AllowPrivateReasoningDrop: true}

	// Complete response malformed shapes fail closed even in lossy mode.
	badComplete := []string{
		// thinking missing thinking field
		`{"id":"m1","type":"message","role":"assistant","model":"c","content":[{"type":"thinking","signature":"s"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`,
		// thinking with unknown field
		`{"id":"m1","type":"message","role":"assistant","model":"c","content":[{"type":"thinking","thinking":"x","extra":1}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`,
		// redacted_thinking with empty data
		`{"id":"m1","type":"message","role":"assistant","model":"c","content":[{"type":"redacted_thinking","data":""}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`,
		// thinking_tokens > output_tokens
		`{"id":"m1","type":"message","role":"assistant","model":"c","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":5,"output_tokens_details":{"thinking_tokens":6}}}`,
		// unknown field inside output_tokens_details
		`{"id":"m1","type":"message","role":"assistant","model":"c","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":5,"output_tokens_details":{"thinking_tokens":1,"other":2}}}`,
	}
	for i, raw := range badComplete {
		if _, rerr := DecodeAnthropicResponseWithOptions([]byte(raw), DefaultLimits(), lossy); rerr == nil || rerr.Status != 502 {
			t.Fatalf("case %d must fail closed 502 in lossy mode, got %v", i, rerr)
		}
	}

	// Stream cross-kind delta (text_delta on thinking block) fails closed in lossy mode.
	dec := NewAnthropicStreamDecoderWithOptions(DefaultLimits(), lossy)
	frames := []Frame{
		asFr("message_start", asStartData(asMinMsg(`"m1"`, `{"input_tokens":5}`))),
		asFr("content_block_start", asBlockStart(0, `{"type":"thinking","thinking":""}`)),
		asFr("content_block_delta", asDelta(0, `{"type":"text_delta","text":"cross-kind"}`)),
	}
	var lastErr *RouterError
	for _, f := range frames {
		if _, rerr := dec.DecodeFrame(f); rerr != nil {
			lastErr = rerr
			break
		}
	}
	if lastErr == nil || lastErr.Status != 502 {
		t.Fatalf("cross-kind text_delta on thinking block must 502: %v", lastErr)
	}

	// Stream unclosed thinking block before message_delta fails closed.
	dec2 := NewAnthropicStreamDecoderWithOptions(DefaultLimits(), lossy)
	frames2 := []Frame{
		asFr("message_start", asStartData(asMinMsg(`"m2"`, `{"input_tokens":5}`))),
		asFr("content_block_start", asBlockStart(0, `{"type":"thinking","thinking":""}`)),
		asFr("message_delta", asMsgDelta(`{"stop_reason":"end_turn"}`, `{"output_tokens":5}`)),
	}
	lastErr = nil
	for _, f := range frames2 {
		if _, rerr := dec2.DecodeFrame(f); rerr != nil {
			lastErr = rerr
			break
		}
	}
	if lastErr == nil || lastErr.Status != 502 {
		t.Fatalf("unclosed thinking block before message_delta must 502: %v", lastErr)
	}
}
