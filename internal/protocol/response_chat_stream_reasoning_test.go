// Kimi-class native Chat SSE delta.reasoning variant: live instances vary
// between delta.reasoning (string) and delta.reasoning_content. Both are
// provider-private chain-of-thought with identical policy: absent/null/""
// is exact, malformed is 502 in both modes, substantive is strict-502 and
// lossy-dropped. Dropped bytes never become text and never affect finish;
// finish plus authoritative usage plus [DONE] remain required.
package protocol

import (
	"strings"
	"testing"
)

func TestChatStreamReasoningVariantSubstantiveBeforeVisible(t *testing.T) {
	secret := "kimi-stream-private-abc"
	usage := csUsage(9, 4)
	datas := []string{
		csReasonChunk(`{"reasoning":"`+secret+`"}`, ""),
		csReasonChunk(`{"reasoning":" more"}`, ""),
		csReasonChunk(`{"content":"hi"}`, ""),
		csReasonChunk(`{}`, "stop"),
		csUsageChunk(usage),
		"[DONE]",
	}
	// Strict: first reasoning delta is 502 with the value-free path.
	dec := NewChatStreamDecoderWithPolicy(DefaultLimits(), false)
	if _, rerr := dec.DecodeFrame(Frame{Data: datas[0]}); rerr == nil || rerr.Status != 502 {
		t.Fatalf("strict reasoning delta must 502, got %v", rerr)
	} else {
		if !strings.Contains(rerr.Msg, "chunk.choices[0].delta.reasoning") {
			t.Fatalf("strict stream error must name path: %q", rerr.Msg)
		}
		if strings.Contains(rerr.Msg, secret) {
			t.Fatalf("strict stream error echoes private content: %q", rerr.Msg)
		}
	}
	// Lossy: drops reasoning, emits only visible text, terminates.
	dec = NewChatStreamDecoderWithPolicy(DefaultLimits(), true)
	var all []ResponseEvent
	for _, d := range datas {
		evs, rerr := dec.DecodeFrame(Frame{Data: d})
		if rerr != nil {
			t.Fatalf("lossy DecodeFrame(%q): %v", d, rerr)
		}
		all = append(all, evs...)
	}
	if tail, rerr := dec.Close(); rerr != nil || len(tail) != 0 {
		t.Fatalf("Close = %v %v, want no events", tail, rerr)
	}
	var texts []string
	for _, ev := range all {
		if f, ok := ev.(TextFragment); ok {
			texts = append(texts, f.Text)
		}
	}
	if len(texts) != 1 || texts[0] != "hi" {
		t.Fatalf("lossy text fragments = %q, want [hi]", texts)
	}
	var sawUsage, sawComplete bool
	for _, ev := range all {
		if u, ok := ev.(UsageEvent); ok && u.Terminal() {
			sawUsage = true
		}
		if c, ok := ev.(CompletionEvent); ok && c.Finish.Kind == FinishStop {
			sawComplete = true
		}
	}
	if !sawUsage || !sawComplete {
		t.Fatalf("lossy terminal missing usage=%v complete=%v: %#v", sawUsage, sawComplete, all)
	}
	var joined string
	for _, s := range texts {
		joined += s
	}
	if strings.Contains(joined, secret) || strings.Contains(joined, "more") {
		t.Fatalf("stream projected private reasoning to text: %q", joined)
	}
}

