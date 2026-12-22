package server

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/arhammahajan/router/internal/capability"
	"github.com/arhammahajan/router/internal/config"
)

type codeAssistFixture struct {
	Method  string            `json:"method"`
	Path    string            `json:"path"`
	Headers map[string]string `json:"headers"`
	Body    json.RawMessage   `json:"body"`
}

func loadCodeAssistFixture(t *testing.T, name string) codeAssistFixture {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "codeassist", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	var f codeAssistFixture
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatalf("parse fixture %s: %v", name, err)
	}
	return f
}

func codeAssistCfg(t *testing.T, authMode string, apiKeys []string) *config.Config {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "router.toml")
	var keyLines strings.Builder
	for i, k := range apiKeys {
		if i > 0 {
			keyLines.WriteString(", ")
		}
		b, _ := json.Marshal(k)
		keyLines.Write(b)
	}
	body := `
[server]
auth_mode = "` + authMode + `"
api_keys = [` + keyLines.String() + `]
allow_dynamic_routes = true
max_generations = 8

[retry]
max_attempts = 1

[providers.gemup]
dialect = "gemini"
base_url = "http://127.0.0.1:9"
api_key = "gem-secret"
count_tokens = true
session_header = "x-up-session"

[providers.chatup]
dialect = "openai-chat"
base_url = "http://127.0.0.1:9"
api_key = "chat-secret"
compatibility = "lossy"
session_header = "x-up-session"

[providers.respup]
dialect = "openai-responses"
base_url = "http://127.0.0.1:9"
api_key = "resp-secret"
compatibility = "lossy"
session_header = "x-up-session"

[providers.anthup]
dialect = "anthropic"
base_url = "http://127.0.0.1:9"
api_key = "anth-secret"
compatibility = "lossy"
session_header = "x-up-session"

[[models]]
name = "router-alpha"
provider = "gemup"
model = "gemini-2.5-pro"

[[models]]
name = "router-chat"
provider = "chatup"
model = "gpt-4o-mini"

[[models]]
name = "router-resp"
provider = "respup"
model = "gpt-4.1"

[[models]]
name = "router-anth"
provider = "anthup"
model = "claude-sonnet-4-5"

[[models]]
name = "literal-high"
provider = "gemup"
model = "literal-high-up"

[[models]]
name = "team/ns:model#1"
provider = "gemup"
model = "team-ns-up"
`
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(p)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func rewriteFixtureModel(t *testing.T, body json.RawMessage, model string) string {
	t.Helper()
	var env map[string]json.RawMessage
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatal(err)
	}
	mb, _ := json.Marshal(model)
	env["model"] = mb
	out, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func TestCodeAssistFixturesAcrossUpstreams(t *testing.T) {
	fixtures := []string{"stream_text.json", "stream_tool_result.json"}

	for _, fname := range fixtures {
		fix := loadCodeAssistFixture(t, fname)

		t.Run(fname+"/native_gemini", func(t *testing.T) {
			h := newNativeHarness(t, codeAssistCfg(t, "none", nil))
			h.handler = func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"hello\"}]},\"finishReason\":\"STOP\"}]}\n\n")
			}
			status, _, data := postNative(t, h.router.URL+fix.Path, string(fix.Body), fix.Headers)
			if status != 200 {
				t.Fatalf("status=%d body=%s", status, data)
			}
			h.mu.Lock()
			defer h.mu.Unlock()
			if h.lastPath != "/v1beta/models/gemini-2.5-pro:streamGenerateContent" {
				t.Fatalf("upstream path=%q", h.lastPath)
			}
			if h.lastRaw != "alt=sse" {
				t.Fatalf("upstream query=%q, want alt=sse", h.lastRaw)
			}
			var wire map[string]any
			if err := json.Unmarshal(h.lastBody, &wire); err != nil {
				t.Fatalf("unmarshal upstream body: %v", err)
			}
			for _, removed := range []string{"labels", "sessionId", "session_id", "model"} {
				if _, has := wire[removed]; has {
					t.Fatalf("upstream body still contains %q: %s", removed, h.lastBody)
				}
			}
			gc, _ := wire["generationConfig"].(map[string]any)
			tc, _ := gc["thinkingConfig"].(map[string]any)
			if tc == nil {
				t.Fatalf("expected thinkingConfig with includeThoughts:true, got %s", h.lastBody)
			}
			if _, hasBudget := tc["thinkingBudget"]; hasBudget {
				t.Fatalf("antigravity thinkingBudget must be stripped: %s", h.lastBody)
			}
			if tc["includeThoughts"] != true {
				t.Fatalf("includeThoughts:true must be preserved: %s", h.lastBody)
			}
			contents, _ := wire["contents"].([]any)
			if fname == "stream_tool_result.json" {
				if len(contents) != 3 {
					t.Fatalf("expected 3 content turns, got %d", len(contents))
				}
				turn2, _ := contents[2].(map[string]any)
				if turn2["role"] != "user" {
					t.Fatalf("functionResponse turn role=%v, want user", turn2["role"])
				}
			}
			if gotSess := h.lastHdr.Get("X-Up-Session"); gotSess == "" {
				t.Fatalf("expected derived cascade_id session header, got empty")
			}
		})

		t.Run(fname+"/chat_upstream", func(t *testing.T) {
			h := newNativeHarness(t, codeAssistCfg(t, "none", nil))
			h.handler = func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"gpt-4o-mini\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"},\"finish_reason\":null}]}\n\n")
				_, _ = io.WriteString(w, "data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"gpt-4o-mini\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":2,\"total_tokens\":7}}\n\n")
				_, _ = io.WriteString(w, "data: [DONE]\n\n")
			}
			body := rewriteFixtureModel(t, fix.Body, "router-chat")
			status, _, data := postNative(t, h.router.URL+fix.Path, body, fix.Headers)
			if status != 200 {
				t.Fatalf("status=%d body=%s", status, data)
			}
			h.mu.Lock()
			defer h.mu.Unlock()
			if h.lastPath != "/chat/completions" {
				t.Fatalf("upstream path=%q", h.lastPath)
			}
			var wire map[string]any
			if err := json.Unmarshal(h.lastBody, &wire); err != nil {
				t.Fatal(err)
			}
			if wire["model"] != "gpt-4o-mini" || wire["stream"] != true {
				t.Fatalf("unexpected chat upstream body: %s", h.lastBody)
			}
			if msgs, _ := wire["messages"].([]any); len(msgs) < 2 {
				t.Fatalf("expected system+user messages, got %s", h.lastBody)
			}
			if fname == "stream_tool_result.json" {
				if !strings.Contains(string(h.lastBody), `"role":"tool"`) || !strings.Contains(string(h.lastBody), `"tool_call_id":"call_mock1"`) {
					t.Fatalf("expected translated tool message in chat body: %s", h.lastBody)
				}
			}
		})

		t.Run(fname+"/responses_upstream", func(t *testing.T) {
			h := newNativeHarness(t, codeAssistCfg(t, "none", nil))
			h.handler = func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, grResponsesSSEText(9, "resp_ca_1"))
			}
			body := rewriteFixtureModel(t, fix.Body, "router-resp")
			status, _, data := postNative(t, h.router.URL+fix.Path, body, fix.Headers)
			if status != 200 {
				t.Fatalf("status=%d body=%s", status, data)
			}
			h.mu.Lock()
			defer h.mu.Unlock()
			if h.lastPath != "/responses" {
				t.Fatalf("upstream path=%q", h.lastPath)
			}
			var wire map[string]any
			if err := json.Unmarshal(h.lastBody, &wire); err != nil {
				t.Fatal(err)
			}
			if wire["model"] != "gpt-4.1" || wire["stream"] != true {
				t.Fatalf("unexpected responses upstream body: %s", h.lastBody)
			}
			if fname == "stream_tool_result.json" {
				if !strings.Contains(string(h.lastBody), `"type":"function_call_output"`) || !strings.Contains(string(h.lastBody), `"call_id":"call_mock1"`) {
					t.Fatalf("expected function_call_output in responses body: %s", h.lastBody)
				}
			}
		})

		t.Run(fname+"/anthropic_upstream", func(t *testing.T) {
			h := newNativeHarness(t, codeAssistCfg(t, "none", nil))
			h.handler = func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-sonnet-4-5\",\"content\":[],\"stop_reason\":null,\"usage\":{\"input_tokens\":5,\"output_tokens\":0}}}\n\n")
				_, _ = io.WriteString(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
				_, _ = io.WriteString(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\n")
				_, _ = io.WriteString(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
				_, _ = io.WriteString(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\n")
				_, _ = io.WriteString(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			}
			body := rewriteFixtureModel(t, fix.Body, "router-anth")
			status, _, data := postNative(t, h.router.URL+fix.Path, body, fix.Headers)
			if status != 200 {
				t.Fatalf("status=%d body=%s", status, data)
			}
			h.mu.Lock()
			defer h.mu.Unlock()
			if h.lastPath != "/v1/messages" {
				t.Fatalf("upstream path=%q", h.lastPath)
			}
			var wire map[string]any
			if err := json.Unmarshal(h.lastBody, &wire); err != nil {
				t.Fatal(err)
			}
			if wire["model"] != "claude-sonnet-4-5" || wire["stream"] != true {
				t.Fatalf("unexpected anthropic upstream body: %s", h.lastBody)
			}
			if fname == "stream_tool_result.json" {
				if !strings.Contains(string(h.lastBody), `"type":"tool_result"`) || !strings.Contains(string(h.lastBody), `"tool_use_id":"call_mock1"`) {
					t.Fatalf("expected tool_result in anthropic body: %s", h.lastBody)
				}
			}
		})
	}
}

type failOnReadBody struct {
	readCalled bool
}

func (f *failOnReadBody) Read(_ []byte) (int, error) {
	f.readCalled = true
	return 0, errors.New("body must not be read before auth")
}

func TestCodeAssistAuthMatrix(t *testing.T) {
	const (
		validKey      = "sk-router-valid-1234"
		slashKey      = "sk/slash:key"
		googleOAuth   = "ya29.google-oauth-do-not-trust"
		minimalReqStr = `{"model":"router-alpha","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`
	)

	t.Run("required_mode", func(t *testing.T) {
		h := newNativeHarness(t, codeAssistCfg(t, "required", []string{validKey, slashKey}))
		h.handler = func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"ok"}]}}]}`))
		}

		cases := []struct {
			name    string
			method  string
			path    string
			headers map[string]string
			want    int
		}{
			{
				name:    "valid_path_key_ignores_google_oauth_header",
				method:  http.MethodPost,
				path:    "/ca/" + validKey + "/v1internal:generateContent",
				headers: map[string]string{"Authorization": "Bearer " + googleOAuth},
				want:    200,
			},
			{
				name:    "percent_encoded_path_key_decoded_once",
				method:  http.MethodPost,
				path:    "/ca/sk%2Fslash:key/v1internal:generateContent",
				headers: map[string]string{"Authorization": "Bearer " + googleOAuth},
				want:    200,
			},
			{
				name:    "double_encoded_path_key_not_double_decoded",
				method:  http.MethodPost,
				path:    "/ca/sk%252Fslash:key/v1internal:generateContent",
				headers: map[string]string{"Authorization": "Bearer " + googleOAuth},
				want:    401,
			},
			{
				name:    "wrong_path_key_rejected_even_with_valid_header",
				method:  http.MethodPost,
				path:    "/ca/wrong-key/v1internal:generateContent",
				headers: map[string]string{"X-Api-Key": validKey, "Authorization": "Bearer " + validKey},
				want:    401,
			},
			{
				name:    "no_path_key_valid_header_alongside_google_oauth",
				method:  http.MethodPost,
				path:    "/v1internal:generateContent",
				headers: map[string]string{"Authorization": "Bearer " + googleOAuth, "X-Api-Key": validKey},
				want:    200,
			},
			{
				name:    "no_path_key_valid_bearer",
				method:  http.MethodPost,
				path:    "/v1internal:generateContent",
				headers: map[string]string{"Authorization": "Bearer " + validKey},
				want:    200,
			},
			{
				name:    "no_path_key_google_oauth_only_rejected",
				method:  http.MethodPost,
				path:    "/v1internal:generateContent",
				headers: map[string]string{"Authorization": "Bearer " + googleOAuth},
				want:    401,
			},
			{
				name:    "query_key_not_accepted",
				method:  http.MethodPost,
				path:    "/v1internal:generateContent?key=" + validKey,
				headers: nil,
				want:    401,
			},
			{
				name:    "unknown_method_requires_auth_first",
				method:  http.MethodPost,
				path:    "/v1internal:unknownMethod",
				headers: map[string]string{"Authorization": "Bearer " + googleOAuth},
				want:    401,
			},
			{
				name:    "unknown_method_after_auth_returns_404_gemini_shape",
				method:  http.MethodPost,
				path:    "/ca/" + validKey + "/v1internal:unknownMethod",
				headers: map[string]string{"Authorization": "Bearer " + googleOAuth},
				want:    404,
			},
			{
				name:    "non_post_returns_405",
				method:  http.MethodGet,
				path:    "/ca/" + validKey + "/v1internal:generateContent",
				headers: nil,
				want:    405,
			},
			{
				name:    "non_post_without_prefix_returns_405",
				method:  http.MethodGet,
				path:    "/v1internal:generateContent",
				headers: nil,
				want:    405,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				req, err := http.NewRequest(tc.method, h.router.URL+tc.path, strings.NewReader(minimalReqStr))
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Content-Type", "application/json")
				for k, v := range tc.headers {
					req.Header.Set(k, v)
				}
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				data, _ := io.ReadAll(resp.Body)
				if resp.StatusCode != tc.want {
					t.Fatalf("status=%d, want %d; body=%s", resp.StatusCode, tc.want, data)
				}
				if tc.want >= 400 {
					var payload map[string]any
					if err := json.Unmarshal(data, &payload); err != nil {
						t.Fatalf("error body not JSON: %s", data)
					}
					errObj, _ := payload["error"].(map[string]any)
					if errObj == nil || errObj["status"] == nil {
						t.Fatalf("expected google.rpc.Status shape, got %s", data)
					}
				}
			})
		}
	})

	t.Run("unauthenticated_does_not_read_body", func(t *testing.T) {
		srv := New(codeAssistCfg(t, "required", []string{validKey}))
		body := &failOnReadBody{}
		req := httptest.NewRequest(http.MethodPost, "/v1internal:generateContent", body)
		req.Header.Set("Authorization", "Bearer "+googleOAuth)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != 401 {
			t.Fatalf("status=%d, want 401", rec.Code)
		}
		if body.readCalled {
			t.Fatalf("body must not be read on unauthenticated request")
		}
	})

	t.Run("auth_none_accepts_all_and_strips_google_oauth_from_bearer_compat", func(t *testing.T) {
		cfg := codeAssistCfg(t, "none", nil)
		cfg.Server.BearerSessionCompat = true
		h := newNativeHarness(t, cfg)
		h.handler = func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"ok"}]}}]}`))
		}

		// Marked token that BearerSessionCompat would extract if Authorization were left intact.
		markedGoogleToken := "rtr_sess_google_oauth_secret_value_123"
		status, _, data := postNative(t, h.router.URL+"/v1internal:generateContent", minimalReqStr,
			map[string]string{"Authorization": "Bearer " + markedGoogleToken})
		if status != 200 {
			t.Fatalf("status=%d body=%s", status, data)
		}
		h.mu.Lock()
		gotSess := h.lastHdr.Get("X-Up-Session")
		gotAuth := h.lastHdr.Get("Authorization")
		h.mu.Unlock()
		if gotSess != "" {
			t.Fatalf("Google OAuth token leaked into bearer session compat: %q", gotSess)
		}
		if gotAuth != "" {
			t.Fatalf("unexpected upstream Authorization: %q", gotAuth)
		}

		// Path key is also accepted under auth_mode=none.
		status, _, data = postNative(t, h.router.URL+"/ca/any-path-key/v1internal:generateContent", minimalReqStr,
			map[string]string{"Authorization": "Bearer " + googleOAuth})
		if status != 200 {
			t.Fatalf("path key under auth_mode=none: status=%d body=%s", status, data)
		}
	})
}

