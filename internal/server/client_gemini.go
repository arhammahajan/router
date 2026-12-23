package server

import (
	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/protocol"
)

// geminiClient is the Gemini client side. ?alt=sse streams data-only events;
// otherwise the stream is one JSON array.
type geminiClient struct {
	sseClient
	array bool
}

func newGeminiClient(t *translation, _ *protocol.Generation) clientSpoke {
	return geminiClient{array: t.jsonArray}
}

func (geminiClient) dialect() string { return config.DialectGemini }

func (g geminiClient) contentType() string {
	if g.array {
		return "application/json"
	}
	return "text/event-stream"
}

// failureFrame is a google.rpc.Status event. A broken array stays without its
// closing bracket, which is how the client detects the truncation.
func (g geminiClient) failureFrame(rerr *protocol.RouterError) []byte {
	if g.array {
		return nil
	}
	out := protocol.RouterError{Status: 502, Code: protocol.CodeUpstreamBad, Msg: "Upstream stream reported an error"}
	if rerr != nil {
		switch rerr.Code {
		case protocol.CodeContextLengthExceeded:
			out = protocol.RouterError{Status: 400, Code: protocol.CodeContextLengthExceeded, Msg: protocol.GeminiOverflowMessage}
		case protocol.CodeUpstreamStreamStalled:
			out = errStreamStalled
		}
	}
	return append(append([]byte("data: "), geminiErrorPayload(out)...), '\n', '\n')
}
