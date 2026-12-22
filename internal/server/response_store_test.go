package server

import (
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/arhammahajan/router/internal/config"
)

func storeHarness(t *testing.T) (*nativeHarness, *config.Config) {
	cfg := nativeCfg(t)
	cfg.Server.ResponseStoreTTL = 60
	cfg.Server.ResponseStoreMaxBytes = 1 << 20
	return newNativeHarness(t, cfg), cfg
}

// chatAnswers replies in Chat, as JSON or SSE, with one tool call.
func chatAnswers(w http.ResponseWriter, body []byte, turn int) {
	n := strconv.Itoa(turn)
	call := `"tool_calls":[{"index":0,"id":"call_` + n + `","type":"function","function":{"name":"look","arguments":"{\"q\":1}"}}]`
	usage := `"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}`
	if strings.Contains(string(body), `"stream":true`) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"id":"c`+n+`","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"Looking",`+call+`},"finish_reason":null}]}`+"\n\n"+
			`data: {"id":"c`+n+`","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}],`+usage+"}\n\ndata: [DONE]\n\n")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"id":"c`+n+`","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"Looking",`+
		strings.Replace(call, `"index":0,`, "", 1)+`},"finish_reason":"tool_calls"}],`+usage+`}`)
}

func responseID(t *testing.T, data []byte) string {
	t.Helper()
	text := string(data)
	if i := strings.Index(text, `"response":`); i >= 0 {
		text = text[i:]
	}
	i := strings.Index(text, `"id":"resp`)
	if i < 0 {
		t.Fatalf("no response ID in %s", data)
	}
	return strings.SplitN(text[i+len(`"id":"`):], `"`, 2)[0]
}

func TestResponseStoreContinues(t *testing.T) {
	for _, stream := range []string{"false", "true"} {
		t.Run("stream="+stream, func(t *testing.T) {
			h, _ := storeHarness(t)
			h.handler = func(w http.ResponseWriter, r *http.Request) { chatAnswers(w, h.lastBody, h.calls) }
			tools := `"tools":[{"type":"function","name":"look","parameters":{"type":"object","properties":{"q":{"type":"integer"}}},"strict":false}]`
			status, hdr, data := postNative(t, h.router.URL+"/v1/responses",
				`{"model":"chat-model","instructions":"first only","input":"Find it","store":true,"stream":`+stream+`,`+tools+`}`, nil)
			if status != 200 || hdr.Get("X-Model-Router-Loss") != "" {
				t.Fatalf("first turn: %d %s %s", status, hdr.Get("X-Model-Router-Loss"), data)
			}
			id := responseID(t, data)
			status, _, data = postNative(t, h.router.URL+"/v1/responses",
				`{"model":"chat-model","previous_response_id":"`+id+`","input":[{"type":"function_call_output","call_id":"call_1","output":"found"}],`+tools+`}`, nil)
			if status != 200 {
				t.Fatalf("second turn: %d %s", status, data)
			}
			var sent struct {
				Messages []struct {
					Role       string            `json:"role"`
					ToolCallID string            `json:"tool_call_id"`
					ToolCalls  []json.RawMessage `json:"tool_calls"`
				} `json:"messages"`
			}
			_ = json.Unmarshal(h.lastBody, &sent)
			roles := ""
			for _, m := range sent.Messages {
				roles += m.Role + " "
			}
			if !strings.HasPrefix(roles, "user assistant ") || !strings.HasSuffix(roles, "tool ") {
				t.Errorf("second turn sent %s: %s", roles, h.lastBody)
			}
			if strings.Contains(string(h.lastBody), "first only") {
				t.Error("instructions carried over")
			}
			// The third turn sees both earlier ones.
			postNative(t, h.router.URL+"/v1/responses", `{"model":"chat-model","previous_response_id":"`+responseID(t, data)+`","input":[{"type":"function_call_output","call_id":"call_2","output":"again"}],`+tools+`}`, nil)
			if body := string(h.lastBody); !strings.Contains(body, "Find it") || !strings.Contains(body, "found") || !strings.Contains(body, "again") {
				t.Errorf("third turn sent %s", body)
			}
		})
	}
}