func TestCodeAssistSecretIsolationLogsAndTelemetry(t *testing.T) {
	const (
		pathKey     = "sk-ca-secret-path-key-987654321"
		googleToken = "ya29.super-secret-google-oauth-token-0000"
	)

	var lastUpHdr http.Header
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastUpHdr = r.Header.Clone()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"ok\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":10,\"candidatesTokenCount\":4}}\n\n")
	}))
	defer up.Close()

	dbPath := filepath.Join(t.TempDir(), "telemetry.db")
	cfg := codeAssistCfg(t, "required", []string{pathKey})
	for _, prov := range cfg.Providers {
		prov.BaseURL = up.URL
	}
	cfg.Telemetry = &config.TelemetryConfig{
		DBPath:                  dbPath,
		RetentionDays:           90,
		SnapshotIntervalSeconds: 300,
		Currency:                "USD",
		KeyLabels: map[string]string{
			config.KeyFingerprint(pathKey): "ca-laptop",
		},
	}
	srv := New(cfg)
	defer srv.CloseTelemetry(context.Background())

	logBuf := captureLogOutput(t)

	// 1. Successful generation via /ca/{pathKey}/v1internal:streamGenerateContent?alt=sse
	body := `{"model":"router-alpha","userAgent":"antigravity","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`
	req := httptest.NewRequest(http.MethodPost, "/ca/"+pathKey+"/v1internal:streamGenerateContent?alt=sse", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+googleToken)
	req.Header.Set("User-Agent", "antigravity/cli/1.6.2")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 2. Unknown method via /ca/{pathKey}/v1internal:bogusMethod (triggers unsupported_endpoint log)
	req404 := httptest.NewRequest(http.MethodPost, "/ca/"+pathKey+"/v1internal:bogusMethod", strings.NewReader(`{}`))
	req404.Header.Set("Authorization", "Bearer "+googleToken)
	rec404 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec404, req404)
	if rec404.Code != 404 {
		t.Fatalf("unknown method status=%d, want 404", rec404.Code)
	}
	if strings.Contains(rec404.Body.String(), pathKey) || strings.Contains(rec404.Body.String(), googleToken) {
		t.Fatalf("404 body leaked secret: %s", rec404.Body.String())
	}

	// 3. Invalid /ca/ sub-path where the key matches an allowlisted log segment ("models")
	reqAllow := httptest.NewRequest(http.MethodPost, "/ca/models/notv1internal", strings.NewReader(`{}`))
	recAllow := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recAllow, reqAllow)
	if recAllow.Code != 404 {
		t.Fatalf("invalid /ca/ path status=%d, want 404", recAllow.Code)
	}
	if strings.Contains(logBuf.String(), "/ca/models/") {
		t.Fatalf("unsupported log leaked allowlisted key segment: %s", logBuf.String())
	}

	// 4. Header-key auth with Google token in Authorization (telemetry must fingerprint router key, not Google token)
	reqHdr := httptest.NewRequest(http.MethodPost, "/v1internal:generateContent", strings.NewReader(body))
	reqHdr.Header.Set("Authorization", "Bearer "+googleToken)
	reqHdr.Header.Set("X-Api-Key", pathKey)
	recHdr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recHdr, reqHdr)
	if recHdr.Code != 200 {
		t.Fatalf("header-auth status=%d body=%s", recHdr.Code, recHdr.Body.String())
	}

	if err := srv.Telemetry().Flush(context.Background()); err != nil {
		t.Fatalf("flush telemetry: %v", err)
	}

	// Check upstream headers never saw pathKey or googleToken.
	for name, vals := range lastUpHdr {
		for _, v := range vals {
			if strings.Contains(v, pathKey) || strings.Contains(v, googleToken) {
				t.Fatalf("upstream header %s leaked secret: %q", name, v)
			}
		}
	}

	// Check logs never contain pathKey or googleToken.
	logs := logBuf.String()
	for _, secret := range []string{pathKey, googleToken} {
		if strings.Contains(logs, secret) {
			t.Fatalf("log output leaked %q:\n%s", secret, logs)
		}
	}

	// Check telemetry rows: endpoint must be /v1internal:{method}, key must be pathKey's fingerprint (never googleToken's).
	rows := queryAllRequests(t, srv.Telemetry().Store().DB())
	if len(rows) != 2 {
		t.Fatalf("got %d telemetry rows, want 2", len(rows))
	}
	// Both rows can share a millisecond, so their order is not fixed.
	endpoints := map[string]bool{rows[0].Endpoint: true, rows[1].Endpoint: true}
	if !endpoints["/v1internal:streamGenerateContent"] || !endpoints["/v1internal:generateContent"] {
		t.Fatalf("endpoints = %v, want both key-free v1internal paths", endpoints)
	}
	googleFP := config.KeyFingerprint(googleToken)
	for i, row := range rows {
		if row.APIKeyID != config.KeyFingerprint(pathKey) || row.APIKeyLabel != "ca-laptop" {
			t.Fatalf("row[%d] key metadata wrong: id=%q label=%q", i, row.APIKeyID, row.APIKeyLabel)
		}
		if row.APIKeyID == googleFP {
			t.Fatalf("row[%d] fingerprinted Google OAuth token", i)
		}
	}

	// Check raw DB bytes contain neither secret nor googleToken fingerprint.
	rawDB, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{pathKey, googleToken, googleFP, "ya29."} {
		if strings.Contains(string(rawDB), forbidden) {
			t.Fatalf("telemetry DB contains forbidden string %q", forbidden)
		}
	}
}

