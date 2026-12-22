package server

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/arhammahajan/router/internal/config"
)

// routeOf returns a routed public name and upstream ID for a provider.
func routeOf(t *testing.T, cfg *config.Config, prov string) (public, upstream string) {
	t.Helper()
	for i := range cfg.Models {
		if cfg.Models[i].Provider == prov {
			cfg.Models[i].Upstream = "up/" + prov // differs from the public name
			return cfg.Models[i].Name, cfg.Models[i].Upstream
		}
	}
	t.Fatalf("no model for %s", prov)
	return "", ""
}

func do(t *testing.T, method, url, contentType string, body io.Reader, headers map[string]string) (int, http.Header, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, url, body)
	if err != nil {
		t.Fatal(err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, data
}

func TestModelEndpointsRelay(t *testing.T) {
	cfg := nativeCfg(t)
	chat, chatUp := routeOf(t, cfg, "chatup")
	resp, _ := routeOf(t, cfg, "respup")
	gem, gemUp := routeOf(t, cfg, "gemup")
	h := newNativeHarness(t, cfg)
	h.handler = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		w.WriteHeader(201)
		_, _ = w.Write([]byte{0xff, 0xfb, 0x00, 0x01})
	}
	cases := []struct{ path, model, wantPath string }{
		{"/v1/embeddings", chat, "/embeddings"},
		{"/embeddings", chat, "/embeddings"},
		{"/v1/completions", chat, "/completions"},
		{"/v1/images/generations", chat, "/images/generations"},
		{"/v1/audio/speech", chat, "/audio/speech"},
		{"/v1/moderations", chat, "/moderations"},
		{"/v1/rerank", chat, "/rerank"},
		{"/v1/responses/compact", resp, "/responses/compact"},
		{"/v1beta/interactions", gem, "/v1beta/interactions"},
	}
	for _, tc := range cases {
		status, hdr, data := postNative(t, h.router.URL+tc.path, `{"model":"`+tc.model+`","n":12345678901234567890}`, nil)
		if status != 201 || hdr.Get("Content-Type") != "audio/mpeg" || !bytes.Equal(data, []byte{0xff, 0xfb, 0x00, 0x01}) {
			t.Errorf("%s: %d %s %x", tc.path, status, hdr.Get("Content-Type"), data)
		}
		if h.lastPath != tc.wantPath {
			t.Errorf("%s went to %s, want %s", tc.path, h.lastPath, tc.wantPath)
		}
		if body := string(h.lastBody); !strings.Contains(body, `"model":"up/`) || !strings.Contains(body, "12345678901234567890") {
			t.Errorf("%s sent %s", tc.path, body)
		}
	}
	if status, _, data := postNative(t, h.router.URL+"/v1/embeddings", `{"model":"`+gem+`","input":"x"}`, nil); status != 400 || !strings.Contains(string(data), "does not offer this API") {
		t.Errorf("embeddings on a Gemini provider: %d %s", status, data)
	}
	if status, _, _ := postNative(t, h.router.URL+"/v1/embeddings", `{"input":"x"}`, nil); status != 400 {
		t.Errorf("missing model: %d", status)
	}
	_, _ = chatUp, gemUp
}

func TestMultipartModelRewrite(t *testing.T) {
	cfg := nativeCfg(t)
	model, upstream := routeOf(t, cfg, "chatup")
	h := newNativeHarness(t, cfg)
	audio := []byte("RIFF\r\n--not-a-boundary\x00\xff")
	var form bytes.Buffer
	mw := multipart.NewWriter(&form)
	file, _ := mw.CreateFormFile("file", "a.wav")
	_, _ = file.Write(audio)
	_ = mw.WriteField("model", model)
	_ = mw.WriteField("language", "en")
	_ = mw.Close()
	status, _, data := do(t, "POST", h.router.URL+"/v1/audio/transcriptions", mw.FormDataContentType(), &form, nil)
	if status != 200 {
		t.Fatalf("%d %s", status, data)
	}
	boundary, ok := multipartBoundary(h.lastHdr.Get("Content-Type"))
	if !ok {
		t.Fatalf("content type %q", h.lastHdr.Get("Content-Type"))
	}
	got, err := multipart.NewReader(bytes.NewReader(h.lastBody), boundary).ReadForm(1 << 20)
	if err != nil {
		t.Fatal(err)
	}
	if got.Value["model"][0] != upstream || got.Value["language"][0] != "en" {
		t.Errorf("fields %v", got.Value)
	}
	f, _ := got.File["file"][0].Open()
	if sent, _ := io.ReadAll(f); !bytes.Equal(sent, audio) || got.File["file"][0].Filename != "a.wav" {
		t.Errorf("file changed: %q", sent)
	}
}

