package protocol

import (
	"fmt"
	"io"
)

// geminiCodec is Gemini GenerateContent. Model and streaming mode live in the
// URL, and a stream is either SSE or one JSON array.
type geminiCodec struct{}

func (geminiCodec) DecodeRequest(raw []byte, opts RequestOptions) (*Generation, []Loss, *RouterError) {
	return decodeGeminiRequest(raw, opts.Model, opts.Stream, opts.Limits, destinationFor(opts.To))
}

func (geminiCodec) EncodeRequest(g *Generation, planned PlannedEffort, _ string, _ PromptCacheOptions) ([]byte, PromptCacheHintKind, *RouterError) {
	wire, rerr := EncodeGeminiRequestWithPlan(g, planned)
	return wire, PromptCacheHintNone, rerr
}

func (geminiCodec) DecodeResponse(raw []byte, opts ResponseOptions) (Response, *RouterError) {
	return DecodeGeminiResponseWithPolicy(raw, opts.Limits, opts.Lossy)
}

func (geminiCodec) NewStreamDecoder(r io.Reader, opts ResponseOptions) (FrameSource, StreamDecoder) {
	dec := NewGeminiStreamDecoderWithPolicy(opts.Limits, !opts.UpstreamArray, opts.Lossy)
	if opts.UpstreamArray {
		return NewJSONArrayFrameReader(r, opts.Limits), dec
	}
	return NewSSEFrameReader(r, opts.Limits), dec
}

func (geminiCodec) EncodeResponse(resp Response, opts ResponseOptions) ([]byte, *RouterError) {
	return EncodeGeminiResponse(resp, opts.PublicModel)
}

func (geminiCodec) NewEventEncoder(opts ResponseOptions) EventEncoder {
	return NewGeminiEventEncoder(opts.PublicModel, opts.Limits, !opts.ClientArray)
}

func (geminiCodec) EncodeCountTokens(g *Generation, planned PlannedEffort, upstreamModel string) ([]byte, *RouterError) {
	g.Stream = false
	return EncodeGeminiCountTokensRequest(g, planned, upstreamModel)
}

func (geminiCodec) ParseTokenCount(raw []byte) (int64, *RouterError) {
	return tokenCountMember(raw, "totalTokens")
}

func (geminiCodec) RenderTokenCount(n int64) []byte {
	return []byte(fmt.Sprintf(`{"totalTokens":%d}`, n))
}
