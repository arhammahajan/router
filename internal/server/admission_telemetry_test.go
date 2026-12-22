package server

import (
	"context"
	"database/sql"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/protocol"
	"github.com/arhammahajan/router/internal/telemetry"
)

func queryAdmissionRows(t *testing.T, db *sql.DB) []telemetry.RequestRecord {
	t.Helper()
	rows, err := db.Query(`
		SELECT id, ts, model, requested_model, provider, provider_kind, account_id,
		       ingress, upstream, endpoint, transport, stream, status,
		       error_class, error_detail, api_key_id, api_key_label, client_name,
		       routing_ms, connect_ms, ttft_ms, duration_ms,
		       input_tokens, cache_read_tokens, cache_write_tokens, output_tokens, reasoning_tokens, cost_usd
		FROM requests ORDER BY ts ASC, rowid ASC`)
	if err != nil {
		t.Fatalf("query requests: %v", err)
	}
	defer rows.Close()
	var out []telemetry.RequestRecord
	for rows.Next() {
		var r telemetry.RequestRecord
		var stream int
		if err := rows.Scan(
			&r.ID, &r.TS, &r.Model, &r.RequestedModel, &r.Provider, &r.ProviderKind, &r.AccountID,
			&r.Ingress, &r.Upstream, &r.Endpoint, &r.Transport, &stream, &r.Status,
			&r.ErrorClass, &r.ErrorDetail, &r.APIKeyID, &r.APIKeyLabel, &r.ClientName,
			&r.RoutingMS, &r.ConnectMS, &r.TTFTMS, &r.DurationMS,
			&r.InputTokens, &r.CacheReadTokens, &r.CacheWriteTokens, &r.OutputTokens, &r.ReasoningTokens, &r.CostUSD,
		); err != nil {
			t.Fatalf("scan: %v", err)
		}
		r.Stream = stream != 0
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows err: %v", err)
	}
	return out
}

func newAdmissionTestServer(t *testing.T, dbPath string, withTel bool) *Server {
	t.Helper()
	cfg := testTelemetryConfig(t, "http://127.0.0.1:9", config.DialectOpenAIChat, dbPath)
	cfg.Server.MaxConnections = 1
	cfg.Server.MaxGenerations = 1
	cfg.Server.GenerationQueueTimeout = 0
	if !withTel {
		cfg.Telemetry = nil
	}
	srv := New(cfg)
	if withTel {
		t.Cleanup(func() { srv.CloseTelemetry(context.Background()) })
	}
	return srv
}

var overloadLogRe = regexp.MustCompile(`route=([a-z]+) overloaded limit=([a-z_]+) request_id=(req_[0-9a-f]+[0-9A-F]{8})`)

