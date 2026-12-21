package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/protocol"
)

const (
	testPNG1B64 = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="
	testPNG2B64 = "R0lGODlhAQABAIAAAAAAAP///yH5BAEAAAAALAAAAAABAAEAAAIBRAA7"
	testPNG3B64 = "UklGRh4AAABXRUJQVlA4TBEAAAAvAAAAAAfQ//73v/+BiOh/AAA="
)

// parseLossHeader decodes X-Model-Router-Loss as []protocol.Loss.
func parseLossHeader(t *testing.T, hdr http.Header) []protocol.Loss {
	t.Helper()
	raw := hdr.Get("X-Model-Router-Loss")
	if raw == "" {
		return nil
	}
	var losses []protocol.Loss
	if err := json.Unmarshal([]byte(raw), &losses); err != nil {
		t.Fatalf("invalid X-Model-Router-Loss JSON %q: %v", raw, err)
	}
	return losses
}

func hasVisionFallbackLoss(losses []protocol.Loss) bool {
	for _, l := range losses {
		if l.Field == "vision_fallback" && l.Action == "approximated" && strings.Contains(l.Reason, "images replaced with text descriptions") {
			return true
		}
	}
	return false
}

// newMockDescriptor creates an OpenAI Chat descriptor upstream that inspects
// the image URL in the request and returns a deterministic description.
func newMockDescriptor(t *testing.T, fn func(imageURL, prompt string) (int, string)) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var calls atomic.Int64
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Model    string `json:"model"`
			Stream   bool   `json:"stream"`
			Messages []struct {
				Role    string `json:"role"`
				Content []struct {
					Type     string `json:"type"`
					Text     string `json:"text"`
					ImageURL *struct {
						URL string `json:"url"`
					} `json:"image_url"`
				} `json:"content"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(raw, &req); err != nil {
			w.WriteHeader(400)
			return
		}
		var imgURL, prompt string
		if len(req.Messages) > 0 {
			for _, b := range req.Messages[0].Content {
				if b.Type == "image_url" && b.ImageURL != nil {
					imgURL = b.ImageURL.URL
				}
				if b.Type == "text" {
					prompt = b.Text
				}
			}
		}
		status, desc := fn(imgURL, prompt)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if status >= 200 && status < 300 {
			_, _ = w.Write([]byte(okChatResponse(req.Model, desc)))
		} else {
			_, _ = w.Write([]byte(desc))
		}
	}))
	t.Cleanup(ts.Close)
	return ts, &calls
}

func TestVisionFallbackAllFourDialectsAndOrderAndPreservation(t *testing.T) {
	descSrv, descCalls := newMockDescriptor(t, func(imgURL, _ string) (int, string) {
		switch {
		case strings.Contains(imgURL, testPNG1B64):
			return 200, "first red pixel"
		case strings.Contains(imgURL, testPNG2B64):
			return 200, "second gif pixel"
		case imgURL == "https://ssrf.example.invalid/cat.png":
			return 200, "remote cat photo"
		default:
			return 200, "unknown image"
		}
	})

	var mu sync.Mutex
	capturedBodies := map[string][]byte{}

	chatTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		capturedBodies["chat"] = b
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(okChatResponse("chat-m", "chat ok")))
	}))
	defer chatTarget.Close()

	respTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		capturedBodies["responses"] = b
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"resp_1","object":"response","status":"completed","model":"resp-m","output":[{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"resp ok"}]}],"usage":{"input_tokens":5,"output_tokens":2,"total_tokens":7}}`))
	}))
	defer respTarget.Close()

	anthTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		capturedBodies["anthropic"] = b
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(okAnthropicResponse("anth-m", "anth ok")))
	}))
	defer anthTarget.Close()

	gemTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		capturedBodies["gemini"] = b
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"gem ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":2,"totalTokenCount":7}}`))
	}))
	defer gemTarget.Close()

	cfg := loadTestConfig(t, fmt.Sprintf(`
[server]
auth_mode = "none"
max_generations = 1

[vision_fallback]
descriptor_model = "vision-desc"
cache_size = 0

[providers.desc]
dialect = "openai-chat"
base_url = %q
api_key = "k-d"

[providers.chat_p]
dialect = "openai-chat"
base_url = %q
api_key = "k-c"
compatibility = "lossy"

[providers.resp_p]
dialect = "openai-responses"
base_url = %q
api_key = "k-r"
compatibility = "lossy"

[providers.anth_p]
dialect = "anthropic"
base_url = %q
api_key = "k-a"
compatibility = "lossy"

[providers.gem_p]
dialect = "gemini"
base_url = %q
api_key = "k-g"
compatibility = "lossy"

[[models]]
name = "vision-desc"
provider = "desc"
model = "desc-m"

[[models]]
name = "chat-text"
provider = "chat_p"
model = "chat-m"
vision_fallback = "always"

[[models]]
name = "resp-text"
provider = "resp_p"
model = "resp-m"
vision_fallback = "always"

[[models]]
name = "anth-text"
provider = "anth_p"
model = "anth-m"
vision_fallback = "always"

