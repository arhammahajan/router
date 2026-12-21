package protocol

import (
	"encoding/json"
	"testing"
)

func TestDecodeAnthropicStripsBillingHeaderAcrossAllDestinations(t *testing.T) {
	type decoderCase struct {
		name           string
		decodeDefault  func([]byte, Limits) (*Generation, []Loss, *RouterError)
		decodeWithOpts func([]byte, Limits, AnthropicDecodeOptions) (*Generation, []Loss, *RouterError)
		encode         func(*Generation) ([]byte, *RouterError)
		checkMulti     func(*testing.T, []byte)
		checkSingle    func(*testing.T, []byte)
		checkPreserved func(*testing.T, []byte)
	}

	encodeChat := func(g *Generation) ([]byte, *RouterError) {
		return EncodeChatRequest(g, PlannedEffort{}, "up")
	}
	encodeResp := func(g *Generation) ([]byte, *RouterError) {
		return EncodeResponsesRequest(g, PlannedEffort{}, "up")
	}
	encodeGem := func(g *Generation) ([]byte, *RouterError) {
		return EncodeGeminiRequestWithPlan(g, PlannedEffort{})
	}
	encodeCountResp := func(g *Generation) ([]byte, *RouterError) {
		return EncodeResponsesCountTokensRequest(g, PlannedEffort{}, "up")
	}
	encodeCountGem := func(g *Generation) ([]byte, *RouterError) {
		return EncodeGeminiCountTokensRequest(g, PlannedEffort{}, "up")
	}

	assertChatSystem := func(want []string) func(*testing.T, []byte) {
		return func(t *testing.T, wire []byte) {
			t.Helper()
			var body struct {
				Messages []struct {
					Role    string `json:"role"`
					Content any    `json:"content"`
				} `json:"messages"`
			}
			if err := json.Unmarshal(wire, &body); err != nil {
				t.Fatalf("unmarshal chat wire: %v", err)
			}
			var got []string
			for _, m := range body.Messages {
				if m.Role != "system" {
					continue
				}
				switch c := m.Content.(type) {
				case string:
					got = append(got, c)
				case []any:
					for _, rawPart := range c {
						pm, _ := rawPart.(map[string]any)
						if s, ok := pm["text"].(string); ok {
							got = append(got, s)
						}
					}
				default:
					t.Fatalf("unexpected chat system content %T: %#v", m.Content, m.Content)
				}
			}
			if len(got) != len(want) {
				t.Fatalf("chat system texts = %#v, want %#v", got, want)
			}
			for i := range want {
				if got[i] != want[i] {
					t.Fatalf("chat system[%d] = %q, want %q", i, got[i], want[i])
				}
			}
		}
	}

	assertResponsesSystem := func(want []string) func(*testing.T, []byte) {
		return func(t *testing.T, wire []byte) {
			t.Helper()
			var body map[string]any
			if err := json.Unmarshal(wire, &body); err != nil {
				t.Fatalf("unmarshal responses wire: %v", err)
			}
			var got []string
			if inst, ok := body["instructions"].(string); ok && inst != "" {
				got = append(got, inst)
			}
			input, _ := body["input"].([]any)
			for _, rawItem := range input {
				item, ok := rawItem.(map[string]any)
				if !ok || (item["role"] != "system" && item["role"] != "developer") {
					continue
				}
				switch c := item["content"].(type) {
				case string:
					got = append(got, c)
				case []any:
					for _, rawPart := range c {
						pm, _ := rawPart.(map[string]any)
						if s, ok := pm["text"].(string); ok {
							got = append(got, s)
						}
					}
				}
			}
			if len(want) == 0 {
				if _, hasInst := body["instructions"]; hasInst {
					t.Fatalf("expected no instructions field, got %#v", body["instructions"])
				}
				if len(got) != 0 {
					t.Fatalf("expected no system messages, got %#v", got)
				}
				return
			}
			if len(got) != len(want) {
				t.Fatalf("responses system texts = %#v, want %#v (wire=%s)", got, want, wire)
			}
			for i := range want {
				if got[i] != want[i] {
					t.Fatalf("responses system[%d] = %q, want %q", i, got[i], want[i])
				}
			}
		}
	}

	assertGeminiSystem := func(wrapped bool, want []string) func(*testing.T, []byte) {
		return func(t *testing.T, wire []byte) {
			t.Helper()
			var root map[string]any
			if err := json.Unmarshal(wire, &root); err != nil {
				t.Fatalf("unmarshal gemini wire: %v", err)
			}
			if wrapped {
				root, _ = root["generateContentRequest"].(map[string]any)
			}
			si, hasSI := root["systemInstruction"]
			if len(want) == 0 {
				if hasSI {
					t.Fatalf("expected no systemInstruction, got %#v", si)
				}
				return
			}
			if !hasSI {
				t.Fatalf("expected systemInstruction %#v, got none", want)
			}
			siObj, _ := si.(map[string]any)
			parts, _ := siObj["parts"].([]any)
			var got []string
			for _, p := range parts {
				pm, _ := p.(map[string]any)
				if s, ok := pm["text"].(string); ok {
					got = append(got, s)
				}
			}
			if len(got) != len(want) {
				t.Fatalf("gemini systemInstruction texts = %#v, want %#v", got, want)
			}
			for i := range want {
				if got[i] != want[i] {
					t.Fatalf("gemini systemInstruction[%d] = %q, want %q", i, got[i], want[i])
				}
			}
		}
	}

	const billingText = "x-anthropic-billing-header: cc_version=2.1.353.7ba; cc_entrypoint=sdk-cli;"
	const promptText = "You are a helpful coding assistant."

	cases := []decoderCase{
		{
			name:           "chat",
			decodeDefault:  DecodeAnthropicRequest,
			decodeWithOpts: DecodeAnthropicRequestWithOptions,
			encode:         encodeChat,
			checkMulti:     assertChatSystem([]string{promptText}),
			checkSingle:    assertChatSystem(nil),
			checkPreserved: assertChatSystem([]string{billingText + promptText}),
		},
		{
			name:           "responses",
			decodeDefault:  DecodeAnthropicForResponses,
			decodeWithOpts: DecodeAnthropicForResponsesWithOptions,
			encode:         encodeResp,
			checkMulti:     assertResponsesSystem([]string{promptText}),
			checkSingle:    assertResponsesSystem(nil),
			checkPreserved: assertResponsesSystem([]string{billingText, promptText}),
		},
		{
			name:           "gemini",
			decodeDefault:  DecodeAnthropicForGemini,
			decodeWithOpts: DecodeAnthropicForGeminiWithOptions,
			encode:         encodeGem,
			checkMulti:     assertGeminiSystem(false, []string{promptText}),
			checkSingle:    assertGeminiSystem(false, nil),
			checkPreserved: assertGeminiSystem(false, []string{billingText, promptText}),
		},
		{
			name:           "count_tokens_responses",
			decodeDefault:  DecodeAnthropicCountTokensForResponses,
			decodeWithOpts: DecodeAnthropicCountTokensForResponsesWithOptions,
			encode:         encodeCountResp,
			checkMulti:     assertResponsesSystem([]string{promptText}),
			checkSingle:    assertResponsesSystem(nil),
			checkPreserved: assertResponsesSystem([]string{billingText, promptText}),
		},
		{
			name:           "count_tokens_gemini",
			decodeDefault:  DecodeAnthropicCountTokensForGemini,
			decodeWithOpts: DecodeAnthropicCountTokensForGeminiWithOptions,
			encode:         encodeCountGem,
			checkMulti:     assertGeminiSystem(true, []string{promptText}),
			checkSingle:    assertGeminiSystem(true, nil),
			checkPreserved: assertGeminiSystem(true, []string{billingText, promptText}),
		},
	}

	multiBody := `{"model":"claude-sonnet-4-5","max_tokens":64,"system":[{"type":"text","text":"` + billingText + `"},{"type":"text","text":"` + promptText + `"}],"messages":[{"role":"user","content":"hi"}]}`
	singleBody := `{"model":"claude-sonnet-4-5","max_tokens":64,"system":[{"type":"text","text":"` + billingText + `"}],"messages":[{"role":"user","content":"hi"}]}`

	for _, tc := range cases {
		t.Run(tc.name+"/multi_block_stripped_strict_and_lossy", func(t *testing.T) {
			g, losses, rerr := tc.decodeDefault([]byte(multiBody), DefaultLimits())
			if rerr != nil {
				t.Fatalf("unexpected error: %v", rerr)
			}
			if len(losses) != 0 {
				t.Fatalf("stripping billing header must not record any loss, got %+v", losses)
			}
			if _, rerr := EnforcePolicy(losses, false); rerr != nil {
				t.Fatalf("strict policy refused: %v", rerr)
			}
			wire, rerr := tc.encode(g)
			if rerr != nil {
				t.Fatalf("encode failed: %v", rerr)
			}
			tc.checkMulti(t, wire)
		})

		t.Run(tc.name+"/single_block_omits_system", func(t *testing.T) {
			g, losses, rerr := tc.decodeDefault([]byte(singleBody), DefaultLimits())
			if rerr != nil {
				t.Fatalf("unexpected error: %v", rerr)
			}
			if len(losses) != 0 {
				t.Fatalf("stripping single billing header must not record any loss, got %+v", losses)
			}
			for _, m := range g.Messages {
				if m.Role == RoleSystem {
					t.Fatalf("expected no RoleSystem message in IR, got %+v", m)
				}
			}
			wire, rerr := tc.encode(g)
			if rerr != nil {
				t.Fatalf("encode failed: %v", rerr)
			}
			tc.checkSingle(t, wire)
		})

		t.Run(tc.name+"/opt_false_preserves_verbatim", func(t *testing.T) {
			g, losses, rerr := tc.decodeWithOpts([]byte(multiBody), DefaultLimits(), AnthropicDecodeOptions{StripClaudeBillingHeader: false})
			if rerr != nil {
				t.Fatalf("unexpected error: %v", rerr)
			}
			if len(losses) != 0 {
				t.Fatalf("unexpected losses: %+v", losses)
			}
			wire, rerr := tc.encode(g)
			if rerr != nil {
				t.Fatalf("encode failed: %v", rerr)
			}
			tc.checkPreserved(t, wire)
		})
	}
}

