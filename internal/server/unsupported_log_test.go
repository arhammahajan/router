package server

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/telemetry"
)

func newUnsupportedLogTestServer(t *testing.T, telDB string) *Server {
	t.Helper()
	cfg := &config.Config{
		Server: config.Server{
			AllowDynamicRoutes: true,
			AuthMode:           "none",
			MaxBodyBytes:       config.DefaultMaxBodyBytes,
			MaxConnections:     config.DefaultMaxConnections,
			MaxGenerations:     config.DefaultMaxGenerations,
			WriteTimeout:       30,
		},
		Retry: config.Retry{
			MaxAttempts: 1,
			Deadline:    30,
			BackoffBase: 0.1,
			BackoffMax:  1,
		},
		Providers: map[string]*config.Provider{},
		Models:    []config.Model{},
	}
	if telDB != "" {
		cfg.Telemetry = &config.TelemetryConfig{
			DBPath: telDB,
		}
	}
	s := New(cfg)
	if telDB != "" {
		t.Cleanup(func() {
			s.CloseTelemetry(context.Background())
		})
	}
	return s
}

func captureLogOutput(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	origOut := log.Writer()
	origFlags := log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(origOut)
		log.SetFlags(origFlags)
	})
	return &buf
}

func nonEmptyLines(s string) []string {
	var out []string
	for _, line := range strings.Split(s, "\n") {
		if line != "" {
			out = append(out, line)
		}
	}
	return out
}