func TestCodeAssistAuthNoneTelemetryDoesNotFingerprintGoogleToken(t *testing.T) {
	const googleToken = "ya29.auth-none-google-oauth-token-12345"

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"ok"}]}}]}`))
	}))
	defer up.Close()

	dbPath := filepath.Join(t.TempDir(), "telemetry.db")
	cfg := codeAssistCfg(t, "none", nil)
	for _, prov := range cfg.Providers {
		prov.BaseURL = up.URL
	}
	cfg.Telemetry = &config.TelemetryConfig{
		DBPath:                  dbPath,
		RetentionDays:           90,
		SnapshotIntervalSeconds: 300,
		Currency:                "USD",
	}
	srv := New(cfg)
	defer srv.CloseTelemetry(context.Background())

	body := `{"model":"router-alpha","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`
	req := httptest.NewRequest(http.MethodPost, "/v1internal:generateContent", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+googleToken)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if err := srv.Telemetry().Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	rows := queryAllRequests(t, srv.Telemetry().Store().DB())
	if len(rows) != 1 {
		t.Fatalf("got %d rows, want 1", len(rows))
	}
	if rows[0].APIKeyID != "anonymous" || rows[0].APIKeyLabel != "anonymous" {
		t.Fatalf("auth_mode=none with Google token must record anonymous, got id=%q label=%q", rows[0].APIKeyID, rows[0].APIKeyLabel)
	}
}

