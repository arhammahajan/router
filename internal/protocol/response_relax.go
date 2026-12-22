// Lossy response relaxation.
//
// The source response decoders are strict: they refuse any upstream member
// they cannot carry. That is the right contract for strict providers, but a
// lossy provider opted into losing what the client dialect cannot express,
// and a citation or a hosted search block is no reason to fail a whole
// answer. The relaxer runs in front of the unchanged decoders on lossy
// translated routes only: it removes what they would refuse for having no
// representation and records each removal as a Loss.
//
// It never repairs broken data. Anything it does not recognise as
// removable (malformed JSON, contradictory identities, truncated streams)
// passes through byte for byte, so the strict decoder still reports it.
package protocol

import (
	"bytes"
	"encoding/json"
	"strings"
)

// ResponseRelaxer removes unrepresentable extras from one upstream
// response. It holds the state one stream needs, so use one per response.
type ResponseRelaxer struct {
	source Dialect
	lim    Limits
	losses []Loss
	seen   map[string]bool

	// Anthropic: indexes of dropped content blocks still streaming.
	droppedBlocks map[int]bool
	// Responses: upstream output_index -> forwarded index (-1 dropped).
	outputIndex map[int]int
	nextOutput  int
}

// NewResponseRelaxer creates a relaxer for one response from an upstream
// speaking source.
func NewResponseRelaxer(source Dialect, lim Limits) *ResponseRelaxer {
	return &ResponseRelaxer{source: source, lim: lim, seen: map[string]bool{},
		droppedBlocks: map[int]bool{}, outputIndex: map[int]int{}}
}

// Losses returns what has been removed so far, in the order it was met.
func (r *ResponseRelaxer) Losses() []Loss { return r.losses }

func (r *ResponseRelaxer) note(field, action, reason string) {
	if r.seen[field] || len(r.losses) >= maxLossRecords {
		return
	}
	r.seen[field] = true
	r.losses = append(r.losses, Loss{Field: field, Action: action, Reason: reason})
}

func (r *ResponseRelaxer) dropped(field string) {
	r.note(field, "dropped", "upstream output has no representation in the client protocol")
}

// JSON relaxes one complete response body.
func (r *ResponseRelaxer) JSON(body []byte) []byte {
	switch r.source {
	case DialectChat:
		return r.edited(body, r.chatBody)
	case DialectAnthropic:
		return r.edited(body, func(m members) bool { return r.anthropicMessage(m, "response") })
	case DialectResponses:
		return r.edited(body, r.responsesEnvelope)
	case DialectGemini:
		return r.edited(body, r.geminiBody)
	}
	return body
}

// Event relaxes the data payload of one stream event. keep is false when
// nothing of the event is left to forward.
func (r *ResponseRelaxer) Event(name string, data []byte) (out []byte, keep bool) {
	if len(data) == 0 || data[0] != '{' {
		return data, true
	}
	m, ok := asMembers(data)
	if !ok {
		return data, true
	}
	changed := false
	switch r.source {
	case DialectChat:
		if isError(m) {
			return data, true
		}
		changed = r.chatBody(m)
		// Azure opens with a prompt-filter chunk that has no choices and
		// blank identities, and a chunk can lose its only extra choice.
		if choices, ok := asArray(m["choices"]); ok && len(choices) == 0 && !populated(m["usage"]) {
			return nil, false
		}
	case DialectAnthropic:
		changed, keep = r.anthropicEvent(m)
		if !keep {
			return nil, false
		}
	case DialectResponses:
		changed, keep = r.responsesEvent(m, name)
		if !keep {
			return nil, false
		}
	case DialectGemini:
		if isError(m) {
			return data, true
		}
		changed = r.geminiBody(m)
	}
	if !changed {
		return data, true
	}
	return rawJSON(m), true
}

func isError(m members) bool {
	raw, ok := m["error"]
	return ok && !isNull(raw)
}

// --- member editing ---------------------------------------------------

type members = map[string]json.RawMessage

func asMembers(raw json.RawMessage) (members, bool) {
	var m members
	if json.Unmarshal(raw, &m) != nil || m == nil {
		return nil, false
	}
	return m, true
}