[[models]]
name = "gem-text"
provider = "gem_p"
model = "gem-m"
vision_fallback = "always"
`, descSrv.URL+"/v1", chatTarget.URL+"/v1", respTarget.URL+"/v1", anthTarget.URL, gemTarget.URL))

	srv := New(cfg)

	// 1. OpenAI Chat: 2 images (base64 + remote URL) + large integer preservation
	t.Run("openai-chat", func(t *testing.T) {
		body := fmt.Sprintf(`{
			"model":"chat-text",
			"seed":9007199254740993,
			"messages":[{
				"role":"user",
				"content":[
					{"type":"text","text":"compare:"},
					{"type":"image_url","image_url":{"url":"data:image/png;base64,%s"}},
					{"type":"image_url","image_url":{"url":"https://ssrf.example.invalid/cat.png"}}
				]
			}]
		}`, testPNG1B64)
		rec := doJSONPost(t, srv, "/v1/chat/completions", body, nil)
		if rec.Code != 200 {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
		losses := parseLossHeader(t, rec.Header())
		if !hasVisionFallbackLoss(losses) {
			t.Fatalf("missing vision_fallback loss: %+v", losses)
		}
		got := string(capturedBodies["chat"])
		if !strings.Contains(got, `"seed":9007199254740993`) {
			t.Fatalf("large integer corrupted in forwarded body: %s", got)
		}
		if strings.Contains(got, "image_url") {
			t.Fatalf("image_url leaked to upstream: %s", got)
		}
		var parsed struct {
			Messages []struct {
				Content []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(capturedBodies["chat"], &parsed); err != nil {
			t.Fatalf("unmarshal upstream chat: %v", err)
		}
		blocks := parsed.Messages[0].Content
		if len(blocks) != 3 ||
			blocks[0].Text != "compare:" ||
			blocks[1].Type != "text" || blocks[1].Text != "[Image Description: first red pixel]" ||
			blocks[2].Type != "text" || blocks[2].Text != "[Image Description: remote cat photo]" {
			t.Fatalf("unexpected chat blocks order/content: %+v", blocks)
		}
	})

	// 2. OpenAI Responses: multi-image order + input_text replacement
	t.Run("openai-responses", func(t *testing.T) {
		body := fmt.Sprintf(`{
			"model":"resp-text",
			"input":[{
				"role":"user",
				"content":[
					{"type":"input_image","image_url":"data:image/gif;base64,%s"},
					{"type":"input_text","text":"between"},
					{"type":"input_image","image_url":"data:image/png;base64,%s"}
				]
			}]
		}`, testPNG2B64, testPNG1B64)
		rec := doJSONPost(t, srv, "/v1/responses", body, nil)
		if rec.Code != 200 {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
		if !hasVisionFallbackLoss(parseLossHeader(t, rec.Header())) {
			t.Fatalf("missing vision_fallback loss")
		}
		var parsed struct {
			Input []struct {
				Content []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
			} `json:"input"`
		}
		if err := json.Unmarshal(capturedBodies["responses"], &parsed); err != nil {
			t.Fatalf("unmarshal upstream responses: %v", err)
		}
		blocks := parsed.Input[0].Content
		if len(blocks) != 3 ||
			blocks[0].Type != "input_text" || blocks[0].Text != "[Image Description: second gif pixel]" ||
			blocks[1].Type != "input_text" || blocks[1].Text != "between" ||
			blocks[2].Type != "input_text" || blocks[2].Text != "[Image Description: first red pixel]" {
			t.Fatalf("unexpected responses blocks: %+v", blocks)
		}
	})

	// 2b. OpenAI Responses: file_id-only input_image fails closed with 400
	t.Run("openai-responses-file-id-rejected", func(t *testing.T) {
		before := descCalls.Load()
		body := `{"model":"resp-text","input":[{"role":"user","content":[{"type":"input_image","file_id":"file-abc123"}]}]}`
		rec := doJSONPost(t, srv, "/v1/responses", body, nil)
		if rec.Code != 400 {
			t.Fatalf("expected 400 for file_id-only input_image, got %d: %s", rec.Code, rec.Body.String())
		}
		if descCalls.Load() != before {
			t.Fatalf("descriptor should not be called for file_id-only input_image")
		}
	})

	// 3. Anthropic Messages: base64 + url images
	t.Run("anthropic", func(t *testing.T) {
		body := fmt.Sprintf(`{
			"model":"anth-text",
			"max_tokens":128,
			"messages":[{
				"role":"user",
				"content":[
					{"type":"image","source":{"type":"base64","media_type":"image/png","data":"%s"}},
					{"type":"image","source":{"type":"url","url":"https://ssrf.example.invalid/cat.png"}}
				]
			}]
		}`, testPNG1B64)
		rec := doJSONPost(t, srv, "/v1/messages", body, nil)
		if rec.Code != 200 {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
		if !hasVisionFallbackLoss(parseLossHeader(t, rec.Header())) {
			t.Fatalf("missing vision_fallback loss")
		}
		var parsed struct {
			Messages []struct {
				Content []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(capturedBodies["anthropic"], &parsed); err != nil {
			t.Fatalf("unmarshal upstream anthropic: %v", err)
		}
		blocks := parsed.Messages[0].Content
		if len(blocks) != 2 ||
			blocks[0].Type != "text" || blocks[0].Text != "[Image Description: first red pixel]" ||
			blocks[1].Type != "text" || blocks[1].Text != "[Image Description: remote cat photo]" {
			t.Fatalf("unexpected anthropic blocks: %+v", blocks)
		}
	})

	// 4. Gemini: inlineData image/* replaced, non-image inlineData untouched
	t.Run("gemini", func(t *testing.T) {
		body := fmt.Sprintf(`{
			"contents":[{
				"role":"user",
				"parts":[
					{"inlineData":{"mimeType":"image/png","data":"%s"}},
					{"inlineData":{"mimeType":"application/pdf","data":"JVBERi0xLjQ="}},
					{"inlineData":{"mimeType":"image/gif","data":"%s"}}
				]
			}]
		}`, testPNG1B64, testPNG2B64)
		rec := doJSONPost(t, srv, "/v1beta/models/gem-text:generateContent", body, nil)
		if rec.Code != 200 {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
		if !hasVisionFallbackLoss(parseLossHeader(t, rec.Header())) {
			t.Fatalf("missing vision_fallback loss")
		}
		var parsed struct {
			Contents []struct {
				Parts []struct {
					Text       string `json:"text"`
					InlineData *struct {
						MimeType string `json:"mimeType"`
						Data     string `json:"data"`
					} `json:"inlineData"`
				} `json:"parts"`
			} `json:"contents"`
		}
		if err := json.Unmarshal(capturedBodies["gemini"], &parsed); err != nil {
			t.Fatalf("unmarshal upstream gemini: %v", err)
		}
		parts := parsed.Contents[0].Parts
		if len(parts) != 3 ||
			parts[0].Text != "[Image Description: first red pixel]" || parts[0].InlineData != nil ||
			parts[1].InlineData == nil || parts[1].InlineData.MimeType != "application/pdf" ||
			parts[2].Text != "[Image Description: second gif pixel]" || parts[2].InlineData != nil {
			t.Fatalf("unexpected gemini parts: %+v", parts)
		}
	})
}

func TestVisionFallbackMergesTranslationLosses(t *testing.T) {
	descSrv, _ := newMockDescriptor(t, func(_, _ string) (int, string) {
		return 200, "a chart"
	})

	var anthBody []byte
	anthTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		anthBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(okAnthropicResponse("claude-text", "answer")))
	}))
	defer anthTarget.Close()

	cfg := loadTestConfig(t, fmt.Sprintf(`
