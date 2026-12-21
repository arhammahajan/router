package protocol

import (
	"os"
	"strings"
	"testing"
)

func TestKB20ResponsesAssistantOutputText(t *testing.T) {
	lim := DefaultLimits()
	decoders := []struct {
		name string
		fn   func([]byte, Limits) (*Generation, []Loss, *RouterError)
	}{
		{"chat", DecodeResponsesRequest},
		{"anthropic", DecodeResponsesForAnthropic},
		{"gemini", DecodeResponsesForGemini},
	}

	validBodies := []struct {
		name string
		body string
	}{
		{"plain", `{"model":"m","input":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hi"}]},{"type":"message","role":"user","content":"next"}]}`},
		{"empty_annotations", `{"model":"m","input":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hi","annotations":[]}]},{"type":"message","role":"user","content":"next"}]}`},
		{"empty_logprobs", `{"model":"m","input":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hi","annotations":[],"logprobs":[]}]},{"type":"message","role":"user","content":"next"}]}`},
		{"null_optional", `{"model":"m","input":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hi","annotations":null,"logprobs":null}]},{"type":"message","role":"user","content":"next"}]}`},
	}
	for _, dec := range decoders {
		for _, vb := range validBodies {
			g, losses, rerr := dec.fn([]byte(vb.body), lim)
			if rerr != nil {
				t.Fatalf("%s/%s: unexpected error: %v", dec.name, vb.name, rerr)
			}
			if len(losses) != 0 {
				t.Fatalf("%s/%s: expected no losses, got %+v", dec.name, vb.name, losses)
			}
			if len(g.Messages) != 2 || g.Messages[0].Role != RoleAssistant || len(g.Messages[0].Texts) != 1 || g.Messages[0].Texts[0].Text != "hi" {
				t.Fatalf("%s/%s: unexpected messages: %+v", dec.name, vb.name, g.Messages)
			}
		}

		// Non-assistant roles MUST still reject output_text.
		for _, role := range []string{"user", "system", "developer"} {
			raw := `{"model":"m","input":[{"type":"message","role":"` + role + `","content":[{"type":"output_text","text":"nope"}]}]}`
			if _, _, rerr := dec.fn([]byte(raw), lim); rerr == nil || rerr.Status != 400 || rerr.Code != CodeInvalidGeneration {
				t.Fatalf("%s/role=%s: expected 400 %s, got %v", dec.name, role, CodeInvalidGeneration, rerr)
			}
		}

		// Invalid/unsupported fields on assistant output_text MUST fail closed.
		badBodies := []struct {
			name string
			body string
			code string
		}{
			{"nonempty_annotations", `{"model":"m","input":[{"role":"assistant","content":[{"type":"output_text","text":"hi","annotations":[{"type":"url_citation"}]}]}]}`, CodeInvalidGeneration},
			{"nonempty_logprobs", `{"model":"m","input":[{"role":"assistant","content":[{"type":"output_text","text":"hi","logprobs":[{}]}]}]}`, CodeInvalidGeneration},
			{"malformed_annotations", `{"model":"m","input":[{"role":"assistant","content":[{"type":"output_text","text":"hi","annotations":"bad"}]}]}`, CodeInvalidRequest},
			{"malformed_logprobs", `{"model":"m","input":[{"role":"assistant","content":[{"type":"output_text","text":"hi","logprobs":123}]}]}`, CodeInvalidRequest},
			{"unknown_key", `{"model":"m","input":[{"role":"assistant","content":[{"type":"output_text","text":"hi","extra":1}]}]}`, CodeInvalidGeneration},
			{"missing_text", `{"model":"m","input":[{"role":"assistant","content":[{"type":"output_text"}]}]}`, CodeInvalidRequest},
		}
		for _, bb := range badBodies {
			if _, _, rerr := dec.fn([]byte(bb.body), lim); rerr == nil || rerr.Status != 400 || rerr.Code != bb.code {
				t.Fatalf("%s/%s: expected 400 %s, got %v", dec.name, bb.name, bb.code, rerr)
			}
		}

		// Codex fixture decodes cleanly across all three destinations.
		raw, err := os.ReadFile("testdata/agentgateway/requests/responses/codex-assistant-history.json")
		if err != nil {
			t.Fatalf("read codex fixture: %v", err)
		}
		if _, _, rerr := dec.fn(raw, lim); rerr != nil {
			t.Fatalf("%s/codex-assistant-history: %v", dec.name, rerr)
		}
	}
}