func TestCodeAssistSessionHeaderDerivation(t *testing.T) {
	h := newNativeHarness(t, codeAssistCfg(t, "none", nil))
	h.handler = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"ok"}]}}]}`))
	}

	cases := []struct {
		name        string
		body        string
		headers     map[string]string
		wantSession string
	}{
		{
			name:        "labels_cascade_id_wins_over_sessionId",
			body:        `{"model":"router-alpha","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"labels":{"cascade_id":"casc-123"},"sessionId":"-999"}}`,
			wantSession: "casc-123",
		},
		{
			name:        "negative_sessionId_replaces_leading_dash_with_n",
			body:        `{"model":"router-alpha","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"sessionId":"-1234567890123456789"}}`,
			wantSession: "n1234567890123456789",
		},
		{
			name:        "snake_case_session_id_used",
			body:        `{"model":"router-alpha","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"session_id":"cli-sess-42"}}`,
			wantSession: "cli-sess-42",
		},
		{
			name:        "client_session_header_preserved",
			body:        `{"model":"router-alpha","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"labels":{"cascade_id":"casc-123"}}}`,
			headers:     map[string]string{"Session-Id": "client-explicit-sess"},
			wantSession: "client-explicit-sess",
		},
		{
			name:        "unusable_session_value_dropped_silently",
			body:        `{"model":"router-alpha","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"sessionId":"not a valid session id!"}}`,
			wantSession: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, _, data := postNative(t, h.router.URL+"/v1internal:generateContent", tc.body, tc.headers)
			if status != 200 {
				t.Fatalf("status=%d body=%s", status, data)
			}
			h.mu.Lock()
			got := h.lastHdr.Get("X-Up-Session")
			h.mu.Unlock()
			if got != tc.wantSession {
				t.Fatalf("upstream session header=%q, want %q", got, tc.wantSession)
			}
		})
	}
}