[server]
auth_mode = "none"

[vision_fallback]
descriptor_model = "vision-desc"

[providers.desc]
dialect = "openai-chat"
base_url = %q
api_key = "k-d"

[providers.anth]
dialect = "anthropic"
base_url = %q
api_key = "k-a"
compatibility = "lossy"

[[models]]
name = "vision-desc"
provider = "desc"
model = "desc-m"

[[models]]
name = "chat-to-anth-lossy"
provider = "anth"
model = "claude-text"
vision_fallback = "always"
`, descSrv.URL+"/v1", anthTarget.URL))

	srv := New(cfg)
	// Chat ingress -> Anthropic egress with seed (dropped loss) + image (vision_fallback loss)
	body := fmt.Sprintf(`{
		"model":"chat-to-anth-lossy",
		"seed":42,
		"messages":[{
			"role":"user",
			"content":[
				{"type":"image_url","image_url":{"url":"data:image/png;base64,%s"}},
				{"type":"text","text":"explain"}
			]
		}]
	}`, testPNG1B64)
	rec := doJSONPost(t, srv, "/v1/chat/completions", body, nil)
	if rec.Code != 200 {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(string(anthBody), "[Image Description: a chart]") {
		t.Fatalf("expected translated Anthropic body to contain description, got %s", string(anthBody))
	}
	losses := parseLossHeader(t, rec.Header())
	if !hasVisionFallbackLoss(losses) {
		t.Fatalf("missing vision_fallback loss in merged header: %+v", losses)
	}
	hasSeedLoss := false
	for _, l := range losses {
		if l.Field == "seed" {
			hasSeedLoss = true
		}
	}
	if !hasSeedLoss {
		t.Fatalf("expected translation loss for seed to be preserved alongside vision_fallback, got: %+v", losses)
	}
}

func TestVisionFallbackModesAutoAlwaysOffAndByteIdentical(t *testing.T) {
	descSrv, descCalls := newMockDescriptor(t, func(_, _ string) (int, string) {
		return 200, "described"
	})

	var lastBody []byte
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(okChatResponse("m", "ok")))
	}))
	defer target.Close()

	cfg := loadTestConfig(t, fmt.Sprintf(`
[server]
auth_mode = "none"

[vision_fallback]
descriptor_model = "vision-desc"
cache_size = 0

[providers.desc]
dialect = "openai-chat"
base_url = %q
api_key = "k-d"

[providers.lossy_p]
dialect = "openai-chat"
base_url = %q
api_key = "k-t"
compatibility = "lossy"

[[models]]
name = "vision-desc"
provider = "desc"
model = "desc-m"

[[models]]
name = "auto-no-vision"
provider = "lossy_p"
model = "auto-no-vision"
vision_fallback = "auto"

[[models]]
name = "auto-has-vision"
provider = "lossy_p"
model = "auto-has-vision"
vision_fallback = "auto"

[[models]]
name = "auto-unknown"
provider = "lossy_p"
model = "auto-unknown"
vision_fallback = "auto"

[[models]]
name = "always-unknown"
provider = "lossy_p"
model = "always-unknown"
vision_fallback = "always"

[[models]]
name = "off-route"
provider = "lossy_p"
model = "off-route"
vision_fallback = "off"

[capabilities.overrides."auto-no-vision".modalities.input]
image = false

