package protocol

import (
	"fmt"
	"strings"
	"testing"
)

func runningUsageChunk(delta, finish string, completion int) string {
	fin := "null"
	if finish != "" {
		fin = `"` + finish + `"`
	}
	return fmt.Sprintf(`{"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":%s,"finish_reason":%s}],"usage":{"prompt_tokens":10,"completion_tokens":%d,"total_tokens":%d}}`,
		delta, fin, completion, 10+completion)
}

// Backends of deepseek-v4.1-flash send a running total on every chunk. The
// final total comes with the finish marker, alone or repeated afterwards.
func TestChatStreamRunningUsageReportsOnlyFinalTotal(t *testing.T) {
	tail := `{"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":7,"total_tokens":17}}`
	content := []string{
		runningUsageChunk(`{"role":"assistant","content":""}`, "", 0),
		runningUsageChunk(`{"content":"he"}`, "", 3),
		runningUsageChunk(`{"content":"llo"}`, "", 6),
	}
	finish := runningUsageChunk(`{}`, "stop", 7)
	noUsage := strings.Replace(finish, `,"usage":{"prompt_tokens":10,"completion_tokens":7,"total_tokens":17}`, "", 1)
	for name, tc := range map[string]struct {
		end    []string
		wantOK bool
	}{
		"final on finish":            {[]string{finish}, true},
		"final repeated":             {[]string{finish, tail}, true},
		"final only after finish":    {[]string{noUsage, tail}, true},
		"no final total is an error": {[]string{noUsage}, false},
	} {
		for _, lossy := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/lossy=%v", name, lossy), func(t *testing.T) {
				d := NewChatStreamDecoderWithPolicy(DefaultLimits(), lossy)
				var text string
				var usage []ResponseUsage
				var failed *RouterError
				frames := append(append([]string{}, content...), tc.end...)
				for _, data := range append(frames, "[DONE]") {
					evs, rerr := d.DecodeFrame(Frame{Data: data})
					if rerr != nil {
						failed = rerr
						break
					}
					for _, ev := range evs {
						switch e := ev.(type) {
						case TextFragment:
							text += e.Text
						case UsageEvent:
							usage = append(usage, e.Usage)
						}
					}
				}
				if !tc.wantOK {
					if failed == nil {
						t.Fatal("a running total was accepted as final")
					}
					return
				}
				if failed != nil {
					t.Fatalf("stream failed: %v", failed)
				}
				if text != "hello" || len(usage) != 1 || *usage[0].Completion != 7 || *usage[0].Total != 17 {
					t.Fatalf("text=%q usage=%+v, want hello and one total of 7/17", text, usage)
				}
			})
		}
	}
}
