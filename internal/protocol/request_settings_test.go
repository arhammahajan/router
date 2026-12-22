package protocol

import (
	"encoding/json"
	"strings"
	"testing"
)

// settingsPair decodes a request with one dialect's settings and encodes it
// for one destination.
type settingsPair struct {
	name string
	dest string
	run  func(extra string) (map[string]any, []Loss, *RouterError)
}

func settingsPairs(t *testing.T) map[string][]settingsPair {
	t.Helper()
	lim := DefaultLimits()
	encode := map[string]func(*Generation) ([]byte, *RouterError){
		"chat":      func(g *Generation) ([]byte, *RouterError) { return EncodeChatRequest(g, AbsentEffort(), "up") },
		"responses": func(g *Generation) ([]byte, *RouterError) { return EncodeResponsesRequest(g, AbsentEffort(), "up") },
		"anthropic": func(g *Generation) ([]byte, *RouterError) { return EncodeAnthropicRequest(g, "up") },
		"gemini":    EncodeGeminiRequest,
	}
	type decoder = func([]byte) (*Generation, []Loss, *RouterError)
	gemini := func(fn func([]byte, string, bool, Limits) (*Generation, []Loss, *RouterError)) decoder {
		return func(b []byte) (*Generation, []Loss, *RouterError) { return fn(b, "m", false, lim) }
	}
	plain := func(fn func([]byte, Limits) (*Generation, []Loss, *RouterError)) decoder {
		return func(b []byte) (*Generation, []Loss, *RouterError) { return fn(b, lim) }
	}
	sources := []struct {
		name, base string
		dests      map[string]decoder
	}{
		{"chat", `{"model":"m","messages":[{"role":"user","content":"hi"}],%s}`, map[string]decoder{
			"responses": plain(DecodeChatForResponses), "anthropic": plain(DecodeChatRequest), "gemini": plain(DecodeChatForGemini)}},
		{"responses", `{"model":"m","input":"hi",%s}`, map[string]decoder{
			"chat": plain(DecodeResponsesRequest), "anthropic": plain(DecodeResponsesForAnthropic), "gemini": plain(DecodeResponsesForGemini)}},
		{"anthropic", `{"model":"m","max_tokens":8,"messages":[{"role":"user","content":"hi"}],%s}`, map[string]decoder{
			"chat": plain(DecodeAnthropicRequest), "responses": plain(DecodeAnthropicForResponses), "gemini": plain(DecodeAnthropicForGemini)}},
		{"gemini", `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],%s}`, map[string]decoder{
			"chat": gemini(DecodeGeminiRequest), "responses": gemini(DecodeGeminiForResponses), "anthropic": gemini(DecodeGeminiForAnthropic)}},
	}
	out := map[string][]settingsPair{}
	for _, src := range sources {
		for dest, dec := range src.dests {
			out[src.name] = append(out[src.name], settingsPair{
				name: src.name + "->" + dest, dest: dest,
				run: func(extra string) (map[string]any, []Loss, *RouterError) {
					g, losses, rerr := dec([]byte(strings.Replace(src.base, "%s", extra, 1)))
					if rerr != nil {
						return nil, nil, rerr
					}
					raw, rerr := encode[dest](g)
					if rerr != nil {
						return nil, nil, rerr
					}
					var body map[string]any
					if err := json.Unmarshal(raw, &body); err != nil {
						t.Fatal(err)
					}
					return body, losses, nil
				},
			})
		}
	}
	return out
}

// at reads a dotted path from decoded JSON; list indexes are "0" to "9".
func at(v any, path string) any {
	for _, key := range strings.Split(path, ".") {
		switch node := v.(type) {
		case map[string]any:
			v = node[key]
		case []any:
			i := int(key[0] - '0')
			if i >= len(node) {
				return nil
			}
			v = node[i]
		default:
			return nil
		}
	}
	return v
}