func asArray(raw json.RawMessage) ([]json.RawMessage, bool) {
	var a []json.RawMessage
	if json.Unmarshal(raw, &a) != nil || a == nil {
		return nil, false
	}
	return a, true
}

// rawJSON encodes without HTML escaping, so text and tool arguments keep
// the spelling the upstream sent.
func rawJSON(v any) json.RawMessage {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return bytes.TrimSpace(buf.Bytes())
}

func memberString(m members, key string) string {
	var s string
	_ = json.Unmarshal(m[key], &s)
	return s
}

func memberCount(m members, key string) (int, bool) {
	raw, ok := m[key]
	if !ok || isNull(raw) {
		return 0, false
	}
	n, rerr := responseInt(raw)
	return n, rerr == nil
}

// populated reports whether a member carries information: null, empty and
// zero values are defaults whose removal loses nothing.
func populated(raw json.RawMessage) bool {
	switch string(bytes.TrimSpace(raw)) {
	case "", "null", `""`, "[]", "{}", "false", "0", "0.0":
		return false
	}
	return true
}

func (r *ResponseRelaxer) edited(raw json.RawMessage, edit func(members) bool) json.RawMessage {
	m, ok := asMembers(raw)
	if !ok || !edit(m) {
		return raw
	}
	return rawJSON(m)
}

// edit applies fn to the object stored under key.
func (r *ResponseRelaxer) edit(m members, key string, fn func(members) bool) bool {
	raw, ok := m[key]
	if !ok {
		return false
	}
	child, ok := asMembers(raw)
	if !ok || !fn(child) {
		return false
	}
	m[key] = rawJSON(child)
	return true
}

// filter applies fn to each object of the array stored under key. fn
// returns whether it changed the element and whether to keep it; elements
// that are not objects stay for the decoder to judge.
func (r *ResponseRelaxer) filter(m members, key string, fn func(int, members) (changed, keep bool)) bool {
	items, ok := asArray(m[key])
	if !ok {
		return false
	}
	out := make([]json.RawMessage, 0, len(items))
	changed := false
	for i, raw := range items {
		item, ok := asMembers(raw)
		if !ok {
			out = append(out, raw)
			continue
		}
		edited, keep := fn(i, item)
		if !keep {
			changed = true
			continue
		}
		if edited {
			changed = true
			raw = rawJSON(item)
		}
		out = append(out, raw)
	}
	if changed {
		m[key] = rawJSON(out)
	}
	return changed
}

// remove deletes the named members, recording those that carried anything.
func (r *ResponseRelaxer) remove(m members, path string, keys ...string) bool {
	changed := false
	for _, k := range keys {
		raw, ok := m[k]
		if !ok {
			continue
		}
		if populated(raw) {
			r.dropped(path + "." + k)
		}
		delete(m, k)
		changed = true
	}
	return changed
}

// only deletes every member outside allowed.
func (r *ResponseRelaxer) only(m members, path string, allowed map[string]bool) bool {
	var extra []string
	for k := range m {
		if !allowed[k] {
			extra = append(extra, k)
		}
	}
	sortStrings(extra)
	return r.remove(m, path, extra...)
}

func memberSet(keys string) map[string]bool {
	set := map[string]bool{}
	for _, k := range strings.Fields(keys) {
		set[k] = true
	}
	return set
}

// --- OpenAI Chat --------------------------------------------------------

var (
	relaxChatTop = memberSet(`id object created model choices usage system_fingerprint
		service_tier obfuscation error`)
	relaxChatChoice = memberSet(`index message delta finish_reason native_finish_reason`)
	// audio and function_call stay so the decoder still refuses them: they
	// are the answer itself, not an extra beside it.
	relaxChatMessage = memberSet(`role content tool_calls refusal audio function_call name
		reasoning_content reasoning reasoning_details`)
	relaxChatCall     = memberSet(`id type function custom index`)
	relaxChatFunction = memberSet(`name arguments`)
	relaxChatUsage    = memberSet(`prompt_tokens completion_tokens total_tokens
		prompt_tokens_details completion_tokens_details prompt_cache_hit_tokens
		prompt_cache_miss_tokens cost opencode`)
	relaxChatPromptDetails     = memberSet(`cached_tokens text_tokens cache_write_tokens cached_creation_tokens`)
	relaxChatCompletionDetails = memberSet(`reasoning_tokens text_tokens`)
)

