package protocol

import (
	"fmt"

	"github.com/arhammahajan/router/internal/upstreamerr"
)

// Fixed, sanitized context-overflow messages for translated error envelopes.
// Never echo raw upstream error text; Anthropic's counted variant formats
// strictly parsed base-10 integers only.
const (
	OpenAIOverflowMessage           = "Your input exceeds the context window of this model. Please adjust your input and try again."
	GeminiOverflowMessage           = "Input exceeds the model's context window"
	AnthropicGenericOverflowMessage = "prompt is too long: your prompt exceeds the model's context window"
)

// AnthropicOverflowMessage formats the Anthropic-native overflow message that
// Claude Code recognizes ("prompt is too long..."). Only positive integers
// parsed from upstream counts are ever interpolated.
func AnthropicOverflowMessage(promptTokens, maxTokens int64) string {
	if promptTokens > 0 && maxTokens > 0 {
		return fmt.Sprintf("prompt is too long: %d tokens > %d maximum", promptTokens, maxTokens)
	}
	return AnthropicGenericOverflowMessage
}

// classifyStreamErrorBytes inspects an upstream in-band error payload and
// returns a sanitized context-overflow RouterError when the body classifies as
// context_overflow, or the standard sanitized 502 stream error otherwise.
func classifyStreamErrorBytes(body []byte) *RouterError {
	cls := upstreamerr.ClassifyBody(body)
	if cls.Class == upstreamerr.ClassContextOverflow {
		return &RouterError{
			Status:       400,
			Code:         CodeContextLengthExceeded,
			Msg:          OpenAIOverflowMessage,
			PromptTokens: cls.Overflow.PromptTokens,
			MaxTokens:    cls.Overflow.MaxTokens,
		}
	}
	return &RouterError{Status: 502, Code: CodeUpstreamBad, Msg: "Upstream stream reported an error"}
}