// TestSettingsAcrossPairs states, for every source spelling of a setting,
// where it lands on each destination. An empty path is a dropped loss.
func TestSettingsAcrossPairs(t *testing.T) {
	const closed = `{"type":"object","properties":{"a":{"type":"string"}},"required":["a"],"additionalProperties":false}`
	schemaAt := map[string]string{
		"chat":      "response_format.json_schema.schema.type",
		"responses": "text.format.schema.type",
		"anthropic": "output_config.format.schema.type",
		"gemini":    "generationConfig.responseJsonSchema.type",
	}
	jsonAt := map[string]string{
		"chat": "response_format.type", "responses": "text.format.type",
		"anthropic": "", "gemini": "generationConfig.responseMimeType",
	}
	jsonValue := map[string]any{"chat": "json_object", "responses": "json_object", "gemini": "application/json"}
	topK := map[string]string{"chat": "", "responses": "", "anthropic": "top_k", "gemini": "generationConfig.topK"}
	strictAt := map[string]string{
		"chat": "tools.0.function.strict", "responses": "tools.0.strict", "anthropic": "tools.0.strict", "gemini": "",
	}
	only := func(dest, path string) map[string]string { return map[string]string{dest: path} }
	cases := []struct {
		source, extra string
		want          map[string]string
		value         any
		values        map[string]any
	}{
		{"chat", `"response_format":{"type":"json_schema","json_schema":{"name":"n","strict":true,"schema":` + closed + `}}`, schemaAt, "object", nil},
		{"responses", `"text":{"format":{"type":"json_schema","name":"n","strict":true,"schema":` + closed + `}}`, schemaAt, "object", nil},
		{"anthropic", `"output_config":{"format":{"type":"json_schema","schema":` + closed + `}}`, schemaAt, "object", nil},
		{"gemini", `"generationConfig":{"responseMimeType":"application/json","responseJsonSchema":` + closed + `}`, schemaAt, "object", nil},
		{"chat", `"response_format":{"type":"json_object"}`, jsonAt, nil, jsonValue},
		{"responses", `"text":{"format":{"type":"json_object"}}`, jsonAt, nil, jsonValue},
		{"gemini", `"generationConfig":{"responseMimeType":"application/json"}`, jsonAt, nil, jsonValue},
		{"chat", `"extra_body":{"top_k":7}`, topK, 7.0, nil},
		{"anthropic", `"top_k":7`, topK, 7.0, nil},
		{"gemini", `"generationConfig":{"topK":7}`, topK, 7.0, nil},
		{"chat", `"tools":[{"type":"function","function":{"name":"f","strict":true,"parameters":` + closed + `}}]`, strictAt, true, nil},
		{"responses", `"tools":[{"type":"function","name":"f","strict":true,"parameters":` + closed + `}]`, strictAt, true, nil},
		{"anthropic", `"tools":[{"name":"f","strict":true,"input_schema":` + closed + `}]`, strictAt, true, nil},
		{"chat", `"seed":7`, only("gemini", "generationConfig.seed"), 7.0, nil},
		{"gemini", `"generationConfig":{"seed":7}`, only("chat", "seed"), 7.0, nil},
		{"chat", `"seed":4294967296`, nil, nil, nil},
		{"chat", `"presence_penalty":0.5`, only("gemini", "generationConfig.presencePenalty"), 0.5, nil},
		{"gemini", `"generationConfig":{"frequencyPenalty":0.5}`, only("chat", "frequency_penalty"), 0.5, nil},
		{"chat", `"verbosity":"low"`, only("responses", "text.verbosity"), "low", nil},
		{"responses", `"text":{"verbosity":"low"}`, only("chat", "verbosity"), "low", nil},
		{"chat", `"metadata":{"k":"v"}`, nil, nil, nil},
		{"responses", `"metadata":{"k":"v"}`, nil, nil, nil},
	}
	pairs := settingsPairs(t)
	for _, tc := range cases {
		for _, p := range pairs[tc.source] {
			body, losses, rerr := p.run(tc.extra)
			if rerr != nil {
				t.Errorf("%s %s: %v", p.name, tc.extra, rerr)
				continue
			}
			path := tc.want[p.dest]
			if path == "" {
				if len(losses) != 1 || losses[0].Action != "dropped" {
					t.Errorf("%s %s: want one dropped loss, got %v", p.name, tc.extra, losses)
				}
				continue
			}
			want := tc.value
			if tc.values != nil {
				want = tc.values[p.dest]
			}
			if got := at(body, path); got != want || len(losses) != 0 {
				t.Errorf("%s %s: %s = %v, want %v; losses %v", p.name, tc.extra, path, got, want, losses)
			}
		}
	}
}

func TestDefaultTextFormatIsNoLoss(t *testing.T) {
	pairs := settingsPairs(t)
	for source, extra := range map[string]string{
		"chat":      `"response_format":{"type":"text"}`,
		"responses": `"text":{"format":{"type":"text"}}`,
		"gemini":    `"generationConfig":{"responseMimeType":"text/plain"}`,
	} {
		for _, p := range pairs[source] {
			if _, losses, rerr := p.run(extra); rerr != nil || len(losses) != 0 {
				t.Errorf("%s: %v %v", p.name, losses, rerr)
			}
		}
	}
}