func TestCodeAssistThinkingAndLevelSuffix(t *testing.T) {
	h := newNativeHarness(t, codeAssistCfg(t, "none", nil))
	h.handler = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"ok"}]}}]}`))
	}

	t.Run("high_suffix_strips_and_replaces_thinkingBudget", func(t *testing.T) {
		body := `{"model":"router-alpha-high","userAgent":"antigravity","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"maxOutputTokens":4096,"thinkingConfig":{"includeThoughts":true,"thinkingBudget":1024}}}}`
		status, _, data := postNative(t, h.router.URL+"/v1internal:generateContent", body, nil)
		if status != 200 {
			t.Fatalf("status=%d body=%s", status, data)
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.lastPath != "/v1beta/models/gemini-2.5-pro:generateContent" {
			t.Fatalf("upstream path=%q", h.lastPath)
		}
		var wire map[string]any
		if err := json.Unmarshal(h.lastBody, &wire); err != nil {
			t.Fatal(err)
		}
		gc, _ := wire["generationConfig"].(map[string]any)
		tc, _ := gc["thinkingConfig"].(map[string]any)
		if tc["thinkingLevel"] != "HIGH" {
			t.Fatalf("thinkingLevel=%v, want HIGH (body=%s)", tc["thinkingLevel"], h.lastBody)
		}
		if _, hasBudget := tc["thinkingBudget"]; hasBudget {
			t.Fatalf("thinkingBudget must be removed when thinkingLevel is set: %s", h.lastBody)
		}
		if tc["includeThoughts"] != true {
			t.Fatalf("includeThoughts lost: %s", h.lastBody)
		}
	})

	t.Run("high_suffix_creates_generationConfig_when_absent", func(t *testing.T) {
		body := `{"model":"models/router-alpha-low","userAgent":"antigravity","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`
		status, _, data := postNative(t, h.router.URL+"/v1internal:generateContent", body, nil)
		if status != 200 {
			t.Fatalf("status=%d body=%s", status, data)
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.lastPath != "/v1beta/models/gemini-2.5-pro:generateContent" {
			t.Fatalf("upstream path=%q", h.lastPath)
		}
		var wire map[string]any
		if err := json.Unmarshal(h.lastBody, &wire); err != nil {
			t.Fatal(err)
		}
		gc, _ := wire["generationConfig"].(map[string]any)
		tc, _ := gc["thinkingConfig"].(map[string]any)
		if tc["thinkingLevel"] != "LOW" {
			t.Fatalf("thinkingLevel=%v, want LOW (body=%s)", tc["thinkingLevel"], h.lastBody)
		}
	})

	t.Run("real_route_ending_in_high_is_not_stripped", func(t *testing.T) {
		body := `{"model":"literal-high","userAgent":"antigravity","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`
		status, _, data := postNative(t, h.router.URL+"/v1internal:generateContent", body, nil)
		if status != 200 {
			t.Fatalf("status=%d body=%s", status, data)
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.lastPath != "/v1beta/models/literal-high-up:generateContent" {
			t.Fatalf("upstream path=%q, want literal-high-up", h.lastPath)
		}
		if strings.Contains(string(h.lastBody), "thinkingLevel") {
			t.Fatalf("real -high route must not inject thinkingLevel: %s", h.lastBody)
		}
	})

	t.Run("model_with_slash_colon_hash", func(t *testing.T) {
		body := `{"model":"team/ns:model#1","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`
		status, _, data := postNative(t, h.router.URL+"/v1internal:generateContent", body, nil)
		if status != 200 {
			t.Fatalf("status=%d body=%s", status, data)
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.lastPath != "/v1beta/models/team-ns-up:generateContent" {
			t.Fatalf("upstream path=%q", h.lastPath)
		}
	})

	t.Run("antigravity_removes_empty_or_false_only_thinkingConfig", func(t *testing.T) {
		for _, tcBody := range []string{
			`{"model":"router-alpha","userAgent":"antigravity","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"maxOutputTokens":100,"thinkingConfig":{"thinkingBudget":1024}}}}`,
			`{"model":"router-alpha","userAgent":"antigravity","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"maxOutputTokens":100,"thinkingConfig":{"includeThoughts":false,"thinkingBudget":1024}}}}`,
			`{"model":"router-alpha","userAgent":"antigravity","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"maxOutputTokens":100,"thinkingConfig":{"includeThoughts":false}}}}`,
		} {
			status, _, data := postNative(t, h.router.URL+"/v1internal:generateContent", tcBody, nil)
			if status != 200 {
				t.Fatalf("status=%d body=%s", status, data)
			}
			h.mu.Lock()
			var wire map[string]any
			_ = json.Unmarshal(h.lastBody, &wire)
			h.mu.Unlock()
			gc, _ := wire["generationConfig"].(map[string]any)
			if _, has := gc["thinkingConfig"]; has {
				t.Fatalf("empty/false-only thinkingConfig must be removed: %v", gc)
			}
		}
	})

	t.Run("unlisted_dynamic_name_keeps_high_suffix", func(t *testing.T) {
		body := `{"model":"gemup/gemini-2.5-flash-high","userAgent":"antigravity","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`
		status, _, data := postNative(t, h.router.URL+"/v1internal:generateContent", body, nil)
		if status != 200 {
			t.Fatalf("status=%d body=%s", status, data)
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.lastPath != "/v1beta/models/gemini-2.5-flash-high:generateContent" {
			t.Fatalf("an unlisted name may be a real upstream model, got upstream path %q", h.lastPath)
		}
		if strings.Contains(string(h.lastBody), "thinkingLevel") {
			t.Fatalf("unexpected thinkingLevel in upstream body: %s", h.lastBody)
		}
	})
}

func TestCodeAssistGeminiCLIEnvelope(t *testing.T) {
	h := newNativeHarness(t, codeAssistCfg(t, "none", nil))
	h.handler = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"ok"}]}}]}`))
	}

	// gemini-cli: user_prompt_id, no userAgent, request.session_id, own thinkingBudget,
	// plus a large integer that must keep its original bytes.
	body := `{
		"model": "models/router-alpha",
		"project": "my-proj",
		"user_prompt_id": "prompt-abc-1",
		"request": {
			"session_id": "cli-session-99",
			"contents": [{"role": "user", "parts": [{"text": "hello"}]}],
			"generationConfig": {
				"seed": 9007199254740993,
				"thinkingConfig": {"includeThoughts": true, "thinkingBudget": 4096}
			}
		}
	}`
	status, _, data := postNative(t, h.router.URL+"/v1internal:generateContent", body, nil)
	if status != 200 {
		t.Fatalf("status=%d body=%s", status, data)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.lastPath != "/v1beta/models/gemini-2.5-pro:generateContent" {
		t.Fatalf("upstream path=%q", h.lastPath)
	}
	if h.lastHdr.Get("X-Up-Session") != "cli-session-99" {
		t.Fatalf("session header=%q, want cli-session-99", h.lastHdr.Get("X-Up-Session"))
	}
	if !strings.Contains(string(h.lastBody), `"thinkingBudget": 4096`) && !strings.Contains(string(h.lastBody), `"thinkingBudget":4096`) {
		t.Fatalf("gemini-cli thinkingBudget must be preserved: %s", h.lastBody)
	}
	if !strings.Contains(string(h.lastBody), "9007199254740993") {
		t.Fatalf("untouched large integer bytes must be preserved: %s", h.lastBody)
	}
	if strings.Contains(string(h.lastBody), "session_id") {
		t.Fatalf("session_id must be removed from body: %s", h.lastBody)
	}
}

func TestCodeAssistCountTokens(t *testing.T) {
	h := newNativeHarness(t, codeAssistCfg(t, "none", nil))
	h.handler = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"totalTokens":42}`))
	}

	body := `{
		"request": {
			"model": "models/router-alpha",
			"sessionId": "-555",
			"contents": [
				{"role": "user", "parts": [{"text": "call read"}]},
				{"role": "model", "parts": [{"functionCall": {"name": "read", "args": {}}}]},
				{"role": "model", "parts": [{"functionResponse": {"name": "read", "response": {"ok": true}}}]}
			]
		}
	}`
	status, _, data := postNative(t, h.router.URL+"/v1internal:countTokens?prettyPrint=false", body, nil)
	if status != 200 {
		t.Fatalf("status=%d body=%s", status, data)
	}
	var resp map[string]any
	if err := json.Unmarshal(data, &resp); err != nil {
		t.Fatal(err)
	}
	if resp["totalTokens"] != float64(42) {
		t.Fatalf("countTokens response must be unwrapped totalTokens=42, got %s", data)
	}
	if _, wrapped := resp["response"]; wrapped {
		t.Fatalf("countTokens response must not be wrapped: %s", data)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.lastPath != "/v1beta/models/gemini-2.5-pro:countTokens" {
		t.Fatalf("upstream path=%q", h.lastPath)
	}
	if h.lastRaw != "" {
		t.Fatalf("query params must not be forwarded on countTokens, got %q", h.lastRaw)
	}
	if strings.Contains(string(h.lastBody), "sessionId") {
		t.Fatalf("sessionId must be cleaned on countTokens: %s", h.lastBody)
	}
	var wire map[string]any
	if err := json.Unmarshal(h.lastBody, &wire); err != nil {
		t.Fatal(err)
	}
	contents, _ := wire["contents"].([]any)
	if len(contents) != 3 {
		t.Fatalf("expected 3 content turns, got %s", h.lastBody)
	}
	if turn2, _ := contents[2].(map[string]any); turn2["role"] != "user" {
		t.Fatalf("countTokens must fix functionResponse role to user, got %v", turn2["role"])
	}
}

