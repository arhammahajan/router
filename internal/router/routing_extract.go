package router

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/arhammahajan/router/internal/config"
)

const (
	ccrSubagentOpenTag         = "<CCR-SUBAGENT-MODEL>"
	claudeBillingHeaderPrefix  = "x-anthropic-billing-header:"
	maxRoutingExtractJSONDepth = 32
)

// RequestProperties holds the metadata-only properties extracted from an
// already-read request body and headers for routing rule evaluation.
//
// Privacy invariant: systemTexts is unexported and never leaves rule
// evaluation; it is never logged, persisted to telemetry, or returned by
// /diagnostics/explain.
type RequestProperties struct {
	Ingress            string `json:"ingress"`
	BodyBytes          int64  `json:"body_bytes"`
	EstimatedTokens    int64  `json:"estimated_input_tokens"`
	Stream             bool   `json:"stream"`
	HasTools           bool   `json:"has_tools"`
	HasImages          bool   `json:"has_images"`
	HasThinking        bool   `json:"has_thinking"`
	ClaudeCodeSubagent bool   `json:"claude_code_subagent"`
	Client             string `json:"client,omitempty"`

	// systemTexts holds extracted system-prompt text segments purely in-memory
	// for literal system_contains checks during rule evaluation. Never exported
	// or serialized.
	systemTexts []string
}

// sanitizeClientName mirrors telemetry.SanitizeClientName so standalone router
// callers (and explain without telemetry) produce identical client strings.
func sanitizeClientName(ua string) string {
	ua = strings.TrimSpace(ua)
	if ua == "" {
		return ""
	}
	if idx := strings.IndexAny(ua, " \t\r\n("); idx > 0 {
		ua = ua[:idx]
	}
	ua = strings.ReplaceAll(ua, "/", " ")
	if len(ua) > 48 {
		ua = ua[:48]
	}
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r > 0x7e {
			return -1
		}
		return r
	}, ua)
}

