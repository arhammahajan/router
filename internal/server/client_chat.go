package server

import (
	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/protocol"
)

// chatClient is the Chat Completions client side. A broken Chat stream just
// ends: no [DONE] and no invented finish_reason.
type chatClient struct{ sseClient }

func newChatClient(*translation, *protocol.Generation) clientSpoke { return chatClient{} }

func (chatClient) dialect() string                           { return config.DialectOpenAIChat }
func (chatClient) failureFrame(*protocol.RouterError) []byte { return nil }
