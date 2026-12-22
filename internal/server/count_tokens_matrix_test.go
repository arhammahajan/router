package server

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/provider"
)

// countIngress is one counting endpoint and a request that says "Hi".
type countIngress struct {
	path, body, want string
}

func countIngresses(model string) map[string]countIngress {
	return map[string]countIngress{
		"anthropic": {"/v1/messages/count_tokens",
			`{"model":"` + model + `","system":"Be brief","messages":[{"role":"user","content":"Hi"}]}`,
			`{"input_tokens":7}`},
		"responses": {"/v1/responses/input_tokens",
			`{"model":"` + model + `","instructions":"Be brief","input":"Hi"}`,
			`{"object":"response.input_tokens","input_tokens":7}`},
		"gemini": {"/v1beta/models/" + model + ":countTokens",
			`{"generateContentRequest":{"model":"models/` + model + `","systemInstruction":{"parts":[{"text":"Be brief"}]},"contents":[{"role":"user","parts":[{"text":"Hi"}]}]}}`,
			`{"totalTokens":7}`},
	}
}

func sameJSON(t *testing.T, got []byte, want string) {
	t.Helper()
	var g, w any
	if json.Unmarshal(got, &g) != nil || json.Unmarshal([]byte(want), &w) != nil {
		t.Fatalf("not JSON: %s", got)
	}
	a, _ := json.Marshal(g)
	b, _ := json.Marshal(w)
	if string(a) != string(b) {
		t.Fatalf("got %s, want %s", a, b)
	}
}

// TestCountTokensEveryPair counts from every ingress through every upstream
// dialect and checks the endpoint, the answer shape and that nothing outside
// the prompt is sent.
func TestCountTokensEveryPair(t *testing.T) {
	yes := true
	upstreams := map[string]struct{ provider, path, answer string }{
		"chat-model": {"chatup", "/responses/input_tokens", `{"object":"response.input_tokens","input_tokens":7}`},
		"resp-model": {"respup", "/responses/input_tokens", `{"object":"response.input_tokens","input_tokens":7}`},
		"claude":     {"anthup", "/v1/messages/count_tokens", `{"input_tokens":7}`},
		"gem-model":  {"gemup", "/v1beta/models/{m}:countTokens", `{"totalTokens":7}`},
	}
	cfg := nativeCfg(t)
	models := map[string]*config.Model{}
	for i := range cfg.Models {
		for name, up := range upstreams {
			if cfg.Models[i].Provider == up.provider && models[name] == nil {
				models[name] = &cfg.Models[i]
			}
		}
	}
	for name, up := range upstreams {
		cfg.Providers[up.provider].CountTokens = &yes
		if models[name] == nil {
			t.Fatalf("no model for %s", up.provider)
		}
	}
	h := newNativeHarness(t, cfg)
	for name, up := range upstreams {
		for ingress, in := range countIngresses(models[name].Name) {
			t.Run(ingress+"_to_"+up.provider, func(t *testing.T) {
				h.handler = func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, up.answer)
				}
				status, _, data := postNative(t, h.router.URL+in.path, in.body, nil)
				if status != 200 {
					t.Fatalf("status %d: %s", status, data)
				}
				sameJSON(t, data, in.want)
				if want := strings.Replace(up.path, "{m}", models[name].Upstream, 1); h.lastPath != want {
					t.Errorf("upstream path %s, want %s", h.lastPath, want)
				}
				sent := string(h.lastBody)
				if !strings.Contains(sent, "Be brief") || !strings.Contains(sent, `"Hi"`) {
					t.Errorf("prompt missing: %s", sent)
				}
				for _, field := range []string{"max_tokens", "stream", "store", "temperature"} {
					if strings.Contains(sent, `"`+field+`"`) {
						t.Errorf("%s sent: %s", field, sent)
					}
				}
			})
		}
	}
}