func TestResponseStoreResources(t *testing.T) {
	h, _ := storeHarness(t)
	h.handler = func(w http.ResponseWriter, r *http.Request) { chatAnswers(w, h.lastBody, h.calls) }
	alice := map[string]string{"Authorization": "Bearer alice"}
	_, _, data := postNative(t, h.router.URL+"/v1/responses", `{"model":"chat-model","input":"Find it"}`, alice)
	id := responseID(t, data)
	at := h.router.URL + "/v1/responses/" + id
	if status, _, got := do(t, "GET", at, "", nil, alice); status != 200 || string(got) != string(data) {
		t.Errorf("retrieve: %d %s", status, got)
	}
	if status, _, got := do(t, "GET", at+"/input_items", "", nil, alice); status != 200 || !strings.Contains(string(got), "Find it") {
		t.Errorf("input_items: %d %s", status, got)
	}
	bob := map[string]string{"Authorization": "Bearer bob"}
	if status, _, _ := do(t, "GET", at, "", nil, bob); status != 404 {
		t.Errorf("another client read it: %d", status)
	}
	if status, _, got := postNative(t, h.router.URL+"/v1/responses", `{"model":"chat-model","input":"x","previous_response_id":"`+id+`"}`, bob); status != 400 || !strings.Contains(string(got), "previous_response_not_found") {
		t.Errorf("another client continued it: %d %s", status, got)
	}
	if status, _, got := do(t, "DELETE", at, "", nil, alice); status != 200 || !strings.Contains(string(got), `"deleted":true`) {
		t.Errorf("delete: %d %s", status, got)
	}
	if status, _, _ := do(t, "GET", at, "", nil, alice); status != 404 {
		t.Errorf("deleted response still there: %d", status)
	}
	_, _, data = postNative(t, h.router.URL+"/v1/responses", `{"model":"chat-model","input":"x","store":false}`, alice)
	if status, _, _ := do(t, "GET", h.router.URL+"/v1/responses/"+responseID(t, data), "", nil, alice); status != 404 {
		t.Errorf("store:false was stored: %d", status)
	}
}

func TestResponseStoreBounds(t *testing.T) {
	now := time.Unix(0, 0)
	s := newResponseStore(config.Server{ResponseStoreTTL: 10, ResponseStoreMaxBytes: 100})
	s.now = func() time.Time { return now }
	for _, key := range []string{"a", "b", "c"} {
		s.put(&storedResponse{key: key, size: 40})
	}
	if s.get("a") != nil || s.get("b") == nil || s.get("c") == nil || s.size != 80 {
		t.Errorf("size bound: %d bytes", s.size)
	}
	s.put(&storedResponse{key: "huge", size: 101})
	if s.get("huge") != nil || s.get("c") == nil {
		t.Error("an oversized entry displaced others")
	}
	now = now.Add(10 * time.Second)
	if s.get("b") != nil || s.size != 0 || len(s.entries) != 0 {
		t.Errorf("expired entries kept: %d", s.size)
	}
	if newResponseStore(config.Server{}) != nil {
		t.Error("the store must be off by default")
	}
}

func TestResponseStoreLeavesNativeAlone(t *testing.T) {
	h, cfg := storeHarness(t)
	model, _ := routeOf(t, cfg, "respup")
	h.handler = func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"id":"resp_up","object":"response","status":"completed","output":[]}`)
	}
	postNative(t, h.router.URL+"/v1/responses", `{"model":"`+model+`","input":"x","store":true,"previous_response_id":"resp_theirs"}`, nil)
	if body := string(h.lastBody); !strings.Contains(body, `"store":true`) || !strings.Contains(body, "resp_theirs") {
		t.Errorf("native body changed: %s", body)
	}
	if status, _, _ := do(t, "GET", h.router.URL+"/v1/responses/resp_up", "", nil, nil); status != 404 {
		t.Errorf("a native response was stored: %d", status)
	}
}
