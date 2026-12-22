// Destination-aware bridging for generation settings.
//
// Decoders validate their own wire shape, then hand each setting to one of
// the carry functions here. A carry function reports false when the
// destination has no equivalent, and the decoder then records its loss.
//
//	                    Chat         Responses    Anthropic       Gemini
//	JSON schema answer  exact        exact        schema subset   exact
//	any JSON object     exact        exact        loss            exact
//	strict tools        exact        exact        schema subset   loss
//	top_k               loss         loss         exact           exact
//	seed                exact        loss         loss            int32 only
//	penalties           exact        loss         loss            exact
//	verbosity           exact        exact        loss            loss
//
// Sources:
//
//	https://developers.openai.com/api/docs/guides/structured-outputs
//	https://platform.claude.com/docs/en/build-with-claude/structured-outputs
//	https://ai.google.dev/gemini-api/docs/structured-output
package protocol

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"strings"
)

// OutputFormat asks for a JSON answer. A nil Schema means any JSON object.
type OutputFormat struct {
	Name        string
	Description string
	Schema      json.RawMessage
	// Strict is the OpenAI flag; nil means the source left it out.
	Strict *bool
}

// defaultFormatName fills the name OpenAI requires and the other dialects
// do not have.
const defaultFormatName = "response"

const (
	reasonSchemaGuides   = "the schema is outside OpenAI's strict rules, so it guides the answer without being enforced"
	reasonSchemaNarrowed = "the schema was narrowed to the subset Anthropic enforces; removed limits moved into descriptions"
	reasonSchemaOpen     = "the schema has an object with no declared properties, which Anthropic cannot enforce"
	reasonNoJSONObject   = "Anthropic has no schema-free JSON mode"
	reasonGeminiStrict   = "Gemini function declarations carry no strict schema guarantee"
)

func (d contentDest) openAI() bool {
	return d == contentDestChat || d == contentDestResponses
}

// carryFormat stores a requested JSON answer shape in the form dest can
// enforce. field names the source control in diagnostics.
func (g *Generation) carryFormat(f *OutputFormat, field string, dest contentDest, lose loseFunc) {
	switch dest {
	case contentDestAnthropic:
		if f.Schema == nil {
			lose(field, reasonNoJSONObject, false)
			return
		}
		schema, changed, ok := anthropicSchema(f.Schema)
		if !ok {
			lose(field, reasonSchemaOpen, false)
			return
		}
		if changed {
			lose(field, reasonSchemaNarrowed, true)
		}
		f.Schema = schema
	case contentDestChat, contentDestResponses:
		if f.Schema != nil && f.Name == "" {
			// Only Anthropic and Gemini sources leave the name out, and
			// both promise that the answer matches the schema.
			f.Name = defaultFormatName
			strict := openAIStrictSchema(f.Schema)
			f.Strict = &strict
			if !strict {
				lose(field, reasonSchemaGuides, true)
			}
		}
	}
	if !dest.openAI() && f.Schema != nil && f.Description != "" {
		f.Schema = describedSchema(f.Schema, f.Description)
	}
	g.Format = f
}

// carryStrictTool keeps an explicit strict flag where dest can honor it.
// portable is false when the source and dest strict rules differ although
// both are OpenAI-shaped destinations (an Anthropic source).
func carryStrictTool(t *ToolDef, field string, dest contentDest, openAISource bool, lose loseFunc) {
	if t.Strict == nil || !*t.Strict {
		return
	}
	off := false
	switch dest {
	case contentDestGemini:
		t.Strict = nil
		lose(field, reasonGeminiStrict, false)
	case contentDestAnthropic:
		schema, changed, ok := anthropicSchema(t.Schema)
		if !ok {
			t.Strict = nil
			lose(field, reasonSchemaOpen, false)
			return
		}
		if changed {
			lose(field, reasonSchemaNarrowed, true)
		}
		t.Schema = schema
	default:
		if !openAISource && !openAIStrictSchema(t.Schema) {
			t.Strict = &off
			lose(field, reasonSchemaGuides, true)
		}
	}
}

func (g *Generation) carryTopK(k int, dest contentDest) bool {
	if dest.openAI() {
		return false
	}
	g.ExtraTopK = &k
	return true
}

func (g *Generation) carrySeed(seed int64, dest contentDest) bool {
	if dest == contentDestGemini && (seed < math.MinInt32 || seed > math.MaxInt32) {
		return false
	}
	if dest != contentDestGemini && dest != contentDestChat {
		return false
	}
	g.Seed = &seed
	return true
}

