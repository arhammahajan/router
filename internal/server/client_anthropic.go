package server

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/protocol"
)

// anthropicClient is the Anthropic Messages client side. A broken stream ends
// with one error event and no message_stop.
type anthropicClient struct {
	sseClient
	errorSent bool
}

func newAnthropicClient(*translation, *protocol.Generation) clientSpoke { return &anthropicClient{} }

func (*anthropicClient) dialect() string { return config.DialectAnthropic }

func (c *anthropicClient) sent(p []byte) {
	c.errorSent = c.errorSent || detectsAnthropicErrorEvent(p)
}

func (c *anthropicClient) failureFrame(rerr *protocol.RouterError) []byte {
	if c.errorSent {
		return nil
	}
	errType, errMsg := "api_error", "Upstream stream reported an error"
	if rerr != nil {
		switch rerr.Code {
		case protocol.CodeContextLengthExceeded:
			errType = "invalid_request_error"
			errMsg = protocol.AnthropicOverflowMessage(rerr.PromptTokens, rerr.MaxTokens)
		case protocol.CodeUpstreamStreamStalled:
			errMsg = protocol.MsgUpstreamStreamStalled
		}
	}
	var frame bytes.Buffer
	frame.WriteString("event: error\ndata: ")
	enc := json.NewEncoder(&frame) // ends the data line itself
	enc.SetEscapeHTML(false)
	if err := enc.Encode(map[string]any{
		"type":  "error",
		"error": map[string]any{"type": errType, "message": errMsg},
	}); err != nil {
		return nil
	}
	frame.WriteByte('\n')
	return frame.Bytes()
}

// detectsAnthropicErrorEvent reports whether a downstream frame carries an
// actual Anthropic SSE error event, so the boundary does not emit a second
// one. Only the explicit SSE framing counts: a line whose field name is
// "event" with value "error". Prompt or tool data containing the substring
// "event: error" inside a data: JSON payload must never mark errorSent.
func detectsAnthropicErrorEvent(p []byte) bool {
	start := 0
	for i := 0; i <= len(p); i++ {
		var line string
		if i == len(p) {
			if start >= len(p) {
				break
			}
			line = string(p[start:])
		} else if p[i] == '\n' {
			line = string(p[start:i])
			start = i + 1
		} else {
			continue
		}
		line = strings.TrimSuffix(line, "\r")
		name, value, found := strings.Cut(line, ":")
		if !found {
			continue
		}
		if strings.TrimSpace(name) != "event" {
			continue
		}
		if strings.TrimSpace(value) == "error" {
			return true
		}
	}
	return false
}
