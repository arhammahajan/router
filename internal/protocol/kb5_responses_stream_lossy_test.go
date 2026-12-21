package protocol

import (
	"bytes"
	"strings"
	"testing"
)

func kb5CLIProxySSE(omitMsgStatus, omitPartAdded, omitToolStatus, omitToolID, omitDeltaItemID, omitDoneID, omitTerminalID bool) string {
	var sb strings.Builder
	write := func(ev, data string) {
		sb.WriteString("event: " + ev + "\n")
		sb.WriteString("data: " + data + "\n\n")
	}

	write("response.created", `{"type":"response.created","sequence_number":0,"response":{"id":"resp_cli","object":"response","created_at":1,"model":"opencode-model","status":"in_progress","output":[]}}`)

	msgItem := `{"type":"message","id":"msg_1","role":"assistant","content":[]}`
	if !omitMsgStatus {
		msgItem = `{"type":"message","id":"msg_1","status":"in_progress","role":"assistant","content":[]}`
	}
	write("response.output_item.added", `{"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":`+msgItem+`}`)

	seq := 2
	if !omitPartAdded {
		write("response.content_part.added", `{"type":"response.content_part.added","sequence_number":2,"output_index":0,"content_index":0,"item_id":"msg_1","part":{"type":"output_text","text":""}}`)
		seq++
	}
	write("response.output_text.delta", `{"type":"response.output_text.delta","sequence_number":`+itoa(seq)+`,"output_index":0,"content_index":0,"item_id":"msg_1","delta":""}`)
	seq++
	write("response.output_text.delta", `{"type":"response.output_text.delta","sequence_number":`+itoa(seq)+`,"output_index":0,"content_index":0,"item_id":"msg_1","delta":"Hel"}`)
	seq++
	write("response.output_text.delta", `{"type":"response.output_text.delta","sequence_number":`+itoa(seq)+`,"output_index":0,"content_index":0,"item_id":"msg_1","delta":"lo"}`)
	seq++
	write("response.output_text.done", `{"type":"response.output_text.done","sequence_number":`+itoa(seq)+`,"output_index":0,"content_index":0,"item_id":"msg_1","text":"Hello"}`)
	seq++
	write("response.content_part.done", `{"type":"response.content_part.done","sequence_number":`+itoa(seq)+`,"output_index":0,"content_index":0,"item_id":"msg_1","part":{"type":"output_text","text":"Hello"}}`)
	seq++
	write("response.output_item.done", `{"type":"response.output_item.done","sequence_number":`+itoa(seq)+`,"output_index":0,"item":{"type":"message","id":"msg_1","status":"completed","role":"assistant","content":[{"type":"output_text","text":"Hello"}]}}`)
	seq++

	toolFields := `"type":"function_call","call_id":"call_1","name":"get_weather","arguments":""`
	if !omitToolID {
		toolFields += `,"id":"fc_1"`
	}
	if !omitToolStatus {
		toolFields += `,"status":"in_progress"`
	}
	write("response.output_item.added", `{"type":"response.output_item.added","sequence_number":`+itoa(seq)+`,"output_index":1,"item":{`+toolFields+`}}`)
	seq++

	deltaItemID := `"item_id":"fc_1",`
	if omitToolID {
		if omitDeltaItemID {
			deltaItemID = ""
		} else {
			deltaItemID = `"item_id":"call_1",`
		}
	}
	write("response.function_call_arguments.delta", `{"type":"response.function_call_arguments.delta","sequence_number":`+itoa(seq)+`,"output_index":1,`+deltaItemID+`"delta":"{\"city\":\"NYC\"}"}`)
	seq++
	write("response.function_call_arguments.done", `{"type":"response.function_call_arguments.done","sequence_number":`+itoa(seq)+`,"output_index":1,`+deltaItemID+`"arguments":"{\"city\":\"NYC\"}"}`)
	seq++

	doneID := `"id":"fc_1",`
	if omitToolID {
		if omitDoneID {
			doneID = ""
		} else {
			doneID = `"id":"call_1",`
		}
	}
	write("response.output_item.done", `{"type":"response.output_item.done","sequence_number":`+itoa(seq)+`,"output_index":1,"item":{"type":"function_call",`+doneID+`"call_id":"call_1","name":"get_weather","status":"completed","arguments":"{\"city\":\"NYC\"}"}}`)
	seq++

	termID := `"id":"fc_1",`
	if omitToolID {
		if omitTerminalID {
			termID = ""
		} else {
			termID = `"id":"call_1",`
		}
	}
	write("response.completed", `{"type":"response.completed","sequence_number":`+itoa(seq)+`,"response":{"id":"resp_cli","object":"response","created_at":1,"model":"opencode-model","status":"completed","output":[{"type":"message","id":"msg_1","status":"completed","role":"assistant","content":[{"type":"output_text","text":"Hello"}]},{"type":"function_call",`+termID+`"call_id":"call_1","name":"get_weather","status":"completed","arguments":"{\"city\":\"NYC\"}"}],"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15}}}`)
	return sb.String()
}