func TestChatStreamReasoningVariantExact(t *testing.T) {
	usage := csUsage(9, 4)
	// Null and empty-string reasoning alongside content/finish is exact in
	// both modes; omitted entirely is identical.
	for _, policy := range []bool{false, true} {
		for _, frag := range []string{`{"reasoning":null}`, `{"reasoning":""}`} {
			dec := NewChatStreamDecoderWithPolicy(DefaultLimits(), policy)
			datas := []string{
				csReasonChunk(`{"content":"hi"}`, ""),
				csReasonChunk(frag, "stop"),
				csUsageChunk(usage),
				"[DONE]",
			}
			var all []ResponseEvent
			for _, d := range datas {
				evs, rerr := dec.DecodeFrame(Frame{Data: d})
				if rerr != nil {
					t.Fatalf("policy=%v frag=%s DecodeFrame(%q): %v", policy, frag, d, rerr)
				}
				all = append(all, evs...)
			}
			if _, rerr := dec.Close(); rerr != nil {
				t.Fatalf("policy=%v frag=%s Close: %v", policy, frag, rerr)
			}
			if _, ok := all[len(all)-1].(CompletionEvent); !ok {
				t.Fatalf("policy=%v frag=%s terminal = %T, want CompletionEvent", policy, frag, all[len(all)-1])
			}
		}
	}
}

func TestChatStreamReasoningVariantMalformed(t *testing.T) {
	// Malformed reasoning types fail in both modes at the first frame.
	for _, frag := range []string{`{"reasoning":5}`, `{"reasoning":true}`, `{"reasoning":[]}`, `{"reasoning":{}}`} {
		for _, policy := range []bool{false, true} {
			dec := NewChatStreamDecoderWithPolicy(DefaultLimits(), policy)
			if _, rerr := dec.DecodeFrame(Frame{Data: csReasonChunk(frag, "")}); rerr == nil || rerr.Status != 502 {
				t.Fatalf("policy=%v malformed %s must 502, got %v", policy, frag, rerr)
			}
		}
	}
}

func TestChatStreamReasoningVariantPostFinish(t *testing.T) {
	usage := csUsage(5, 2)
	// Empty reasoning after the finish marker stays exact in both modes.
	for _, policy := range []bool{false, true} {
		dec := NewChatStreamDecoderWithPolicy(DefaultLimits(), policy)
		datas := []string{
			csReasonChunk(`{"content":"hi"}`, ""),
			csReasonChunk(`{}`, "stop"),
			csReasonChunk(`{"reasoning":""}`, ""),
			csReasonChunk(`{"reasoning":null}`, ""),
			csUsageChunk(usage),
			"[DONE]",
		}
		for _, d := range datas {
			if _, rerr := dec.DecodeFrame(Frame{Data: d}); rerr != nil {
				t.Fatalf("policy=%v post-finish empty DecodeFrame(%q): %v", policy, d, rerr)
			}
		}
		if _, rerr := dec.Close(); rerr != nil {
			t.Fatalf("policy=%v post-finish empty Close: %v", policy, rerr)
		}
	}
	// Substantive reasoning after finish is rejected even with the lossy
	// drop: terminal content is closed and only empty deltas may follow.
	for _, policy := range []bool{false, true} {
		dec := NewChatStreamDecoderWithPolicy(DefaultLimits(), policy)
		prefix := []string{
			csReasonChunk(`{"content":"hi"}`, ""),
			csReasonChunk(`{}`, "stop"),
		}
		for _, d := range prefix {
			if _, rerr := dec.DecodeFrame(Frame{Data: d}); rerr != nil {
				t.Fatalf("policy=%v prefix DecodeFrame(%q): %v", policy, d, rerr)
			}
		}
		if _, rerr := dec.DecodeFrame(Frame{Data: csReasonChunk(`{"reasoning":"late"}`, "")}); rerr == nil || rerr.Status != 502 {
			t.Fatalf("policy=%v post-finish substantive must 502, got %v", policy, rerr)
		}
	}
}

