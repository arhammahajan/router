// Cross-dialect token-counting translation for Anthropic
// POST /v1/messages/count_tokens targeting OpenAI Responses
// (/responses/input_tokens) and Gemini (:countTokens) upstreams.
//
// Requests reuse the shared Anthropic source validator and destination
// encoders so validation, tool schemas, reasoning plans, and strict/lossy
// loss policies match generation exactly, except that max_tokens is optional
// and stream=true is rejected.
package protocol

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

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

// TranslateResponsesCountTokensJSON validates an OpenAI
// /responses/input_tokens response ({"object":"response.input_tokens",
// "input_tokens":N}) and renders Anthropic's {"input_tokens":N}.
func TranslateResponsesCountTokensJSON(raw []byte) ([]byte, *RouterError) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return nil, invalidCountTokensUpstreamError()
	}
	if rawObj, ok := obj["object"]; ok {
		var kind string
		if err := json.Unmarshal(rawObj, &kind); err != nil || kind != "response.input_tokens" {
			return nil, invalidCountTokensUpstreamError()
		}
	}
	n, ok := parseNonNegativeJSONInt(obj["input_tokens"])
	if !ok {
		return nil, invalidCountTokensUpstreamError()
	}
	return []byte(fmt.Sprintf(`{"input_tokens":%d}`, n)), nil
}

// TranslateGeminiCountTokensJSON validates a Gemini :countTokens response
// ({"totalTokens":N}) and renders Anthropic's {"input_tokens":N}.
func TranslateGeminiCountTokensJSON(raw []byte) ([]byte, *RouterError) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return nil, invalidCountTokensUpstreamError()
	}
	n, ok := parseNonNegativeJSONInt(obj["totalTokens"])
	if !ok {
		return nil, invalidCountTokensUpstreamError()
	}
	return []byte(fmt.Sprintf(`{"input_tokens":%d}`, n)), nil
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