func TestDecodeAnthropicBillingHeaderNarrowMatchingRules(t *testing.T) {
	t.Run("non_first_system_block_never_stripped", func(t *testing.T) {
		raw := `{"model":"claude-sonnet-4-5","max_tokens":64,"system":[{"type":"text","text":"First prompt."},{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1;"}],"messages":[{"role":"user","content":"hi"}]}`
		g, losses, rerr := DecodeAnthropicRequest([]byte(raw), DefaultLimits())
		if rerr != nil || len(losses) != 0 {
			t.Fatalf("unexpected err=%v losses=%+v", rerr, losses)
		}
		if len(g.Messages) < 1 || g.Messages[0].Role != RoleSystem || len(g.Messages[0].Texts) != 2 {
			t.Fatalf("expected both system blocks preserved, got %+v", g.Messages)
		}
		if g.Messages[0].Texts[1].Text != "x-anthropic-billing-header: cc_version=2.1;" {
			t.Fatalf("system[1] altered: %+v", g.Messages[0].Texts)
		}
	})

	t.Run("plain_string_system_untouched", func(t *testing.T) {
		raw := `{"model":"claude-sonnet-4-5","max_tokens":64,"system":"x-anthropic-billing-header: cc_version=2.1;","messages":[{"role":"user","content":"hi"}]}`
		g, losses, rerr := DecodeAnthropicRequest([]byte(raw), DefaultLimits())
		if rerr != nil || len(losses) != 0 {
			t.Fatalf("unexpected err=%v losses=%+v", rerr, losses)
		}
		if len(g.Messages) < 1 || g.Messages[0].Role != RoleSystem || len(g.Messages[0].Texts) != 1 || g.Messages[0].Texts[0].Text != "x-anthropic-billing-header: cc_version=2.1;" {
			t.Fatalf("plain string system must stay untouched, got %+v", g.Messages)
		}
	})

	t.Run("leading_whitespace_not_stripped", func(t *testing.T) {
		raw := `{"model":"claude-sonnet-4-5","max_tokens":64,"system":[{"type":"text","text":" x-anthropic-billing-header: cc_version=2.1;"}],"messages":[{"role":"user","content":"hi"}]}`
		g, _, rerr := DecodeAnthropicRequest([]byte(raw), DefaultLimits())
		if rerr != nil {
			t.Fatalf("unexpected err=%v", rerr)
		}
		if len(g.Messages) < 1 || g.Messages[0].Role != RoleSystem || g.Messages[0].Texts[0].Text != " x-anthropic-billing-header: cc_version=2.1;" {
			t.Fatalf("leading-space block must not be stripped, got %+v", g.Messages)
		}
	})

	t.Run("missing_type_field_rejected", func(t *testing.T) {
		raw := `{"model":"claude-sonnet-4-5","max_tokens":64,"system":[{"text":"x-anthropic-billing-header: cc_version=2.1;"}],"messages":[{"role":"user","content":"hi"}]}`
		if _, _, rerr := DecodeAnthropicRequest([]byte(raw), DefaultLimits()); rerr == nil || rerr.Status != 400 || rerr.Code != CodeInvalidGeneration {
			t.Fatalf("system[0] without type=text must fail 400 %s, got %v", CodeInvalidGeneration, rerr)
		}
		if isClaudeBillingSystemBlock(map[string]json.RawMessage{"text": json.RawMessage(`"x-anthropic-billing-header: cc_version=2.1;"`)}, "x-anthropic-billing-header: cc_version=2.1;") {
			t.Fatal("isClaudeBillingSystemBlock must return false when type is missing")
		}
	})

	t.Run("stripped_block_cache_control_discarded_but_malformed_still_rejected", func(t *testing.T) {
		rawGood := `{"model":"claude-sonnet-4-5","max_tokens":64,"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1;","cache_control":{"type":"ephemeral"}},{"type":"text","text":"Real prompt."}],"messages":[{"role":"user","content":"hi"}]}`
		g, losses, rerr := DecodeAnthropicRequest([]byte(rawGood), DefaultLimits())
		if rerr != nil {
			t.Fatalf("unexpected err=%v", rerr)
		}
		if len(losses) != 0 {
			t.Fatalf("expected stripped block's cache_control loss discarded, got %+v", losses)
		}
		if len(g.Messages) < 1 || g.Messages[0].Role != RoleSystem || len(g.Messages[0].Texts) != 1 || g.Messages[0].Texts[0].Text != "Real prompt." {
			t.Fatalf("unexpected system messages: %+v", g.Messages)
		}

		// When strip is disabled, system[0].cache_control is diagnosed as usual.
		_, lossesKeep, rerr := DecodeAnthropicRequestWithOptions([]byte(rawGood), DefaultLimits(), AnthropicDecodeOptions{StripClaudeBillingHeader: false})
		if rerr != nil {
			t.Fatalf("unexpected err=%v", rerr)
		}
		if len(lossesKeep) != 1 || lossesKeep[0].Field != "system[0].cache_control" {
			t.Fatalf("expected system[0].cache_control loss when not stripping, got %+v", lossesKeep)
		}

		// Malformed unknown field on system[0] is still a 400 even when stripping.
		rawBad := `{"model":"claude-sonnet-4-5","max_tokens":64,"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1;","bogus":1}],"messages":[{"role":"user","content":"hi"}]}`
		if _, _, rerr := DecodeAnthropicRequest([]byte(rawBad), DefaultLimits()); rerr == nil || rerr.Status != 400 {
			t.Fatalf("expected 400 for malformed billing header block, got %v", rerr)
		}
	})
}