func TestUnsupportedEndpointHandlersAndResponses(t *testing.T) {
	const (
		noAccount    = "No provider offers this API through the router. Set account_apis = true on the provider that should."
		responses404 = `{"error":{"code":"account_api_unavailable","message":"` + noAccount + `","param":null,"type":"invalid_request_error"}}`
		batches404   = `{"error":{"message":"` + noAccount + `","type":"not_found_error"},"type":"error"}`
		noModel404   = `{"error":{"code":"model_not_found","message":"Model \"absent\" is not served by this router","param":null,"type":"invalid_request_error"}}`
		resource404  = `{"error":{"code":404,"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","domain":"router","reason":"ACCOUNT_API_UNAVAILABLE"}],"message":"` + noAccount + `","status":"NOT_FOUND"}}`
		anthropic404 = `{"error":{"message":"Not implemented in this build","type":"not_found_error"},"type":"error"}`
		chat404      = `{"error":{"code":"not_found","message":"Not implemented in this build (milestone 2: Chat ingress only)","param":null,"type":"invalid_request_error"}}`
		gemini404    = `{"error":{"code":404,"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","domain":"router","reason":"MODEL_NOT_FOUND"}],"message":"Unknown route or unsupported Gemini method; generateContent and streamGenerateContent are supported","status":"NOT_FOUND"}}`
		geminiUnk404 = `{"error":{"code":404,"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","domain":"router","reason":"UNKNOWN_ROUTE"}],"message":"Unknown route or unsupported Gemini method; generateContent and streamGenerateContent are supported","status":"NOT_FOUND"}}`
	)

	cases := []struct {
		name         string
		method       string
		target       string
		ua           string
		wantStatus   int
		wantBody     string
		wantLogLine  string
		wantGeminiRt bool
		body         string // default {"secret":"DO_NOT_LOG"}
	}{
		{
			name:        "responses compact",
			method:      http.MethodPost,
			target:      "/v1/responses/compact",
			ua:          "codex-cli/0.48.0 (linux)",
			wantStatus:  404,
			wantBody:    noModel404,
			wantLogLine: `unsupported_endpoint method=POST path=/v1/responses/compact status=404 client="codex-cli 0.48.0"`,
			body:        `{"model":"absent","secret":"DO_NOT_LOG"}`,
		},
		{
			name:        "responses id cancel",
			method:      http.MethodPost,
			target:      "/v1/responses/resp_secret_123/cancel",
			ua:          "openai-python/1.50.0",
			wantStatus:  404,
			wantBody:    responses404,
			wantLogLine: `unsupported_endpoint method=POST path=/v1/responses/{id}/cancel status=404 client="openai-python 1.50.0"`,
		},
		{
			name:        "responses id input_items",
			method:      http.MethodGet,
			target:      "/responses/resp_secret_123/input_items",
			ua:          "",
			wantStatus:  404,
			wantBody:    responses404,
			wantLogLine: `unsupported_endpoint method=GET path=/responses/{id}/input_items status=404 client=""`,
		},
		{
			name:        "messages batches",
			method:      http.MethodPost,
			target:      "/v1/messages/batches",
			ua:          "claude-code/2.0",
			wantStatus:  404,
			wantBody:    batches404,
			wantLogLine: `unsupported_endpoint method=POST path=/v1/messages/batches status=404 client="claude-code 2.0"`,
		},
		{
			name:        "messages alias subresource",
			method:      http.MethodGet,
			target:      "/messages/msg_abc/cancel",
			ua:          "anthropic-sdk/0.30",
			wantStatus:  404,
			wantBody:    anthropic404,
			wantLogLine: `unsupported_endpoint method=GET path=/messages/{id}/cancel status=404 client="anthropic-sdk 0.30"`,
		},
		{
			name:        "embeddings catch-all",
			method:      http.MethodPost,
			target:      "/v1/embeddings",
			ua:          "test-client/1.0",
			wantStatus:  404,
			wantBody:    noModel404,
			wantLogLine: `unsupported_endpoint method=POST path=/v1/embeddings status=404 client="test-client 1.0"`,
			body:        `{"model":"absent","secret":"DO_NOT_LOG"}`,
		},
		{
			name:        "images generations catch-all",
			method:      http.MethodPost,
			target:      "/v1/images/generations",
			ua:          "test-client/1.0",
			wantStatus:  404,
			wantBody:    noModel404,
			wantLogLine: `unsupported_endpoint method=POST path=/v1/images/generations status=404 client="test-client 1.0"`,
			body:        `{"model":"absent","secret":"DO_NOT_LOG"}`,
		},
		{
			name:        "audio speech catch-all",
			method:      http.MethodPost,
			target:      "/v1/audio/speech",
			ua:          "test-client/1.0",
			wantStatus:  404,
			wantBody:    noModel404,
			wantLogLine: `unsupported_endpoint method=POST path=/v1/audio/speech status=404 client="test-client 1.0"`,
			body:        `{"model":"absent","secret":"DO_NOT_LOG"}`,
		},
		{
			name:        "files catch-all",
			method:      http.MethodPost,
			target:      "/v1/files",
			ua:          "test-client/1.0",
			wantStatus:  404,
			wantBody:    responses404,
			wantLogLine: `unsupported_endpoint method=POST path=/v1/files status=404 client="test-client 1.0"`,
		},
		{
			name:        "batches catch-all",
			method:      http.MethodPost,
			target:      "/v1/batches",
			ua:          "test-client/1.0",
			wantStatus:  404,
			wantBody:    responses404,
			wantLogLine: `unsupported_endpoint method=POST path=/v1/batches status=404 client="test-client 1.0"`,
		},
		{
			name:        "fine_tuning jobs catch-all",
			method:      http.MethodPost,
			target:      "/v1/fine_tuning/jobs",
			ua:          "test-client/1.0",
			wantStatus:  404,
			wantBody:    responses404,
			wantLogLine: `unsupported_endpoint method=POST path=/v1/fine_tuning/jobs status=404 client="test-client 1.0"`,
		},
		{
			name:        "moderations catch-all",
			method:      http.MethodPost,
			target:      "/v1/moderations",
			ua:          "test-client/1.0",
			wantStatus:  404,
			wantBody:    noModel404,
			wantLogLine: `unsupported_endpoint method=POST path=/v1/moderations status=404 client="test-client 1.0"`,
			body:        `{"model":"absent","secret":"DO_NOT_LOG"}`,
		},
		{
			name:        "conversations catch-all",
			method:      http.MethodPost,
			target:      "/v1/conversations",
			ua:          "test-client/1.0",
			wantStatus:  404,
			wantBody:    responses404,
			wantLogLine: `unsupported_endpoint method=POST path=/v1/conversations status=404 client="test-client 1.0"`,
		},
		{
			name:        "vertex ai catch-all",
			method:      http.MethodPost,
			target:      "/v1/projects/secret-proj/locations/us-central1/publishers/meta/models/llama:predict",
			ua:          "gcloud/1.0",
			wantStatus:  404,
			wantBody:    `{"error":{"code":404,"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","domain":"router","reason":"UNKNOWN_ROUTE"}],"message":"Unknown Vertex AI route; google and anthropic publisher models are supported","status":"NOT_FOUND"}}`,
			wantLogLine: `unsupported_endpoint method=POST path=/v1/projects/{id}/locations/{id}/publishers/{id}/models/... status=404 client="gcloud 1.0"`,
		},
		{
			name:        "nativeNotFound v1beta cachedContents",
			method:      http.MethodGet,
			target:      "/v1beta/cachedContents/secret_id",
			ua:          "google-genai/1.0",
			wantStatus:  404,
			wantBody:    resource404,
			wantLogLine: `unsupported_endpoint method=GET path=/v1beta/cachedContents/{id} status=404 client="google-genai 1.0"`,
		},
		{
			name:         "gemini known unsupported 501 bidiGenerateContent",
			method:       http.MethodPost,
			target:       "/v1beta/models/gemini-2.5-flash:bidiGenerateContent?key=SECRETKEY",
			ua:           "google-genai/1.0",
			wantStatus:   501,
			wantBody:     `{"error":{"code":501,"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","domain":"router","reason":"UNIMPLEMENTED_METHOD"}],"message":"bidiGenerateContent is a WebSocket method; connect to /ws/google.ai.generativelanguage.v1beta.GenerativeService.BidiGenerateContent","status":"UNIMPLEMENTED"}}`,
			wantLogLine:  `unsupported_endpoint method=POST path=/v1beta/models/{id}:bidiGenerateContent status=501 client="google-genai 1.0"`,
			wantGeminiRt: true,
		},
		{
			name:         "gemini embedContent without a route",
			method:       http.MethodPost,
			target:       "/v1beta/models/text-embedding-004:embedContent?key=SECRETKEY",
			ua:           "google-genai/1.0",
			wantStatus:   404,
			wantBody:     `{"error":{"code":404,"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","domain":"router","reason":"MODEL_NOT_FOUND"}],"message":"Model \"text-embedding-004\" is not served by this router","status":"NOT_FOUND"}}`,
			wantLogLine:  `unsupported_endpoint method=POST path=/v1beta/models/{id}:embedContent status=404 client="google-genai 1.0"`,
			wantGeminiRt: false,
		},
		{
			name:         "gemini unknown method 404",
			method:       http.MethodPost,
			target:       "/v1beta/models/gemini-2.5-flash:secretCustomMethod",
			ua:           "google-genai/1.0",
			wantStatus:   404,
			wantBody:     geminiUnk404,
			wantLogLine:  `unsupported_endpoint method=POST path=/v1beta/models/{id}:{id} status=404 client="google-genai 1.0"`,
			wantGeminiRt: true,
		},
		{
			name:         "gemini unparseable path 404",
			method:       http.MethodPost,
			target:       "/v1beta/models/gemini-2.5-flash",
			ua:           "google-genai/1.0",
			wantStatus:   404,
			wantBody:     geminiUnk404,
			wantLogLine:  `unsupported_endpoint method=POST path=/v1beta/models/{id} status=404 client="google-genai 1.0"`,
			wantGeminiRt: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newUnsupportedLogTestServer(t, "")
			buf := captureLogOutput(t)

			body := tc.body
			if body == "" {
				body = `{"secret":"DO_NOT_LOG"}`
			}
			req := httptest.NewRequest(tc.method, tc.target, strings.NewReader(body))
			if tc.ua != "" {
				req.Header.Set("User-Agent", tc.ua)
			}
			req.Header.Set("Authorization", "Bearer HEADER_SECRET")
			rr := httptest.NewRecorder()
			s.Handler().ServeHTTP(rr, req)

			if rr.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body=%s)", rr.Code, tc.wantStatus, rr.Body.String())
			}
			if gotCT := rr.Header().Get("Content-Type"); gotCT != "application/json" {
				t.Fatalf("Content-Type = %q, want application/json", gotCT)
			}
			if gotBody := rr.Body.String(); gotBody != tc.wantBody {
				t.Fatalf("body mismatch:\ngot:  %s\nwant: %s", gotBody, tc.wantBody)
			}

			logs := buf.String()
			if strings.Contains(logs, "SECRETKEY") || strings.Contains(logs, "HEADER_SECRET") || strings.Contains(logs, "DO_NOT_LOG") {
				t.Fatalf("log leaked sensitive data: %q", logs)
			}
			lines := nonEmptyLines(logs)
			foundUnsupported := false
			foundGeminiRoute := false
			for _, line := range lines {
				if line == tc.wantLogLine {
					foundUnsupported = true
				}
				if strings.HasPrefix(line, fmt.Sprintf("route=gemini status=%d ", tc.wantStatus)) {
					foundGeminiRoute = true
				}
			}
			if !foundUnsupported {
				t.Fatalf("missing expected log line:\nwant: %s\ngot:\n%s", tc.wantLogLine, logs)
			}
			if tc.wantGeminiRt && !foundGeminiRoute {
				t.Fatalf("missing existing route=gemini log line; got:\n%s", logs)
			}
			wantCount := 1
			if tc.wantGeminiRt {
				wantCount = 2
			}
			if len(lines) != wantCount {
				t.Fatalf("got %d log lines, want %d:\n%s", len(lines), wantCount, logs)
			}
		})
	}
}