func TestGeminiModelMethodsRelay(t *testing.T) {
	cfg := nativeCfg(t)
	model, _ := routeOf(t, cfg, "gemup")
	chat, _ := routeOf(t, cfg, "chatup")
	h := newNativeHarness(t, cfg)
	name := "models/" + model
	cases := map[string]string{
		"embedContent":           `{"model":"` + name + `","content":{"parts":[{"text":"` + name + `"}]}}`,
		"batchEmbedContents":     `{"requests":[{"model":"` + name + `"},{"model":"` + name + `"}]}`,
		"batchGenerateContent":   `{"batch":{"model":"` + name + `","inputConfig":{"requests":{"requests":[{"request":{"model":"` + name + `"}}]}}}}`,
		"asyncBatchEmbedContent": `{"batch":{"model":"` + name + `"}}`,
		"predict":                `{"instances":[{"prompt":"x"}]}`,
		"predictLongRunning":     `{"instances":[{"prompt":"x"}]}`,
		"generateAnswer":         `{"contents":[]}`,
	}
	for method, body := range cases {
		status, _, data := postNative(t, h.router.URL+"/v1beta/models/"+model+":"+method+"?key=client", body, nil)
		if status != 200 || h.lastPath != "/v1beta/models/up/gemup:"+method || h.lastRaw != "" {
			t.Errorf("%s: %d %s to %s?%s", method, status, data, h.lastPath, h.lastRaw)
		}
		sent := string(h.lastBody)
		if strings.Contains(sent, `"model":"`+name) || strings.Count(sent, `"model":"models/up/gemup"`) != strings.Count(body, `"model":`) {
			t.Errorf("%s sent %s", method, sent)
		}
		if method == "embedContent" && !strings.Contains(sent, `"text":"`+name+`"`) {
			t.Errorf("content was rewritten: %s", sent)
		}
	}
	if status, _, _ := postNative(t, h.router.URL+"/v1beta/models/"+chat+":embedContent", `{}`, nil); status != 400 {
		t.Errorf("embedContent on a Chat provider: %d", status)
	}
}

