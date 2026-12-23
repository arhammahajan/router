package protocol

import (
	"fmt"
	"io"
)

// chatCodec is OpenAI Chat Completions.
type chatCodec struct{}

func (chatCodec) DecodeRequest(raw []byte, opts RequestOptions) (*Generation, []Loss, *RouterError) {
	return decodeChatRequest(raw, opts.Limits, destinationFor(opts.To))
}

func (chatCodec) EncodeRequest(g *Generation, planned PlannedEffort, upstreamModel string, cache PromptCacheOptions) ([]byte, PromptCacheHintKind, *RouterError) {
	kind := ApplyOpenAIPromptCacheHint(g, cache)
	wire, rerr := EncodeChatRequest(g, planned, upstreamModel)
	return wire, kind, rerr
}

func (chatCodec) DecodeResponse(raw []byte, opts ResponseOptions) (Response, *RouterError) {
	return DecodeChatResponseWithPolicy(raw, opts.Limits, opts.Lossy)
}

func (chatCodec) NewStreamDecoder(r io.Reader, opts ResponseOptions) (FrameSource, StreamDecoder) {
	dec := NewChatStreamDecoderWithPolicy(opts.Limits, opts.Lossy)
	dec.SetStripLlamaSwapLoadingState(opts.StripLlamaSwapLoadingState)
	return NewSSEFrameReader(r, opts.Limits), dec
}

func (chatCodec) EncodeResponse(resp Response, opts ResponseOptions) ([]byte, *RouterError) {
	return EncodeChatResponse(resp, opts.PublicModel)
}

func (chatCodec) NewEventEncoder(opts ResponseOptions) EventEncoder {
	return NewChatEventEncoder(opts.PublicModel, opts.IncludeUsage, opts.Limits)
}

// Chat has no counting endpoint of its own. llama.cpp counts a Chat body and
// answers in the Responses shape.
func (chatCodec) EncodeCountTokens(g *Generation, planned PlannedEffort, upstreamModel string) ([]byte, *RouterError) {
	g.Stream = false
	return EncodeChatRequest(g, planned, upstreamModel)
}

func (chatCodec) ParseTokenCount(raw []byte) (int64, *RouterError) {
	return responsesCodec{}.ParseTokenCount(raw)
}

func (chatCodec) RenderTokenCount(n int64) []byte {
	return []byte(fmt.Sprintf(`{"input_tokens":%d}`, n))
}