func TestUnsupportedEndpointNativeNotFoundDirect(t *testing.T) {
	s := newUnsupportedLogTestServer(t, "")
	buf := captureLogOutput(t)

	cases := []struct {
		target string
		want   string
	}{
		{"/v1/responses/", `unsupported_endpoint method=GET path=/v1/responses/ status=404 client=""`},
		{"/v1/messages/secret", `unsupported_endpoint method=GET path=/v1/messages/{id} status=404 client=""`},
		{"/v1/tunedModels", `unsupported_endpoint method=GET path=/v1/tunedModels status=404 client=""`},
	}

	for _, tc := range cases {
		buf.Reset()
		req := httptest.NewRequest(http.MethodGet, tc.target, nil)
		rr := httptest.NewRecorder()
		if !s.nativeNotFound(rr, req) {
			t.Fatalf("nativeNotFound(%s) = false, want true", tc.target)
		}
		lines := nonEmptyLines(buf.String())
		if len(lines) != 1 || lines[0] != tc.want {
			t.Fatalf("nativeNotFound(%s) logs = %q, want [%q]", tc.target, lines, tc.want)
		}
	}
}

func TestUnsupportedEndpointSanitization(t *testing.T) {
	cases := []struct {
		name       string
		method     string
		target     string
		ua         string
		wantMethod string
		wantPath   string
		wantClient string
		forbid     []string
	}{
		{
			name:       "query key secret stripped",
			method:     http.MethodPost,
			target:     "/v1beta/models/my-secret-model:embedContent?key=AIzaSECRET&alt=sse",
			ua:         "sdk/1.0",
			wantMethod: "POST",
			wantPath:   "/v1beta/models/{id}:embedContent",
			wantClient: "sdk 1.0",
			forbid:     []string{"AIzaSECRET", "my-secret-model", "alt=sse", "key="},
		},
		{
			name:       "encoded slash cannot forge segment",
			method:     http.MethodPost,
			target:     "/v1/responses/secret%2Fcompact",
			ua:         "codex/1.0",
			wantMethod: "POST",
			wantPath:   "/v1/responses/{id}",
			wantClient: "codex 1.0",
			forbid:     []string{"secret", "compact", "%2F"},
		},
		{
			name:       "encoded newline cannot forge line",
			method:     http.MethodGet,
			target:     "/v1/responses/abc%0Aunsupported_endpoint%20method=GET",
			ua:         "codex/1.0",
			wantMethod: "GET",
			wantPath:   "/v1/responses/{id}",
			wantClient: "codex 1.0",
			forbid:     []string{"abc", "%0A", "\n", "method=GET\n"},
		},
		{
			name:       "encoded colon in gemini model name",
			method:     http.MethodPost,
			target:     "/v1beta/models/org%2Fsecret%3Akey:countTokens",
			ua:         "genai/1.0",
			wantMethod: "POST",
			wantPath:   "/v1beta/models/{id}:countTokens",
			wantClient: "genai 1.0",
			forbid:     []string{"org", "secret", "key", "%3A", "%2F"},
		},
		{
			name:       "encoded newline in gemini method suffix",
			method:     http.MethodPost,
			target:     "/v1beta/models/m:embedContent%0Aforged",
			ua:         "genai/1.0",
			wantMethod: "POST",
			wantPath:   "/v1beta/models/{id}:{id}",
			wantClient: "genai 1.0",
			forbid:     []string{"forged", "embedContent", "%0A"},
		},
		{
			name:       "long path truncated by segments",
			method:     http.MethodGet,
			target:     "/v1/responses/" + strings.Repeat("secret/", 20),
			ua:         "bot/1.0",
			wantMethod: "GET",
			wantPath:   "/v1/responses/{id}/{id}/{id}/{id}/{id}/{id}/...",
			wantClient: "bot 1.0",
			forbid:     []string{"secret"},
		},
		{
			name:       "long allowlisted path truncated by length",
			method:     http.MethodGet,
			target:     "/" + strings.Repeat("transcriptions/", 15),
			ua:         "bot/1.0",
			wantMethod: "GET",
			wantPath:   "/transcriptions/transcriptions/transcriptions/transcriptions/transcriptions/transcriptions/transcriptions/transcriptions/...",
			wantClient: "bot 1.0",
		},
		{
			name:       "unknown method becomes OTHER",
			method:     "PROPFIND",
			target:     "/v1/files/secret_file",
			ua:         "scanner/1.0",
			wantMethod: "OTHER",
			wantPath:   "/v1/files/{id}",
			wantClient: "scanner 1.0",
			forbid:     []string{"PROPFIND", "secret_file"},
		},
		{
			name:       "hostile user agent sanitized quoted and capped",
			method:     http.MethodGet,
			target:     "/v1/embeddings",
			ua:         "evil\"agent\\name/" + strings.Repeat("A", 80) + "\nforged=1 status=200",
			wantMethod: "GET",
			wantPath:   "/v1/embeddings",
			wantClient: `evil"agent\name ` + strings.Repeat("A", 32),
			forbid:     []string{"forged=1", "status=200"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newUnsupportedLogTestServer(t, "")
			buf := captureLogOutput(t)

			req := httptest.NewRequest(tc.method, tc.target, nil)
			req.Header.Set("User-Agent", tc.ua)
			s.logUnsupportedEndpoint(req, 404)

			lines := nonEmptyLines(buf.String())
			if len(lines) != 1 {
				t.Fatalf("got %d lines, want 1: %q", len(lines), buf.String())
			}
			line := lines[0]
			want := fmt.Sprintf("unsupported_endpoint method=%s path=%s status=404 client=%q",
				tc.wantMethod, tc.wantPath, tc.wantClient)
			if line != want {
				t.Fatalf("line mismatch:\ngot:  %s\nwant: %s", line, want)
			}
			if len(tc.wantPath) > maxUnsupportedPathLen {
				t.Fatalf("path length %d exceeds cap %d", len(tc.wantPath), maxUnsupportedPathLen)
			}
			for _, bad := range tc.forbid {
				if strings.Contains(line, bad) {
					t.Fatalf("line contains forbidden %q: %s", bad, line)
				}
			}
		})
	}
}

