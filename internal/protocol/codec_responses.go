package protocol

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
)

// responsesCodec is OpenAI Responses.
type responsesCodec struct{}

func (responsesCodec) DecodeRequest(raw []byte, opts RequestOptions) (*Generation, []Loss, *RouterError) {
	return decodeResponsesRequest(raw, opts.Limits, destinationFor(opts.To))
}

func (responsesCodec) EncodeRequest(g *Generation, planned PlannedEffort, upstreamModel string, cache PromptCacheOptions) ([]byte, PromptCacheHintKind, *RouterError) {
	kind := ApplyOpenAIPromptCacheHint(g, cache)
	wire, rerr := EncodeResponsesRequest(g, planned, upstreamModel)
	return wire, kind, rerr
}

func (responsesCodec) DecodeResponse(raw []byte, opts ResponseOptions) (Response, *RouterError) {
	return DecodeResponsesResponseWithPolicy(raw, opts.Limits, opts.Lossy)
}

func (responsesCodec) NewStreamDecoder(r io.Reader, opts ResponseOptions) (FrameSource, StreamDecoder) {
	return NewSSEFrameReader(r, opts.Limits), NewResponsesStreamDecoderWithPolicy(opts.Limits, opts.Lossy)
}

func (responsesCodec) EncodeResponse(resp Response, opts ResponseOptions) ([]byte, *RouterError) {
	return EncodeResponsesResponse(resp, opts.PublicModel)
}

func (responsesCodec) NewEventEncoder(opts ResponseOptions) EventEncoder {
	return NewResponsesEventEncoder(opts.PublicModel, opts.Limits)
}

func (responsesCodec) EncodeCountTokens(g *Generation, planned PlannedEffort, upstreamModel string) ([]byte, *RouterError) {
	g.Stream = false
	return EncodeResponsesCountTokensRequest(g, planned, upstreamModel)
}

func (responsesCodec) ParseTokenCount(raw []byte) (int64, *RouterError) {
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) == nil {
		if kind, ok := obj["object"]; ok && !bytes.Equal(bytes.TrimSpace(kind), []byte(`"response.input_tokens"`)) {
			return 0, invalidCountTokensUpstreamError()
		}
	}
	return tokenCountMember(raw, "input_tokens")
}

func (responsesCodec) RenderTokenCount(n int64) []byte {
	return []byte(fmt.Sprintf(`{"object":"response.input_tokens","input_tokens":%d}`, n))
}