func TestCodeAssistMalformedEnvelopes(t *testing.T) {
	h := newNativeHarness(t, codeAssistCfg(t, "none", nil))

	cases := []struct {
		name string
		path string
		body string
	}{
		{"invalid_json", "/v1internal:generateContent", `{not json`},
		{"non_object_body", "/v1internal:generateContent", `[]`},
		{"missing_model", "/v1internal:generateContent", `{"request":{"contents":[]}}`},
		{"empty_model", "/v1internal:generateContent", `{"model":"","request":{"contents":[]}}`},
		{"models_prefix_only", "/v1internal:generateContent", `{"model":"models/","request":{"contents":[]}}`},
		{"non_string_model", "/v1internal:generateContent", `{"model":123,"request":{"contents":[]}}`},
		{"missing_request", "/v1internal:generateContent", `{"model":"router-alpha"}`},
		{"null_request", "/v1internal:generateContent", `{"model":"router-alpha","request":null}`},
		{"array_request", "/v1internal:generateContent", `{"model":"router-alpha","request":[]}`},
		{"count_missing_request", "/v1internal:countTokens", `{}`},
		{"count_missing_request_model", "/v1internal:countTokens", `{"request":{"contents":[]}}`},
		{"count_empty_request_model", "/v1internal:countTokens", `{"request":{"model":"models/","contents":[]}}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, _, data := postNative(t, h.router.URL+tc.path, tc.body, nil)
			if status != 400 {
				t.Fatalf("status=%d, want 400; body=%s", status, data)
			}
			var payload map[string]any
			if err := json.Unmarshal(data, &payload); err != nil {
				t.Fatalf("not JSON: %s", data)
			}
			if errObj, _ := payload["error"].(map[string]any); errObj == nil || errObj["status"] != "INVALID_ARGUMENT" {
				t.Fatalf("expected google.rpc INVALID_ARGUMENT, got %s", data)
			}
		})
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.calls != 0 {
		t.Fatalf("malformed envelopes must never hit upstream, got %d calls", h.calls)
	}
}

func TestCodeAssistGzipBody(t *testing.T) {
	h := newNativeHarness(t, codeAssistCfg(t, "none", nil))
	h.handler = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"unzipped"}]}}]}`))
	}

	plain := `{"model":"router-alpha","userAgent":"antigravity","request":{"contents":[{"role":"user","parts":[{"text":"compressed"}]}]}}`
	var gzBuf bytes.Buffer
	zw := gzip.NewWriter(&gzBuf)
	if _, err := zw.Write([]byte(plain)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}

	req, err := http.NewRequest(http.MethodPost, h.router.URL+"/v1internal:generateContent", bytes.NewReader(gzBuf.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Content-Encoding", "gzip")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		t.Fatalf("status=%d body=%s", resp.StatusCode, data)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if !strings.Contains(string(h.lastBody), "compressed") {
		t.Fatalf("upstream did not receive decoded gzip body: %s", h.lastBody)
	}
	if ce := h.lastHdr.Get("Content-Encoding"); ce != "" {
		t.Fatalf("Content-Encoding must be stripped after decode, got %q", ce)
	}
}