// carryPenalty stores a presence or frequency penalty in slot.
func carryPenalty(slot **float64, v float64, dest contentDest) bool {
	if dest != contentDestGemini && dest != contentDestChat {
		return false
	}
	*slot = &v
	return true
}

func (g *Generation) carryVerbosity(level string, dest contentDest) bool {
	if !dest.openAI() {
		return false
	}
	g.Verbosity = level
	return true
}

// carryChatSetting carries one well-formed Chat setting, or records it as
// a loss. The caller has validated the outer shape.
func (g *Generation) carryChatSetting(key string, raw json.RawMessage, dest contentDest, lose loseFunc, lim Limits) *RouterError {
	bad := func(msg string) *RouterError {
		return &RouterError{Status: 400, Code: CodeInvalidRequest, Msg: msg}
	}
	carried := false
	switch key {
	case "response_format":
		obj, _ := asMembers(raw)
		switch memberString(obj, "type") {
		case "json_object":
			g.carryFormat(&OutputFormat{}, key, dest, lose)
		case "json_schema":
			spec, _ := asMembers(obj["json_schema"])
			f, rerr := decodeSchemaFormat(spec, "response_format.json_schema", lim)
			if rerr != nil {
				return rerr
			}
			g.carryFormat(f, key, dest, lose)
		}
		return nil
	case "seed":
		seed, rerr := jsonInt(raw, "'seed' must be an integer")
		if rerr != nil {
			return bad("'seed' must be an integer")
		}
		carried = g.carrySeed(seed, dest)
	case "presence_penalty", "frequency_penalty":
		v, rerr := jsonFinite(raw, "")
		if rerr != nil {
			return bad(fmt.Sprintf("'%s' must be a number", key))
		}
		if v < -2 || v > 2 {
			return bad(fmt.Sprintf("'%s' is outside the supported numeric range", key))
		}
		slot := &g.PresencePenalty
		if key == "frequency_penalty" {
			slot = &g.FrequencyPenalty
		}
		carried = carryPenalty(slot, v, dest)
	case "verbosity":
		var level string
		_ = json.Unmarshal(raw, &level)
		carried = g.carryVerbosity(level, dest)
	}
	if !carried {
		lose(key, "no reviewed bridge mapping", false)
	}
	return nil
}

func isChatSetting(key string) bool {
	switch key {
	case "response_format", "seed", "presence_penalty", "frequency_penalty", "verbosity":
		return true
	}
	return false
}

// carryResponsesText carries a validated Responses text object: the answer
// format and the verbosity.
func (g *Generation) carryResponsesText(raw json.RawMessage, dest contentDest, lose loseFunc, lim Limits) *RouterError {
	obj, _ := asMembers(raw)
	if level := memberString(obj, "verbosity"); level != "" && !g.carryVerbosity(level, dest) {
		lose("text.verbosity", "no reviewed bridge mapping", false)
	}
	format, ok := asMembers(obj["format"])
	if !ok {
		return nil
	}
	switch memberString(format, "type") {
	case "json_object":
		g.carryFormat(&OutputFormat{}, "text.format", dest, lose)
	case "json_schema":
		delete(format, "type")
		f, rerr := decodeSchemaFormat(format, "text.format", lim)
		if rerr != nil {
			return rerr
		}
		g.carryFormat(f, "text.format", dest, lose)
	}
	return nil
}

// decodeSchemaFormat reads the OpenAI {name, description, schema, strict}
// members shared by Chat response_format and Responses text.format.
func decodeSchemaFormat(m members, path string, lim Limits) (*OutputFormat, *RouterError) {
	bad := func(msg string) *RouterError {
		return &RouterError{Status: 400, Code: CodeInvalidRequest, Msg: msg}
	}
	f := &OutputFormat{}
	for k, v := range m {
		switch k {
		case "name", "description":
			if k == "description" && isNull(v) {
				continue
			}
			var s string
			if json.Unmarshal(v, &s) != nil {
				return nil, bad(fmt.Sprintf("'%s.%s' must be a string", path, k))
			}
			if k == "name" {
				f.Name = s
			} else {
				f.Description = s
			}
		case "schema":
			if isNull(v) {
				continue
			}
			schema, rerr := gdecCompactObject("'"+path+".schema'", v, lim)
			if rerr != nil {
				return nil, rerr
			}
			f.Schema = schema
		case "strict":
			if isNull(v) {
				continue
			}
			var b bool
			if json.Unmarshal(v, &b) != nil {
				return nil, bad(fmt.Sprintf("'%s.strict' must be bool", path))
			}
			f.Strict = &b
		default:
			return nil, bad(fmt.Sprintf("Unsupported or invalid request field for translation: %q", path+"."+k))
		}
	}
	if f.Name == "" {
		return nil, bad(fmt.Sprintf("'%s.name' must be a non-empty string", path))
	}
	if f.Schema == nil {
		return nil, bad(fmt.Sprintf("'%s.schema' must be an object", path))
	}
	return f, nil
}