func (r *ResponseRelaxer) chatBody(m members) bool {
	changed := r.only(m, "response", relaxChatTop)
	changed = r.filter(m, "choices", r.chatChoice) || changed
	return r.edit(m, "usage", r.chatUsage) || changed
}

func (r *ResponseRelaxer) chatChoice(_ int, c members) (changed, keep bool) {
	const path = "response.choices"
	if n, ok := memberCount(c, "index"); ok && n > 0 {
		r.note(path, "dropped", "only the first choice is translated")
		return false, false
	}
	changed = r.only(c, path, relaxChatChoice)
	message := func(msg members) bool {
		edited := r.only(msg, path+".message", relaxChatMessage)
		edited = r.chatContent(msg) || edited
		return r.filter(msg, "tool_calls", func(_ int, call members) (bool, bool) {
			callPath := path + ".message.tool_calls"
			pruned := r.only(call, callPath, relaxChatCall)
			return r.edit(call, "function", func(fn members) bool {
				return r.only(fn, callPath+".function", relaxChatFunction)
			}) || pruned, true
		}) || edited
	}
	changed = r.edit(c, "message", message) || changed
	return r.edit(c, "delta", message) || changed, true
}

// chatContent flattens the typed content parts some gateways return where
// Chat defines one string. Only text survives.
func (r *ResponseRelaxer) chatContent(msg members) bool {
	parts, ok := asArray(msg["content"])
	if !ok {
		return false
	}
	var text strings.Builder
	for _, raw := range parts {
		part, ok := asMembers(raw)
		if !ok {
			return false
		}
		if typ := memberString(part, "type"); typ != "text" {
			r.dropped("response.choices.message.content." + safeKind(typ))
			continue
		}
		text.WriteString(memberString(part, "text"))
	}
	msg["content"] = rawJSON(text.String())
	return true
}

func (r *ResponseRelaxer) chatUsage(u members) bool {
	const path = "response.usage"
	changed := r.only(u, path, relaxChatUsage)
	changed = r.edit(u, "prompt_tokens_details", func(d members) bool {
		return r.only(d, path+".prompt_tokens_details", relaxChatPromptDetails)
	}) || changed
	changed = r.edit(u, "completion_tokens_details", func(d members) bool {
		return r.only(d, path+".completion_tokens_details", relaxChatCompletionDetails)
	}) || changed
	// Gemini-backed gateways leave thinking out of completion_tokens (or
	// omit the counter when nothing visible was generated) while still
	// billing it in the total. The total is the authoritative figure.
	prompt, okP := memberCount(u, "prompt_tokens")
	total, okT := memberCount(u, "total_tokens")
	completion, okC := memberCount(u, "completion_tokens")
	if okP && okT && total >= prompt && (!populated(u["completion_tokens"]) || okC) && total-prompt > completion {
		u["completion_tokens"] = rawJSON(total - prompt)
		r.note(path+".completion_tokens", "approximated", "raised to the generated share of total_tokens")
		changed = true
	} else if okP && okT && !okC && !populated(u["completion_tokens"]) && total == prompt {
		u["completion_tokens"] = rawJSON(0)
		changed = true
	}
	return r.reasoningShare(u, "completion_tokens", "completion_tokens_details") || changed
}

// reasoningShare drops a reasoning count larger than the output it is a
// share of, a miscount some local servers report.
func (r *ResponseRelaxer) reasoningShare(u members, output, details string) bool {
	total, ok := memberCount(u, output)
	if !ok {
		return false
	}
	return r.edit(u, details, func(d members) bool {
		if n, ok := memberCount(d, "reasoning_tokens"); !ok || n <= total {
			return false
		}
		return r.remove(d, "response.usage."+details, "reasoning_tokens")
	})
}

// safeKind keeps an upstream-supplied type name usable in a diagnostic:
// anything beyond a short identifier is not echoed.
func safeKind(s string) string {
	if s == "" || len(s) > 64 {
		return "unknown"
	}
	for _, c := range s {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '_' && c != '.' {
			return "unknown"
		}
	}
	return s
}