func TestUnsupportedEndpointPathLengthCap(t *testing.T) {
	// Eight 14-char allowlisted words = 120 bytes plus "/..." = 124 <= 128.
	got := normalizeUnsupportedPath("/" + strings.Repeat("transcriptions/", 8) + "extra")
	if len(got) > maxUnsupportedPathLen {
		t.Fatalf("len=%d exceeds %d: %q", len(got), maxUnsupportedPathLen, got)
	}
	if !strings.HasSuffix(got, "/...") {
		t.Fatalf("expected truncation marker in %q", got)
	}

	// Ensure a single allowlisted word repeated past maxUnsupportedPathLen never overflows.
	var parts []string
	for i := 0; i < 30; i++ {
		parts = append(parts, "transcriptions")
	}
	got2 := normalizeUnsupportedPath("/" + strings.Join(parts, "/"))
	if len(got2) > maxUnsupportedPathLen {
		t.Fatalf("len=%d exceeds %d: %q", len(got2), maxUnsupportedPathLen, got2)
	}
}

func TestUnsupportedEndpointRateLimitAndRepeatedCount(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s := newUnsupportedLogTestServer(t, "")
	s.unsupportedLog = newUnsupportedEndpointLimiter(func() time.Time { return now }, time.Minute, 16)
	buf := captureLogOutput(t)

	send := func(target, ua string) {
		req := httptest.NewRequest(http.MethodPost, target, nil)
		req.Header.Set("User-Agent", ua)
		s.logUnsupportedEndpoint(req, 404)
	}

	// First call emits immediately without repeated=.
	send("/v1/responses/compact", "codex-cli/0.48.0")
	// Repeats inside the 1-minute window are suppressed.
	now = now.Add(10 * time.Second)
	send("/v1/responses/compact", "codex-cli/0.48.0")
	now = now.Add(20 * time.Second)
	send("/v1/responses/compact", "codex-cli/0.48.0")
	now = now.Add(29 * time.Second)
	send("/v1/responses/compact", "codex-cli/0.48.0")

	// Different client is tracked separately and emits immediately.
	send("/v1/responses/compact", "other-cli/1.0")

	if got := nonEmptyLines(buf.String()); len(got) != 2 {
		t.Fatalf("before window expiry got %d lines, want 2:\n%s", len(got), buf.String())
	}

	// Advance past 1 minute from the first call: emits with repeated=3.
	now = now.Add(1 * time.Second)
	send("/v1/responses/compact", "codex-cli/0.48.0")

	// Advance another minute with no suppressed calls: repeated= omitted.
	now = now.Add(61 * time.Second)
	send("/v1/responses/compact", "codex-cli/0.48.0")

	lines := nonEmptyLines(buf.String())
	want := []string{
		`unsupported_endpoint method=POST path=/v1/responses/compact status=404 client="codex-cli 0.48.0"`,
		`unsupported_endpoint method=POST path=/v1/responses/compact status=404 client="other-cli 1.0"`,
		`unsupported_endpoint method=POST path=/v1/responses/compact status=404 client="codex-cli 0.48.0" repeated=3`,
		`unsupported_endpoint method=POST path=/v1/responses/compact status=404 client="codex-cli 0.48.0"`,
	}
	if len(lines) != len(want) {
		t.Fatalf("got %d lines, want %d:\ngot:\n%s", len(lines), len(want), buf.String())
	}
	for i := range want {
		if lines[i] != want[i] {
			t.Fatalf("line %d:\ngot:  %s\nwant: %s", i, lines[i], want[i])
		}
	}
}