func TestRecordAdmissionRejectMaxGenerationsAllIngresses(t *testing.T) {
	cases := []struct {
		name         string
		path         string
		target       string
		route        string
		ingress      string
		body         string
		authHdr      string
		authVal      string
		wantModel    string
		queueTimeout float64
	}{
		{
			name:    "chat",
			path:    "/v1/chat/completions",
			target:  "/v1/chat/completions",
			route:   "chat",
			ingress: config.DialectOpenAIChat,
			body:    `{"model":"gpt-4o","messages":[{"role":"user","content":"BODY_SECRET_CHAT_12345"}]}`,
			authHdr: "Authorization",
			authVal: "Bearer sk-client-secret-9999",
		},
		{
			name:    "messages",
			path:    "/v1/messages",
			target:  "/v1/messages",
			route:   "anthropic",
			ingress: config.DialectAnthropic,
			body:    `{"model":"gpt-4o","max_tokens":16,"messages":[{"role":"user","content":"BODY_SECRET_ANTH_12345"}]}`,
			authHdr: "x-api-key",
			authVal: "sk-client-secret-9999",
		},
		{
			name:    "responses",
			path:    "/v1/responses",
			target:  "/v1/responses",
			route:   "responses",
			ingress: config.DialectOpenAIResponses,
			body:    `{"model":"gpt-4o","input":"BODY_SECRET_RESP_12345"}`,
			authHdr: "Authorization",
			authVal: "Bearer sk-client-secret-9999",
		},
		{
			name:      "gemini",
			path:      "/v1beta/models/gemini-2.5-flash:generateContent",
			target:    "/v1beta/models/gemini-2.5-flash:generateContent?key=sk-client-secret-9999",
			route:     "gemini",
			ingress:   config.DialectGemini,
			body:      `{"contents":[{"role":"user","parts":[{"text":"BODY_SECRET_GEM_12345"}]}]}`,
			wantModel: "gemini-2.5-flash",
		},
	}

	// A request that queued has had its body read, so its model is known; an
	// immediate rejection only knows the model when it is in the URL.
	base := cases
	for _, tc := range base {
		tc.name += "_queued"
		tc.queueTimeout = 0.02
		if tc.wantModel == "" {
			tc.wantModel = "gpt-4o"
		}
		cases = append(cases, tc)
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dbPath := filepath.Join(t.TempDir(), "telemetry.db")
			srv := newAdmissionTestServer(t, dbPath, true)
			srv.cfg.Server.GenerationQueueTimeout = tc.queueTimeout
			logBuf := captureLogs(t)

			// Hold the single generation slot to force immediate 503 overload.
			srv.gens <- struct{}{}
			defer func() { <-srv.gens }()

			req := httptest.NewRequest(http.MethodPost, tc.target, strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("User-Agent", "codex-cli/0.48.0 (linux)")
			if tc.authHdr != "" {
				req.Header.Set(tc.authHdr, tc.authVal)
			}
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)

			if rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("status = %d, want 503; body=%s", rec.Code, rec.Body.String())
			}
			if err := srv.Telemetry().Flush(context.Background()); err != nil {
				t.Fatalf("flush: %v", err)
			}

			rows := queryAdmissionRows(t, srv.Telemetry().Store().DB())
			if len(rows) != 1 {
				t.Fatalf("got %d rows, want 1", len(rows))
			}
			r := rows[0]
			if r.Status != 503 || r.ErrorClass != telemetry.ErrClassOverloaded {
				t.Fatalf("status/class wrong: status=%d class=%q", r.Status, r.ErrorClass)
			}
			if r.ErrorDetail != "Router overloaded (max_generations)" {
				t.Fatalf("error_detail = %q, want %q", r.ErrorDetail, "Router overloaded (max_generations)")
			}
			if r.Provider != "" || r.ProviderKind != "" || r.AccountID != "" || r.Upstream != "" || r.Model != "" {
				t.Fatalf("expected empty provider/upstream/account/model, got %+v", r)
			}
			if r.RequestedModel != tc.wantModel {
				t.Fatalf("requested_model = %q, want %q", r.RequestedModel, tc.wantModel)
			}
			if r.Ingress != tc.ingress || r.Endpoint != tc.path {
				t.Fatalf("ingress/endpoint = %q/%q, want %q/%q", r.Ingress, r.Endpoint, tc.ingress, tc.path)
			}
			if r.ClientName != "codex-cli 0.48.0" {
				t.Fatalf("client_name = %q, want %q", r.ClientName, "codex-cli 0.48.0")
			}
			if r.APIKeyID != config.KeyFingerprint("sk-client-secret-9999") || r.APIKeyLabel != "laptop" {
				t.Fatalf("api key attribution wrong: id=%q label=%q", r.APIKeyID, r.APIKeyLabel)
			}
			if r.InputTokens != 0 || r.CacheReadTokens != 0 || r.CacheWriteTokens != 0 ||
				r.OutputTokens != 0 || r.ReasoningTokens != 0 || r.CostUSD != 0 {
				t.Fatalf("expected zero tokens and cost, got %+v", r)
			}
			if r.DurationMS < 0 {
				t.Fatalf("negative duration: %d", r.DurationMS)
			}

			// Verify journal log line matches row ID and route.
			logs := logBuf.String()
			m := overloadLogRe.FindStringSubmatch(logs)
			if m == nil {
				t.Fatalf("missing overloaded log line in %q", logs)
			}
			if m[1] != tc.route || m[2] != "max_generations" || m[3] != r.ID {
				t.Fatalf("log mismatch: got route=%q limit=%q id=%q, want route=%q limit=max_generations id=%q",
					m[1], m[2], m[3], tc.route, r.ID)
			}

			// Privacy check: no secret or body content in DB file or log.
			rawDB, err := os.ReadFile(dbPath)
			if err != nil {
				t.Fatal(err)
			}
			for _, forbidden := range []string{
				"sk-client-secret-9999",
				"BODY_SECRET_CHAT_12345",
				"BODY_SECRET_ANTH_12345",
				"BODY_SECRET_RESP_12345",
				"BODY_SECRET_GEM_12345",
			} {
				if strings.Contains(string(rawDB), forbidden) {
					t.Fatalf("DB contains secret/body %q", forbidden)
				}
				if strings.Contains(logs, forbidden) {
					t.Fatalf("log contains secret/body %q", forbidden)
				}
			}
		})
	}
}

