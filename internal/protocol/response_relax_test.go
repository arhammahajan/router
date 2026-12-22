package protocol

import (
	"bytes"
	"io"
	"strings"
	"testing"
	"testing/iotest"
)

func relaxStream(t *testing.T, source Dialect, in string, array bool, lim Limits) string {
	t.Helper()
	// One byte per read exercises every split point.
	src := io.NopCloser(iotest.OneByteReader(strings.NewReader(in)))
	out, err := io.ReadAll(NewResponseRelaxer(source, lim).Stream(src, array))
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func TestRelaxStreamKeepsUnaffectedBytes(t *testing.T) {
	lim := DefaultLimits()
	for name, in := range map[string]string{
		"plain":     "data: {\"id\":\"c\", \"choices\":[{\"index\":0,\"delta\":{\"content\":\"<a>\"}}]}\r\n\r\ndata: [DONE]\n\n",
		"comments":  ": keepalive\n\n: another\n\ndata: {\"id\":\"c\"}\n\n",
		"malformed": "data: {\"choices\": [\n\ndata: nope\n\n",
		"truncated": "data: {\"id\":\"c\"}\n\ndata: {\"id\":\"c\"",
	} {
		if got := relaxStream(t, DialectChat, in, false, lim); got != in {
			t.Errorf("%s: changed\n%q\n%q", name, in, got)
		}
	}
	array := "[{\"candidates\":[{\"index\":0,\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"}{\\\"\"}]}}]}\n,\r\n{\"modelVersion\":\"m\"}]"
	if got := relaxStream(t, DialectGemini, array, true, lim); got != array {
		t.Errorf("array changed\n%q\n%q", array, got)
	}
}

func TestRelaxStreamArrayElements(t *testing.T) {
	in := `[{"candidates":[{"index":0,"groundingMetadata":{"a":"}"},"content":{"role":"model","parts":[{"text":"hm","thought":true},{"text":"hi"}]}}]},{"modelVersion":"m"}]`
	want := `[{"candidates":[{"content":{"parts":[{"text":"hi"}],"role":"model"},"index":0}]},{"modelVersion":"m"}]`
	if got := relaxStream(t, DialectGemini, in, true, DefaultLimits()); got != want {
		t.Errorf("got %s", got)
	}
}

func TestRelaxStreamOversizedEventPassesThrough(t *testing.T) {
	lim := DefaultLimits()
	lim.MaxFrameBytes = 64
	in := "data: {\"citations\":[1],\"choices\":[" + strings.Repeat(" ", 200) + "]}\n\ndata: {\"citations\":[1]}\n\n"
	if got := relaxStream(t, DialectChat, in, false, lim); got != in {
		t.Errorf("oversized event was not left to the decoder: %q", got)
	}
}

func TestRelaxStreamForwardsReadErrors(t *testing.T) {
	src := io.NopCloser(io.MultiReader(strings.NewReader("data: {}\n\ndata: par"), iotest.ErrReader(ErrStreamStalled)))
	out, err := io.ReadAll(NewResponseRelaxer(DialectChat, DefaultLimits()).Stream(src, false))
	if err != ErrStreamStalled || string(out) != "data: {}\n\ndata: par" {
		t.Errorf("got %q, %v", out, err)
	}
}

// A refusal is an answer: every dialect must be able to deliver it in lossy
// mode, complete and streamed, with a finish that does not read as success.
func TestLossyRefusalReachesEveryDialect(t *testing.T) {
	lim := DefaultLimits()
	policy := AnthropicResponsePolicy{AllowGatewayBillingDrop: true, AllowPrivateReasoningDrop: true}
	chat, rerr := DecodeChatResponseWithPolicy([]byte(`{"id":"c","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":null,"refusal":"no can do"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`), lim, true)
	if rerr != nil {
		t.Fatal(rerr)
	}
	responses, rerr := DecodeResponsesResponseWithPolicy([]byte(`{"id":"r","object":"response","created_at":1,"model":"m","status":"completed","output":[{"type":"message","id":"m","role":"assistant","status":"completed","content":[{"type":"refusal","refusal":"no can do"}]}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`), lim, true)
	if rerr != nil {
		t.Fatal(rerr)
	}
	anthropic, rerr := DecodeAnthropicResponseWithOptions([]byte(`{"id":"a","type":"message","role":"assistant","model":"m","content":[{"type":"text","text":"no can do"}],"stop_reason":"refusal","stop_sequence":null,"usage":{"input_tokens":1,"output_tokens":1}}`), lim, policy)
	if rerr != nil {
		t.Fatal(rerr)
	}
	encoders := map[Dialect]struct {
		json   func(Response) ([]byte, *RouterError)
		stream func() EventEncoder
		finish string
	}{
		DialectChat: {func(r Response) ([]byte, *RouterError) { return EncodeChatResponse(r, "p") },
			func() EventEncoder { return NewChatEventEncoder("p", true, lim) }, `"content_filter"`},
		DialectResponses: {func(r Response) ([]byte, *RouterError) { return EncodeResponsesResponse(r, "p") },
			func() EventEncoder { return NewResponsesEventEncoder("p", lim) }, ``},
		DialectAnthropic: {func(r Response) ([]byte, *RouterError) { return EncodeAnthropicResponseWithPolicy(r, "p", true) },
			func() EventEncoder { return NewAnthropicEventEncoderWithPolicy("p", lim, true) }, `"stop_reason":"refusal"`},
		DialectGemini: {func(r Response) ([]byte, *RouterError) { return EncodeGeminiResponse(r, "p") },
			func() EventEncoder { return NewGeminiEventEncoder("p", lim, true) }, `"finishReason":"SAFETY"`},
	}
	for _, resp := range []Response{chat, responses, anthropic} {
		for dest, enc := range encoders {
			if dest == resp.Source {
				continue
			}
			body, rerr := enc.json(resp)
			if rerr != nil {
				t.Errorf("%s->%s: %v", resp.Source, dest, rerr)
				continue
			}
			if !bytes.Contains(body, []byte("no can do")) || !bytes.Contains(body, []byte(enc.finish)) {
				t.Errorf("%s->%s: %s", resp.Source, dest, body)
			}
			var out bytes.Buffer
			encoder := enc.stream()
			for _, ev := range responseEvents(t, resp) {
				if eerr := encoder.Encode(&out, func() {}, ev); eerr != nil {
					t.Fatalf("%s->%s stream: %v", resp.Source, dest, eerr.Err)
				}
			}
			if !strings.Contains(out.String(), "no can do") || !strings.Contains(out.String(), enc.finish) {
				t.Errorf("%s->%s stream: %s", resp.Source, dest, out.String())
			}
			strict := resp
			strict.Lossy = false
			if _, rerr := enc.json(strict); dest == DialectGemini && rerr == nil {
				t.Errorf("%s->%s: strict must refuse", resp.Source, dest)
			}
		}
	}
}

func responseEvents(t *testing.T, resp Response) []ResponseEvent {
	t.Helper()
	evs := []ResponseEvent{ResponseStart{ID: resp.ID, Model: resp.Model, Source: resp.Source, Lossy: resp.Lossy}}
	for _, item := range resp.Items {
		kind, text := BlockText, ""
		switch v := item.(type) {
		case TextItem:
			text = v.Text
		case RefusalItem:
			kind, text = BlockRefusal, v.Text
		}
		open, rerr := NewBlockOpen(item.responseItemID(), kind, "", "")
		if rerr != nil {
			t.Fatal(rerr)
		}
		frag, rerr := NewTextFragment(item.responseItemID(), text)
		if rerr != nil {
			t.Fatal(rerr)
		}
		evs = append(evs, open, frag, BlockClose{Item: item.responseItemID()})
	}
	done, rerr := NewCompletionEvent(resp.Finish)
	if rerr != nil {
		t.Fatal(rerr)
	}
	return append(evs, UsageEvent{Usage: resp.Usage}, done)
}

func TestRelaxNotesOnlyWhatCarriedInformation(t *testing.T) {
	for _, tc := range []struct {
		source Dialect
		body   string
		want   string
	}{
		{DialectChat, `{"choices":[{"index":0,"logprobs":null,"message":{"content":"a","annotations":[]}}],"extra":null}`, ""},
		{DialectChat, `{"choices":[{"index":0,"logprobs":{"content":[1]},"message":{"content":[{"type":"thinking","thinking":[]},{"type":"text","text":"a"}]}}]}`,
			"dropped response.choices.logprobs;dropped response.choices.message.content.thinking"},
		{DialectChat, `{"choices":[],"usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":9}}`, "approximated response.usage.completion_tokens"},
		{DialectAnthropic, `{"content":[{"type":"text","text":"a","citations":null}],"stop_reason":"pause_turn"}`, "approximated response.stop_reason"},
		{DialectAnthropic, `{"content":[{"type":"<script>"}]}`, "dropped response.content.unknown"},
		{DialectResponses, `{"output":[{"type":"reasoning","summary":[],"encrypted_content":"x"}],"tools":[1],"top_logprobs":2}`, ""},
		{DialectResponses, `{"status":"incomplete","incomplete_details":{"reason":"max_context_length"}}`, "approximated response.incomplete_details.reason"},
		{DialectGemini, `{"candidates":[{"finishReason":"MAX_TOKENS","content":{"role":"model"}}],"usageMetadata":{"promptTokenCount":3,"thoughtsTokenCount":4,"totalTokenCount":7}}`, ""},
	} {
		r := NewResponseRelaxer(tc.source, DefaultLimits())
		out := r.JSON([]byte(tc.body))
		var got []string
		for _, l := range r.Losses() {
			got = append(got, l.Action+" "+l.Field)
		}
		if strings.Join(got, ";") != tc.want {
			t.Errorf("%s %s\n got %v\nwant %s\nbody %s", tc.source, tc.body, got, tc.want, out)
		}
	}
}