func TestMalformedSettingsRefused(t *testing.T) {
	pairs := settingsPairs(t)
	for _, tc := range []struct{ source, extra string }{
		{"chat", `"response_format":{"type":"json_schema","json_schema":{"schema":{}}}`},
		{"chat", `"response_format":{"type":"json_schema","json_schema":{"name":"n"}}`},
		{"chat", `"response_format":{"type":"json_schema","json_schema":{"name":"n","schema":{},"x":1}}`},
		{"chat", `"presence_penalty":3`},
		{"responses", `"text":{"format":{"type":"json_schema","name":"n"}}`},
		{"responses", `"metadata":{"k":1}`},
		{"anthropic", `"output_config":{"format":{"type":"json_schema"}}`},
		{"gemini", `"generationConfig":{"seed":1.5}`},
	} {
		for _, p := range pairs[tc.source] {
			if _, _, rerr := p.run(tc.extra); rerr == nil || rerr.Status != 400 {
				t.Errorf("%s %s: want 400, got %v", p.name, tc.extra, rerr)
			}
		}
	}
}

func TestAnthropicSchema(t *testing.T) {
	for _, tc := range []struct {
		name, in, want string
		changed, ok    bool
	}{
		{"closed is untouched",
			`{"type":"object","properties":{"b":{"type":"string"},"a":{"enum":["x"]}},"required":["b"],"additionalProperties":false}`,
			`{"type":"object","properties":{"b":{"type":"string"},"a":{"enum":["x"]}},"required":["b"],"additionalProperties":false}`, false, true},
		{"objects are closed in place, order kept",
			`{"type":"object","properties":{"b":{"type":"object","properties":{"z":{"type":"null"}}},"a":{"type":"string"}},"additionalProperties":true}`,
			`{"type":"object","properties":{"b":{"type":"object","properties":{"z":{"type":"null"}},"additionalProperties":false},"a":{"type":"string"}},"additionalProperties":false}`, true, true},
		{"limits move into the description",
			`{"type":"integer","description":"Age <years>","minimum":0,"maximum":150}`,
			`{"type":"integer","description":"Age <years>\n\n{minimum: 0, maximum: 150}"}`, true, true},
		{"arrays, unions and definitions",
			`{"type":"array","minItems":3,"items":{"oneOf":[{"type":"string","format":"date"},{"$ref":"#/$defs/d"}]},"$defs":{"d":{"type":"string","format":"phone"}}}`,
			`{"type":"array","items":{"anyOf":[{"type":"string","format":"date"},{"$ref":"#/$defs/d"}]},"$defs":{"d":{"type":"string","description":"{format: phone}"}},"description":"{minItems: 3}"}`, true, true},
		{"an empty property list means no arguments", `{"type":"object","properties":{}}`,
			`{"type":"object","properties":{},"additionalProperties":false}`, true, true},
		{"open objects cannot be enforced", `{"type":"object","properties":{"m":{"type":"object","additionalProperties":{"type":"string"}}},"additionalProperties":false}`, "", false, false},
		{"bare objects cannot be enforced", `{"type":["object","null"]}`, "", false, false},
	} {
		got, changed, ok := anthropicSchema(json.RawMessage(tc.in))
		if ok != tc.ok || (ok && (changed != tc.changed || string(got) != tc.want)) {
			t.Errorf("%s: got %s changed=%v ok=%v", tc.name, got, changed, ok)
		}
	}
}

func TestOpenAIStrictSchema(t *testing.T) {
	for in, want := range map[string]bool{
		`{"type":"object","properties":{},"additionalProperties":false}`:                                                                true,
		`{"type":"object","properties":{"a":{"type":"string"}},"required":["a"],"additionalProperties":false}`:                          true,
		`{"type":"object","properties":{"a":{"type":"string"}},"additionalProperties":false}`:                                           false,
		`{"type":"object","properties":{"a":{"type":"string"}},"required":["a"]}`:                                                       false,
		`{"type":"object","properties":{"a":{"type":"string","default":"x"}},"required":["a"],"additionalProperties":false}`:            false,
		`{"type":"object","properties":{"a":{"type":"array","items":{"type":"object"}}},"required":["a"],"additionalProperties":false}`: false,
		`{"type":"object","properties":{"a":{"anyOf":[{"type":"null"},{"$ref":"#"}]}},"required":["a"],"additionalProperties":false}`:   true,
		`{"anyOf":[{"type":"string"}]}`: false,
	} {
		if got := openAIStrictSchema(json.RawMessage(in)); got != want {
			t.Errorf("%s: got %v", in, got)
		}
	}
}

