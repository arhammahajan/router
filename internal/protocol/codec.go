// The translation hub.
//
//	client request  --DecodeRequest-->  Generation  --EncodeRequest-->  upstream
//	client response <--EncodeResponse-- Response    <--DecodeResponse-- upstream
//	client stream   <--NewEventEncoder- events      <--NewStreamDecoder upstream
//
// Every dialect is one Codec between its own wire format and the shared IR
// (ir.go, response_ir_types.go). No codec knows another dialect: a request
// decoder sees only the destination profile (destination.go), and the
// response side meets in TranslateResponse and TranslateResponseStream below.
// N dialects therefore need N codecs, not N*(N-1) translators.
//
// To add a dialect: name it in response_ir_types.go, add its profile to
// destinations, implement Codec in codec_<name>.go and register it in codecs.
package protocol

import (
	"io"
)

// RequestOptions says how to decode one client request.
type RequestOptions struct {
	// To is the upstream dialect; its profile decides which settings are
	// carried and which become losses.
	To     Dialect
	Limits Limits
	// CountTokens decodes a token-counting body instead of a generation.
	CountTokens bool
	// Model and Stream come from the URL for dialects that keep them out of
	// the body (Gemini). Others ignore them.
	Model  string
	Stream bool
	// StripClaudeBillingHeader removes Claude Code's leading billing system
	// block from Anthropic requests.
	StripClaudeBillingHeader bool
}

// ResponseOptions says how to translate one upstream response.
type ResponseOptions struct {
	// PublicModel is the model name the client asked for.
	PublicModel string
	Limits      Limits
	// Plan restores client tool identities the request encoder replaced.
	Plan *ToolPlan
	// Lossy drops validated provider extensions the client dialect cannot
	// express. Without it they are a 502.
	Lossy bool
	// OmitThinking leaves out Anthropic thinking blocks, a declared omission
	// that is allowed on strict routes too. Without it they are a 502.
	OmitThinking bool
	// StripLlamaSwapLoadingState removes llama-swap's loading messages from
	// Chat streams.
	StripLlamaSwapLoadingState bool
	// UpstreamArray and ClientArray select JSON-array framing instead of SSE
	// for a streamed Gemini response.
	UpstreamArray bool
	ClientArray   bool
	// IncludeUsage adds the usage chunk to a Chat stream.
	IncludeUsage bool
}

// Codec translates one dialect to and from the IR. Implementations are
// stateless and perform no I/O of their own.
type Codec interface {
	// DecodeRequest validates a client request. Settings opts.To cannot
	// carry are returned as losses for EnforcePolicy.
	DecodeRequest(raw []byte, opts RequestOptions) (*Generation, []Loss, *RouterError)
	// EncodeRequest renders the upstream request and reports which automatic
	// prompt-cache hint it applied. It may set g.PromptCacheKey.
	EncodeRequest(g *Generation, planned PlannedEffort, upstreamModel string, cache PromptCacheOptions) ([]byte, PromptCacheHintKind, *RouterError)

	// DecodeResponse reads a complete upstream response.
	DecodeResponse(raw []byte, opts ResponseOptions) (Response, *RouterError)
	// NewStreamDecoder reads a streamed upstream response.
	NewStreamDecoder(r io.Reader, opts ResponseOptions) (FrameSource, StreamDecoder)
	// EncodeResponse renders a complete response for the client.
	EncodeResponse(resp Response, opts ResponseOptions) ([]byte, *RouterError)
	// NewEventEncoder renders a streamed response for the client.
	NewEventEncoder(opts ResponseOptions) EventEncoder

	// EncodeCountTokens renders the upstream token-counting request.
	EncodeCountTokens(g *Generation, planned PlannedEffort, upstreamModel string) ([]byte, *RouterError)
	// ParseTokenCount reads an upstream counting response. A missing or
	// malformed count is a 502; the router never estimates.
	ParseTokenCount(raw []byte) (int64, *RouterError)
	// RenderTokenCount writes a count in the client's response shape.
	RenderTokenCount(n int64) []byte
}

var codecs = map[Dialect]Codec{
	DialectChat:      chatCodec{},
	DialectResponses: responsesCodec{},
	DialectAnthropic: anthropicCodec{},
	DialectGemini:    geminiCodec{},
}

// CodecFor returns the codec of a dialect. An unknown dialect is a
// programming error: routes are checked before translation.
func CodecFor(d Dialect) Codec {
	c, ok := codecs[d]
	if !ok {
		panic("protocol: no codec for dialect " + string(d))
	}
	return c
}

// TranslateResponse converts a complete upstream response for the client.
func TranslateResponse(from, to Dialect, raw []byte, opts ResponseOptions) ([]byte, *RouterError) {
	resp, rerr := CodecFor(from).DecodeResponse(raw, opts)
	if rerr != nil {
		return nil, rerr
	}
	if resp, rerr = opts.Plan.restoreFrom(from, resp, opts.Limits); rerr != nil {
		return nil, rerr
	}
	return CodecFor(to).EncodeResponse(resp, opts)
}

// TranslateResponseStream converts a streamed upstream response for the
// client as it arrives. See TranslateStream for the failure rules.
func TranslateResponseStream(from, to Dialect, r io.Reader, w io.Writer, flush func(), opts ResponseOptions) *RouterError {
	frames, dec := CodecFor(from).NewStreamDecoder(r, opts)
	dec = opts.Plan.wrapFrom(from, dec, opts.Limits)
	enc := CodecFor(to).NewEventEncoder(opts)
	return TranslateStream(frames, dec, enc, w, flush, opts.Limits, from)
}

// restoreFrom gives tool calls back the identities the client declared. An
// upstream with native custom tools received them unchanged, so there the
// plan only checks that each call came back in the family it was declared in.
func (p *ToolPlan) restoreFrom(from Dialect, resp Response, lim Limits) (Response, *RouterError) {
	if p == nil {
		return resp, nil
	}
	if destinationFor(from).nativeCustomTools {
		return resp, p.CheckNativeCustomFamily(resp)
	}
	return p.RestoreResponse(resp, lim)
}

// wrapFrom is restoreFrom for a stream.
func (p *ToolPlan) wrapFrom(from Dialect, dec StreamDecoder, lim Limits) StreamDecoder {
	if p == nil {
		return dec
	}
	if destinationFor(from).nativeCustomTools {
		return p.WrapNativeCustomGuard(dec)
	}
	return p.WrapDecoder(dec, lim)
}