func TestChatStreamReasoningVariantNoTruncationExcuse(t *testing.T) {
	// Reasoning drop does not excuse truncation: usage plus [DONE] remain
	// required.
	dec := NewChatStreamDecoderWithPolicy(DefaultLimits(), true)
	truncated := []string{
		csReasonChunk(`{"reasoning":"think"}`, ""),
		csReasonChunk(`{"content":"hi"}`, ""),
		csReasonChunk(`{}`, "stop"),
		"[DONE]",
	}
	failed := false
	for _, d := range truncated {
		if _, rerr := dec.DecodeFrame(Frame{Data: d}); rerr != nil {
			failed = true
			break
		}
	}
	if !failed {
		if _, rerr := dec.Close(); rerr == nil {
			t.Fatal("truncated stream (missing usage) must fail even with reasoning drop")
		}
	}
}

func TestChatStreamReasoningDetails(t *testing.T) {
	secret := "private-stream-detail-xyz"
	usage := csUsage(9, 4)
	// Null and empty arrays are exact in both strict and lossy modes.
	for _, policy := range []bool{false, true} {
		for _, frag := range []string{`{"reasoning_details":null}`, `{"reasoning_details":[]}`} {
			dec := NewChatStreamDecoderWithPolicy(DefaultLimits(), policy)
			datas := []string{
				csReasonChunk(`{"content":"hi"}`, ""),
				csReasonChunk(frag, "stop"),
				csUsageChunk(usage),
				"[DONE]",
			}
			for _, d := range datas {
				if _, rerr := dec.DecodeFrame(Frame{Data: d}); rerr != nil {
					t.Fatalf("policy=%v frag=%s DecodeFrame(%q): %v", policy, frag, d, rerr)
				}
			}
			if _, rerr := dec.Close(); rerr != nil {
				t.Fatalf("policy=%v frag=%s Close: %v", policy, frag, rerr)
			}
		}
	}
	detail := `[{"type":"reasoning.text","text":"` + secret + `","format":"unknown","index":0}]`
	datas := []string{
		csReasonChunk(`{"reasoning_details":`+detail+`}`, ""),
		csReasonChunk(`{"content":"ok"}`, ""),
		csReasonChunk(`{}`, "stop"),
		csUsageChunk(usage),
		"[DONE]",
	}
	// Strict refuses substantive delta.reasoning_details with a value-free path.
	dec := NewChatStreamDecoderWithPolicy(DefaultLimits(), false)
	if _, rerr := dec.DecodeFrame(Frame{Data: datas[0]}); rerr == nil || rerr.Status != 502 {
		t.Fatalf("strict reasoning_details must 502, got %v", rerr)
	} else if !strings.Contains(rerr.Msg, "chunk.choices[0].delta.reasoning_details") {
		t.Fatalf("strict error missing path: %q", rerr.Msg)
	} else if strings.Contains(rerr.Msg, secret) {
		t.Fatalf("strict error leaked secret: %q", rerr.Msg)
	}
	// Lossy drops substantive delta.reasoning_details and emits only visible text.
	dec = NewChatStreamDecoderWithPolicy(DefaultLimits(), true)
	var texts []string
	for _, d := range datas {
		evs, rerr := dec.DecodeFrame(Frame{Data: d})
		if rerr != nil {
			t.Fatalf("lossy DecodeFrame(%q): %v", d, rerr)
		}
		for _, ev := range evs {
			if f, ok := ev.(TextFragment); ok {
				texts = append(texts, f.Text)
			}
		}
	}
	if _, rerr := dec.Close(); rerr != nil {
		t.Fatalf("lossy Close: %v", rerr)
	}
	if len(texts) != 1 || texts[0] != "ok" {
		t.Fatalf("lossy texts = %q, want [ok]", texts)
	}
	// Malformed, unknown variants, unknown keys, and oversized payloads fail in both modes.
	big := strings.Repeat("r", DefaultLimits().MaxArgsChars+1)
	badDetails := []string{
		`"nope"`,
		`{}`,
		`5`,
		`[{"type":"reasoning.other","text":"x","format":"f","index":0}]`,
		`[{"type":"reasoning.text","text":"x","format":"f","index":0,"extra":1}]`,
		`[{"type":"reasoning.text","text":"x","format":"f","index":0},{"type":"reasoning.text","text":"y","format":"f","index":0}]`,
		`[{"type":"reasoning.text","text":"x","format":"f"}]`,
		`[{"type":"reasoning.text","text":"` + big + `","format":"f","index":0}]`,
	}
	for _, bad := range badDetails {
		for _, policy := range []bool{false, true} {
			dec := NewChatStreamDecoderWithPolicy(DefaultLimits(), policy)
			if _, rerr := dec.DecodeFrame(Frame{Data: csReasonChunk(`{"reasoning_details":`+bad+`}`, "")}); rerr == nil || rerr.Status != 502 {
				t.Fatalf("policy=%v bad reasoning_details %s must 502, got %v", policy, bad[:min(len(bad), 40)], rerr)
			}
		}
	}
	// Post-finish: empty reasoning_details stays ok; substantive fails in both modes.
	for _, policy := range []bool{false, true} {
		dec := NewChatStreamDecoderWithPolicy(DefaultLimits(), policy)
		for _, d := range []string{csReasonChunk(`{"content":"hi"}`, ""), csReasonChunk(`{}`, "stop")} {
			if _, rerr := dec.DecodeFrame(Frame{Data: d}); rerr != nil {
				t.Fatalf("policy=%v prefix: %v", policy, rerr)
			}
		}
		if _, rerr := dec.DecodeFrame(Frame{Data: csReasonChunk(`{"reasoning_details":[]}`, "")}); rerr != nil {
			t.Fatalf("policy=%v post-finish empty reasoning_details: %v", policy, rerr)
		}
		if _, rerr := dec.DecodeFrame(Frame{Data: csReasonChunk(`{"reasoning_details":`+detail+`}`, "")}); rerr == nil || rerr.Status != 502 {
			t.Fatalf("policy=%v post-finish substantive reasoning_details must 502, got %v", policy, rerr)
		}
	}
}