func TestAccountResources(t *testing.T) {
	cfg := nativeCfg(t)
	claude, claudeUp := routeOf(t, cfg, "anthup")
	for _, name := range []string{"chatup", "anthup", "gemup"} {
		cfg.Providers[name].AccountAPIs = true
	}
	h := newNativeHarness(t, cfg)
	anthropic := map[string]string{"anthropic-version": "2023-06-01"}
	cases := []struct {
		method, path string
		headers      map[string]string
		wantPath     string
		wantQuery    string
		wantAuth     string // header carrying the upstream secret
		secret       string
	}{
		{"GET", "/v1/files?limit=2", nil, "/files", "limit=2", "Authorization", "Bearer chat-secret"},
		{"DELETE", "/v1/files/file-1", nil, "/files/file-1", "", "Authorization", "Bearer chat-secret"},
		{"GET", "/v1/files/file-1/content", nil, "/files/file-1/content", "", "Authorization", "Bearer chat-secret"},
		{"GET", "/v1/responses/resp_1/input_items", nil, "/responses/resp_1/input_items", "", "Authorization", "Bearer chat-secret"},
		{"GET", "/v1/files", anthropic, "/v1/files", "", "X-Api-Key", "anth-secret"},
		{"GET", "/v1/messages/batches/b1/results", nil, "/v1/messages/batches/b1/results", "", "X-Api-Key", "anth-secret"},
		{"GET", "/v1beta/files/abc?key=client", nil, "/v1beta/files/abc", "", "X-Goog-Api-Key", "gem-secret"},
		{"GET", "/v1beta/interactions/i1?include_input=true", nil, "/v1beta/interactions/i1", "include_input=true", "X-Goog-Api-Key", "gem-secret"},
		{"GET", "/v1beta/models/veo/operations/op1", nil, "/v1beta/models/veo/operations/op1", "", "X-Goog-Api-Key", "gem-secret"},
	}
	for _, tc := range cases {
		status, _, data := do(t, tc.method, h.router.URL+tc.path, "", nil, tc.headers)
		if status != 200 || h.lastPath != tc.wantPath || h.lastRaw != tc.wantQuery || h.lastHdr.Get(tc.wantAuth) != tc.secret {
			t.Errorf("%s %s: %d %s; upstream %s?%s auth %q", tc.method, tc.path, status, data, h.lastPath, h.lastRaw, h.lastHdr.Get(tc.wantAuth))
		}
	}

	status, _, data := postNative(t, h.router.URL+"/v1/messages/batches",
		`{"requests":[{"custom_id":"a","params":{"model":"`+claude+`"}},{"custom_id":"b","params":{"model":"claude-raw"}}]}`, nil)
	if status != 200 || !strings.Contains(string(h.lastBody), claudeUp) || !strings.Contains(string(h.lastBody), "claude-raw") {
		t.Errorf("batch create: %d %s sent %s", status, data, h.lastBody)
	}

	// Uploads stream through unchanged, with their protocol headers.
	upload := strings.Repeat("\x00binary\xff", 5000)
	status, _, _ = do(t, "POST", h.router.URL+"/upload/v1beta/files?upload_id=u1", "video/mp4", strings.NewReader(upload),
		map[string]string{"X-Goog-Upload-Command": "upload, finalize"})
	if status != 200 || h.lastPath != "/upload/v1beta/files" || h.lastRaw != "upload_id=u1" || string(h.lastBody) != upload ||
		h.lastHdr.Get("Content-Type") != "video/mp4" || h.lastHdr.Get("X-Goog-Upload-Command") == "" {
		t.Errorf("upload: %d to %s?%s, %d bytes, %v", status, h.lastPath, h.lastRaw, len(h.lastBody), h.lastHdr)
	}

	calls := h.calls
	for _, bad := range []string{"/v1/files/%2e%2e%2forganization", "/v1/files/a%2Fb", "/v1/files/a%5Cb"} {
		if status, _, _ := do(t, "GET", h.router.URL+bad, "", nil, nil); status != 404 {
			t.Errorf("%s: %d", bad, status)
		}
	}
	if h.calls != calls {
		t.Error("an unlisted path reached the upstream")
	}
}

func TestAccountProviderChoice(t *testing.T) {
	cfg := nativeCfg(t)
	h := newNativeHarness(t, cfg)
	get := func(headers map[string]string) (int, string) {
		status, _, data := do(t, "GET", h.router.URL+"/v1/files", "", nil, headers)
		return status, string(data)
	}
	if status, body := get(nil); status != 404 || !strings.Contains(body, "account_apis = true") {
		t.Errorf("nobody opted in: %d %s", status, body)
	}
	if status, _ := get(map[string]string{ProviderHeader: "chatup"}); status != 404 {
		t.Errorf("a named provider without opt-in: %d", status)
	}
	if h.calls != 0 {
		t.Error("a refused call reached the upstream")
	}

	cfg = nativeCfg(t)
	cfg.Providers["chatup"].AccountAPIs, cfg.Providers["respup"].AccountAPIs = true, true
	h = newNativeHarness(t, cfg)
	if status, body := get(nil); status != 400 || !strings.Contains(body, ProviderHeader) {
		t.Errorf("ambiguous: %d %s", status, body)
	}
	if status, _ := get(map[string]string{ProviderHeader: "respup"}); status != 200 || h.lastHdr.Get("Authorization") != "Bearer resp-secret" || h.lastHdr.Get(ProviderHeader) != "" {
		t.Errorf("named provider: %d %v", status, h.lastHdr)
	}
	model, _ := routeOf(t, nativeCfg(t), "respup")
	if status, _, _ := postNative(t, h.router.URL+"/v1/videos", `{"model":"`+model+`"}`, nil); status != 200 || h.lastHdr.Get("Authorization") != "Bearer resp-secret" {
		t.Errorf("provider from model: %d", status)
	}
}

