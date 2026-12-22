// Token counting for every ingress that has a counting endpoint (Anthropic,
// Responses, Gemini) through every upstream that can count.
//
// A count request is decoded, planned and encoded exactly like the generation
// it stands for, so the number describes the prompt the router would really
// send. Only fields that never reach the prompt are removed afterwards.
package protocol

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// DecodeCountTokens decodes a counting request from its ingress dialect for
// the upstream dialect that will count it. The body is generation-shaped;
// for Gemini it is the inner GenerateContentRequest (see GeminiCountBody).
func DecodeCountTokens(ingress, via Dialect, raw []byte, publicModel string, lim Limits, opts AnthropicDecodeOptions) (*Generation, []Loss, *RouterError) {
	switch ingress {
	case DialectAnthropic:
		switch via {
		case DialectChat:
			return decodeAnthropicSourceWithOptions(raw, lim, anthropicDestChat, true, opts)
		case DialectResponses:
			return decodeAnthropicSourceWithOptions(raw, lim, anthropicDestResponses, true, opts)
		case DialectGemini:
			return decodeAnthropicSourceWithOptions(raw, lim, anthropicDestGemini, true, opts)
		}
	case DialectResponses:
		switch via {
		case DialectChat:
			return DecodeResponsesRequest(raw, lim)
		case DialectAnthropic:
			return DecodeResponsesForAnthropic(raw, lim)
		case DialectGemini:
			return DecodeResponsesForGemini(raw, lim)
		}
	case DialectGemini:
		switch via {
		case DialectChat:
			return DecodeGeminiRequest(raw, publicModel, false, lim)
		case DialectResponses:
			return DecodeGeminiForResponses(raw, publicModel, false, lim)
		case DialectAnthropic:
			return DecodeGeminiForAnthropic(raw, publicModel, false, lim)
		}
	}
	return nil, nil, &RouterError{Status: 400, Code: "count_tokens_unsupported",
		Msg: "Exact token counting is unavailable for this model. The router does not estimate token counts."}
}

// EncodeCountTokens renders the counting body for the upstream dialect.
func EncodeCountTokens(via Dialect, gen *Generation, planned PlannedEffort, upstreamModel string) ([]byte, *RouterError) {
	gen.Stream = false
	switch via {
	case DialectAnthropic:
		return encodeAnthropicCountTokens(gen, planned, upstreamModel)
	case DialectResponses:
		return EncodeResponsesCountTokensRequest(gen, planned, upstreamModel)
	case DialectGemini:
		return EncodeGeminiCountTokensRequest(gen, planned, upstreamModel)
	default:
		return EncodeChatRequest(gen, planned, upstreamModel)
	}
}

func encodeAnthropicCountTokens(gen *Generation, planned PlannedEffort, upstreamModel string) ([]byte, *RouterError) {
	wire, _, rerr := EncodeAnthropicRequestWithOptions(gen, planned, upstreamModel, PromptCacheOptions{})
	if rerr != nil {
		return nil, rerr
	}
	return keepMembers(wire, "model", "messages", "system", "tools", "tool_choice", "thinking", "output_config")
}

// keepMembers drops every top-level member that is not named.
func keepMembers(wire []byte, names ...string) ([]byte, *RouterError) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(wire, &obj); err != nil || obj == nil {
		return nil, &RouterError{Status: 500, Code: "encoding_error", Msg: "failed to encode upstream request"}
	}
	kept := make(map[string]json.RawMessage, len(names))
	for _, name := range names {
		if raw, ok := obj[name]; ok {
			kept[name] = raw
		}
	}
	out, err := json.Marshal(kept)
	if err != nil {
		return nil, &RouterError{Status: 500, Code: "encoding_error", Msg: "failed to encode upstream request"}
	}
	return out, nil
}