[capabilities.overrides."auto-has-vision".modalities.input]
image = true
`, descSrv.URL+"/v1", target.URL+"/v1"))

	srv := New(cfg)

	reqFor := func(model string) string {
		// Deliberate quirky whitespace/formatting to test byte-identical passthrough.
		return fmt.Sprintf(`{ "model" : %q , "messages" : [ { "role" : "user" , "content" : [ { "type" : "image_url" , "image_url" : { "url" : "data:image/png;base64,%s" } } ] } ] }`, model, testPNG1B64)
	}

	// auto + modalities.input.image == false -> triggers
	rec := doJSONPost(t, srv, "/v1/chat/completions", reqFor("auto-no-vision"), nil)
	if rec.Code != 200 || !hasVisionFallbackLoss(parseLossHeader(t, rec.Header())) || !strings.Contains(string(lastBody), "[Image Description: described]") {
		t.Fatalf("auto-no-vision should trigger: code=%d hdr=%q body=%s", rec.Code, rec.Header().Get("X-Model-Router-Loss"), string(lastBody))
	}
	if descCalls.Load() != 1 {
		t.Fatalf("descCalls = %d, want 1", descCalls.Load())
	}

	// auto + modalities.input.image == true -> skips, byte-identical
	rawHas := reqFor("auto-has-vision")
	rec = doJSONPost(t, srv, "/v1/chat/completions", rawHas, nil)
	if rec.Code != 200 || rec.Header().Get("X-Model-Router-Loss") != "" || string(lastBody) != rawHas {
		t.Fatalf("auto-has-vision should skip byte-identically: code=%d hdr=%q", rec.Code, rec.Header().Get("X-Model-Router-Loss"))
	}
	if descCalls.Load() != 1 {
		t.Fatalf("descCalls = %d, want 1", descCalls.Load())
	}

	// auto + modalities.input.image unknown -> skips, byte-identical
	rawUnk := reqFor("auto-unknown")
	rec = doJSONPost(t, srv, "/v1/chat/completions", rawUnk, nil)
	if rec.Code != 200 || rec.Header().Get("X-Model-Router-Loss") != "" || string(lastBody) != rawUnk {
		t.Fatalf("auto-unknown should skip byte-identically: code=%d hdr=%q", rec.Code, rec.Header().Get("X-Model-Router-Loss"))
	}
	if descCalls.Load() != 1 {
		t.Fatalf("descCalls = %d, want 1", descCalls.Load())
	}

	// always + modalities.input.image unknown -> triggers
	rec = doJSONPost(t, srv, "/v1/chat/completions", reqFor("always-unknown"), nil)
	if rec.Code != 200 || !hasVisionFallbackLoss(parseLossHeader(t, rec.Header())) || !strings.Contains(string(lastBody), "[Image Description: described]") {
		t.Fatalf("always-unknown should trigger: code=%d hdr=%q", rec.Code, rec.Header().Get("X-Model-Router-Loss"))
	}
	if descCalls.Load() != 2 {
		t.Fatalf("descCalls = %d, want 2", descCalls.Load())
	}

	// off -> byte-identical passthrough
	rawOff := reqFor("off-route")
	rec = doJSONPost(t, srv, "/v1/chat/completions", rawOff, nil)
	if rec.Code != 200 || rec.Header().Get("X-Model-Router-Loss") != "" || string(lastBody) != rawOff {
		t.Fatalf("off-route must be byte-identical: code=%d hdr=%q body=%s", rec.Code, rec.Header().Get("X-Model-Router-Loss"), string(lastBody))
	}
	if descCalls.Load() != 2 {
		t.Fatalf("descCalls = %d, want 2", descCalls.Load())
	}
}

func TestVisionFallbackRuntimeStrictDefenseInDepth(t *testing.T) {
	descSrv, descCalls := newMockDescriptor(t, func(_, _ string) (int, string) {
		return 200, "should not run"
	})
	var lastBody []byte
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(okChatResponse("m", "ok")))
	}))
	defer target.Close()

	// Programmatic config bypassing TOML validation to exercise runtime defense-in-depth.
	cfg := &config.Config{
		Server: config.Server{
			AuthMode:       "none",
			MaxBodyBytes:   1 << 20,
			MaxConnections: 8,
			MaxGenerations: 8,
		},
		Retry: config.Retry{MaxAttempts: 1, Deadline: 10},
		Providers: map[string]*config.Provider{
			"desc": {
				Name:           "desc",
				DefaultDialect: config.DialectOpenAIChat,
				BaseURL:        descSrv.URL + "/v1",
				APIKey:         "k",
				Timeout:        5,
			},
			"strict_p": {
				Name:           "strict_p",
				DefaultDialect: config.DialectOpenAIChat,
				BaseURL:        target.URL + "/v1",
				APIKey:         "k",
				Timeout:        5,
			},
		},
		Models: []config.Model{
			{Name: "desc-m", Provider: "desc", Upstream: "desc-m"},
			{Name: "strict-m", Provider: "strict_p", Upstream: "strict-m", VisionFallback: config.VisionFallbackAlways},
		},
		VisionFallback: &config.VisionFallbackConfig{
			DescriptorModel: "desc-m",
			CacheSize:       10,
			MaxImages:       4,
			Timeout:         5,
		},
	}
	srv := New(cfg)
	raw := fmt.Sprintf(`{"model":"strict-m","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,%s"}}]}]}`, testPNG1B64)
	rec := doJSONPost(t, srv, "/v1/chat/completions", raw, nil)
	if rec.Code != 200 {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if descCalls.Load() != 0 {
		t.Fatalf("descriptor must not run on strict provider, calls = %d", descCalls.Load())
	}
	if string(lastBody) != raw {
		t.Fatalf("strict provider body must remain untouched")
	}
}

func TestVisionFallbackLRUCacheHitEvictionAndDisabled(t *testing.T) {
	descSrv, descCalls := newMockDescriptor(t, func(imgURL, _ string) (int, string) {
		switch {
		case strings.Contains(imgURL, testPNG1B64):
			return 200, "desc-1"
		case strings.Contains(imgURL, testPNG2B64):
			return 200, "desc-2"
		default:
			return 200, "desc-3"
		}
	})
	var lastBody []byte
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(okChatResponse("m", "ok")))
	}))
	defer target.Close()

	makeSrv := func(cacheSize int) *Server {
		cfg := loadTestConfig(t, fmt.Sprintf(`