func TestVertexIngress(t *testing.T) {
	cfg := nativeCfg(t)
	gem, _ := routeOf(t, cfg, "gemup")
	claude, claudeUp := routeOf(t, cfg, "anthup")
	h := newNativeHarness(t, cfg)
	google := "/v1/projects/p/locations/global/publishers/google/models/" + gem
	body := `{"contents":[{"role":"user","parts":[{"text":"Hi"}]}]}`
	if status, _, data := postNative(t, h.router.URL+google+":generateContent", body, nil); status != 200 || h.lastPath != "/v1beta/models/up/gemup:generateContent" {
		t.Errorf("generateContent: %d %s to %s", status, data, h.lastPath)
	}
	if status, _, _ := postNative(t, h.router.URL+strings.Replace(google, "/v1/", "/v1beta1/", 1)+":embedContent", `{}`, nil); status != 200 || !strings.HasSuffix(h.lastPath, ":embedContent") {
		t.Errorf("v1beta1 embedContent: %d to %s", status, h.lastPath)
	}
	status, _, data := postNative(t, h.router.URL+"/v1/projects/p/locations/global/publishers/anthropic/models/"+claude+":streamRawPredict",
		`{"anthropic_version":"vertex-2023-10-16","anthropic_beta":["b1","b2"],"max_tokens":5,"messages":[{"role":"user","content":"Hi"}]}`, nil)
	var sent map[string]any
	_ = json.Unmarshal(h.lastBody, &sent)
	if status != 200 || h.lastPath != "/v1/messages" || sent["model"] != claudeUp || sent["stream"] != true || sent["anthropic_version"] != nil ||
		h.lastHdr.Get("Anthropic-Beta") != "b1,b2" || h.lastHdr.Get("Anthropic-Version") == "" {
		t.Errorf("streamRawPredict: %d %s to %s sent %s with %v", status, data, h.lastPath, h.lastBody, h.lastHdr)
	}
}

func TestVertexUpstream(t *testing.T) {
	cfg := nativeCfg(t)
	gem, _ := routeOf(t, cfg, "gemup")
	h := newNativeHarness(t, cfg)
	yes := true
	cfg.Providers["gemup"].CountTokens = &yes
	cfg.Providers["gemup"].BaseURL = h.upstream.URL + "/v1/projects/p/locations/l/publishers/google"
	srv := New(cfg)
	h.handler = func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, `{"totalTokens":3}`) }
	h.router.Config.Handler = srv.Handler()
	status, _, data := postNative(t, h.router.URL+"/v1/messages/count_tokens",
		`{"model":"`+gem+`","system":"S","messages":[{"role":"user","content":"Hi"}]}`, nil)
	if status != 200 || h.lastPath != "/v1/projects/p/locations/l/publishers/google/models/up/gemup:countTokens" {
		t.Fatalf("%d %s to %s", status, data, h.lastPath)
	}
	if body := string(h.lastBody); strings.Contains(body, "generateContentRequest") || !strings.Contains(body, "systemInstruction") {
		t.Errorf("Vertex counts the bare request, sent %s", body)
	}
}

func TestModelDiscoveryShapes(t *testing.T) {
	cfg := nativeCfg(t)
	name, _ := routeOf(t, cfg, "gemup")
	h := newNativeHarness(t, cfg)
	get := func(path string, headers map[string]string) (int, map[string]any) {
		status, _, data := do(t, "GET", h.router.URL+path, "", nil, headers)
		var out map[string]any
		_ = json.Unmarshal(data, &out)
		return status, out
	}
	google, anthropic := map[string]string{"X-Goog-Api-Key": "k"}, map[string]string{"Anthropic-Version": "2023-06-01"}
	for _, path := range []string{"/v1/models", "/models"} {
		if _, out := get(path, nil); out["object"] != "list" || out["has_more"] != nil {
			t.Errorf("%s OpenAI: %v", path, out)
		}
		if _, out := get(path, anthropic); out["has_more"] != false || out["data"].([]any)[0].(map[string]any)["type"] != "model" {
			t.Errorf("%s Anthropic: %v", path, out)
		}
		if _, out := get(path, google); out["models"] == nil {
			t.Errorf("%s Gemini: %v", path, out)
		}
		one := path + "/" + name
		if status, out := get(one, nil); status != 200 || out["id"] != name || out["object"] != "model" {
			t.Errorf("%s OpenAI: %v", one, out)
		}
		if status, out := get(one, google); status != 200 || out["name"] != "models/"+name {
			t.Errorf("%s Gemini: %v", one, out)
		}
		if status, _ := get(path+"/absent", nil); status != 404 {
			t.Errorf("absent model: %d", status)
		}
	}
}

