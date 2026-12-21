package protocol

import (
	"strings"
	"testing"
)

// cliproxyOpenCodeGoChatStream mirrors CLIProxyAPI's OpenCode Go chat stream:
// the finish marker repeats on the trailing usage chunk.
var cliproxyOpenCodeGoChatStream = []string{
	`{"id":"gen-1","object":"chat.completion.chunk","created":1797853769,"model":"hy4-flash","choices":[{"index":0,"finish_reason":null,"delta":{"role":"assistant","content":"OK"}}]}`,
	`{"id":"gen-1","object":"chat.completion.chunk","created":1797853769,"model":"hy4-flash","choices":[{"index":0,"finish_reason":"stop","delta":{"role":"assistant","content":""}}]}`,
	`{"id":"gen-1","object":"chat.completion.chunk","created":1797853769,"model":"hy4-flash","choices":[{"index":0,"finish_reason":"stop","delta":{"role":"assistant","content":""}}],"usage":{"prompt_tokens":31,"completion_tokens":2,"total_tokens":33}}`,
	"[DONE]",
}

func TestChatStreamRepeatedIdenticalFinishLossyOnly(t *testing.T) {
	decode := func(lossy bool, frames []string) *RouterError {
		dec := NewChatStreamDecoderWithPolicy(DefaultLimits(), lossy)
		for _, d := range frames {
			if _, rerr := dec.DecodeFrame(Frame{Data: d}); rerr != nil {
				return rerr
			}
		}
		_, rerr := dec.Close()
		return rerr
	}
	if rerr := decode(true, cliproxyOpenCodeGoChatStream); rerr != nil {
		t.Fatalf("lossy decoder must accept an identical repeated finish: %v", rerr)
	}
	if rerr := decode(false, cliproxyOpenCodeGoChatStream); rerr == nil || !strings.Contains(rerr.Msg, "duplicate finish") {
		t.Fatalf("strict decoder must refuse a repeated finish, got %v", rerr)
	}
	conflict := append([]string{}, cliproxyOpenCodeGoChatStream...)
	conflict[2] = strings.Replace(conflict[2], `"finish_reason":"stop"`, `"finish_reason":"length"`, 1)
	if rerr := decode(true, conflict); rerr == nil || !strings.Contains(rerr.Msg, "duplicate finish") {
		t.Fatalf("lossy decoder must refuse a conflicting finish, got %v", rerr)
	}
}

func TestChatResponseToolCallIndexEcho(t *testing.T) {
	body := func(idx string) []byte {
		return []byte(`{"id":"c1","object":"chat.completion","created":1,"model":"hy4-flash","choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":null,"tool_calls":[` +
			`{"index":` + idx + `,"id":"call_a","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Paris\"}"}}]}}],` +
			`"usage":{"prompt_tokens":5,"completion_tokens":5,"total_tokens":10}}`)
	}
	if _, rerr := DecodeChatResponse(body("0"), DefaultLimits()); rerr != nil {
		t.Fatalf("positional tool_calls index must be accepted: %v", rerr)
	}
	for _, bad := range []string{"1", `"0"`, "-1"} {
		if _, rerr := DecodeChatResponse(body(bad), DefaultLimits()); rerr == nil {
			t.Fatalf("tool_calls index %s must be refused", bad)
		}
	}
}