[server]
auth_mode = "none"

[vision_fallback]
descriptor_model = "vision-desc"
cache_size = %d

[providers.desc]
dialect = "openai-chat"
base_url = %q
api_key = "k-d"

[providers.lossy_p]
dialect = "openai-chat"
base_url = %q
api_key = "k-t"
compatibility = "lossy"

[[models]]
name = "vision-desc"
provider = "desc"
model = "desc-m"

[[models]]
name = "text-m"
provider = "lossy_p"
model = "m"
vision_fallback = "always"
`, cacheSize, descSrv.URL+"/v1", target.URL+"/v1"))
		return New(cfg)
	}

	sendImg := func(srv *Server, b64 string) {
		body := fmt.Sprintf(`{"model":"text-m","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,%s"}}]}]}`, b64)
		rec := doJSONPost(t, srv, "/v1/chat/completions", body, nil)
		if rec.Code != 200 {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
	}

	// LRU cache size = 2
	srv := makeSrv(2)
	sendImg(srv, testPNG1B64) // miss (1) -> cache: [1]
	sendImg(srv, testPNG1B64) // hit (1)  -> cache: [1]
	if descCalls.Load() != 1 || !strings.Contains(string(lastBody), "[Image Description: desc-1]") {
		t.Fatalf("expected cache hit: calls=%d body=%s", descCalls.Load(), string(lastBody))
	}
	sendImg(srv, testPNG2B64) // miss (2) -> cache: [2, 1]
	sendImg(srv, testPNG1B64) // hit (2)  -> cache: [1, 2] (2 is now LRU)
	if descCalls.Load() != 2 {
		t.Fatalf("expected 2 calls after hitting 1, got %d", descCalls.Load())
	}
	sendImg(srv, testPNG3B64) // miss (3) -> evicts 2 -> cache: [3, 1]
	if descCalls.Load() != 3 {
		t.Fatalf("expected 3 calls, got %d", descCalls.Load())
	}
	sendImg(srv, testPNG1B64) // still cached -> hit (3)
	if descCalls.Load() != 3 {
		t.Fatalf("expected 1 to stay cached after 2 was evicted, got %d", descCalls.Load())
	}
	sendImg(srv, testPNG2B64) // evicted -> miss (4)
	if descCalls.Load() != 4 {
		t.Fatalf("expected 2 to be evicted and re-fetched, got %d", descCalls.Load())
	}

	// cache_size = 0 disables caching
	srvNoCache := makeSrv(0)
	before := descCalls.Load()
	sendImg(srvNoCache, testPNG1B64)
	sendImg(srvNoCache, testPNG1B64)
	if descCalls.Load()-before != 2 {
		t.Fatalf("cache_size=0 should call descriptor every time, got %d calls", descCalls.Load()-before)
	}
}

func TestVisionFallbackRecursionGuard(t *testing.T) {
	// descriptor_model points to ITSELF (which has vision_fallback = "always")!
	// Without recursion guard this would infinite-loop.
	var calls atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		raw, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			// First call must be the descriptor call with the raw image_url
			if !strings.Contains(string(raw), "image_url") {
				t.Errorf("first call (descriptor) expected raw image_url, got %s", string(raw))
			}
			_, _ = w.Write([]byte(okChatResponse("self-m", "described by self")))
			return
		}
		// Second call is the target call with the injected description
		if !strings.Contains(string(raw), "[Image Description: described by self]") {
			t.Errorf("second call (target) expected description, got %s", string(raw))
		}
		_, _ = w.Write([]byte(okChatResponse("self-m", "final answer")))
	}))
	defer upstream.Close()

	cfg := loadTestConfig(t, fmt.Sprintf(`
[server]
auth_mode = "none"

[vision_fallback]
descriptor_model = "self-route"

[providers.p]
dialect = "openai-chat"
base_url = %q
api_key = "k"
compatibility = "lossy"

