package protocol

import (
	"fmt"
	"io"
)

// anthropicCodec is Anthropic Messages.
type anthropicCodec struct{}

func (anthropicCodec) DecodeRequest(raw []byte, opts RequestOptions) (*Generation, []Loss, *RouterError) {
	return decodeAnthropicRequest(raw, opts.Limits, destinationFor(opts.To), opts.CountTokens, opts.StripClaudeBillingHeader)
}

func (anthropicCodec) EncodeRequest(g *Generation, planned PlannedEffort, upstreamModel string, cache PromptCacheOptions) ([]byte, PromptCacheHintKind, *RouterError) {
	return EncodeAnthropicRequestWithOptions(g, planned, upstreamModel, cache)
}

func anthropicResponsePolicy(opts ResponseOptions) AnthropicResponsePolicy {
	return AnthropicResponsePolicy{
		AllowGatewayBillingDrop:   opts.Lossy,
		AllowPrivateReasoningDrop: opts.OmitThinking,
	}
}

func (anthropicCodec) DecodeResponse(raw []byte, opts ResponseOptions) (Response, *RouterError) {
	return DecodeAnthropicResponseWithOptions(raw, opts.Limits, anthropicResponsePolicy(opts))
}

func (anthropicCodec) NewStreamDecoder(r io.Reader, opts ResponseOptions) (FrameSource, StreamDecoder) {
	return NewSSEFrameReader(r, opts.Limits), NewAnthropicStreamDecoderWithOptions(opts.Limits, anthropicResponsePolicy(opts))
}

func (anthropicCodec) EncodeResponse(resp Response, opts ResponseOptions) ([]byte, *RouterError) {
	return EncodeAnthropicResponseWithPolicy(resp, opts.PublicModel, opts.Lossy)
}

func (anthropicCodec) NewEventEncoder(opts ResponseOptions) EventEncoder {
	return NewAnthropicEventEncoderWithPolicy(opts.PublicModel, opts.Limits, opts.Lossy)
}

func (anthropicCodec) EncodeCountTokens(g *Generation, planned PlannedEffort, upstreamModel string) ([]byte, *RouterError) {
	g.Stream = false
	return encodeAnthropicCountTokens(g, planned, upstreamModel)
}

func (anthropicCodec) ParseTokenCount(raw []byte) (int64, *RouterError) {
	return tokenCountMember(raw, "input_tokens")
}

func (anthropicCodec) RenderTokenCount(n int64) []byte {
	return []byte(fmt.Sprintf(`{"input_tokens":%d}`, n))
}