// --- Anthropic Messages -------------------------------------------------

var (
	relaxAnthropicMessage = memberSet(`id type role model content stop_reason stop_sequence stop_details usage`)
	relaxAnthropicBlocks  = map[string]map[string]bool{
		"text":              memberSet(`type text`),
		"tool_use":          memberSet(`type id name input`),
		"thinking":          memberSet(`type thinking signature`),
		"redacted_thinking": memberSet(`type data`),
	}
	relaxAnthropicUsage = memberSet(`input_tokens output_tokens cache_creation_input_tokens
		cache_read_input_tokens output_tokens_details service_tier speed
		inference_geo cost opencode`)
	relaxAnthropicDelta       = memberSet(`stop_reason stop_sequence stop_details`)
	relaxAnthropicStopDetails = memberSet(`type category explanation`)
	relaxAnthropicEvent       = memberSet(`type delta usage`)
)

func (r *ResponseRelaxer) anthropicMessage(m members, path string) bool {
	changed := r.only(m, path, relaxAnthropicMessage)
	changed = r.filter(m, "content", func(_ int, b members) (bool, bool) { return r.anthropicBlock(b) }) || changed
	changed = r.anthropicStop(m, path) || changed
	return r.edit(m, "usage", r.anthropicUsage) || changed
}

func (r *ResponseRelaxer) anthropicBlock(b members) (changed, keep bool) {
	typ := memberString(b, "type")
	if typ == "" {
		return false, true
	}
	allowed, ok := relaxAnthropicBlocks[typ]
	if !ok {
		// Hosted tool traffic, uploads and compaction are server-side work
		// the client never asked this dialect for.
		r.dropped("response.content." + safeKind(typ))
		return false, false
	}
	return r.only(b, "response.content."+typ, allowed), true
}

func (r *ResponseRelaxer) anthropicStop(m members, path string) bool {
	changed := r.edit(m, "stop_details", func(d members) bool {
		return r.only(d, path+".stop_details", relaxAnthropicStopDetails)
	})
	mapped := ""
	switch memberString(m, "stop_reason") {
	case "pause_turn":
		mapped = "end_turn"
	case "model_context_window_exceeded":
		mapped = "max_tokens"
	default:
		return changed
	}
	r.note(path+".stop_reason", "approximated", "rendered as "+mapped)
	m["stop_reason"] = rawJSON(mapped)
	return true
}

func (r *ResponseRelaxer) anthropicUsage(u members) bool {
	// The per-TTL split only decomposes cache_creation_input_tokens.
	_, split := u["cache_creation"]
	delete(u, "cache_creation")
	return r.only(u, "response.usage", relaxAnthropicUsage) || split
}

func (r *ResponseRelaxer) anthropicEvent(m members) (changed, keep bool) {
	typ := memberString(m, "type")
	index, hasIndex := memberCount(m, "index")
	switch typ {
	case "message_start":
		return r.edit(m, "message", func(msg members) bool { return r.anthropicMessage(msg, "response") }), true
	case "content_block_start":
		block, ok := asMembers(m["content_block"])
		if !ok || !hasIndex {
			return false, true
		}
		edited, keepBlock := r.anthropicBlock(block)
		if !keepBlock {
			r.droppedBlocks[index] = true
			return false, false
		}
		if edited {
			m["content_block"] = rawJSON(block)
		}
		return edited, true
	case "content_block_delta":
		if hasIndex && r.droppedBlocks[index] {
			return false, false
		}
		delta, ok := asMembers(m["delta"])
		if ok && memberString(delta, "type") == "citations_delta" {
			r.dropped("response.content.text.citations")
			return false, false
		}
		return false, true
	case "content_block_stop":
		if hasIndex && r.droppedBlocks[index] {
			delete(r.droppedBlocks, index)
			return false, false
		}
		return false, true
	case "message_delta":
		changed = r.only(m, "response", relaxAnthropicEvent)
		changed = r.edit(m, "delta", func(d members) bool {
			edited := r.only(d, "response", relaxAnthropicDelta)
			return r.anthropicStop(d, "response") || edited
		}) || changed
		return r.edit(m, "usage", r.anthropicUsage) || changed, true
	case "message_stop", "ping", "error", "":
		return false, true
	}
	// Anthropic documents that new event types may appear and are to be
	// ignored by clients that do not know them.
	r.dropped("response.event." + safeKind(typ))
	return false, false
}