[[models]]
name = "self-route"
provider = "p"
model = "self-m"
vision_fallback = "always"
`, upstream.URL+"/v1"))

	srv := New(cfg)
	body := fmt.Sprintf(`{"model":"self-route","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,%s"}}]}]}`, testPNG1B64)
	rec := doJSONPost(t, srv, "/v1/chat/completions", body, nil)
	if rec.Code != 200 {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if calls.Load() != 2 {
		t.Fatalf("expected exactly 2 upstream calls (1 descriptor + 1 target), got %d", calls.Load())
	}
	if !strings.Contains(rec.Body.String(), "final answer") {
		t.Fatalf("unexpected response body: %s", rec.Body.String())
	}
}

func TestVisionFallbackFailClosed(t *testing.T) {
	const secretLeak = "SECRET_DESCRIPTOR_UPSTREAM_BODY_DO_NOT_LEAK"

	cases := []struct {
		name       string
		descStatus int
		descBody   string
		descDelay  time.Duration
		timeoutSec float64
		descModel  string
		wantStatus int
		wantCode   string
	}{
		{
			name:       "descriptor returns 500",
			descStatus: 500,
			descBody:   `{"error":{"message":"` + secretLeak + `"}}`,
			timeoutSec: 5.0,
			descModel:  "vision-desc",
			wantStatus: 502,
			wantCode:   protocol.CodeVisionFallbackFailed,
		},
		{
			name:       "descriptor returns empty content",
			descStatus: 200,
			descBody:   okChatResponse("desc-m", "   "),
			timeoutSec: 5.0,
			descModel:  "vision-desc",
			wantStatus: 502,
			wantCode:   protocol.CodeVisionFallbackFailed,
		},
		{
			name:       "descriptor times out",
			descStatus: 200,
			descBody:   okChatResponse("desc-m", "too late"),
			descDelay:  300 * time.Millisecond,
			timeoutSec: 0.05,
			descModel:  "vision-desc",
			wantStatus: 504,
			wantCode:   protocol.CodeVisionFallbackTimeout,
		},
		{
			name:       "descriptor model unresolvable",
			descStatus: 200,
			descBody:   okChatResponse("desc-m", "unused"),
			timeoutSec: 5.0,
			descModel:  "nonexistent-descriptor",
			wantStatus: 502,
			wantCode:   protocol.CodeVisionFallbackFailed,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var targetCalls atomic.Int64
			target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				targetCalls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(okChatResponse("m", "should never be called")))
			}))
			defer target.Close()

			descSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.descDelay > 0 {
					select {
					case <-time.After(tc.descDelay):
					case <-r.Context().Done():
						return
					}
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.descStatus)
				_, _ = w.Write([]byte(tc.descBody))
			}))
			defer descSrv.Close()

			cfg := loadTestConfig(t, fmt.Sprintf(`
[server]
auth_mode = "none"

[vision_fallback]
descriptor_model = %q
timeout = %v
cache_size = 0

[providers.desc]
dialect = "openai-chat"
base_url = %q
api_key = "k-d"

[providers.chat_p]
dialect = "openai-chat"
base_url = %q
api_key = "k-t"
compatibility = "lossy"

[providers.anth_p]
dialect = "anthropic"
base_url = %q
api_key = "k-a"
compatibility = "lossy"

[providers.gem_p]
dialect = "gemini"
base_url = %q
api_key = "k-g"
compatibility = "lossy"

[[models]]
name = "vision-desc"
provider = "desc"
model = "desc-m"

[[models]]
name = "chat-m"
provider = "chat_p"
model = "m"
vision_fallback = "always"

[[models]]
name = "anth-m"
provider = "anth_p"
model = "m"
vision_fallback = "always"

[[models]]
name = "gem-m"
provider = "gem_p"
model = "m"
vision_fallback = "always"
`, tc.descModel, tc.timeoutSec, descSrv.URL+"/v1", target.URL+"/v1", target.URL, target.URL))

			srv := New(cfg)

			// Chat ingress
			chatReq := fmt.Sprintf(`{"model":"chat-m","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,%s"}}]}]}`, testPNG1B64)
			rec := doJSONPost(t, srv, "/v1/chat/completions", chatReq, nil)
			if rec.Code != tc.wantStatus {
				t.Fatalf("chat status = %d, want %d, body = %s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), tc.wantCode) {
				t.Fatalf("chat body missing code %q: %s", tc.wantCode, rec.Body.String())
			}
			if strings.Contains(rec.Body.String(), secretLeak) || strings.Contains(rec.Body.String(), testPNG1B64) {
				t.Fatalf("chat error leaked secret or image bytes: %s", rec.Body.String())
			}

			// Anthropic ingress envelope
			anthReq := fmt.Sprintf(`{"model":"anth-m","max_tokens":64,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"%s"}}]}]}`, testPNG1B64)
			recA := doJSONPost(t, srv, "/v1/messages", anthReq, nil)
			if recA.Code != tc.wantStatus {
				t.Fatalf("anthropic status = %d, want %d, body = %s", recA.Code, tc.wantStatus, recA.Body.String())
			}
			if !strings.Contains(recA.Body.String(), `"type":"error"`) || strings.Contains(recA.Body.String(), secretLeak) {
				t.Fatalf("unexpected anthropic error envelope: %s", recA.Body.String())
			}

			// Gemini ingress google.rpc envelope
			gemReq := fmt.Sprintf(`{"contents":[{"role":"user","parts":[{"inlineData":{"mimeType":"image/png","data":"%s"}}]}]}`, testPNG1B64)
			recG := doJSONPost(t, srv, "/v1beta/models/gem-m:generateContent", gemReq, nil)
			if recG.Code != tc.wantStatus {
				t.Fatalf("gemini status = %d, want %d, body = %s", recG.Code, tc.wantStatus, recG.Body.String())
			}
			if !strings.Contains(recG.Body.String(), strings.ToUpper(tc.wantCode)) || strings.Contains(recG.Body.String(), secretLeak) {
				t.Fatalf("unexpected gemini error envelope: %s", recG.Body.String())
			}

			if targetCalls.Load() != 0 {
				t.Fatalf("target upstream must NEVER be called on descriptor failure, got %d calls", targetCalls.Load())
			}
		})
	}
}

func TestVisionFallbackWithItem11CrossProviderFallback(t *testing.T) {
	descSrv, descCalls := newMockDescriptor(t, func(_, _ string) (int, string) {
		return 200, "fallback screenshot"
	})

	var primaryBody []byte
	primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(503)
		_, _ = w.Write([]byte(`{"error":{"type":"overloaded_error","message":"busy"}}`))
	}))
	defer primarySrv.Close()

	var fallbackBody []byte
	fallbackSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fallbackBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(okChatResponse("text-only-m", "handled by fallback")))
	}))
	defer fallbackSrv.Close()

	cfg := loadTestConfig(t, fmt.Sprintf(`
