// Chat ingress for Gemini upstream: narrow typed decode of a Chat
// Completions request into the shared Generation IR with a
// Gemini-destination loss plan. It performs no I/O and reads no environment.
//
// The shared Chat source validator in chat_decode.go (decodeChatSource)
// performs the decode under the Gemini destination policy; this file keeps
// only the Gemini-specific tool decoder below. The destination differences
// versus DecodeChatRequest live in that policy:
//
//   - stop: Chat stop sequences map exactly onto Gemini
//     generationConfig.stopSequences (camelCase per the REST contract).
//     Gemini supports at most 5 entries; more than 5 has no exact mapping
//     and is diagnosed as a loss (never silently truncated).
//   - extra_body.top_k: diagnosed as a loss, never forwarded as Gemini topK.
//     The Chat extra_body extension is an Anthropic-native control; carrying
//     it to Gemini topK would be capability inference.
//   - store: Gemini generateContent is stateless with no store parameter.
//     Explicit false matches exactly; true is a diagnosed loss.
//   - tools strict: Gemini FunctionDeclaration has no strict guarantee.
//     Omitted or explicit false is exact (no guarantee requested); explicit
//     true is a diagnosed loss, never silently weakened.
//   - parallel_tool_calls=false: no Gemini mapping, diagnosed as a loss;
//     true or omitted is exact (Gemini default allows parallel calls).
//   - temperature/top_p/max_tokens: exact when portable (0..2, 0..1,
//     positive int to maxOutputTokens). n>1 is a loss (candidateCount>1
//     has no reviewed streaming mapping and is never requested here).
//   - metadata: same-protocol route; explicit null means absent, any present
//     value is rejected.
//
// Null policy mirrors the sibling decoders: explicit null on an optional
// field means absent, except for `stream` (explicit bool) and nested bool
// controls (null is a type error). Malformed known fields and unknown
// nested members are validation errors in both modes.
//
// Source: GenerateContentRequest contents/systemInstruction/tools/
// toolConfig/generationConfig, FunctionDeclaration
// parameters/parametersJsonSchema mutual exclusivity, and stopSequences
// (at most 5): https://ai.google.dev/api/generate-content
package protocol

import ()

// DecodeChatForGemini decodes a Chat Completions request body into the IR
// plus the Gemini-destination loss plan. It performs no I/O.
//
// The shared Chat source validator in chat_decode.go performs the decode
// under this destination's policy (stop cap, store statelessness,
// parallel-disable and strict losses).
func DecodeChatForGemini(raw []byte, lim Limits) (*Generation, []Loss, *RouterError) {
	return decodeChatSource(raw, lim, chatSourcePolicy{
		dest:            chatDestGemini,
		validateLoss:    validateLossField,
		storeLossReason: "stateless Gemini translation carries no stored state",
	})
}