func TestKB5CLIProxyStreamLossyPassesAndStrictRejects(t *testing.T) {
	lim := DefaultLimits()
	cases := []struct {
		name            string
		omitMsgStatus   bool
		omitPartAdded   bool
		omitToolStatus  bool
		omitToolID      bool
		omitDeltaItemID bool
		omitDoneID      bool
		omitTerminalID  bool
	}{
		{name: "omit_message_status", omitMsgStatus: true},
		{name: "omit_content_part_added", omitPartAdded: true},
		{name: "omit_tool_status", omitToolStatus: true},
		{name: "omit_tool_id_reuse_call_id", omitToolID: true},
		{name: "omit_tool_id_everywhere", omitToolID: true, omitDeltaItemID: true, omitDoneID: true, omitTerminalID: true},
		{name: "all_quirks_combined", omitMsgStatus: true, omitPartAdded: true, omitToolStatus: true, omitToolID: true},
		{name: "all_quirks_combined_no_id_anywhere", omitMsgStatus: true, omitPartAdded: true, omitToolStatus: true, omitToolID: true, omitDeltaItemID: true, omitDoneID: true, omitTerminalID: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sse := kb5CLIProxySSE(tc.omitMsgStatus, tc.omitPartAdded, tc.omitToolStatus, tc.omitToolID, tc.omitDeltaItemID, tc.omitDoneID, tc.omitTerminalID)

			// Strict mode MUST reject every deviation.
			var strictBuf bytes.Buffer
			if rerr := (&ResponsesToChatSSETranslator{PublicModel: "pub", IncludeUsage: true, Limits: lim, AllowPrivateReasoningDrop: false}).Translate(strings.NewReader(sse), &strictBuf, func() {}); rerr == nil || rerr.Status != 502 {
				t.Fatalf("strict mode must reject %s with 502, got %v", tc.name, rerr)
			}

			// Lossy mode MUST succeed across all Responses stream translators.
			var chatBuf, anthBuf, gemSSEBuf, gemArrBuf bytes.Buffer
			if rerr := (&ResponsesToChatSSETranslator{PublicModel: "pub", IncludeUsage: true, Limits: lim, AllowPrivateReasoningDrop: true}).Translate(strings.NewReader(sse), &chatBuf, func() {}); rerr != nil {
				t.Fatalf("lossy chat translator rejected %s: %v", tc.name, rerr)
			}
			if !strings.Contains(chatBuf.String(), "Hel") || !strings.Contains(chatBuf.String(), "lo") || !strings.Contains(chatBuf.String(), "get_weather") {
				t.Fatalf("lossy chat output missing text or tool call: %s", chatBuf.String())
			}
			if rerr := (&ResponsesToAnthropicSSETranslator{PublicModel: "pub", Limits: lim, AllowPrivateReasoningDrop: true}).Translate(strings.NewReader(sse), &anthBuf, func() {}); rerr != nil {
				t.Fatalf("lossy anthropic translator rejected %s: %v", tc.name, rerr)
			}
			if !strings.Contains(anthBuf.String(), "Hel") || !strings.Contains(anthBuf.String(), "lo") || !strings.Contains(anthBuf.String(), "get_weather") {
				t.Fatalf("lossy anthropic output missing text or tool call: %s", anthBuf.String())
			}
			if rerr := (&ResponsesToGeminiSSETranslator{PublicModel: "pub", Limits: lim, AllowPrivateReasoningDrop: true}).Translate(strings.NewReader(sse), &gemSSEBuf, func() {}); rerr != nil {
				t.Fatalf("lossy gemini sse translator rejected %s: %v", tc.name, rerr)
			}
			if !strings.Contains(gemSSEBuf.String(), "Hel") || !strings.Contains(gemSSEBuf.String(), "lo") || !strings.Contains(gemSSEBuf.String(), "get_weather") {
				t.Fatalf("lossy gemini sse output missing text or tool call: %s", gemSSEBuf.String())
			}
			if rerr := (&ResponsesToGeminiJSONArrayTranslator{PublicModel: "pub", Limits: lim, AllowPrivateReasoningDrop: true}).Translate(strings.NewReader(sse), &gemArrBuf, func() {}); rerr != nil {
				t.Fatalf("lossy gemini array translator rejected %s: %v", tc.name, rerr)
			}
			if !strings.Contains(gemArrBuf.String(), "Hel") || !strings.Contains(gemArrBuf.String(), "lo") || !strings.Contains(gemArrBuf.String(), "get_weather") {
				t.Fatalf("lossy gemini array output missing text or tool call: %s", gemArrBuf.String())
			}
		})
	}
}