// ParseTokenCount reads the count from an upstream counting response. Chat
// counting endpoints (llama.cpp) answer in the Responses shape. A missing or
// malformed count is a 502; the router never estimates.
func ParseTokenCount(via Dialect, raw []byte) (int64, *RouterError) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return 0, invalidCountTokensUpstreamError()
	}
	field := "input_tokens"
	switch via {
	case DialectGemini:
		field = "totalTokens"
	case DialectResponses, DialectChat:
		if rawObj, ok := obj["object"]; ok {
			var kind string
			if err := json.Unmarshal(rawObj, &kind); err != nil || kind != "response.input_tokens" {
				return 0, invalidCountTokensUpstreamError()
			}
		}
	}
	n, ok := parseNonNegativeJSONInt(obj[field])
	if !ok {
		return 0, invalidCountTokensUpstreamError()
	}
	return n, nil
}

// RenderTokenCount writes the count in the ingress dialect's response shape.
func RenderTokenCount(ingress Dialect, n int64) []byte {
	switch ingress {
	case DialectGemini:
		return []byte(fmt.Sprintf(`{"totalTokens":%d}`, n))
	case DialectResponses:
		return []byte(fmt.Sprintf(`{"object":"response.input_tokens","input_tokens":%d}`, n))
	default:
		return []byte(fmt.Sprintf(`{"input_tokens":%d}`, n))
	}
}