// --- OpenAI Responses ---------------------------------------------------

var (
	relaxResponsesCore = memberSet(`id object created_at model status output usage error incomplete_details`)
	// Echoes of the request configuration: dropping them loses no output.
	relaxResponsesEcho = memberSet(`background billing frequency_penalty presence_penalty image
		input_transformations instructions max_output_tokens max_tool_calls parallel_tool_calls
		previous_response_id prompt prompt_cache_key prompt_cache_options prompt_cache_retention
		reasoning safety_identifier store temperature top_p text tool_choice top_logprobs tools
		tool_usage truncation user metadata service_tier completed_at output_text`)
	relaxResponsesItems = map[string]map[string]bool{
		"message":          memberSet(`id type role content status phase`),
		"function_call":    memberSet(`id type call_id name arguments status namespace`),
		"custom_tool_call": memberSet(`id type call_id name input status namespace`),
	}
	relaxResponsesParts = map[string]map[string]bool{
		"output_text": memberSet(`type text`),
		"refusal":     memberSet(`type refusal`),
	}
	relaxResponsesUsage = memberSet(`input_tokens input_tokens_details output_tokens
		output_tokens_details total_tokens cost opencode`)
	relaxResponsesInputDetails  = memberSet(`cached_tokens cache_write_tokens text_tokens`)
	relaxResponsesOutputDetails = memberSet(`reasoning_tokens text_tokens`)
	// Members of the events the decoder understands, minus the per-token
	// extras it refuses.
	relaxResponsesEvents = map[string]map[string]bool{
		"response.created":                       memberSet(`type sequence_number response`),
		"response.in_progress":                   memberSet(`type sequence_number response`),
		"response.queued":                        memberSet(`type sequence_number response`),
		"response.completed":                     memberSet(`type sequence_number response`),
		"response.incomplete":                    memberSet(`type sequence_number response`),
		"response.output_item.added":             memberSet(`type sequence_number output_index item`),
		"response.output_item.done":              memberSet(`type sequence_number output_index item`),
		"response.content_part.added":            memberSet(`type sequence_number output_index item_id content_index part`),
		"response.content_part.done":             memberSet(`type sequence_number output_index item_id content_index part`),
		"response.output_text.delta":             memberSet(`type sequence_number output_index item_id content_index delta obfuscation`),
		"response.output_text.done":              memberSet(`type sequence_number output_index item_id content_index text`),
		"response.refusal.delta":                 memberSet(`type sequence_number output_index item_id content_index delta`),
		"response.refusal.done":                  memberSet(`type sequence_number output_index item_id content_index refusal`),
		"response.function_call_arguments.delta": memberSet(`type sequence_number output_index item_id delta`),
		"response.function_call_arguments.done":  memberSet(`type sequence_number output_index item_id arguments name`),
		"response.custom_tool_call_input.delta":  memberSet(`type sequence_number output_index item_id delta`),
		"response.custom_tool_call_input.done":   memberSet(`type sequence_number output_index item_id input`),
	}
	// obfuscation is random padding, never output.
	relaxPadding = "obfuscation"
)

func (r *ResponseRelaxer) responsesEnvelope(m members) bool {
	changed := false
	for k := range m {
		if relaxResponsesEcho[k] {
			delete(m, k)
			changed = true
		}
	}
	changed = r.only(m, "response", relaxResponsesCore) || changed
	changed = r.filter(m, "output", func(_ int, item members) (bool, bool) { return r.responsesItem(item) }) || changed
	if memberString(m, "status") == "incomplete" {
		details, _ := asMembers(m["incomplete_details"])
		switch memberString(details, "reason") {
		case "max_output_tokens", "content_filter":
		default:
			// A full context window, or no reason given: the generation was
			// cut short, which every dialect reports as a length stop.
			m["incomplete_details"] = json.RawMessage(`{"reason":"max_output_tokens"}`)
			r.note("response.incomplete_details.reason", "approximated", "rendered as a length stop")
			changed = true
		}
	}
	return r.edit(m, "usage", r.responsesUsage) || changed
}