func TestUnsupportedEndpointLimiterKeyCap(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	l := newUnsupportedEndpointLimiter(func() time.Time { return now }, time.Minute, 3)

	// Fill the 3 active slots.
	for i := 0; i < 3; i++ {
		emit, rep := l.allow(unsupportedEndpointKey{method: "GET", path: "/v1/embeddings", status: 404, client: fmt.Sprintf("c%d", i)})
		if !emit || rep != 0 {
			t.Fatalf("slot %d: emit=%v rep=%d, want true, 0", i, emit, rep)
		}
	}
	if len(l.entries) != 3 {
		t.Fatalf("entries len = %d, want 3", len(l.entries))
	}

	// Overflow keys coalesce into the overflow bucket without growing the map.
	emit, rep := l.allow(unsupportedEndpointKey{method: "GET", path: "/v1/embeddings", status: 404, client: "overflow1"})
	if !emit || rep != 0 {
		t.Fatalf("first overflow: emit=%v rep=%d, want true, 0", emit, rep)
	}
	for i := 2; i <= 5; i++ {
		emit, _ = l.allow(unsupportedEndpointKey{method: "GET", path: "/v1/embeddings", status: 404, client: fmt.Sprintf("overflow%d", i)})
		if emit {
			t.Fatalf("overflow%d should have been suppressed", i)
		}
	}
	if len(l.entries) > 3 {
		t.Fatalf("entries exceeded cap: %d > 3", len(l.entries))
	}

	// Advance past window: overflow emits repeated=4, and expired entries evict.
	now = now.Add(time.Minute)
	emit, rep = l.allow(unsupportedEndpointKey{method: "GET", path: "/v1/embeddings", status: 404, client: "fresh"})
	if !emit || rep != 0 {
		t.Fatalf("after expiry fresh key: emit=%v rep=%d, want true, 0", emit, rep)
	}
	if len(l.entries) != 1 {
		t.Fatalf("after eviction entries len = %d, want 1", len(l.entries))
	}
}