[server]
auth_mode = "none"

[vision_fallback]
descriptor_model = "vision-desc"

[providers.desc]
dialect = "openai-chat"
base_url = %q
api_key = "k-d"

[providers.vision_primary]
dialect = "openai-chat"
base_url = %q
api_key = "k-p"

[providers.text_fallback]
dialect = "openai-chat"
base_url = %q
api_key = "k-f"
compatibility = "lossy"

[[models]]
name = "vision-desc"
provider = "desc"
model = "desc-m"

[[models]]
name = "smart"
provider = "vision_primary"
model = "vision-m"
fallbacks = ["text-only"]

[[models]]
name = "text-only"
provider = "text_fallback"
model = "text-only-m"
vision_fallback = "always"
`, descSrv.URL+"/v1", primarySrv.URL+"/v1", fallbackSrv.URL+"/v1"))

	srv := New(cfg)
	body := fmt.Sprintf(`{"model":"smart","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,%s"}}]}]}`, testPNG1B64)
	rec := doJSONPost(t, srv, "/v1/chat/completions", body, nil)
	if rec.Code != 200 {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	// Primary must have received the raw image_url (not described text)
	if !strings.Contains(string(primaryBody), "image_url") || strings.Contains(string(primaryBody), "Image Description") {
		t.Fatalf("primary should receive raw image, got: %s", string(primaryBody))
	}
	// Fallback must have received the described text (not raw image_url)
	if strings.Contains(string(fallbackBody), "image_url") || !strings.Contains(string(fallbackBody), "[Image Description: fallback screenshot]") {
		t.Fatalf("fallback should receive described text, got: %s", string(fallbackBody))
	}
	if descCalls.Load() != 1 {
		t.Fatalf("descriptor should be called once (only for fallback), got %d", descCalls.Load())
	}
	if !hasVisionFallbackLoss(parseLossHeader(t, rec.Header())) {
		t.Fatalf("expected X-Model-Router-Loss on fallback success, got %q", rec.Header().Get("X-Model-Router-Loss"))
	}
	attempts := rec.Header().Get(AttemptsHeaderName)
	if !strings.Contains(attempts, "smart;status=503") || !strings.Contains(attempts, "text-only;status=200") {
		t.Fatalf("unexpected X-Model-Router-Attempts: %q", attempts)
	}
}

func TestVisionFallbackMaxImagesEnforced(t *testing.T) {
	descSrv, descCalls := newMockDescriptor(t, func(_, _ string) (int, string) {
		return 200, "desc"
	})
	var targetCalls atomic.Int64
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(okChatResponse("m", "ok")))
	}))
	defer target.Close()

	cfg := loadTestConfig(t, fmt.Sprintf(`
[server]
auth_mode = "none"

[vision_fallback]
descriptor_model = "vision-desc"
max_images = 2

[providers.desc]
dialect = "openai-chat"
base_url = %q
api_key = "k-d"

[providers.lossy_p]
dialect = "openai-chat"
base_url = %q
api_key = "k-t"
compatibility = "lossy"

[[models]]
name = "vision-desc"
provider = "desc"
model = "desc-m"

[[models]]
name = "text-m"
provider = "lossy_p"
model = "m"
vision_fallback = "always"
`, descSrv.URL+"/v1", target.URL+"/v1"))

	srv := New(cfg)
	body := fmt.Sprintf(`{
		"model":"text-m",
		"messages":[{
			"role":"user",
			"content":[
				{"type":"image_url","image_url":{"url":"data:image/png;base64,%s"}},
				{"type":"image_url","image_url":{"url":"data:image/gif;base64,%s"}},
				{"type":"image_url","image_url":{"url":"data:image/webp;base64,%s"}}
			]
		}]
	}`, testPNG1B64, testPNG2B64, testPNG3B64)
	rec := doJSONPost(t, srv, "/v1/chat/completions", body, nil)
	if rec.Code != 400 {
		t.Fatalf("expected 400 when exceeding max_images, got %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "max_images") {
		t.Fatalf("expected clear max_images error, got: %s", rec.Body.String())
	}
	if descCalls.Load() != 0 || targetCalls.Load() != 0 {
		t.Fatalf("neither descriptor (%d) nor target (%d) should be called when max_images exceeded", descCalls.Load(), targetCalls.Load())
	}
}

func TestVisionFallbackDynamicDescriptorModelAndStreamingLossHeader(t *testing.T) {
	descSrv, _ := newMockDescriptor(t, func(_, _ string) (int, string) {
		return 200, "streamed image description"
	})

	streamTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		_, _ = w.Write([]byte("data: {\"id\":\"chatcmpl-s\",\"object\":\"chat.completion.chunk\",\"created\":1700000000,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
	}))
	defer streamTarget.Close()

	cfg := loadTestConfig(t, fmt.Sprintf(`
[server]
auth_mode = "none"
allow_dynamic_routes = true

[vision_fallback]
descriptor_model = "desc_p/dynamic-vision-id"

[providers.desc_p]
dialect = "openai-chat"
base_url = %q
api_key = "k-d"

[providers.lossy_p]
dialect = "openai-chat"
base_url = %q
api_key = "k-t"
compatibility = "lossy"