func (r *ResponseRelaxer) responsesUsage(u members) bool {
	const path = "response.usage"
	changed := r.only(u, path, relaxResponsesUsage)
	changed = r.edit(u, "input_tokens_details", func(d members) bool {
		return r.only(d, path+".input_tokens_details", relaxResponsesInputDetails)
	}) || changed
	changed = r.edit(u, "output_tokens_details", func(d members) bool {
		return r.only(d, path+".output_tokens_details", relaxResponsesOutputDetails)
	}) || changed
	return r.reasoningShare(u, "output_tokens", "output_tokens_details") || changed
}

func (r *ResponseRelaxer) responsesItem(item members) (changed, keep bool) {
	typ := memberString(item, "type")
	if typ == "" {
		return false, true
	}
	allowed, ok := relaxResponsesItems[typ]
	if !ok {
		// Encrypted reasoning is private state no client dialect was ever
		// going to show; visible reasoning is a real loss.
		if typ != "reasoning" || populated(item["summary"]) || populated(item["content"]) {
			r.dropped("response.output." + safeKind(typ))
		}
		return false, false
	}
	changed = r.only(item, "response.output."+typ, allowed)
	if typ == "message" {
		changed = r.filter(item, "content", func(_ int, p members) (bool, bool) { return r.responsesPart(p) }) || changed
	}
	return changed, true
}

func (r *ResponseRelaxer) responsesPart(p members) (changed, keep bool) {
	typ := memberString(p, "type")
	if typ == "" {
		return false, true
	}
	allowed, ok := relaxResponsesParts[typ]
	if !ok {
		r.dropped("response.output.message." + safeKind(typ))
		return false, false
	}
	return r.only(p, "response.output.message."+typ, allowed), true
}

func (r *ResponseRelaxer) responsesEvent(m members, name string) (changed, keep bool) {
	typ := memberString(m, "type")
	if typ == "" {
		typ = name
	}
	switch typ {
	case "", "error", "response.failed":
		return false, true
	}
	allowed, known := relaxResponsesEvents[typ]
	index, hasIndex := memberCount(m, "output_index")
	if !known {
		if !(hasIndex && r.outputIndex[index] == -1) {
			r.dropped(safeKind(typ))
		}
		return false, false
	}
	if !allowed[relaxPadding] {
		if _, ok := m[relaxPadding]; ok {
			delete(m, relaxPadding)
			changed = true
		}
	}
	changed = r.only(m, typ, allowed) || changed
	if _, ok := m["response"]; ok {
		return r.edit(m, "response", r.responsesEnvelope) || changed, true
	}
	if typ == "response.output_item.added" || typ == "response.output_item.done" {
		item, ok := asMembers(m["item"])
		if !ok || !hasIndex {
			return changed, true
		}
		edited, keepItem := r.responsesItem(item)
		if _, mapped := r.outputIndex[index]; !mapped {
			if keepItem {
				r.outputIndex[index] = r.nextOutput
				r.nextOutput++
			} else {
				r.outputIndex[index] = -1
			}
		}
		if edited {
			m["item"] = rawJSON(item)
			changed = true
		}
	}
	if hasIndex {
		mapped, ok := r.outputIndex[index]
		if ok && mapped == -1 {
			return false, false
		}
		if ok && mapped != index {
			m["output_index"] = rawJSON(mapped)
			changed = true
		}
	}
	if part, ok := asMembers(m["part"]); ok {
		edited, keepPart := r.responsesPart(part)
		if !keepPart {
			return false, false
		}
		if edited {
			m["part"] = rawJSON(part)
			changed = true
		}
	}
	return changed, true
}

// --- Gemini ---------------------------------------------------------------