func TestUnsupportedEndpointLimiterOverflowRepeated(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	l := newUnsupportedEndpointLimiter(func() time.Time { return now }, time.Minute, 2)

	// Keep 2 slots permanently active across the overflow check.
	l.allow(unsupportedEndpointKey{method: "GET", path: "/v1/files", status: 404, client: "a"})
	l.allow(unsupportedEndpointKey{method: "GET", path: "/v1/files", status: 404, client: "b"})
	emit, _ := l.allow(unsupportedEndpointKey{method: "GET", path: "/v1/files", status: 404, client: "ov1"})
	if !emit {
		t.Fatal("expected first overflow to emit")
	}
	emit, _ = l.allow(unsupportedEndpointKey{method: "GET", path: "/v1/files", status: 404, client: "ov2"})
	if emit {
		t.Fatal("expected second overflow to suppress")
	}
	emit, _ = l.allow(unsupportedEndpointKey{method: "GET", path: "/v1/files", status: 404, client: "ov3"})
	if emit {
		t.Fatal("expected third overflow to suppress")
	}

	// Refresh a and b at t=30s (they remain active past t=60s? No, lastLogged is now=30s).
	now = now.Add(30 * time.Second)
	// Simulate active slots replaced right before t=60s using a slightly different check:
	l.mu.Lock()
	for k, e := range l.entries {
		e.lastLogged = now
		l.entries[k] = e
	}
	l.mu.Unlock()

	now = now.Add(31 * time.Second)
	emit, rep := l.allow(unsupportedEndpointKey{method: "GET", path: "/v1/files", status: 404, client: "ov4"})
	if !emit || rep != 2 {
		t.Fatalf("overflow after window: emit=%v rep=%d, want true, 2", emit, rep)
	}
	if len(l.entries) != 2 {
		t.Fatalf("entries len = %d, want 2", len(l.entries))
	}
}

