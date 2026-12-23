package server

import (
	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/protocol"
)

// clientSpoke is the client side of one translated response: what a client
// dialect needs beyond the body its codec renders. One value serves one
// request.
type clientSpoke interface {
	// dialect is the config name of the client dialect.
	dialect() string
	// finish completes a non-streamed body.
	finish(body []byte) ([]byte, *protocol.RouterError)
	// contentType is the content type of a stream.
	contentType() string
	// frame completes one streamed frame before it is written. An error
	// ends the stream.
	frame(p []byte) ([]byte, error)
	// sent sees every frame the client received.
	sent(p []byte)
	// failureFrame renders the error frame that ends a stream already under
	// way, or nil when the dialect has none or it was already sent.
	failureFrame(rerr *protocol.RouterError) []byte
}

// clientSpokes builds the client side for each client dialect.
var clientSpokes = map[string]func(t *translation, gen *protocol.Generation) clientSpoke{
	config.DialectOpenAIChat:      newChatClient,
	config.DialectOpenAIResponses: newResponsesClient,
	config.DialectAnthropic:       newAnthropicClient,
	config.DialectGemini:          newGeminiClient,
}

func newClientSpoke(t *translation, gen *protocol.Generation) clientSpoke {
	return clientSpokes[t.ingress](t, gen)
}

// sseClient holds the defaults: an SSE stream whose frames need nothing more.
type sseClient struct{}

func (sseClient) finish(body []byte) ([]byte, *protocol.RouterError) { return body, nil }
func (sseClient) contentType() string                                { return "text/event-stream" }
func (sseClient) frame(p []byte) ([]byte, error)                     { return p, nil }
func (sseClient) sent([]byte)                                        {}