func TestKB5LossyEdgeCasesStayFailClosed(t *testing.T) {
	lim := DefaultLimits()
	decode := func(frames ...Frame) *RouterError {
		d := NewResponsesStreamDecoderWithPolicy(lim, true)
		for _, f := range frames {
			if _, rerr := d.DecodeFrame(f); rerr != nil {
				return rerr
			}
		}
		return nil
	}
	created := rsF("response.created", `{"type":"response.created","sequence_number":0,"response":{"id":"resp_1","model":"m","status":"in_progress"}}`)

	// Explicit wrong status on added item fails even in lossy mode.
	if rerr := decode(
		created,
		rsF("response.output_item.added", `{"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"type":"message","id":"msg_1","status":"completed","role":"assistant","content":[]}}`),
	); rerr == nil || rerr.Status != 502 {
		t.Fatalf("wrong status on added message must fail in lossy mode, got %v", rerr)
	}

	// Explicit empty id on function_call fails even in lossy mode.
	if rerr := decode(
		created,
		rsF("response.output_item.added", `{"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"type":"function_call","id":"","call_id":"call_1","name":"f"}}`),
	); rerr == nil || rerr.Status != 502 {
		t.Fatalf("empty id on function_call must fail in lossy mode, got %v", rerr)
	}

	// Colliding fallback call_id with an earlier message item id fails in lossy mode.
	if rerr := decode(
		created,
		rsF("response.output_item.added", `{"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"type":"message","id":"dup_1","role":"assistant","content":[]}}`),
		rsF("response.output_item.added", `{"type":"response.output_item.added","sequence_number":2,"output_index":1,"item":{"type":"function_call","call_id":"dup_1","name":"f"}}`),
	); rerr == nil || rerr.Status != 502 {
		t.Fatalf("fallback call_id colliding with message id must fail in lossy mode, got %v", rerr)
	}

	// refusal.delta without content_part.added fails even in lossy mode.
	if rerr := decode(
		created,
		rsF("response.output_item.added", `{"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"type":"message","id":"msg_1","role":"assistant","content":[]}}`),
		rsF("response.refusal.delta", `{"type":"response.refusal.delta","sequence_number":2,"output_index":0,"content_index":0,"item_id":"msg_1","delta":"no"}`),
	); rerr == nil || rerr.Status != 502 {
		t.Fatalf("refusal.delta without part.added must fail in lossy mode, got %v", rerr)
	}

	// content_part.added arriving after synthesized output_text.delta fails as duplicate.
	if rerr := decode(
		created,
		rsF("response.output_item.added", `{"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"type":"message","id":"msg_1","role":"assistant","content":[]}}`),
		rsF("response.output_text.delta", `{"type":"response.output_text.delta","sequence_number":2,"output_index":0,"content_index":0,"item_id":"msg_1","delta":"hi"}`),
		rsF("response.content_part.added", `{"type":"response.content_part.added","sequence_number":3,"output_index":0,"content_index":0,"item_id":"msg_1","part":{"type":"output_text","text":""}}`),
	); rerr == nil || rerr.Status != 502 {
		t.Fatalf("content_part.added after synthesized text delta must fail, got %v", rerr)
	}

	// Item that supplied id at added cannot omit id at done even in lossy mode.
	if rerr := decode(
		created,
		rsF("response.output_item.added", `{"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"f"}}`),
		rsF("response.function_call_arguments.delta", `{"type":"response.function_call_arguments.delta","sequence_number":2,"output_index":0,"item_id":"fc_1","delta":"{}"}`),
		rsF("response.function_call_arguments.done", `{"type":"response.function_call_arguments.done","sequence_number":3,"output_index":0,"item_id":"fc_1","arguments":"{}"}`),
		rsF("response.output_item.done", `{"type":"response.output_item.done","sequence_number":4,"output_index":0,"item":{"type":"function_call","call_id":"call_1","name":"f","status":"completed","arguments":"{}"}}`),
	); rerr == nil || rerr.Status != 502 {
		t.Fatalf("omitting id at done when added supplied id must fail, got %v", rerr)
	}

	// Item that omitted id at added cannot switch to a different id at done.
	if rerr := decode(
		created,
		rsF("response.output_item.added", `{"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"type":"function_call","call_id":"call_1","name":"f"}}`),
		rsF("response.function_call_arguments.delta", `{"type":"response.function_call_arguments.delta","sequence_number":2,"output_index":0,"item_id":"call_1","delta":"{}"}`),
		rsF("response.function_call_arguments.done", `{"type":"response.function_call_arguments.done","sequence_number":3,"output_index":0,"item_id":"call_1","arguments":"{}"}`),
		rsF("response.output_item.done", `{"type":"response.output_item.done","sequence_number":4,"output_index":0,"item":{"type":"function_call","id":"other_id","call_id":"call_1","name":"f","status":"completed","arguments":"{}"}}`),
	); rerr == nil || rerr.Status != 502 {
		t.Fatalf("mismatched id at done when added omitted id must fail, got %v", rerr)
	}

	// custom_tool_call omitting status at added succeeds in lossy mode and fails in strict mode.
	customAdded := rsF("response.output_item.added", `{"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"type":"custom_tool_call","id":"ct_1","call_id":"call_c","name":"shell"}}`)
	if rerr := decode(created, customAdded); rerr != nil {
		t.Fatalf("lossy custom_tool_call without status must pass, got %v", rerr)
	}
	dStrict := NewResponsesStreamDecoder(lim)
	if _, rerr := dStrict.DecodeFrame(created); rerr != nil {
		t.Fatalf("strict created: %v", rerr)
	}
	if _, rerr := dStrict.DecodeFrame(customAdded); rerr == nil || rerr.Status != 502 {
		t.Fatalf("strict custom_tool_call without status must fail 502, got %v", rerr)
	}
}