func TestUnsupportedEndpointConcurrentRace(t *testing.T) {
	l := newUnsupportedEndpointLimiter(nil, time.Minute, 16)
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				l.allow(unsupportedEndpointKey{
					method: "POST",
					path:   "/v1/responses/compact",
					status: 404,
					client: fmt.Sprintf("client-%d", (id+i)%32),
				})
			}
		}(g)
	}
	wg.Wait()
	l.mu.Lock()
	n := len(l.entries)
	l.mu.Unlock()
	if n > 16 {
		t.Fatalf("entries exceeded cap under concurrency: %d > 16", n)
	}
}

func TestSupportedEndpointsAnd405LogNoUnsupportedLine(t *testing.T) {
	telDB := filepath.Join(t.TempDir(), "telemetry.db")
	s := newUnsupportedLogTestServer(t, telDB)
	buf := captureLogOutput(t)

	cases := []struct {
		method     string
		target     string
		wantStatus int
	}{
		{http.MethodGet, "/", 200},
		{http.MethodGet, "/livez", 200},
		{http.MethodGet, "/health", 200},
		{http.MethodGet, "/readyz", 503},
		{http.MethodGet, "/v1/models", 200},
		{http.MethodPost, "/v1/models", 405},
		{http.MethodGet, "/v1/chat/completions", 405},
		{http.MethodGet, "/v1/responses", 405},
		{http.MethodGet, "/v1/messages", 405},
		{http.MethodGet, "/v1/messages/count_tokens", 405},
		{http.MethodDelete, "/v1beta/models/gemini-2.5-flash:generateContent", 405},
		{http.MethodGet, "/v1beta/models", 200},
		{http.MethodGet, "/v1beta/models/does-not-exist", 404},
	}

	for _, tc := range cases {
		req := httptest.NewRequest(tc.method, tc.target, nil)
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, req)
		if rr.Code != tc.wantStatus {
			t.Fatalf("%s %s: status = %d, want %d (body=%s)", tc.method, tc.target, rr.Code, tc.wantStatus, rr.Body.String())
		}
	}

	if strings.Contains(buf.String(), "unsupported_endpoint") {
		t.Fatalf("supported/405 endpoints unexpectedly logged unsupported_endpoint:\n%s", buf.String())
	}

	// Unsupported calls must also write zero telemetry rows.
	for _, target := range []string{"/v1/responses/compact", "/v1/messages/batches", "/v1/embeddings", "/v1beta/models/m:embedContent"} {
		req := httptest.NewRequest(http.MethodPost, target, nil)
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, req)
	}
	if rec := s.Telemetry(); rec != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = rec.Flush(ctx)
		resp, err := rec.Store().QueryRequests(ctx, "24h", 0, telemetry.QueryFilter{Limit: 100}, time.Now().UTC())
		if err != nil {
			t.Fatalf("QueryRequests: %v", err)
		}
		if resp.Total != 0 || len(resp.Items) != 0 {
			t.Fatalf("expected 0 telemetry rows, got total=%d items=%d", resp.Total, len(resp.Items))
		}
	} else {
		t.Fatal("expected telemetry recorder to be enabled for test")
	}
}