// --- wire shapes --------------------------------------------------------

// openAIFormat renders the format members common to both OpenAI dialects.
func (f *OutputFormat) openAIFormat() map[string]any {
	spec := map[string]any{"name": f.Name, "schema": f.Schema}
	if f.Description != "" {
		spec["description"] = f.Description
	}
	if f.Strict != nil {
		spec["strict"] = *f.Strict
	}
	return spec
}

func (f *OutputFormat) chatWire() map[string]any {
	if f.Schema == nil {
		return map[string]any{"type": "json_object"}
	}
	return map[string]any{"type": "json_schema", "json_schema": f.openAIFormat()}
}

func (f *OutputFormat) responsesWire() map[string]any {
	if f.Schema == nil {
		return map[string]any{"type": "json_object"}
	}
	spec := f.openAIFormat()
	spec["type"] = "json_schema"
	return spec
}

// --- schema rules -------------------------------------------------------

// schemaMember is one member of a JSON object in source order. Property
// order is part of a schema's effect on the answer, so edits must keep it.
type schemaMember struct {
	key string
	val json.RawMessage
}

func orderedMembers(raw json.RawMessage) ([]schemaMember, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, false
	}
	var out []schemaMember
	for dec.More() {
		t, err := dec.Token()
		key, ok := t.(string)
		if err != nil || !ok {
			return nil, false
		}
		var val json.RawMessage
		if dec.Decode(&val) != nil {
			return nil, false
		}
		out = append(out, schemaMember{key, val})
	}
	return out, true
}

func joinMembers(ms []schemaMember) json.RawMessage {
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, m := range ms {
		if i > 0 {
			buf.WriteByte(',')
		}
		buf.Write(rawJSON(m.key))
		buf.WriteByte(':')
		buf.Write(m.val)
	}
	buf.WriteByte('}')
	return buf.Bytes()
}

func findMember(ms []schemaMember, key string) *schemaMember {
	for i := range ms {
		if ms[i].key == key {
			return &ms[i]
		}
	}
	return nil
}

// describedSchema adds a format description to a schema for dialects that
// have no separate place for it.
func describedSchema(schema json.RawMessage, desc string) json.RawMessage {
	ms, ok := orderedMembers(schema)
	if !ok {
		return schema
	}
	return joinMembers(appendDescription(ms, desc))
}

func appendDescription(ms []schemaMember, text string) []schemaMember {
	d := findMember(ms, "description")
	if d == nil {
		return append(ms, schemaMember{"description", rawJSON(text)})
	}
	var old string
	if json.Unmarshal(d.val, &old) == nil && old != "" {
		text = old + "\n\n" + text
	}
	d.val = rawJSON(text)
	return ms
}

// isObjectSchema reports whether a node describes an object.
func isObjectSchema(ms []schemaMember) bool {
	if findMember(ms, "properties") != nil {
		return true
	}
	t := findMember(ms, "type")
	if t == nil {
		return false
	}
	var one string
	if json.Unmarshal(t.val, &one) == nil {
		return one == "object"
	}
	var many []string
	_ = json.Unmarshal(t.val, &many)
	for _, s := range many {
		if s == "object" {
			return true
		}
	}
	return false
}

// anthropicFormats are the string formats Anthropic enforces.
var anthropicFormats = memberSet("date-time time date duration email hostname uri ipv4 ipv6 uuid")

// anthropicUnsupported are keywords Anthropic rejects in enforced schemas.
var anthropicUnsupported = memberSet("minimum maximum exclusiveMinimum exclusiveMaximum multipleOf " +
	"minLength maxLength maxItems uniqueItems minProperties maxProperties patternProperties propertyNames " +
	"contains minContains maxContains not if then else dependentRequired dependentSchemas " +
	"unevaluatedProperties unevaluatedItems prefixItems")

