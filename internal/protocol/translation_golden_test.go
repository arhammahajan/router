package protocol

import (
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/arhammahajan/router/internal/capability"
)

// The golden files under testdata/translation pin what one request becomes on
// every other dialect: the exact upstream body, the diagnosed losses, or the
// refusal. Each input is {"source": dialect, "request": body}. Regenerate with
//
//	go test ./internal/protocol -run TestTranslationGolden -update-golden
//
// and review the diff: a change here is a change in what clients get.
var updateGolden = flag.Bool("update-golden", false, "regenerate testdata/translation/*.golden.json")

type decodeFunc = func([]byte, Limits) (*Generation, []Loss, *RouterError)

func geminiIngress(decode func([]byte, string, bool, Limits) (*Generation, []Loss, *RouterError)) decodeFunc {
	return func(raw []byte, lim Limits) (*Generation, []Loss, *RouterError) {
		return decode(raw, "m", false, lim)
	}
}

var translationDecoders = map[string]map[string]decodeFunc{
	"chat":      {"responses": DecodeChatForResponses, "anthropic": DecodeChatRequest, "gemini": DecodeChatForGemini},
	"responses": {"chat": DecodeResponsesRequest, "anthropic": DecodeResponsesForAnthropic, "gemini": DecodeResponsesForGemini},
	"anthropic": {"chat": DecodeAnthropicRequest, "responses": DecodeAnthropicForResponses, "gemini": DecodeAnthropicForGemini},
	"gemini": {"chat": geminiIngress(DecodeGeminiRequest), "responses": geminiIngress(DecodeGeminiForResponses),
		"anthropic": geminiIngress(DecodeGeminiForAnthropic)},
}

func translateForTest(source, dest string, raw []byte) ([]byte, []Loss, *RouterError) {
	gen, losses, rerr := translationDecoders[source][dest](raw, DefaultLimits())
	if rerr != nil {
		return nil, nil, rerr
	}
	caps := capability.ReasoningCapabilities{}
	var wire []byte
	var planLosses []Loss
	var plan PlannedEffort
	switch dest {
	case "chat":
		plan, planLosses = PlanEffort(gen.Reasoning, caps, OrdinaryRoute())
		wire, rerr = EncodeChatRequest(gen, plan, "up")
	case "responses":
		plan, planLosses = PlanEffort(gen.Reasoning, caps, OrdinaryResponsesRoute())
		wire, rerr = EncodeResponsesRequest(gen, plan, "up")
	case "anthropic":
		plan, planLosses = PlanEffort(gen.Reasoning, caps, OrdinaryAnthropicRoute(gen.MaxTokens, true))
		wire, rerr = EncodeAnthropicRequestWithPlan(gen, plan, "up")
	default:
		plan, planLosses = PlanEffort(gen.Reasoning, caps, OrdinaryGeminiRoute())
		wire, rerr = EncodeGeminiRequestWithPlan(gen, plan)
	}
	return wire, append(losses, planLosses...), rerr
}

type goldenOutcome struct {
	Request json.RawMessage `json:"request,omitempty"`
	Losses  []string        `json:"losses,omitempty"`
	Refused string          `json:"refused,omitempty"`
}

func TestTranslationGolden(t *testing.T) {
	inputs, err := filepath.Glob("testdata/translation/*.json")
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	for _, path := range inputs {
		if strings.HasSuffix(path, ".golden.json") {
			continue
		}
		seen++
		t.Run(strings.TrimSuffix(filepath.Base(path), ".json"), func(t *testing.T) {
			var in struct {
				Source  string          `json:"source"`
				Request json.RawMessage `json:"request"`
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(raw, &in); err != nil {
				t.Fatal(err)
			}
			got := map[string]goldenOutcome{}
			for dest := range translationDecoders[in.Source] {
				wire, losses, rerr := translateForTest(in.Source, dest, in.Request)
				if rerr != nil {
					got[dest] = goldenOutcome{Refused: rerr.Code + ": " + rerr.Msg}
					continue
				}
				out := goldenOutcome{Request: wire}
				for _, l := range losses {
					out.Losses = append(out.Losses, l.Action+" "+l.Field+": "+l.Reason)
				}
				sort.Strings(out.Losses)
				got[dest] = out
			}
			have, err := json.MarshalIndent(got, "", "  ")
			if err != nil {
				t.Fatal(err)
			}
			golden := strings.TrimSuffix(path, ".json") + ".golden.json"
			if *updateGolden {
				if err := os.WriteFile(golden, append(have, '\n'), 0o644); err != nil {
					t.Fatal(err)
				}
				return
			}
			want, err := os.ReadFile(golden)
			if err != nil {
				t.Fatal(err)
			}
			if strings.TrimSpace(string(want)) != string(have) {
				t.Errorf("%s changed; got:\n%s", golden, have)
			}
		})
	}
	if seen == 0 {
		t.Fatal("no translation inputs found")
	}
}

func TestInlineMediaBound(t *testing.T) {
	lim := DefaultLimits()
	lim.MaxMediaChars = 8
	for source, raw := range map[string]string{
		"chat":      `{"model":"m","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAAAAAAAAAA"}}]}]}`,
		"responses": `{"model":"m","input":[{"role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,AAAAAAAAAAAA"}]}]}`,
		"anthropic": `{"model":"m","max_tokens":8,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAAAAAAAAAA"}}]}]}`,
		"gemini":    `{"contents":[{"role":"user","parts":[{"inlineData":{"mimeType":"image/png","data":"AAAAAAAAAAAA"}}]}]}`,
	} {
		for dest, decode := range translationDecoders[source] {
			if _, _, rerr := decode([]byte(raw), lim); rerr == nil || rerr.Status != 400 {
				t.Errorf("%s->%s: oversized media must be 400, got %v", source, dest, rerr)
			}
			if _, _, rerr := decode([]byte(raw), DefaultLimits()); rerr != nil {
				t.Errorf("%s->%s: in-bound media refused: %v", source, dest, rerr)
			}
		}
	}
}