func TestRecordGenerationRejectOnlyRecordsOverload(t *testing.T) {
	srv := newAdmissionTestServer(t, filepath.Join(t.TempDir(), "telemetry.db"), true)
	overloaded := &protocol.RouterError{Status: 503, Code: protocol.CodeOverloaded}
	longModel := `{"model":"evil\n` + strings.Repeat("m", 4096) + `"}`
	for _, adm := range []admissionResult{
		{err: &protocol.RouterError{Status: 413, Code: protocol.CodeInvalidRequest}},
		{rejected: true, err: &protocol.RouterError{Status: 504, Code: "request_deadline_exceeded"}},
		{rejected: true, err: overloaded, body: []byte("not json")},
		{rejected: true, err: overloaded, body: []byte(longModel)},
	} {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		srv.recordGenerationReject(req, config.DialectOpenAIChat, "", adm, time.Now())
	}
	if err := srv.Telemetry().Flush(context.Background()); err != nil {
		t.Fatalf("flush: %v", err)
	}
	rows := queryAdmissionRows(t, srv.Telemetry().Store().DB())
	if len(rows) != 2 {
		t.Fatalf("got %d rows, want 2 (only overloads)", len(rows))
	}
	models := map[string]bool{rows[0].RequestedModel: true, rows[1].RequestedModel: true}
	if want := "evil" + strings.Repeat("m", maxRejectedModelLen-4); !models[""] || !models[want] {
		t.Fatalf("requested models = %v, want blank and a sanitized, capped name", models)
	}
}

func TestHandlerMaxConnectionsRecordsOnlyGenerationPaths(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "telemetry.db")
	srv := newAdmissionTestServer(t, dbPath, true)
	logBuf := captureLogs(t)

	// Hold the single handler-level connection slot.
	srv.conns <- struct{}{}
	defer func() { <-srv.conns }()

	// Generation endpoints: all must record a telemetry row + log line.
	genCases := []struct {
		method    string
		target    string
		wantPath  string
		wantRoute string
		wantModel string
	}{
		{http.MethodPost, "/v1/chat/completions", "/v1/chat/completions", "chat", ""},
		{http.MethodPost, "/v1/messages", "/v1/messages", "anthropic", ""},
		{http.MethodPost, "/v1/responses", "/v1/responses", "responses", ""},
		{http.MethodPost, "/v1beta/models/gemini-2.5-pro:generateContent?key=sk-query-secret-xyz", "/v1beta/models/gemini-2.5-pro:generateContent", "gemini", "gemini-2.5-pro"},
		{http.MethodPost, "/v1beta/models/gemini-2.5-flash:streamGenerateContent?alt=sse&key=sk-query-secret-xyz", "/v1beta/models/gemini-2.5-flash:streamGenerateContent", "gemini", "gemini-2.5-flash"},
	}
	for _, tc := range genCases {
		req := httptest.NewRequest(tc.method, tc.target, strings.NewReader(`{"model":"m","input":"SECRET_BODY_CONNS"}`))
		req.Header.Set("Authorization", "Bearer sk-hdr-secret-abc")
		req.Header.Set("User-Agent", "test-client/1.0")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != 503 {
			t.Fatalf("%s status = %d, want 503", tc.target, rec.Code)
		}
	}

	// Non-generation endpoints: must log, must NOT write a telemetry row.
	nonGenCases := []struct {
		method string
		target string
	}{
		{http.MethodGet, "/v1/models"},
		{http.MethodGet, "/livez"},
		{http.MethodPost, "/v1/messages/count_tokens"},
		{http.MethodPost, "/v1beta/models/gemini-2.5-flash:countTokens"},
	}
	for _, tc := range nonGenCases {
		req := httptest.NewRequest(tc.method, tc.target, nil)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != 503 {
			t.Fatalf("%s status = %d, want 503", tc.target, rec.Code)
		}
	}

	if err := srv.Telemetry().Flush(context.Background()); err != nil {
		t.Fatalf("flush: %v", err)
	}

	rows := queryAdmissionRows(t, srv.Telemetry().Store().DB())
	if len(rows) != len(genCases) {
		t.Fatalf("got %d rows, want %d (non-gen endpoints must not record rows)", len(rows), len(genCases))
	}
	for i, tc := range genCases {
		r := rows[i]
		if r.Status != 503 || r.ErrorClass != telemetry.ErrClassOverloaded || r.ErrorDetail != "Router overloaded (max_connections)" {
			t.Fatalf("row %d wrong error fields: %+v", i, r)
		}
		if r.Endpoint != tc.wantPath || r.RequestedModel != tc.wantModel {
			t.Fatalf("row %d endpoint/model = %q/%q, want %q/%q", i, r.Endpoint, r.RequestedModel, tc.wantPath, tc.wantModel)
		}
		if r.Provider != "" || r.Model != "" || r.Upstream != "" || r.AccountID != "" {
			t.Fatalf("row %d expected empty provider/model/upstream/account: %+v", i, r)
		}
	}

	logs := logBuf.String()
	matches := overloadLogRe.FindAllStringSubmatch(logs, -1)
	wantLogCount := len(genCases) + len(nonGenCases)
	if len(matches) != wantLogCount {
		t.Fatalf("got %d overloaded log lines, want %d:\n%s", len(matches), wantLogCount, logs)
	}
	for _, m := range matches {
		if m[2] != "max_connections" {
			t.Fatalf("unexpected limit in log line %q", m[0])
		}
	}
	for _, forbidden := range []string{"sk-query-secret-xyz", "sk-hdr-secret-abc", "SECRET_BODY_CONNS", "?key="} {
		if strings.Contains(logs, forbidden) {
			t.Fatalf("log leaked %q:\n%s", forbidden, logs)
		}
	}
	rawDB, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"sk-query-secret-xyz", "sk-hdr-secret-abc", "SECRET_BODY_CONNS"} {
		if strings.Contains(string(rawDB), forbidden) {
			t.Fatalf("DB leaked %q", forbidden)
		}
	}
}