func TestKB5CLIProxyAPILiveCapturedStreams(t *testing.T) {
	textStream := strings.Join([]string{
		`event: response.created`,
		`data: {"response":{"created_at":1797854206,"id":"gen-1797854205-text","object":"response","status":"in_progress"},"type":"response.created"}`,
		``,
		`event: response.output_item.added`,
		`data: {"item":{"content":[],"id":"gen-1797854205-text","role":"assistant","type":"message"},"output_index":0,"type":"response.output_item.added"}`,
		``,
		`event: response.output_text.delta`,
		`data: {"delta":"OK","item_id":"gen-1797854205-text","output_index":0,"type":"response.output_text.delta"}`,
		``,
		`event: response.output_text.done`,
		`data: {"content_index":0,"item_id":"gen-1797854205-text","output_index":0,"text":"OK","type":"response.output_text.done"}`,
		``,
		`event: response.content_part.done`,
		`data: {"content_index":0,"item_id":"gen-1797854205-text","output_index":0,"part":{"text":"OK","type":"output_text"},"type":"response.content_part.done"}`,
		``,
		`event: response.output_item.done`,
		`data: {"item":{"type":"message","id":"gen-1797854205-text","role":"assistant","content":[{"type":"output_text","text":"OK"}]},"output_index":0,"type":"response.output_item.done"}`,
		``,
		`event: response.completed`,
		`data: {"response":{"id":"gen-1797854205-text","model":"hy4-flash","object":"response","output":[{"type":"message","id":"gen-1797854205-text","role":"assistant","content":[{"type":"output_text","text":"OK"}]}],"status":"completed","usage":{"input_tokens":31,"output_tokens":2,"total_tokens":33,"input_tokens_details":{"cached_tokens":0},"output_tokens_details":{"reasoning_tokens":0}}},"type":"response.completed"}`,
		``,
		``,
	}, "\n")

	toolStream := strings.Join([]string{
		`event: response.created`,
		`data: {"response":{"created_at":1797854270,"id":"gen-1797854269-tool","object":"response","status":"in_progress"},"type":"response.created"}`,
		``,
		`event: response.output_item.added`,
		`data: {"item":{"arguments":"","call_id":"chatcmpl-tool-86f183dcb640c904","name":"get_weather","type":"function_call"},"output_index":0,"type":"response.output_item.added"}`,
		``,
		`event: response.function_call_arguments.delta`,
		`data: {"delta":"{\"city\": \"Paris\"}","item_id":"chatcmpl-tool-86f183dcb640c904","output_index":0,"type":"response.function_call_arguments.delta"}`,
		``,
		`event: response.function_call_arguments.done`,
		`data: {"arguments":"{\"city\": \"Paris\"}","item_id":"chatcmpl-tool-86f183dcb640c904","name":"get_weather","output_index":0,"type":"response.function_call_arguments.done"}`,
		``,
		`event: response.output_item.done`,
		`data: {"item":{"type":"function_call","call_id":"chatcmpl-tool-86f183dcb640c904","name":"get_weather","arguments":"{\"city\": \"Paris\"}"},"output_index":0,"type":"response.output_item.done"}`,
		``,
		`event: response.completed`,
		`data: {"response":{"id":"gen-1797854269-tool","model":"hy4-flash","object":"response","output":[{"type":"function_call","call_id":"chatcmpl-tool-86f183dcb640c904","name":"get_weather","arguments":"{\"city\": \"Paris\"}"}],"status":"completed","usage":{"input_tokens":196,"output_tokens":14,"total_tokens":210,"input_tokens_details":{"cached_tokens":0},"output_tokens_details":{"reasoning_tokens":0}}},"type":"response.completed"}`,
		``,
		``,
	}, "\n")

	lim := DefaultLimits()
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{"text", textStream},
		{"tool", toolStream},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var anthOut, chatOut, gemOut bytes.Buffer
			if rerr := (&ResponsesToAnthropicSSETranslator{PublicModel: "m", Limits: lim, AllowPrivateReasoningDrop: true}).Translate(strings.NewReader(tc.raw), &anthOut, func() {}); rerr != nil {
				t.Fatalf("lossy anthropic failed: %v", rerr)
			}
			if !strings.Contains(anthOut.String(), "message_stop") {
				t.Fatalf("lossy anthropic missing message_stop: %s", anthOut.String())
			}
			if rerr := (&ResponsesToChatSSETranslator{PublicModel: "m", Limits: lim, AllowPrivateReasoningDrop: true}).Translate(strings.NewReader(tc.raw), &chatOut, func() {}); rerr != nil {
				t.Fatalf("lossy chat failed: %v", rerr)
			}
			if !strings.Contains(chatOut.String(), "[DONE]") {
				t.Fatalf("lossy chat missing [DONE]: %s", chatOut.String())
			}
			if rerr := (&ResponsesToGeminiSSETranslator{PublicModel: "m", Limits: lim, AllowPrivateReasoningDrop: true}).Translate(strings.NewReader(tc.raw), &gemOut, func() {}); rerr != nil {
				t.Fatalf("lossy gemini failed: %v", rerr)
			}
			if !strings.Contains(gemOut.String(), `"finishReason":"STOP"`) {
				t.Fatalf("lossy gemini missing finishReason STOP: %s", gemOut.String())
			}
			// Strict mode must still fail closed.
			var strictOut bytes.Buffer
			if rerr := (&ResponsesToAnthropicSSETranslator{PublicModel: "m", Limits: lim, AllowPrivateReasoningDrop: false}).Translate(strings.NewReader(tc.raw), &strictOut, func() {}); rerr == nil || rerr.Status != 502 {
				t.Fatalf("strict mode must reject CLIProxyAPI Responses quirks, got %v", rerr)
			}
		})
	}
}