// localCountHarness serves one local model from an upstream that implements
// only the given paths.
func localCountHarness(t *testing.T, kind string, answers map[string]string) (*nativeHarness, map[string]int) {
	t.Helper()
	cfg := nativeCfg(t)
	p := cfg.Providers["chatup"]
	p.Kind = kind
	p.SupportedDialects = []string{config.DialectOpenAIChat, config.DialectAnthropic}
	h := newNativeHarness(t, cfg)
	seen := map[string]int{}
	h.handler = func(w http.ResponseWriter, r *http.Request) {
		seen[r.URL.Path]++
		answer, ok := answers[r.URL.Path]
		if !ok {
			http.Error(w, `{"error":{"message":"File Not Found"}}`, 404)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, answer)
	}
	return h, seen
}

func TestCountTokensLocalServers(t *testing.T) {
	chatAnswer := `{"object":"response.input_tokens","input_tokens":7}`
	template := map[string]string{
		"/apply-template": `{"prompt":"<s>Be brief Hi"}`,
		"/tokenize":       `{"tokens":[1,2,3,4,5,6,7]}`,
	}
	cases := []struct {
		name, kind string
		answers    map[string]string
	}{
		{"current llama.cpp", provider.KindLlamaCpp, map[string]string{
			"/v1/chat/completions/input_tokens": chatAnswer, "/v1/messages/count_tokens": `{"input_tokens":7}`}},
		{"older server", provider.KindStrata, template},
		{"llama-swap", provider.KindLlamaSwap, map[string]string{
			"/v1/messages/count_tokens":                          `{"input_tokens":7}`,
			"/upstream/up-chat/v1/chat/completions/input_tokens": chatAnswer}},
	}
	for _, tc := range cases {
		h, seen := localCountHarness(t, tc.kind, tc.answers)
		if tc.kind == provider.KindLlamaSwap {
			// The model name is part of the path; take it from the config.
			for path, answer := range tc.answers {
				tc.answers[strings.Replace(path, "up-chat", chatUpstream(t), 1)] = answer
			}
		}
		for ingress, in := range countIngresses("chat-model") {
			t.Run(tc.name+"/"+ingress, func(t *testing.T) {
				status, _, data := postNative(t, h.router.URL+in.path, in.body, nil)
				if status != 200 {
					t.Fatalf("status %d: %s (asked %v)", status, data, seen)
				}
				sameJSON(t, data, in.want)
			})
		}
	}
}

func chatUpstream(t *testing.T) string {
	for _, m := range nativeCfg(t).Models {
		if m.Name == "chat-model" {
			return m.Upstream
		}
	}
	t.Fatal("no chat-model")
	return ""
}

func TestCountTokensTemplateRefusesMedia(t *testing.T) {
	h, _ := localCountHarness(t, provider.KindStrata, map[string]string{
		"/apply-template": `{"prompt":"x"}`, "/tokenize": `{"tokens":[1]}`})
	status, _, data := postNative(t, h.router.URL+"/v1/messages/count_tokens",
		`{"model":"chat-model","messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="}}]}]}`, nil)
	if status != 400 || !strings.Contains(string(data), "does not estimate") {
		t.Fatalf("status %d: %s", status, data)
	}
}

func TestCountTokensUpstreamErrorsPerIngress(t *testing.T) {
	yes := true
	cfg := nativeCfg(t)
	cfg.Providers["anthup"].CountTokens = &yes
	name := ""
	for _, m := range cfg.Models {
		if m.Provider == "anthup" {
			name = m.Name
			break
		}
	}
	h := newNativeHarness(t, cfg)
	for ingress, in := range countIngresses(name) {
		t.Run(ingress, func(t *testing.T) {
			h.handler = func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Retry-After", "9")
				http.Error(w, `{"secret":"do not leak"}`, 429)
			}
			status, hdr, data := postNative(t, h.router.URL+in.path, in.body, nil)
			if status != 429 || hdr.Get("Retry-After") != "9" || strings.Contains(string(data), "leak") {
				t.Errorf("status %d, Retry-After %q: %s", status, hdr.Get("Retry-After"), data)
			}
			h.handler = func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, `{"input_tokens":"7"}`) }
			if status, _, data = postNative(t, h.router.URL+in.path, in.body, nil); status != 502 {
				t.Errorf("malformed count: status %d: %s", status, data)
			}
		})
	}
}