func TestAdmissionRejectWithTelemetryDisabled(t *testing.T) {
	srv := newAdmissionTestServer(t, "", false)
	if srv.Telemetry() != nil {
		t.Fatal("expected nil telemetry")
	}
	logBuf := captureLogs(t)

	// Handler max_connections rejection.
	srv.conns <- struct{}{}
	req1 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-4o"}`))
	req1.Header.Set("Authorization", "Bearer sk-client-secret-9999")
	rec1 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec1, req1)
	<-srv.conns
	if rec1.Code != 503 {
		t.Fatalf("conns status = %d, want 503", rec1.Code)
	}

	// Generation max_generations rejection.
	srv.gens <- struct{}{}
	req2 := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"gpt-4o","max_tokens":1,"messages":[{"role":"user","content":"hi"}]}`))
	req2.Header.Set("x-api-key", "sk-client-secret-9999")
	rec2 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec2, req2)
	<-srv.gens
	if rec2.Code != 503 {
		t.Fatalf("gens status = %d, want 503", rec2.Code)
	}

	matches := overloadLogRe.FindAllStringSubmatch(logBuf.String(), -1)
	if len(matches) != 2 {
		t.Fatalf("expected 2 overloaded log lines with telemetry disabled, got %d:\n%s", len(matches), logBuf.String())
	}
	if matches[0][1] != "chat" || matches[0][2] != "max_connections" || matches[0][3] == "" {
		t.Fatalf("unexpected first log match: %v", matches[0])
	}
	if matches[1][1] != "anthropic" || matches[1][2] != "max_generations" || matches[1][3] == "" {
		t.Fatalf("unexpected second log match: %v", matches[1])
	}
}

func TestAdmissionListenerRateLimitedLogging(t *testing.T) {
	var (
		mu      sync.Mutex
		curTime = time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
		lines   []string
	)
	l := &admissionListener{
		interval: time.Second,
		now: func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return curTime
		},
		logf: func(format string, args ...any) {
			mu.Lock()
			defer mu.Unlock()
			lines = append(lines, strings.TrimSpace(sprintf(format, args...)))
		},
	}

	// First rejection logs immediately with count=1.
	l.logRejection()
	// Burst of 4 more within the same second must be suppressed.
	for i := 0; i < 4; i++ {
		mu.Lock()
		curTime = curTime.Add(100 * time.Millisecond)
		mu.Unlock()
		l.logRejection()
	}
	if len(lines) != 1 || lines[0] != "listener overloaded limit=max_connections rejected=1" {
		t.Fatalf("after burst within 1s got %v", lines)
	}

	// Next rejection after 1s elapses carries the full pending count (4 + 1 = 5).
	mu.Lock()
	curTime = curTime.Add(time.Second)
	mu.Unlock()
	l.logRejection()
	if len(lines) != 2 || lines[1] != "listener overloaded limit=max_connections rejected=5" {
		t.Fatalf("after interval elapsed got %v", lines)
	}

	// Verify actual LimitListenerWithCapacity logs a summary on overload.
	logBuf := captureLogs(t)
	wrapped, addr := testWrappedListener(t, 1)
	admitted, _ := acceptLoop(wrapped)
	idle := dialRaw(t, addr)
	defer idle.Close()
	srvConn := waitAdmitted(t, admitted)
	defer srvConn.Close()

	for i := 0; i < 3; i++ {
		over := dialRaw(t, addr)
		_ = readOverload(t, over)
	}
	got := logBuf.String()
	count := strings.Count(got, "listener overloaded limit=max_connections rejected=")
	if count != 1 {
		t.Fatalf("expected exactly 1 rate-limited listener log line in tight burst, got %d:\n%s", count, got)
	}
}

func sprintf(format string, args ...any) string {
	var b strings.Builder
	log.New(&b, "", 0).Printf(format, args...)
	return b.String()
}