// GeminiCountBody returns the generation request inside a Gemini countTokens
// body: either the wrapped generateContentRequest or the bare
// {contents, systemInstruction, tools, generationConfig} form. The model
// belongs to the URL, so a model member is removed.
func GeminiCountBody(raw []byte) ([]byte, *RouterError) {
	bad := func(msg string) ([]byte, *RouterError) {
		return nil, &RouterError{Status: 400, Code: CodeInvalidRequest, Msg: msg}
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil || top == nil {
		return bad("'body' must be a JSON object")
	}
	inner := top
	for _, name := range []string{"generateContentRequest", "generate_content_request"} {
		wrapped, ok := top[name]
		if !ok {
			continue
		}
		if _, both := top["contents"]; both {
			return bad("'contents' cannot be combined with 'generateContentRequest'")
		}
		inner = nil
		if err := json.Unmarshal(wrapped, &inner); err != nil || inner == nil {
			return bad("'generateContentRequest' must be an object")
		}
		break
	}
	delete(inner, "model")
	out, err := json.Marshal(inner)
	if err != nil {
		return nil, &RouterError{Status: 500, Code: "encoding_error", Msg: "failed to encode upstream request"}
	}
	return out, nil
}

// FlattenGeminiCount turns {"generateContentRequest": {...}} into the bare
// form that Vertex AI expects.
func FlattenGeminiCount(raw []byte) ([]byte, *RouterError) {
	inner, rerr := GeminiCountBody(raw)
	if rerr != nil {
		return nil, rerr
	}
	return keepMembers(inner, "contents", "systemInstruction", "tools", "generationConfig")
}

// DecodeAnthropicCountTokensForResponses decodes an Anthropic count_tokens
// request body into the shared IR plus the Responses-destination loss plan
// using DefaultAnthropicDecodeOptions. Unlike Messages generation, max_tokens
// is optional and stream=true is rejected.
func DecodeAnthropicCountTokensForResponses(raw []byte, lim Limits) (*Generation, []Loss, *RouterError) {
	return DecodeAnthropicCountTokensForResponsesWithOptions(raw, lim, DefaultAnthropicDecodeOptions())
}

// DecodeAnthropicCountTokensForResponsesWithOptions decodes an Anthropic
// count_tokens request body into the shared IR plus the Responses-destination
// loss plan with explicit options.
func DecodeAnthropicCountTokensForResponsesWithOptions(raw []byte, lim Limits, opts AnthropicDecodeOptions) (*Generation, []Loss, *RouterError) {
	return decodeAnthropicSourceWithOptions(raw, lim, anthropicDestResponses, true, opts)
}

// DecodeAnthropicCountTokensForGemini decodes an Anthropic count_tokens
// request body into the shared IR plus the Gemini-destination loss plan using
// DefaultAnthropicDecodeOptions. Unlike Messages generation, max_tokens is
// optional and stream=true is rejected.
func DecodeAnthropicCountTokensForGemini(raw []byte, lim Limits) (*Generation, []Loss, *RouterError) {
	return DecodeAnthropicCountTokensForGeminiWithOptions(raw, lim, DefaultAnthropicDecodeOptions())
}

// DecodeAnthropicCountTokensForGeminiWithOptions decodes an Anthropic
// count_tokens request body into the shared IR plus the Gemini-destination
// loss plan with explicit options.
func DecodeAnthropicCountTokensForGeminiWithOptions(raw []byte, lim Limits, opts AnthropicDecodeOptions) (*Generation, []Loss, *RouterError) {
	return decodeAnthropicSourceWithOptions(raw, lim, anthropicDestGemini, true, opts)
}

// EncodeResponsesCountTokensRequest renders the IR plus planned effort as an
// OpenAI POST /v1/responses/input_tokens request body. It reuses
// EncodeResponsesRequest and strips generation-only fields (store, stream,
// max_output_tokens, temperature, top_p, prompt_cache_key) that the
// input_tokens endpoint does not accept.
func EncodeResponsesCountTokensRequest(gen *Generation, planned PlannedEffort, upstreamModel string) ([]byte, *RouterError) {
	wire, rerr := EncodeResponsesRequest(gen, planned, upstreamModel)
	if rerr != nil {
		return nil, rerr
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(wire, &obj); err != nil || obj == nil {
		return nil, &RouterError{Status: 500, Code: "encoding_error", Msg: "failed to encode upstream request"}
	}
	delete(obj, "store")
	delete(obj, "stream")
	delete(obj, "max_output_tokens")
	delete(obj, "temperature")
	delete(obj, "top_p")
	delete(obj, "prompt_cache_key")
	out, err := json.Marshal(obj)
	if err != nil {
		return nil, &RouterError{Status: 500, Code: "encoding_error", Msg: "failed to encode upstream request"}
	}
	return out, nil
}

// EncodeGeminiCountTokensRequest renders the IR plus planned effort as a
// Gemini POST .../models/{model}:countTokens request body wrapped in
// {"generateContentRequest": {"model": "models/...", ...}}. Wrapping in
// generateContentRequest ensures systemInstruction, tools, toolConfig, and
// generationConfig are counted accurately alongside contents per the Gemini
// REST countTokens contract.
func EncodeGeminiCountTokensRequest(gen *Generation, planned PlannedEffort, upstreamModel string) ([]byte, *RouterError) {
	wire, rerr := EncodeGeminiRequestWithPlan(gen, planned)
	if rerr != nil {
		return nil, rerr
	}
	var inner map[string]json.RawMessage
	if err := json.Unmarshal(wire, &inner); err != nil || inner == nil {
		return nil, &RouterError{Status: 500, Code: "encoding_error", Msg: "failed to encode upstream request"}
	}
	modelName := upstreamModel
	if !strings.HasPrefix(modelName, "models/") && !strings.HasPrefix(modelName, "tunedModels/") {
		modelName = "models/" + modelName
	}
	modelBytes, err := json.Marshal(modelName)
	if err != nil {
		return nil, &RouterError{Status: 500, Code: "encoding_error", Msg: "failed to encode upstream request"}
	}
	inner["model"] = modelBytes
	out, err := json.Marshal(map[string]any{"generateContentRequest": inner})
	if err != nil {
		return nil, &RouterError{Status: 500, Code: "encoding_error", Msg: "failed to encode upstream request"}
	}
	return out, nil
}

func invalidCountTokensUpstreamError() *RouterError {
	return &RouterError{
		Status: 502,
		Code:   CodeUpstreamBad,
		Msg:    "The upstream did not return a valid token count",
	}
}

// parseNonNegativeJSONInt accepts only a plain non-negative JSON integer
// literal (no quotes, bool, fraction, exponent, sign, or leading zeros).
func parseNonNegativeJSONInt(raw json.RawMessage) (int64, bool) {
	s := strings.TrimSpace(string(raw))
	if s == "" {
		return 0, false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	if len(s) > 1 && s[0] == '0' {
		return 0, false
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

// ChatHasMedia reports whether an encoded Chat body carries anything but
// text. The template-and-tokenize fallback cannot count images or audio.
func ChatHasMedia(wire []byte) bool {
	for _, marker := range []string{`"type":"image_url"`, `"type":"input_audio"`, `"type":"file"`, `"type":"video_url"`} {
		if strings.Contains(string(wire), marker) {
			return true
		}
	}
	return false
}