func TestChatStreamVLLMStopReasonNull(t *testing.T) {
	finishNull := `{"id":"chatcmpl-7","object":"chat.completion.chunk","created":1700000000,"model":"gpt-4o","choices":[{"index":0,"delta":{"content":""},"logprobs":null,"finish_reason":"stop","stop_reason":null}]}`
	datas := []string{
		csReasonChunk(`{"reasoning":"step"}`, ""),
		csReasonChunk(`{"content":"4"}`, ""),
		finishNull,
		csUsageChunk(csUsage(3, 2)),
		"[DONE]",
	}
	dec := NewChatStreamDecoderWithPolicy(DefaultLimits(), true)
	for _, d := range datas {
		if _, rerr := dec.DecodeFrame(Frame{Data: d}); rerr != nil {
			t.Fatalf("lossy DecodeFrame(%q): %v", d, rerr)
		}
	}
	if _, rerr := dec.Close(); rerr != nil {
		t.Fatalf("lossy Close: %v", rerr)
	}
	// Non-null stop_reason stays unrepresentable in both modes.
	finishNonNull := `{"id":"chatcmpl-9","object":"chat.completion.chunk","created":1,"model":"Qwen/Qwen3-8B","choices":[{"index":0,"delta":{"content":""},"finish_reason":"stop","stop_reason":"STOPPROBE"}]}`
	for _, policy := range []bool{false, true} {
		dec := NewChatStreamDecoderWithPolicy(DefaultLimits(), policy)
		if _, rerr := dec.DecodeFrame(Frame{Data: finishNonNull}); rerr == nil || rerr.Status != 502 || !strings.Contains(rerr.Msg, "chunk.choices[0].stop_reason") {
			t.Fatalf("policy=%v non-null stop_reason must fail 502 with path, got %v", policy, rerr)
		} else if strings.Contains(rerr.Msg, "STOPPROBE") {
			t.Fatalf("policy=%v stop_reason error leaked value: %q", policy, rerr.Msg)
		}
	}
}
