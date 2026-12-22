package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/arhammahajan/router/internal/config"
)

// richUpstream answers in each dialect with one text, one tool call and the
// extras real providers add: reasoning, hosted tools, citations, logprobs.
var richUpstream = map[string]struct{ json, stream string }{
	"openai-chat": {
		json: `{"id":"c1","object":"chat.completion","created":1,"model":"up","citations":["https://e.com"],"choices":[
			{"index":0,"message":{"role":"assistant","content":"hello <b>","annotations":[{"type":"url_citation","url_citation":{"url":"https://e.com"}}],
			"tool_calls":[{"id":"call_1","type":"function","function":{"name":"look","arguments":"{\"q\":\"a<b\"}"},"extra_content":{"google":{"thought_signature":"s"}}}]},
			"logprobs":{"content":[{"token":"hello","logprob":-0.1}]},"finish_reason":"tool_calls"},
			{"index":1,"message":{"role":"assistant","content":"other"},"finish_reason":"stop"}],
			"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":12,"prompt_tokens_details":{"audio_tokens":2}}}`,
		stream: sse(
			`{"id":"","object":"","created":0,"model":"","choices":[],"prompt_filter_results":[{"prompt_index":0}]}`,
			`{"id":"c1","object":"chat.completion.chunk","created":1,"model":"up","choices":[{"index":0,"delta":{"role":"assistant","content":"hello <b>","annotations":[{"type":"url_citation"}]},"logprobs":{"content":[{"token":"x"}]}}]}`,
			`{"id":"c1","object":"chat.completion.chunk","created":1,"model":"up","choices":[{"index":1,"delta":{"content":"other"}}]}`,
			`{"id":"c1","object":"chat.completion.chunk","created":1,"model":"up","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"look","arguments":"{\"q\":\"a<b\"}"},"extra_content":{"x":1}}]}}]}`,
			`{"id":"c1","object":"chat.completion.chunk","created":1,"model":"up","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
			`{"id":"c1","object":"chat.completion.chunk","created":1,"model":"up","choices":[],"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":12}}`,
			`[DONE]`),
	},
	"anthropic": {
		json: `{"id":"msg_1","type":"message","role":"assistant","model":"up","container":{"id":"k"},"content":[
			{"type":"thinking","thinking":"hm","signature":"s"},
			{"type":"server_tool_use","id":"srv","name":"web_search","input":{"query":"q"}},
			{"type":"web_search_tool_result","tool_use_id":"srv","content":[]},
			{"type":"text","text":"hello <b>","citations":[{"type":"web_search_result_location","url":"https://e.com"}]},
			{"type":"tool_use","id":"call_1","name":"look","input":{"q":"a<b"},"caller":{"type":"direct"}}],
			"stop_reason":"tool_use","stop_sequence":null,
			"usage":{"input_tokens":5,"cache_read_input_tokens":2,"cache_creation":{"ephemeral_5m_input_tokens":0},"output_tokens":5,"server_tool_use":{"web_search_requests":1},"iterations":[{"input_tokens":1}]}}`,
		stream: sseNamed(
			`{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"up","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":5,"cache_read_input_tokens":2,"output_tokens":1}}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"server_tool_use","id":"srv","name":"web_search","input":{}}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{}"}}`,
			`{"type":"content_block_stop","index":0}`,
			`{"type":"content_block_start","index":1,"content_block":{"type":"text","text":"","citations":[]}}`,
			`{"type":"content_block_delta","index":1,"delta":{"type":"citations_delta","citation":{"url":"https://e.com"}}}`,
			`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"hello <b>"}}`,
			`{"type":"content_block_stop","index":1}`,
			`{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"call_1","name":"look","input":{},"caller":{"type":"direct"}}}`,
			`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"q\":\"a<b\"}"}}`,
			`{"type":"content_block_stop","index":2}`,
			`{"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null,"container":{"id":"k"}},"context_management":{"applied_edits":[{"x":1}]},"usage":{"output_tokens":5,"server_tool_use":{"web_search_requests":1}}}`,
			`{"type":"message_stop"}`),
	},
	"openai-responses": {
		json: `{"id":"resp_1","object":"response","created_at":1,"status":"completed","model":"up","background":false,"top_logprobs":3,"moderation":{"x":1},"output":[
			{"type":"reasoning","id":"rs","summary":[{"type":"summary_text","text":"hm"}],"encrypted_content":"e"},
			{"type":"web_search_call","id":"ws","status":"completed","action":{"type":"search","query":"q"}},
			{"type":"message","id":"m","status":"completed","role":"assistant","content":[{"type":"output_text","text":"hello <b>","annotations":[{"type":"url_citation","url":"https://e.com"}],"logprobs":[{"token":"x"}]}]},
			{"type":"function_call","id":"fc","call_id":"call_1","name":"look","arguments":"{\"q\":\"a<b\"}","status":"completed","caller":{"type":"direct"}}],
			"usage":{"input_tokens":7,"output_tokens":5,"total_tokens":12,"input_tokens_details":{"cached_tokens":0,"audio_tokens":1}}}`,
		stream: sseNamed(
			`{"type":"response.created","sequence_number":0,"response":{"id":"resp_1","object":"response","created_at":1,"status":"in_progress","model":"up","output":[],"top_logprobs":3}}`,
			`{"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"type":"reasoning","id":"rs","summary":[]}}`,
			`{"type":"response.reasoning_summary_text.delta","sequence_number":2,"output_index":0,"item_id":"rs","summary_index":0,"delta":"hm"}`,
			`{"type":"response.output_item.done","sequence_number":3,"output_index":0,"item":{"type":"reasoning","id":"rs","summary":[{"type":"summary_text","text":"hm"}]}}`,
			`{"type":"response.output_item.added","sequence_number":4,"output_index":1,"item":{"type":"message","id":"m","status":"in_progress","role":"assistant","content":[]}}`,
			`{"type":"response.content_part.added","sequence_number":5,"output_index":1,"item_id":"m","content_index":0,"part":{"type":"output_text","text":"","annotations":[],"logprobs":[]}}`,
			`{"type":"response.output_text.delta","sequence_number":6,"output_index":1,"item_id":"m","content_index":0,"delta":"hello <b>","logprobs":[{"token":"x"}]}`,
			`{"type":"response.output_text.annotation.added","sequence_number":7,"output_index":1,"item_id":"m","content_index":0,"annotation_index":0,"annotation":{"type":"url_citation"}}`,
			`{"type":"response.output_text.done","sequence_number":8,"output_index":1,"item_id":"m","content_index":0,"text":"hello <b>","logprobs":[{"token":"x"}]}`,
			`{"type":"response.content_part.done","sequence_number":9,"output_index":1,"item_id":"m","content_index":0,"part":{"type":"output_text","text":"hello <b>","annotations":[{"type":"url_citation"}]}}`,
			`{"type":"response.output_item.done","sequence_number":10,"output_index":1,"item":{"type":"message","id":"m","status":"completed","role":"assistant","content":[{"type":"output_text","text":"hello <b>","annotations":[{"type":"url_citation"}]}]}}`,
			`{"type":"response.output_item.added","sequence_number":11,"output_index":2,"item":{"type":"function_call","id":"fc","call_id":"call_1","name":"look","arguments":"","status":"in_progress"}}`,
			`{"type":"response.function_call_arguments.delta","sequence_number":12,"output_index":2,"item_id":"fc","delta":"{\"q\":\"a<b\"}","obfuscation":"zz"}`,
			`{"type":"response.function_call_arguments.done","sequence_number":13,"output_index":2,"item_id":"fc","arguments":"{\"q\":\"a<b\"}"}`,
			`{"type":"response.output_item.done","sequence_number":14,"output_index":2,"item":{"type":"function_call","id":"fc","call_id":"call_1","name":"look","arguments":"{\"q\":\"a<b\"}","status":"completed"}}`,
			`{"type":"response.completed","sequence_number":15,"response":{"id":"resp_1","object":"response","created_at":1,"status":"completed","model":"up","output":[
				{"type":"reasoning","id":"rs","summary":[{"type":"summary_text","text":"hm"}]},
				{"type":"message","id":"m","status":"completed","role":"assistant","content":[{"type":"output_text","text":"hello <b>","annotations":[{"type":"url_citation"}]}]},
				{"type":"function_call","id":"fc","call_id":"call_1","name":"look","arguments":"{\"q\":\"a<b\"}","status":"completed"}],
				"usage":{"input_tokens":7,"output_tokens":5,"total_tokens":12}}}`),
	},
	"gemini": {
		json: `{"responseId":"g1","modelVersion":"up","candidates":[{"index":0,"finishReason":"STOP","avgLogprobs":-0.2,
			"groundingMetadata":{"webSearchQueries":["q"]},"citationMetadata":{"citations":[{"uri":"https://e.com"}]},
			"content":{"role":"model","parts":[{"text":"hm","thought":true},{"executableCode":{"language":"PYTHON","code":"1"}},{"text":"hello <b>"},{"functionCall":{"id":"call_1","name":"look","args":{"q":"a<b"}}}]}},
			{"index":1,"finishReason":"STOP","content":{"role":"model","parts":[{"text":"other"}]}}],
			"usageMetadata":{"promptTokenCount":4,"toolUsePromptTokenCount":3,"candidatesTokenCount":5,"totalTokenCount":12,"promptTokensDetails":[{"modality":"IMAGE","tokenCount":4}]}}`,
		stream: sse(
			`{"responseId":"g1","modelVersion":"up","candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"hm","thought":true}]}}]}`,
			`{"responseId":"g1","modelVersion":"up","candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"hello <b>"}]}}]}`,
			`{"responseId":"g1","modelVersion":"up","candidates":[{"index":0,"groundingMetadata":{"webSearchQueries":["q"]},"finishReason":"STOP","content":{"role":"model","parts":[{"functionCall":{"id":"call_1","name":"look","args":{"q":"a<b"}}}]}}],
				"usageMetadata":{"promptTokenCount":4,"toolUsePromptTokenCount":3,"candidatesTokenCount":5,"totalTokenCount":12}}`),
	},
}