func TestKB23ResponsesEnvelopeMetadataFields(t *testing.T) {
	validExtras := []string{
		`,"frequency_penalty":0.0,"presence_penalty":0.0,"billing":{"payer":"developer"},"image":{"context_compression":"disabled"},"input_transformations":[]`,
		`,"frequency_penalty":-2,"presence_penalty":2,"billing":{"payer":"openai"},"image":{"context_compression":"auto"},"input_transformations":null`,
		`,"frequency_penalty":0.5,"presence_penalty":-0.5,"billing":null,"image":{"context_compression":"enabled"}`,
	}
	for _, extra := range validExtras {
		raw := lunaFullRaw(extra)
		if _, rerr := DecodeResponsesResponse([]byte(raw), DefaultLimits()); rerr != nil {
			t.Fatalf("complete extra %q must pass, got %v", extra, rerr)
		}
		if _, rerr := runR2CStream(t, lunaSSEUpstream(extra, extra), true, DefaultLimits()); rerr != nil {
			t.Fatalf("stream extra %q must pass, got %v", extra, rerr)
		}
	}

	invalidExtras := []string{
		`,"frequency_penalty":"0.0"`,
		`,"frequency_penalty":2.5`,
		`,"presence_penalty":-2.1`,
		`,"presence_penalty":true`,
		`,"billing":"developer"`,
		`,"billing":{"payer":""}`,
		`,"billing":{"payer":123}`,
		`,"image":"disabled"`,
		`,"image":{"context_compression":true}`,
		`,"input_transformations":{}`,
		`,"input_transformations":"none"`,
	}
	for _, extra := range invalidExtras {
		_, rerr := DecodeResponsesResponse([]byte(lunaFullRaw(extra)), DefaultLimits())
		if rerr == nil || rerr.Status != 502 || rerr.Msg != "Upstream returned an invalid response" {
			t.Fatalf("invalid extra %q must fail 502 invalid, got %v", extra, rerr)
		}
	}

	unrepExtras := []struct {
		extra string
		want  string
	}{
		{`,"billing":{"extra":"x"}`, "response.billing.extra"},
		{`,"image":{"extra":"x"}`, "response.image.extra"},
		{`,"image":{"context_compression":"max"}`, "response.image.context_compression"},
		{`,"input_transformations":[{"type":"trim"}]`, "response.input_transformations"},
	}
	for _, tc := range unrepExtras {
		_, rerr := DecodeResponsesResponse([]byte(lunaFullRaw(tc.extra)), DefaultLimits())
		if rerr == nil || rerr.Status != 502 || !strings.Contains(rerr.Msg, tc.want) || !strings.Contains(rerr.Msg, "has no representation") {
			t.Fatalf("unrep extra %q must fail 502 naming %q, got %v", tc.extra, tc.want, rerr)
		}
	}
}