var (
	relaxGeminiTop       = memberSet(`candidates promptFeedback usageMetadata modelVersion responseId createTime error`)
	relaxGeminiCandidate = memberSet(`content finishReason finishMessage safetyRatings index`)
	relaxGeminiContent   = memberSet(`role parts`)
	relaxGeminiPart      = memberSet(`text functionCall thought thoughtSignature`)
	relaxGeminiCall      = memberSet(`name args id partialArgs willContinue thoughtSignature`)
	relaxGeminiFeedback  = memberSet(`blockReason safetyRatings`)
	relaxGeminiUsage     = memberSet(`promptTokenCount candidatesTokenCount totalTokenCount
		cachedContentTokenCount thoughtsTokenCount trafficType cost opencode`)
)

func (r *ResponseRelaxer) geminiBody(m members) bool {
	changed := r.only(m, "response", relaxGeminiTop)
	changed = r.edit(m, "promptFeedback", func(f members) bool {
		return r.only(f, "response.promptFeedback", relaxGeminiFeedback)
	}) || changed
	changed = r.filter(m, "candidates", r.geminiCandidate) || changed
	return r.edit(m, "usageMetadata", r.geminiUsage) || changed
}

func (r *ResponseRelaxer) geminiCandidate(_ int, c members) (changed, keep bool) {
	const path = "response.candidates"
	if n, ok := memberCount(c, "index"); ok && n > 0 {
		r.note(path, "dropped", "only the first candidate is translated")
		return false, false
	}
	changed = r.only(c, path, relaxGeminiCandidate)
	if raw, ok := c["safetyRatings"]; ok && geminiAcceptEmptyRatings(raw) != nil {
		changed = r.remove(c, path, "safetyRatings") || changed
	}
	// A candidate that spent its whole budget thinking finishes with no
	// content, or with content that names only its role.
	if raw, ok := c["content"]; (!ok || isNull(raw)) && populated(c["finishReason"]) {
		c["content"] = json.RawMessage(`{"parts":[]}`)
		return true, true
	}
	return r.edit(c, "content", func(content members) bool {
		edited := r.only(content, path+".content", relaxGeminiContent)
		if raw, ok := content["parts"]; !ok || isNull(raw) {
			content["parts"] = json.RawMessage(`[]`)
			return true
		}
		return r.filter(content, "parts", func(_ int, p members) (bool, bool) { return r.geminiPart(p) }) || edited
	}) || changed, true
}

func (r *ResponseRelaxer) geminiPart(p members) (changed, keep bool) {
	const path = "response.candidates.content.parts"
	_, isCall := p["functionCall"]
	if string(bytes.TrimSpace(p["thought"])) == "true" {
		if !isCall {
			r.dropped(path + ".thought")
			return false, false
		}
		delete(p, "thought")
		changed = true
	}
	changed = r.only(p, path, relaxGeminiPart) || changed
	if _, isText := p["text"]; !isCall && !isText {
		_, signed := p["thoughtSignature"]
		return changed, signed
	}
	return r.edit(p, "functionCall", func(fc members) bool {
		return r.only(fc, path+".functionCall", relaxGeminiCall)
	}) || changed, true
}

func (r *ResponseRelaxer) geminiUsage(u members) bool {
	changed := false
	// Tool results the server fed back are prompt tokens in every other
	// accounting; the total already includes them.
	if n, ok := memberCount(u, "toolUsePromptTokenCount"); ok && n > 0 {
		if prompt, ok := memberCount(u, "promptTokenCount"); ok && prompt+n > prompt {
			u["promptTokenCount"] = rawJSON(prompt + n)
			r.note("response.usageMetadata.toolUsePromptTokenCount", "approximated", "counted as prompt tokens")
		}
	}
	for k := range u {
		// Per-modality breakdowns only decompose totals that are carried.
		if k == "toolUsePromptTokenCount" || strings.HasSuffix(k, "TokensDetails") {
			delete(u, k)
			changed = true
		}
	}
	changed = r.only(u, "response.usageMetadata", relaxGeminiUsage) || changed
	// Protobuf JSON omits zero counters.
	if _, ok := u["candidatesTokenCount"]; !ok {
		prompt, okP := memberCount(u, "promptTokenCount")
		total, okT := memberCount(u, "totalTokenCount")
		thoughts, _ := memberCount(u, "thoughtsTokenCount")
		if okP && okT && prompt+thoughts == total {
			u["candidatesTokenCount"] = json.RawMessage("0")
			changed = true
		}
	}
	return changed
}