func TestAnthropicSystemBlockTypeRequired(t *testing.T) {
	bad := []string{
		`[{"text":"no type"}]`,
		`[{"type":null,"text":"null type"}]`,
		`[{"type":123,"text":"int type"}]`,
		`[{"type":"","text":"empty type"}]`,
		`[{"type":"image","text":"wrong type"}]`,
		`[{"type":"text","text":"ok"},{"text":"missing on second"}]`,
		`[{"type":"text","text":"ok"},{"type":"document","text":"wrong on second"}]`,
	}
	for _, sys := range bad {
		raw := `{"model":"claude-sonnet-4-5","max_tokens":64,"system":` + sys + `,"messages":[{"role":"user","content":"hi"}]}`
		_, _, rerr := DecodeAnthropicRequest([]byte(raw), DefaultLimits())
		if rerr == nil || rerr.Status != 400 || rerr.Code != CodeInvalidGeneration {
			t.Fatalf("system=%s must fail 400 %s, got %v", sys, CodeInvalidGeneration, rerr)
		}
	}
	okRaw := `{"model":"claude-sonnet-4-5","max_tokens":64,"system":[{"type":"text","text":"Be concise."}],"messages":[{"role":"user","content":"hi"}]}`
	if _, _, rerr := DecodeAnthropicRequest([]byte(okRaw), DefaultLimits()); rerr != nil {
		t.Fatalf("valid system text block rejected: %v", rerr)
	}
}