func TestCodeAssistAltAndQueryHandling(t *testing.T) {
	h := newNativeHarness(t, codeAssistCfg(t, "none", nil))
	h.handler = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"ok\"}]},\"finishReason\":\"STOP\"}]}\n\n")
	}

	body := `{"model":"router-alpha","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`

	// streamGenerateContent without alt=sse -> 400
	for _, path := range []string{
		"/v1internal:streamGenerateContent",
		"/v1internal:streamGenerateContent?alt=json",
		"/v1internal:streamGenerateContent?$alt=sse",
		"/v1internal:streamGenerateContent?alt=sse&alt=sse",
	} {
		status, _, data := postNative(t, h.router.URL+path, body, nil)
		if status != 400 {
			t.Fatalf("path %s: status=%d, want 400; body=%s", path, status, data)
		}
		if !strings.Contains(string(data), "alt=sse") {
			t.Fatalf("path %s: expected clear message mentioning alt=sse, got %s", path, data)
		}
	}

	// streamGenerateContent with alt=sse plus extra params -> only alt=sse forwarded
	status, _, data := postNative(t, h.router.URL+"/v1internal:streamGenerateContent?alt=sse&%24alt=json&prettyPrint=false", body, nil)
	if status != 200 {
		t.Fatalf("status=%d body=%s", status, data)
	}
	h.mu.Lock()
	if h.lastRaw != "alt=sse" {
		h.mu.Unlock()
		t.Fatalf("upstream query=%q, want alt=sse", h.lastRaw)
	}
	h.mu.Unlock()

	// generateContent ignores $alt and prettyPrint and forwards no query
	status, _, data = postNative(t, h.router.URL+"/v1internal:generateContent?%24alt=json&prettyPrint=false", body, nil)
	if status != 200 {
		t.Fatalf("status=%d body=%s", status, data)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.lastRaw != "" {
		t.Fatalf("generateContent must drop extra query params, got %q", h.lastRaw)
	}
}

func TestCodeAssistOverloadAndEndpointClassification(t *testing.T) {
	// Unit checks on overloadIngress and isGenerationEndpoint.
	for _, p := range []string{
		"/v1internal:generateContent",
		"/v1internal:streamGenerateContent",
		"/v1internal:loadCodeAssist",
		"/ca/secret-key/v1internal:generateContent",
		"/ca/secret-key/v1internal:streamGenerateContent",
		"/ca/a/b/v1internal:streamGenerateContent",
	} {
		if got := overloadIngress(p); got != config.DialectGemini {
			t.Fatalf("overloadIngress(%q) = %q, want gemini", p, got)
		}
	}

	genCases := []struct {
		target string
		wantOK bool
	}{
		{"/v1internal:generateContent", true},
		{"/v1internal:streamGenerateContent?alt=sse", true},
		{"/ca/my-key/v1internal:generateContent", true},
		{"/ca/a%2Fb/v1internal:streamGenerateContent?alt=sse", true},
		{"/v1internal:countTokens", false},
		{"/ca/my-key/v1internal:loadCodeAssist", false},
		{"/ca/my-key/other", false},
	}
	for _, tc := range genCases {
		req := httptest.NewRequest(http.MethodPost, tc.target, nil)
		model, ok := isGenerationEndpoint(req)
		if ok != tc.wantOK || model != "" {
			t.Fatalf("isGenerationEndpoint(%q) = (%q, %v), want (\"\", %v)", tc.target, model, ok, tc.wantOK)
		}
	}

	// End-to-end max_connections overload on /ca/{key}/v1internal:streamGenerateContent:
	// must return Gemini-shaped 503, record /v1internal:streamGenerateContent in telemetry,
	// and never leak pathKey or Google OAuth token in logs or telemetry DB.
	const (
		pathKey     = "sk-overload-path-secret-5555"
		googleToken = "ya29.overload-google-token-6666"
	)
	dbPath := filepath.Join(t.TempDir(), "telemetry.db")
	cfg := codeAssistCfg(t, "required", []string{pathKey})
	cfg.Server.MaxConnections = 1
	cfg.Server.MaxGenerations = 1
	cfg.Server.GenerationQueueTimeout = 0
	cfg.Telemetry = &config.TelemetryConfig{
		DBPath:                  dbPath,
		RetentionDays:           90,
		SnapshotIntervalSeconds: 300,
		Currency:                "USD",
		KeyLabels: map[string]string{
			config.KeyFingerprint(pathKey): "overload-client",
		},
	}
	srv := New(cfg)
	defer srv.CloseTelemetry(context.Background())

	logBuf := captureLogOutput(t)

	// 1. max_connections overload
	srv.conns <- struct{}{}
	req := httptest.NewRequest(http.MethodPost, "/ca/"+pathKey+"/v1internal:streamGenerateContent?alt=sse",
		strings.NewReader(`{"model":"router-alpha","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`))
	req.Header.Set("Authorization", "Bearer "+googleToken)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	<-srv.conns

	if rec.Code != 503 {
		t.Fatalf("max_connections status=%d, want 503", rec.Code)
	}
	var payload map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("503 body not JSON: %s", rec.Body.String())
	}
	if errObj, _ := payload["error"].(map[string]any); errObj == nil || errObj["status"] != "UNAVAILABLE" {
		t.Fatalf("expected Gemini UNAVAILABLE 503 shape, got %s", rec.Body.String())
	}

	// 2. max_generations overload (inside handleGemini after handleCodeAssist)
	srv.gens <- struct{}{}
	reqGen := httptest.NewRequest(http.MethodPost, "/ca/"+pathKey+"/v1internal:streamGenerateContent?alt=sse",
		strings.NewReader(`{"model":"router-alpha","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`))
	reqGen.Header.Set("Authorization", "Bearer "+googleToken)
	recGen := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recGen, reqGen)
	<-srv.gens

	if recGen.Code != 503 {
		t.Fatalf("max_generations status=%d, want 503", recGen.Code)
	}

	if err := srv.Telemetry().Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	rows := queryAdmissionRows(t, srv.Telemetry().Store().DB())
	if len(rows) != 2 {
		t.Fatalf("got %d admission rows, want 2", len(rows))
	}
	for i, row := range rows {
		if row.Endpoint != "/v1internal:streamGenerateContent" {
			t.Fatalf("row[%d].Endpoint = %q, want /v1internal:streamGenerateContent", i, row.Endpoint)
		}
		if row.Ingress != config.DialectGemini {
			t.Fatalf("row[%d].Ingress = %q, want gemini", i, row.Ingress)
		}
		if row.APIKeyID != config.KeyFingerprint(pathKey) || row.APIKeyLabel != "overload-client" {
			t.Fatalf("row[%d] key metadata wrong: id=%q label=%q", i, row.APIKeyID, row.APIKeyLabel)
		}
	}
	if rows[0].RequestedModel != "" {
		t.Fatalf("max_connections requested_model=%q, want empty", rows[0].RequestedModel)
	}
	if rows[1].RequestedModel != "router-alpha" {
		t.Fatalf("max_generations requested_model=%q, want router-alpha", rows[1].RequestedModel)
	}

	rawDB, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{pathKey, googleToken, config.KeyFingerprint(googleToken)} {
		if strings.Contains(logBuf.String(), secret) {
			t.Fatalf("overload log leaked %q:\n%s", secret, logBuf.String())
		}
		if strings.Contains(string(rawDB), secret) {
			t.Fatalf("overload telemetry DB leaked %q", secret)
		}
	}
}