// extractRequestProperties inspects the already-read request body and headers
// without mutating body. It computes a deterministic routing-only input token
// heuristic: ceil(total_text_runes / 4) across system prompts, conversation
// text/tool calls/results, and tool definitions (skipping base64 binary blobs).
// This heuristic is strictly internal to routing and explain; it is never
// returned as a count_tokens result.
func extractRequestProperties(req RouteRequest) RequestProperties {
	client := strings.TrimSpace(req.ClientName)
	if client == "" && req.Headers != nil {
		client = sanitizeClientName(req.Headers.Get("User-Agent"))
	}
	props := RequestProperties{
		Ingress:   req.Ingress,
		BodyBytes: int64(len(req.Body)),
		Client:    client,
	}
	if req.Stream != nil {
		props.Stream = *req.Stream
	}
	if req.Headers != nil {
		if isSubagentHeader(req.Headers) {
			props.ClaudeCodeSubagent = true
		}
	}
	if len(bytes.TrimSpace(req.Body)) == 0 {
		return props
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(req.Body, &root); err != nil || root == nil {
		return props
	}

	var textRunes int64
	switch req.Ingress {
	case config.DialectAnthropic:
		extractAnthropicProps(root, req.Stream != nil, &props, &textRunes)
	case config.DialectOpenAIResponses:
		extractResponsesProps(root, req.Stream != nil, &props, &textRunes)
	case config.DialectGemini:
		extractGeminiProps(root, &props, &textRunes)
	default:
		extractChatProps(root, req.Stream != nil, &props, &textRunes)
	}
	if textRunes > 0 {
		props.EstimatedTokens = (textRunes + 3) / 4
	}
	return props
}

func isSubagentHeader(h http.Header) bool {
	v := strings.TrimSpace(h.Get("X-Claude-Code-Subagent"))
	return strings.EqualFold(v, "true") || v == "1"
}

func addSystemText(props *RequestProperties, textRunes *int64, s string) {
	if s == "" {
		return
	}
	props.systemTexts = append(props.systemTexts, s)
	*textRunes += int64(utf8.RuneCountInString(s))
	if strings.Contains(s, ccrSubagentOpenTag) {
		props.ClaudeCodeSubagent = true
	}
}

func countTextRunes(textRunes *int64, s string) {
	if s == "" {
		return
	}
	*textRunes += int64(utf8.RuneCountInString(s))
}

func isDataURL(s string) bool {
	return strings.HasPrefix(s, "data:")
}

func jsonArrayNonEmpty(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var arr []json.RawMessage
	return json.Unmarshal(raw, &arr) == nil && len(arr) > 0
}

func jsonStringValue(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 {
		return "", false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false
	}
	return s, true
}

func jsonBoolValue(raw json.RawMessage) (bool, bool) {
	if len(raw) == 0 {
		return false, false
	}
	var b bool
	if err := json.Unmarshal(raw, &b); err != nil {
		return false, false
	}
	return b, true
}

func jsonInt64Value(raw json.RawMessage) (int64, bool) {
	if len(raw) == 0 {
		return 0, false
	}
	var n int64
	if err := json.Unmarshal(raw, &n); err == nil {
		return n, true
	}
	var f float64
	if err := json.Unmarshal(raw, &f); err == nil {
		return int64(f), true
	}
	return 0, false
}

// countArbitraryJSONTextRunes walks an arbitrary JSON payload (e.g. tool
// definitions or function arguments) up to maxRoutingExtractJSONDepth and sums
// UTF-8 rune counts of non-base64 string values.
func countArbitraryJSONTextRunes(raw json.RawMessage, textRunes *int64, depth int) {
	if len(raw) == 0 || depth > maxRoutingExtractJSONDepth {
		return
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return
	}
	switch trimmed[0] {
	case '"':
		var s string
		if json.Unmarshal(trimmed, &s) == nil && !isDataURL(s) {
			countTextRunes(textRunes, s)
		}
	case '[':
		var arr []json.RawMessage
		if json.Unmarshal(trimmed, &arr) == nil {
			for _, item := range arr {
				countArbitraryJSONTextRunes(item, textRunes, depth+1)
			}
		}
	case '{':
		var obj map[string]json.RawMessage
		if json.Unmarshal(trimmed, &obj) == nil {
			for k, v := range obj {
				// Skip raw base64 payloads inside media blocks.
				if k == "data" {
					if _, isStr := jsonStringValue(v); isStr {
						continue
					}
				}
				countArbitraryJSONTextRunes(v, textRunes, depth+1)
			}
		}
	}
}

// claudeBillingIsSubagent detects Claude Code's billing system-header metadata
// marker: "x-anthropic-billing-header: ... cc_is_subagent=true ..." or JSON
// "x-anthropic-billing-header: {\"cc_is_subagent\": true}".
func claudeBillingIsSubagent(text string) bool {
	if !strings.HasPrefix(text, claudeBillingHeaderPrefix) {
		return false
	}
	payload := strings.TrimSpace(text[len(claudeBillingHeaderPrefix):])
	if payload == "" {
		return false
	}
	if strings.HasPrefix(payload, "{") {
		var meta map[string]any
		if json.Unmarshal([]byte(payload), &meta) == nil {
			b, ok := meta["cc_is_subagent"].(bool)
			return ok && b
		}
		return false
	}
	found := 0
	isTrue := false
	for _, part := range strings.Split(payload, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		if strings.TrimSpace(k) == "cc_is_subagent" {
			found++
			isTrue = strings.TrimSpace(v) == "true"
		}
	}
	return found == 1 && isTrue
}

// --- OpenAI Chat ---

func extractChatProps(root map[string]json.RawMessage, streamOverride bool, props *RequestProperties, textRunes *int64) {
	if !streamOverride {
		if b, ok := jsonBoolValue(root["stream"]); ok {
			props.Stream = b
		}
	}
	if jsonArrayNonEmpty(root["tools"]) {
		props.HasTools = true
		countArbitraryJSONTextRunes(root["tools"], textRunes, 0)
	}
	// Thinking / reasoning detection
	if eff, ok := jsonStringValue(root["reasoning_effort"]); ok {
		eff = strings.TrimSpace(eff)
		if eff != "" && !strings.EqualFold(eff, "none") {
			props.HasThinking = true
		}
	}
	if raw, ok := root["reasoning"]; ok {
		var rObj map[string]json.RawMessage
		if json.Unmarshal(raw, &rObj) == nil && rObj != nil {
			if eff, ok := jsonStringValue(rObj["effort"]); ok {
				eff = strings.TrimSpace(eff)
				if eff != "" && !strings.EqualFold(eff, "none") {
					props.HasThinking = true
				}
			}
			if mt, ok := jsonInt64Value(rObj["max_tokens"]); ok && mt > 0 {
				props.HasThinking = true
			}
		}
	}
	if thinkingObjEnabled(root["thinking"]) {
		props.HasThinking = true
	}
	if rawEB, ok := root["extra_body"]; ok {
		var eb map[string]json.RawMessage
		if json.Unmarshal(rawEB, &eb) == nil && eb != nil {
			if thinkingObjEnabled(eb["thinking"]) {
				props.HasThinking = true
			}
		}
	}

	var msgs []json.RawMessage
	if json.Unmarshal(root["messages"], &msgs) != nil {
		return
	}
	for i, rawMsg := range msgs {
		var msg map[string]json.RawMessage
		if json.Unmarshal(rawMsg, &msg) != nil || msg == nil {
			continue
		}
		role, _ := jsonStringValue(msg["role"])
		isSystem := role == "system" || role == "developer"
		checkSubagentTag := role == "user" && i < 2
		extractChatContent(msg["content"], isSystem, checkSubagentTag, props, textRunes)
		if rawTC, ok := msg["tool_calls"]; ok {
			countArbitraryJSONTextRunes(rawTC, textRunes, 0)
		}
	}
}

func extractChatContent(raw json.RawMessage, isSystem, checkSubagentTag bool, props *RequestProperties, textRunes *int64) {
	if len(raw) == 0 {
		return
	}
	if s, ok := jsonStringValue(raw); ok {
		if isSystem {
			addSystemText(props, textRunes, s)
		} else {
			countTextRunes(textRunes, s)
			if checkSubagentTag && strings.Contains(s, ccrSubagentOpenTag) {
				props.ClaudeCodeSubagent = true
			}
		}
		return
	}
	var parts []json.RawMessage
	if json.Unmarshal(raw, &parts) != nil {
		return
	}
	for _, rawPart := range parts {
		if s, ok := jsonStringValue(rawPart); ok {
			if isSystem {
				addSystemText(props, textRunes, s)
			} else {
				countTextRunes(textRunes, s)
				if checkSubagentTag && strings.Contains(s, ccrSubagentOpenTag) {
					props.ClaudeCodeSubagent = true
				}
			}
			continue
		}
		var part map[string]json.RawMessage
		if json.Unmarshal(rawPart, &part) != nil || part == nil {
			continue
		}
		typ, _ := jsonStringValue(part["type"])
		if typ == "image_url" || typ == "image" || typ == "input_image" {
			props.HasImages = true
			continue
		}
		if text, ok := jsonStringValue(part["text"]); ok {
			if isSystem {
				addSystemText(props, textRunes, text)
			} else {
				countTextRunes(textRunes, text)
				if checkSubagentTag && strings.Contains(text, ccrSubagentOpenTag) {
					props.ClaudeCodeSubagent = true
				}
			}
		}
	}
}

func thinkingObjEnabled(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil || obj == nil {
		return false
	}
	typ, _ := jsonStringValue(obj["type"])
	return typ == "enabled" || typ == "adaptive"
}

// --- OpenAI Responses ---

func extractResponsesProps(root map[string]json.RawMessage, streamOverride bool, props *RequestProperties, textRunes *int64) {
	if !streamOverride {
		if b, ok := jsonBoolValue(root["stream"]); ok {
			props.Stream = b
		}
	}
	if jsonArrayNonEmpty(root["tools"]) {
		props.HasTools = true
		countArbitraryJSONTextRunes(root["tools"], textRunes, 0)
	}
	if raw, ok := root["reasoning"]; ok {
		var rObj map[string]json.RawMessage
		if json.Unmarshal(raw, &rObj) == nil && rObj != nil {
			eff, _ := jsonStringValue(rObj["effort"])
			eff = strings.TrimSpace(eff)
			if eff != "" && !strings.EqualFold(eff, "none") {
				props.HasThinking = true
			} else if eff == "" {
				if sum, ok := jsonStringValue(rObj["summary"]); ok && strings.TrimSpace(sum) != "" {
					props.HasThinking = true
				}
				if gs, ok := jsonStringValue(rObj["generate_summary"]); ok && strings.TrimSpace(gs) != "" {
					props.HasThinking = true
				}
			}
		}
	}
	if inst, ok := jsonStringValue(root["instructions"]); ok {
		addSystemText(props, textRunes, inst)
	}
	rawInput := root["input"]
	if len(rawInput) == 0 {
		return
	}
	if s, ok := jsonStringValue(rawInput); ok {
		countTextRunes(textRunes, s)
		if strings.Contains(s, ccrSubagentOpenTag) {
			props.ClaudeCodeSubagent = true
		}
		return
	}
	var items []json.RawMessage
	if json.Unmarshal(rawInput, &items) != nil {
		return
	}
	for i, rawItem := range items {
		var item map[string]json.RawMessage
		if json.Unmarshal(rawItem, &item) != nil || item == nil {
			continue
		}
		typ, _ := jsonStringValue(item["type"])
		if typ == "input_image" || typ == "image" || typ == "image_url" {
			props.HasImages = true
			continue
		}
		role, _ := jsonStringValue(item["role"])
		isSystem := role == "system" || role == "developer"
		checkSubagentTag := role == "user" && i < 2
		extractResponsesContent(item["content"], isSystem, checkSubagentTag, props, textRunes)
		if args, ok := jsonStringValue(item["arguments"]); ok {
			countTextRunes(textRunes, args)
		}
		if out, ok := jsonStringValue(item["output"]); ok {
			countTextRunes(textRunes, out)
		}
		if name, ok := jsonStringValue(item["name"]); ok {
			countTextRunes(textRunes, name)
		}
	}
}

func extractResponsesContent(raw json.RawMessage, isSystem, checkSubagentTag bool, props *RequestProperties, textRunes *int64) {
	if len(raw) == 0 {
		return
	}
	if s, ok := jsonStringValue(raw); ok {
		if isSystem {
			addSystemText(props, textRunes, s)
		} else {
			countTextRunes(textRunes, s)
			if checkSubagentTag && strings.Contains(s, ccrSubagentOpenTag) {
				props.ClaudeCodeSubagent = true
			}
		}
		return
	}
	var parts []json.RawMessage
	if json.Unmarshal(raw, &parts) != nil {
		return
	}
	for _, rawPart := range parts {
		var part map[string]json.RawMessage
		if json.Unmarshal(rawPart, &part) != nil || part == nil {
			continue
		}
		typ, _ := jsonStringValue(part["type"])
		if typ == "input_image" || typ == "image" || typ == "image_url" {
			props.HasImages = true
			continue
		}
		if text, ok := jsonStringValue(part["text"]); ok {
			if isSystem {
				addSystemText(props, textRunes, text)
			} else {
				countTextRunes(textRunes, text)
				if checkSubagentTag && strings.Contains(text, ccrSubagentOpenTag) {
					props.ClaudeCodeSubagent = true
				}
			}
		}
	}
}

// --- Anthropic Messages & count_tokens ---

func extractAnthropicProps(root map[string]json.RawMessage, streamOverride bool, props *RequestProperties, textRunes *int64) {
	if !streamOverride {
		if b, ok := jsonBoolValue(root["stream"]); ok {
			props.Stream = b
		}
	}
	if jsonArrayNonEmpty(root["tools"]) {
		props.HasTools = true
		countArbitraryJSONTextRunes(root["tools"], textRunes, 0)
	}
	if thinkingObjEnabled(root["thinking"]) {
		props.HasThinking = true
	}
	if rawOC, ok := root["output_config"]; ok {
		var oc map[string]json.RawMessage
		if json.Unmarshal(rawOC, &oc) == nil && oc != nil {
			if eff, ok := jsonStringValue(oc["effort"]); ok {
				eff = strings.TrimSpace(eff)
				if eff != "" && !strings.EqualFold(eff, "none") {
					props.HasThinking = true
				}
			}
		}
	}
	// System: string or array of text blocks
	if rawSys, ok := root["system"]; ok {
		if s, ok := jsonStringValue(rawSys); ok {
			if claudeBillingIsSubagent(s) {
				props.ClaudeCodeSubagent = true
			}
			addSystemText(props, textRunes, s)
		} else {
			var blocks []json.RawMessage
			if json.Unmarshal(rawSys, &blocks) == nil {
				for idx, rawBlock := range blocks {
					if s, ok := jsonStringValue(rawBlock); ok {
						if idx == 0 && claudeBillingIsSubagent(s) {
							props.ClaudeCodeSubagent = true
						}
						addSystemText(props, textRunes, s)
						continue
					}
					var block map[string]json.RawMessage
					if json.Unmarshal(rawBlock, &block) != nil || block == nil {
						continue
					}
					if text, ok := jsonStringValue(block["text"]); ok {
						if idx == 0 && claudeBillingIsSubagent(text) {
							props.ClaudeCodeSubagent = true
						}
						addSystemText(props, textRunes, text)
					}
				}
			}
		}
	}
	// Messages
	var msgs []json.RawMessage
	if json.Unmarshal(root["messages"], &msgs) != nil {
		return
	}
	for i, rawMsg := range msgs {
		var msg map[string]json.RawMessage
		if json.Unmarshal(rawMsg, &msg) != nil || msg == nil {
			continue
		}
		role, _ := jsonStringValue(msg["role"])
		checkSubagentTag := role == "user" && i < 2
		extractAnthropicContent(msg["content"], checkSubagentTag, props, textRunes, 0)
	}
}

func extractAnthropicContent(raw json.RawMessage, checkSubagentTag bool, props *RequestProperties, textRunes *int64, depth int) {
	if len(raw) == 0 || depth > maxRoutingExtractJSONDepth {
		return
	}
	if s, ok := jsonStringValue(raw); ok {
		countTextRunes(textRunes, s)
		if checkSubagentTag && strings.Contains(s, ccrSubagentOpenTag) {
			props.ClaudeCodeSubagent = true
		}
		return
	}
	var blocks []json.RawMessage
	if json.Unmarshal(raw, &blocks) != nil {
		return
	}
	for _, rawBlock := range blocks {
		if s, ok := jsonStringValue(rawBlock); ok {
			countTextRunes(textRunes, s)
			if checkSubagentTag && strings.Contains(s, ccrSubagentOpenTag) {
				props.ClaudeCodeSubagent = true
			}
			continue
		}
		var block map[string]json.RawMessage
		if json.Unmarshal(rawBlock, &block) != nil || block == nil {
			continue
		}
		typ, _ := jsonStringValue(block["type"])
		switch typ {
		case "image":
			props.HasImages = true
		case "document":
			// Skip binary document data; count title if present.
			if title, ok := jsonStringValue(block["title"]); ok {
				countTextRunes(textRunes, title)
			}
		case "tool_use":
			if name, ok := jsonStringValue(block["name"]); ok {
				countTextRunes(textRunes, name)
			}
			countArbitraryJSONTextRunes(block["input"], textRunes, depth+1)
		case "tool_result":
			extractAnthropicContent(block["content"], false, props, textRunes, depth+1)
		default:
			if text, ok := jsonStringValue(block["text"]); ok {
				countTextRunes(textRunes, text)
				if checkSubagentTag && strings.Contains(text, ccrSubagentOpenTag) {
					props.ClaudeCodeSubagent = true
				}
			}
		}
	}
}

// --- Gemini ---

func extractGeminiProps(root map[string]json.RawMessage, props *RequestProperties, textRunes *int64) {
	if jsonArrayNonEmpty(root["tools"]) {
		props.HasTools = true
		countArbitraryJSONTextRunes(root["tools"], textRunes, 0)
	}
	// Thinking config under generationConfig or generation_config
	for _, gcKey := range []string{"generationConfig", "generation_config"} {
		rawGC, ok := root[gcKey]
		if !ok {
			continue
		}
		var gc map[string]json.RawMessage
		if json.Unmarshal(rawGC, &gc) != nil || gc == nil {
			continue
		}
		for _, tcKey := range []string{"thinkingConfig", "thinking_config"} {
			rawTC, ok := gc[tcKey]
			if !ok {
				continue
			}
			var tc map[string]json.RawMessage
			if json.Unmarshal(rawTC, &tc) != nil || tc == nil {
				continue
			}
			for _, bKey := range []string{"thinkingBudget", "thinking_budget"} {
				if n, ok := jsonInt64Value(tc[bKey]); ok && n > 0 {
					props.HasThinking = true
				}
			}
			for _, lKey := range []string{"thinkingLevel", "thinking_level"} {
				if lv, ok := jsonStringValue(tc[lKey]); ok {
					lv = strings.TrimSpace(lv)
					if lv != "" && !strings.EqualFold(lv, "THINKING_LEVEL_UNSPECIFIED") && !strings.EqualFold(lv, "NONE") {
						props.HasThinking = true
					}
				}
			}
			for _, itKey := range []string{"includeThoughts", "include_thoughts"} {
				if b, ok := jsonBoolValue(tc[itKey]); ok && b {
					props.HasThinking = true
				}
			}
		}
	}
	// System instruction (systemInstruction / system_instruction)
	for _, siKey := range []string{"systemInstruction", "system_instruction"} {
		rawSI, ok := root[siKey]
		if !ok {
			continue
		}
		var si map[string]json.RawMessage
		if json.Unmarshal(rawSI, &si) != nil || si == nil {
			continue
		}
		var parts []json.RawMessage
		if json.Unmarshal(si["parts"], &parts) == nil {
			for _, rawPart := range parts {
				var part map[string]json.RawMessage
				if json.Unmarshal(rawPart, &part) != nil || part == nil {
					continue
				}
				if text, ok := jsonStringValue(part["text"]); ok {
					addSystemText(props, textRunes, text)
				}
			}
		}
	}
	// Contents
	var contents []json.RawMessage
	if json.Unmarshal(root["contents"], &contents) != nil {
		return
	}
	for i, rawContent := range contents {
		var content map[string]json.RawMessage
		if json.Unmarshal(rawContent, &content) != nil || content == nil {
			continue
		}
		role, _ := jsonStringValue(content["role"])
		checkSubagentTag := (role == "" || role == "user") && i < 2
		var parts []json.RawMessage
		if json.Unmarshal(content["parts"], &parts) != nil {
			continue
		}
		for _, rawPart := range parts {
			var part map[string]json.RawMessage
			if json.Unmarshal(rawPart, &part) != nil || part == nil {
				continue
			}
			if text, ok := jsonStringValue(part["text"]); ok {
				countTextRunes(textRunes, text)
				if checkSubagentTag && strings.Contains(text, ccrSubagentOpenTag) {
					props.ClaudeCodeSubagent = true
				}
			}
			for _, mediaKey := range []string{"inlineData", "inline_data", "fileData", "file_data"} {
				rawMedia, ok := part[mediaKey]
				if !ok {
					continue
				}
				var media map[string]json.RawMessage
				if json.Unmarshal(rawMedia, &media) != nil || media == nil {
					continue
				}
				for _, mKey := range []string{"mimeType", "mime_type"} {
					if mt, ok := jsonStringValue(media[mKey]); ok && strings.HasPrefix(strings.ToLower(strings.TrimSpace(mt)), "image/") {
						props.HasImages = true
					}
				}
			}
			for _, fnKey := range []string{"functionCall", "function_call", "functionResponse", "function_response"} {
				if rawFn, ok := part[fnKey]; ok {
					countArbitraryJSONTextRunes(rawFn, textRunes, 0)
				}
			}
		}
	}
}