[[models]]
name = "text-m"
provider = "lossy_p"
model = "m"
vision_fallback = "always"
`, descSrv.URL+"/v1", streamTarget.URL+"/v1"))

	srv := New(cfg)
	body := fmt.Sprintf(`{"model":"text-m","stream":true,"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,%s"}}]}]}`, testPNG1B64)
	rec := doJSONPost(t, srv, "/v1/chat/completions", body, nil)
	if rec.Code != 200 {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if !hasVisionFallbackLoss(parseLossHeader(t, rec.Header())) {
		t.Fatalf("expected X-Model-Router-Loss on streaming response, got %q", rec.Header().Get("X-Model-Router-Loss"))
	}
	if !strings.Contains(rec.Body.String(), "data: [DONE]") {
		t.Fatalf("expected SSE body, got %s", rec.Body.String())
	}
}

func TestVisionFallbackConcurrencyNoImageAndAnthropicToolResult(t *testing.T) {
	var inFlight atomic.Int64
	var maxInFlight atomic.Int64
	descSrv, descCalls := newMockDescriptor(t, func(imgURL, _ string) (int, string) {
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
		inFlight.Add(-1)
		// Echo a deterministic label derived from the URL suffix for https URLs
		if strings.HasPrefix(imgURL, "https://") {
			if idx := strings.LastIndex(imgURL, "/"); idx >= 0 {
				return 200, "desc-" + imgURL[idx+1:]
			}
		}
		return 200, "desc-inline"
	})

	var lastBody []byte
	chatTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(okChatResponse("m", "ok")))
	}))
	defer chatTarget.Close()

	var lastAnthBody []byte
	anthTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastAnthBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(okAnthropicResponse("m", "ok")))
	}))
	defer anthTarget.Close()

	cfg := loadTestConfig(t, fmt.Sprintf(`
[server]
auth_mode = "none"

[vision_fallback]
descriptor_model = "vision-desc"
cache_size = 0
max_images = 8

[providers.desc]
dialect = "openai-chat"
base_url = %q
api_key = "k-d"

[providers.chat_p]
dialect = "openai-chat"
base_url = %q
api_key = "k-c"
compatibility = "lossy"

[providers.anth_p]
dialect = "anthropic"
base_url = %q
api_key = "k-a"
compatibility = "lossy"

[[models]]
name = "vision-desc"
provider = "desc"
model = "desc-m"

[[models]]
name = "chat-m"
provider = "chat_p"
model = "m"
vision_fallback = "always"

[[models]]
name = "anth-m"
provider = "anth_p"
model = "m"
vision_fallback = "always"
`, descSrv.URL+"/v1", chatTarget.URL+"/v1", anthTarget.URL))

	srv := New(cfg)

	// 1. Text-only request on vision_fallback = "always" -> zero descriptor calls, byte-identical, no loss header
	textOnly := `{ "model" : "chat-m" , "messages" : [ { "role" : "user" , "content" : "hello world" } ] }`
	rec := doJSONPost(t, srv, "/v1/chat/completions", textOnly, nil)
	if rec.Code != 200 || descCalls.Load() != 0 || rec.Header().Get("X-Model-Router-Loss") != "" {
		t.Fatalf("text-only should bypass vision fallback: code=%d calls=%d hdr=%q", rec.Code, descCalls.Load(), rec.Header().Get("X-Model-Router-Loss"))
	}

	// 2. 6 images in one request -> bounded concurrency <= 4 and exact order preserved
	var parts []string
	for i := 1; i <= 6; i++ {
		parts = append(parts, fmt.Sprintf(`{"type":"image_url","image_url":{"url":"https://ssrf.example.invalid/img%d"}}`, i))
	}
	multiBody := fmt.Sprintf(`{"model":"chat-m","messages":[{"role":"user","content":[%s]}]}`, strings.Join(parts, ","))
	rec = doJSONPost(t, srv, "/v1/chat/completions", multiBody, nil)
	if rec.Code != 200 {
		t.Fatalf("multi-image status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if maxInFlight.Load() > visionFallbackMaxConcurrency {
		t.Fatalf("concurrency exceeded semaphore: maxInFlight=%d > %d", maxInFlight.Load(), visionFallbackMaxConcurrency)
	}
	var parsed struct {
		Messages []struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(lastBody, &parsed); err != nil {
		t.Fatalf("unmarshal multi-image body: %v", err)
	}
	for i := 1; i <= 6; i++ {
		want := fmt.Sprintf("[Image Description: desc-img%d]", i)
		if got := parsed.Messages[0].Content[i-1].Text; got != want {
			t.Fatalf("image[%d] = %q, want %q", i-1, got, want)
		}
	}

	// 3. Anthropic nested tool_result.content[] image block
	anthTR := fmt.Sprintf(`{
		"model":"anth-m",
		"max_tokens":64,
		"messages":[{
			"role":"user",
			"content":[{
				"type":"tool_result",
				"tool_use_id":"toolu_1",
				"content":[
					{"type":"text","text":"screenshot:"},
					{"type":"image","source":{"type":"base64","media_type":"image/png","data":"%s"}}
				]
			}]
		}]
	}`, testPNG1B64)
	rec = doJSONPost(t, srv, "/v1/messages", anthTR, nil)
	if rec.Code != 200 {
		t.Fatalf("anthropic tool_result status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(string(lastAnthBody), "[Image Description: desc-inline]") || strings.Contains(string(lastAnthBody), `"type":"image"`) {
		t.Fatalf("expected nested tool_result image to be replaced, got: %s", string(lastAnthBody))
	}
}