// A schema outside OpenAI's strict rules still guides the answer, and an
// effort and a format share one Anthropic output_config.
func TestFormatEdges(t *testing.T) {
	for _, p := range settingsPairs(t)["gemini"] {
		if p.dest == "anthropic" {
			continue
		}
		body, losses, rerr := p.run(`"generationConfig":{"responseMimeType":"application/json","responseSchema":{"type":"OBJECT","properties":{"a":{"type":"STRING"}}}}`)
		if rerr != nil || len(losses) != 1 || losses[0].Action != "approximated" || losses[0].Field != "generationConfig.responseSchema" {
			t.Fatalf("%s: %v %v", p.name, losses, rerr)
		}
		spec := at(body, "text.format")
		if p.dest == "chat" {
			spec = at(body, "response_format.json_schema")
		}
		if at(spec, "strict") != false || at(spec, "name") != "response" || at(spec, "schema.properties.a.type") != "string" {
			t.Fatalf("%s: %v", p.name, spec)
		}
	}
	g, _, rerr := DecodeChatRequest([]byte(`{"model":"m","messages":[{"role":"user","content":"hi"}],
		"response_format":{"type":"json_schema","json_schema":{"name":"n","description":"D","schema":{"type":"string"}}}}`), DefaultLimits())
	if rerr != nil {
		t.Fatal(rerr)
	}
	out, rerr := EncodeAnthropicRequestWithPlan(g, NamedEffortTarget("low"), "up")
	if rerr != nil || !strings.Contains(string(out), `"output_config":{"effort":"low","format":{"schema":{"type":"string","description":"D"},"type":"json_schema"}}`) {
		t.Fatalf("effort and format must share output_config: %s %v", out, rerr)
	}
}

// Clients append an answer to the history exactly as they received it, and
// SDKs merge extra_body into the request body.
func TestChatEchoedAnswerAndMergedExtras(t *testing.T) {
	const echo = `{"model":"m","top_k":3,"messages":[{"role":"user","content":"hi"},
		{"role":"assistant","content":null,"refusal":null,"annotations":[],"audio":null,"function_call":null,"reasoning_content":%s,
		 "tool_calls":[{"id":"c1","type":"function","function":{"name":"f","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"c1","content":"ok"},
		{"role":"assistant","content":null,"refusal":"No."},{"role":"user","content":"why"}]}`
	for reasoning, want := range map[string]int{`null`: 0, `"private"`: 1} {
		g, losses, rerr := DecodeChatRequest([]byte(strings.Replace(echo, "%s", reasoning, 1)), DefaultLimits())
		if rerr != nil || len(losses) != want || g.ExtraTopK == nil || *g.ExtraTopK != 3 {
			t.Fatalf("reasoning %s: %v %v", reasoning, losses, rerr)
		}
		if m := g.Messages[3]; len(m.Texts) != 1 || m.Texts[0].Text != "No." {
			t.Fatalf("refusal must stay in the history: %+v", m)
		}
	}
	for _, msg := range []string{
		`{"role":"user","content":"x","reasoning_content":"y"}`,
		`{"role":"assistant","content":"x","function_call":{"name":"f","arguments":"{}"}}`,
		`{"role":"assistant","content":"x","refusal":1}`,
	} {
		if _, _, rerr := DecodeChatRequest([]byte(`{"model":"m","messages":[`+msg+`]}`), DefaultLimits()); rerr == nil || rerr.Status != 400 {
			t.Fatalf("%s must 400: %v", msg, rerr)
		}
	}
}

func TestAnthropicOutputFormatAlias(t *testing.T) {
	g, losses, rerr := DecodeAnthropicForGemini([]byte(`{"model":"m","max_tokens":8,"messages":[{"role":"user","content":"hi"}],
		"output_format":{"type":"json_schema","schema":{"type":"string"}}}`), DefaultLimits())
	if rerr != nil || len(losses) != 0 || g.Format == nil || string(g.Format.Schema) != `{"type":"string"}` {
		t.Fatalf("output_format must carry the schema: %v %v", losses, rerr)
	}
}