// TestWebSocketRelay drives the handshake and one round trip by hand.
func TestWebSocketRelay(t *testing.T) {
	cfg := nativeCfg(t)
	model, _ := routeOf(t, cfg, "chatup")
	cfg.Providers["gemup"].AccountAPIs = true
	h := newNativeHarness(t, cfg)
	h.handler = func(w http.ResponseWriter, r *http.Request) {
		conn, buf, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		_, _ = conn.Write([]byte("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n"))
		line, _ := buf.ReadString('\n')
		_, _ = conn.Write([]byte("echo " + line))
	}
	dial := func(path, extra string) (string, string) {
		conn, err := net.DialTimeout("tcp", strings.TrimPrefix(h.router.URL, "http://"), 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		_, _ = conn.Write([]byte("GET " + path + " HTTP/1.1\r\nHost: r\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Key: a2V5\r\nSec-WebSocket-Version: 13\r\n" + extra + "\r\n"))
		reader := bufio.NewReader(conn)
		status, _ := reader.ReadString('\n')
		for {
			line, err := reader.ReadString('\n')
			if err != nil || line == "\r\n" {
				break
			}
		}
		if !strings.Contains(status, " 101 ") {
			return status, ""
		}
		_, _ = conn.Write([]byte("frame\n"))
		echo, _ := reader.ReadString('\n')
		return status, echo
	}
	status, echo := dial("/v1/realtime?model="+model, "Sec-WebSocket-Protocol: realtime, openai-insecure-api-key.clientkey\r\n")
	if echo != "echo frame\n" || h.lastPath != "/realtime" || h.lastRaw != "model=up%2Fchatup" {
		t.Errorf("realtime: %q %q to %s?%s", status, echo, h.lastPath, h.lastRaw)
	}
	if h.lastHdr.Get("Authorization") != "Bearer chat-secret" || h.lastHdr.Get("Sec-Websocket-Protocol") != "realtime" {
		t.Errorf("realtime headers %v", h.lastHdr)
	}
	live := "/ws/google.ai.generativelanguage.v1beta.GenerativeService.BidiGenerateContent"
	if status, echo = dial(live+"?key=client", ""); echo != "echo frame\n" || h.lastPath != live || h.lastRaw != "" || h.lastHdr.Get("X-Goog-Api-Key") != "gem-secret" {
		t.Errorf("live: %q %q to %s?%s %v", status, echo, h.lastPath, h.lastRaw, h.lastHdr)
	}
	if status, _ = dial("/ws/other.Service", ""); !strings.Contains(status, " 404 ") {
		t.Errorf("unlisted service: %q", status)
	}
}

func TestRelayRetriesAndErrors(t *testing.T) {
	cfg := nativeCfg(t)
	model, _ := routeOf(t, cfg, "chatup")
	cfg.Retry.MaxAttempts, cfg.Retry.BackoffBase, cfg.Retry.BackoffMax, cfg.Retry.Statuses = 2, 0.001, 0.001, []int{503}
	h := newNativeHarness(t, cfg)
	h.handler = func(w http.ResponseWriter, r *http.Request) {
		if h.calls == 1 {
			http.Error(w, "busy", 503)
			return
		}
		http.Error(w, `{"error":{"message":"input too long"}}`, 400)
	}
	status, _, data := postNative(t, h.router.URL+"/v1/embeddings", `{"model":"`+model+`","input":"x"}`, nil)
	if status != 400 || !strings.Contains(string(data), "input too long") || h.calls != 2 {
		t.Errorf("%d %s after %d calls", status, data, h.calls)
	}
}