func TestKB24GeminiStreamPromptOnlyNonTerminalUsage(t *testing.T) {
	for _, sse := range []bool{true, false} {
		for _, allowDrop := range []bool{false, true} {
			d := NewGeminiStreamDecoderWithPolicy(DefaultLimits(), sse, allowDrop)
			first := gsBuild(gsTextPart("a"), "", `{"promptTokenCount":9,"totalTokenCount":9}`, "")
			events, rerr := d.DecodeFrame(Frame{Data: first})
			if rerr != nil {
				t.Fatalf("sse=%v lossy=%v non-terminal prompt-only usage must pass, got %v", sse, allowDrop, rerr)
			}
			start, ok := events[0].(ResponseStart)
			if !ok || start.InitialUsage == nil {
				t.Fatalf("sse=%v lossy=%v missing InitialUsage", sse, allowDrop)
			}
			u := start.InitialUsage
			if u.Prompt == nil || *u.Prompt != 9 || u.Completion == nil || *u.Completion != 0 || u.Total == nil || *u.Total != 9 {
				t.Fatalf("sse=%v lossy=%v unexpected InitialUsage: %+v", sse, allowDrop, u)
			}
			terminal := gsBuild(gsTextPart("b"), "MAX_TOKENS", `{"promptTokenCount":9,"candidatesTokenCount":4,"totalTokenCount":13}`, "")
			if _, rerr := d.DecodeFrame(Frame{Data: terminal}); rerr != nil {
				t.Fatalf("sse=%v lossy=%v terminal usage failed: %v", sse, allowDrop, rerr)
			}
			if !sse {
				if _, rerr := d.DecodeFrame(Frame{Closed: true}); rerr != nil {
					t.Fatalf("lossy=%v array close failed: %v", allowDrop, rerr)
				}
			}
		}

		// Non-terminal chunk with prompt != total and omitted candidatesTokenCount must fail.
		dMismatch := NewGeminiStreamDecoder(DefaultLimits(), sse)
		badFirst := gsBuild(gsTextPart("a"), "", `{"promptTokenCount":9,"totalTokenCount":12}`, "")
		if _, rerr := dMismatch.DecodeFrame(Frame{Data: badFirst}); rerr == nil || rerr.Status != 502 {
			t.Fatalf("sse=%v non-terminal mismatched prompt/total without candidates must 502, got %v", sse, rerr)
		}

		// Terminal chunk omitting candidatesTokenCount must still fail even when prompt == total.
		dTerm := NewGeminiStreamDecoder(DefaultLimits(), sse)
		badTerm := gsBuild(gsTextPart("a"), "STOP", `{"promptTokenCount":9,"totalTokenCount":9}`, "")
		if _, rerr := dTerm.DecodeFrame(Frame{Data: badTerm}); rerr == nil || rerr.Status != 502 {
			t.Fatalf("sse=%v terminal without candidatesTokenCount must 502, got %v", sse, rerr)
		}
	}

	// Complete response usage parser stays strict.
	if _, rerr := geminiParseUsage([]byte(`{"promptTokenCount":9,"totalTokenCount":9}`)); rerr == nil || rerr.Status != 502 {
		t.Fatalf("complete geminiParseUsage without candidatesTokenCount must 502, got %v", rerr)
	}
}

func TestKB25GeminiThinkingLevelCaseInsensitive(t *testing.T) {
	lim := DefaultLimits()
	decoders := []struct {
		name string
		fn   func([]byte) (*Generation, []Loss, *RouterError)
	}{
		{"chat", func(raw []byte) (*Generation, []Loss, *RouterError) { return DecodeGeminiRequest(raw, "m", false, lim) }},
		{"anthropic", func(raw []byte) (*Generation, []Loss, *RouterError) {
			return DecodeGeminiForAnthropic(raw, "m", false, lim)
		}},
		{"responses", func(raw []byte) (*Generation, []Loss, *RouterError) {
			return DecodeGeminiForResponses(raw, "m", false, lim)
		}},
	}

	for _, dec := range decoders {
		for rawLvl, want := range map[string]string{
			"minimal": "minimal",
			"low":     "low",
			"medium":  "medium",
			"high":    "high",
			"High":    "high",
		} {
			g, _, rerr := dec.fn([]byte(gemBody(`"thinkingLevel":"` + rawLvl + `"`)))
			if rerr != nil {
				t.Fatalf("%s level %q failed: %v", dec.name, rawLvl, rerr)
			}
			if got, ok := g.Reasoning.Level(); !ok || got != want {
				t.Fatalf("%s level %q decoded to (%q,%v), want %q", dec.name, rawLvl, got, ok, want)
			}
		}
		// Lowercase unspecified is absent, no error.
		gUnspec, _, rerr := dec.fn([]byte(gemBody(`"thinkingLevel":"thinking_level_unspecified"`)))
		if rerr != nil || gUnspec.Reasoning.IsPresent() {
			t.Fatalf("%s lowercase unspecified: got (%+v, %v)", dec.name, gUnspec.Reasoning, rerr)
		}
		// XHIGH remains rejected in every case.
		for _, bad := range []string{"XHIGH", "xhigh", "XHigh", "higher", "high ", ""} {
			if _, _, rerr := dec.fn([]byte(gemBody(`"thinkingLevel":"` + bad + `"`))); rerr == nil || rerr.Status != 400 {
				t.Fatalf("%s level %q must fail 400, got %v", dec.name, bad, rerr)
			}
		}
	}
}