func compactJSON(raw string) string {
	var out bytes.Buffer
	if json.Compact(&out, []byte(raw)) != nil {
		return raw
	}
	return out.String()
}

func sse(events ...string) string {
	var b strings.Builder
	for _, ev := range events {
		fmt.Fprintf(&b, "data: %s\n\n", compactJSON(ev))
	}
	return b.String()
}

func sseNamed(events ...string) string {
	var b strings.Builder
	for _, ev := range events {
		var head struct {
			Type string `json:"type"`
		}
		_ = json.Unmarshal([]byte(ev), &head)
		fmt.Fprintf(&b, "event: %s\ndata: %s\n\n", head.Type, compactJSON(ev))
	}
	return b.String()
}

func relaxRouter(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	up := httptest.NewServer(handler)
	t.Cleanup(up.Close)
	var toml strings.Builder
	toml.WriteString("[server]\nauth_mode = \"none\"\n[retry]\nmax_attempts = 1\n")
	for dialect := range richUpstream {
		for _, mode := range []string{"lossy", "strict"} {
			fmt.Fprintf(&toml, "[providers.%s-%s]\ndialect = %q\nbase_url = %q\napi_key = \"k\"\ncompatibility = %q\n[[models]]\nname = \"%s-%s\"\nprovider = \"%s-%s\"\nmodel = \"up\"\n",
				dialect, mode, dialect, up.URL+"/"+dialect, mode, dialect, mode, dialect, mode)
		}
	}
	path := filepath.Join(t.TempDir(), "router.toml")
	if err := os.WriteFile(path, []byte(toml.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	rt := httptest.NewServer(New(cfg).Handler())
	t.Cleanup(rt.Close)
	return rt
}

func ingressCall(client, model string, stream bool) (path, body string) {
	switch client {
	case "openai-chat":
		return "/v1/chat/completions", fmt.Sprintf(`{"model":%q,"stream":%t,"messages":[{"role":"user","content":"hi"}]}`, model, stream)
	case "openai-responses":
		return "/v1/responses", fmt.Sprintf(`{"model":%q,"stream":%t,"input":"hi"}`, model, stream)
	case "anthropic":
		return "/v1/messages", fmt.Sprintf(`{"model":%q,"stream":%t,"max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`, model, stream)
	}
	method := "generateContent"
	if stream {
		method = "streamGenerateContent?alt=sse"
	}
	return "/v1beta/models/" + model + ":" + method, `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`
}

// TestLossyResponseExtrasAcrossPairs proves that what a provider adds to an
// answer never costs a lossy client the answer: on every translated pair the
// text and the tool call arrive, and the removals are reported.
func TestLossyResponseExtrasAcrossPairs(t *testing.T) {
	streaming := false
	rt := relaxRouter(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		dialect, _, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
		if streaming {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, richUpstream[dialect].stream)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, richUpstream[dialect].json)
	}))
	for _, streaming = range []bool{false, true} {
		for upstream := range richUpstream {
			for client := range richUpstream {
				if client == upstream {
					continue
				}
				t.Run(fmt.Sprintf("%s_to_%s_stream=%t", upstream, client, streaming), func(t *testing.T) {
					path, body := ingressCall(client, upstream+"-lossy", streaming)
					resp, err := http.Post(rt.URL+path, "application/json", strings.NewReader(body))
					if err != nil {
						t.Fatal(err)
					}
					defer resp.Body.Close()
					raw, err := io.ReadAll(resp.Body)
					if err != nil {
						t.Fatal(err)
					}
					out := strings.NewReplacer(`\u003c`, "<", `\u003e`, ">", `\"`, `"`).Replace(string(raw))
					if resp.StatusCode != 200 {
						t.Fatalf("status %d: %s", resp.StatusCode, out)
					}
					for _, want := range []string{"hello <b>", "look", "call_1", `"q":"a<b"`} {
						if !strings.Contains(out, want) {
							t.Errorf("missing %q in %s", want, out)
						}
					}
					for _, leak := range []string{"other", "https://e.com", `"hm"`, "web_search", `"error":{`} {
						if strings.Contains(out, leak) {
							t.Errorf("leaked %q in %s", leak, out)
						}
					}
					if done := map[string]string{"openai-chat": "[DONE]", "anthropic": "message_stop",
						"openai-responses": "response.completed", "gemini": `"finishReason":"STOP"`}[client]; streaming && !strings.Contains(out, done) {
						t.Errorf("stream did not finish: %s", out)
					}
					losses := resp.Header.Get(lossHeaderName) + resp.Trailer.Get(lossHeaderName)
					if !strings.Contains(losses, "no representation in the client protocol") {
						t.Errorf("removals not reported: header %q trailer %q", resp.Header.Get(lossHeaderName), resp.Trailer.Get(lossHeaderName))
					}

					// The strict twin still refuses the same answer.
					if !streaming {
						path, body = ingressCall(client, upstream+"-strict", false)
						strict, err := http.Post(rt.URL+path, "application/json", strings.NewReader(body))
						if err != nil {
							t.Fatal(err)
						}
						strict.Body.Close()
						if strict.StatusCode != 502 {
							t.Errorf("strict status %d, want 502", strict.StatusCode)
						}
					}
				})
			}
		}
	}
}