// anthropicSchema rewrites a JSON Schema into the subset Anthropic
// enforces, following its SDKs: every object is closed, and limits it
// cannot enforce move into the description. ok is false when an object
// declares no properties: closing it would force an empty object.
func anthropicSchema(raw json.RawMessage) (out json.RawMessage, changed, ok bool) {
	ms, isObj := orderedMembers(raw)
	if !isObj {
		return raw, false, true
	}
	ok = true
	sub := func(raw json.RawMessage) json.RawMessage {
		s, c, good := anthropicSchema(raw)
		changed = changed || c
		ok = ok && good
		return s
	}
	var kept []schemaMember
	var limits []string
	closed, open := false, false
	for _, m := range ms {
		switch m.key {
		case "properties", "$defs", "definitions":
			props, good := orderedMembers(m.val)
			if good {
				for i := range props {
					props[i].val = sub(props[i].val)
				}
				m.val = joinMembers(props)
			}
		case "items":
			m.val = sub(m.val)
		case "anyOf", "allOf", "oneOf":
			if list, good := asArray(m.val); good {
				for i := range list {
					list[i] = sub(list[i])
				}
				m.val = rawJSON(list)
			}
			if m.key == "oneOf" {
				changed = true
				m.key = "anyOf"
			}
		case "additionalProperties":
			if string(m.val) != "false" {
				open = true
				continue
			}
			closed = true
		case "minItems":
			if s := string(m.val); s != "0" && s != "1" {
				limits = append(limits, m.key+": "+s)
				continue
			}
		case "format":
			var f string
			if json.Unmarshal(m.val, &f) == nil && !anthropicFormats[f] {
				limits = append(limits, m.key+": "+f)
				continue
			}
		default:
			if anthropicUnsupported[m.key] {
				limits = append(limits, m.key+": "+string(m.val))
				continue
			}
		}
		kept = append(kept, m)
	}
	if isObjectSchema(ms) && !closed {
		if p := findMember(ms, "properties"); p == nil || (open && !populated(p.val)) {
			return raw, changed, false
		}
		kept = append(kept, schemaMember{"additionalProperties", json.RawMessage("false")})
		changed = true
	}
	if len(limits) > 0 {
		kept = appendDescription(kept, "{"+strings.Join(limits, ", ")+"}")
		changed = true
	}
	return joinMembers(kept), changed, ok
}

// openAIStrictKeys are the keywords OpenAI strict mode accepts.
var openAIStrictKeys = memberSet("type properties required additionalProperties items enum const anyOf " +
	"$ref $defs definitions description title pattern format minimum maximum exclusiveMinimum " +
	"exclusiveMaximum multipleOf minItems maxItems")

// openAIStrictSchema reports whether OpenAI strict mode accepts a schema as
// written: a closed object at the root, every property required, and no
// unsupported keyword anywhere.
func openAIStrictSchema(raw json.RawMessage) bool {
	ms, ok := orderedMembers(raw)
	return ok && isObjectSchema(ms) && openAIStrictNode(ms)
}

func openAIStrictNode(ms []schemaMember) bool {
	node := func(raw json.RawMessage) bool {
		sub, ok := orderedMembers(raw)
		return ok && openAIStrictNode(sub)
	}
	for _, m := range ms {
		if !openAIStrictKeys[m.key] {
			return false
		}
		switch m.key {
		case "properties", "$defs", "definitions":
			subs, ok := orderedMembers(m.val)
			if !ok {
				return false
			}
			for _, s := range subs {
				if !node(s.val) {
					return false
				}
			}
		case "items":
			if !node(m.val) {
				return false
			}
		case "anyOf":
			list, ok := asArray(m.val)
			if !ok {
				return false
			}
			for _, e := range list {
				if !node(e) {
					return false
				}
			}
		}
	}
	if !isObjectSchema(ms) {
		return true
	}
	if a := findMember(ms, "additionalProperties"); a == nil || string(a.val) != "false" {
		return false
	}
	required := map[string]bool{}
	if r := findMember(ms, "required"); r != nil {
		var names []string
		_ = json.Unmarshal(r.val, &names)
		for _, n := range names {
			required[n] = true
		}
	}
	if p := findMember(ms, "properties"); p != nil {
		props, _ := orderedMembers(p.val)
		for _, m := range props {
			if !required[m.key] {
				return false
			}
		}
	}
	return true
}

// loseOpenAIMetadata validates the metadata labels of a Chat or Responses
// request and records them as a loss: they belong to OpenAI's stored-item
// dashboard, and a translated request is never stored.
func loseOpenAIMetadata(raw json.RawMessage, lose func(string, string)) *RouterError {
	if isNull(raw) {
		return nil
	}
	m, ok := asMembers(raw)
	if !ok {
		return &RouterError{Status: 400, Code: CodeInvalidRequest, Msg: "'metadata' must be an object"}
	}
	for _, v := range m {
		var s string
		if isNull(v) || json.Unmarshal(v, &s) != nil {
			return &RouterError{Status: 400, Code: CodeInvalidRequest, Msg: "'metadata' values must be strings"}
		}
	}
	if len(m) > 0 {
		lose("metadata", "request labels have no equivalent on a translated route")
	}
	return nil
}