// A picked effort reaches each upstream in that upstream's own terms.
func TestCodeAssistEffortAcrossUpstreams(t *testing.T) {
	const contents = `"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"maxOutputTokens":32000,"thinkingConfig":{"includeThoughts":true,"thinkingBudget":1024}}`
	efforts := []string{"none", "low", "high", "xhigh", "max"}
	upstreams := map[string]struct {
		reply string
		read  func(map[string]any) any
		want  []any // by effort
	}{
		"router-alpha": {
			`{"candidates":[{"content":{"parts":[{"text":"ok"}]}}]}`,
			func(m map[string]any) any {
				tc, _ := m["generationConfig"].(map[string]any)["thinkingConfig"].(map[string]any)
				if level, ok := tc["thinkingLevel"]; ok {
					return level
				}
				return tc["thinkingBudget"]
			},
			[]any{0.0, "LOW", "HIGH", "XHIGH", "XHIGH"},
		},
		"router-chat": {
			`{"id":"c","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`,
			func(m map[string]any) any { return m["reasoning_effort"] },
			[]any{"none", "low", "high", "xhigh", "max"},
		},
		"router-resp": {
			`{"id":"r","object":"response","created_at":1,"status":"completed","model":"m","usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2},"output":[{"type":"message","id":"m1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"ok","annotations":[]}]}]}`,
			func(m map[string]any) any {
				r, _ := m["reasoning"].(map[string]any)
				return r["effort"]
			},
			[]any{"none", "low", "high", "xhigh", "max"},
		},
	}
	cfg := codeAssistCfg(t, "none", nil)
	cfg.Models[1].Fallbacks = []string{"router-alpha"}
	if cfg.CapabilityOverrides == nil {
		cfg.CapabilityOverrides = map[string]capability.Overrides{}
	}
	for _, name := range []string{"router-alpha", "router-chat", "router-resp", "router-anth"} {
		cfg.CapabilityOverrides[name] = capability.Overrides{
			"reasoning.supported":     capability.BoolValue(true),
			"reasoning.effort.values": mustStringList(t, efforts),
		}
	}
	h := newNativeHarness(t, cfg)
	send := func(model string) map[string]any {
		t.Helper()
		status, _, data := postNative(t, h.router.URL+"/v1internal:generateContent",
			`{"model":"`+model+`","userAgent":"antigravity","request":{`+contents+`}}`, nil)
		if status != 200 {
			t.Fatalf("%s: status=%d body=%s", model, status, data)
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		var wire map[string]any
		if err := json.Unmarshal(h.lastBody, &wire); err != nil {
			t.Fatal(err)
		}
		return wire
	}
	for name, up := range upstreams {
		h.handler = func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(up.reply))
		}
		for i, effort := range efforts {
			if got := up.read(send(name + "-" + effort)); got != up.want[i] {
				t.Errorf("%s at %s: upstream got %v, want %v", name, effort, got, up.want[i])
			}
		}
	}

	h.handler = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"m","type":"message","role":"assistant","model":"m","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`))
	}
	low, _ := json.Marshal(send("router-anth-low"))
	top, _ := json.Marshal(send("router-anth-max"))
	off, _ := json.Marshal(send("router-anth-none"))
	t.Logf("anthropic low=%s max=%s none=%s", low, top, off)
	if string(low) == string(top) || string(top) == string(off) || string(low) == string(off) {
		t.Errorf("anthropic efforts are not distinct: low=%s max=%s none=%s", low, top, off)
	}

	// The Chat attempt fails, and the Gemini fallback needs its own form.
	h.handler = func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "chat/completions") {
			w.WriteHeader(503)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(upstreams["router-alpha"].reply))
	}
	if got := upstreams["router-alpha"].read(send("router-chat-max")); got != "XHIGH" {
		t.Errorf("fallback to Gemini at max: upstream got %v, want XHIGH", got)
	}
}
