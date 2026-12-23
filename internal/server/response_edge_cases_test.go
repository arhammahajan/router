package server

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/arhammahajan/router/internal/config"
)

// An upstream error larger than max_body_bytes keeps its status and body.
func TestNativeErrorLargerThanBodyLimit(t *testing.T) {
	body := fmt.Sprintf(`{"type":"error","error":{"type":"rate_limit_error","message":%q}}`, strings.Repeat("x", 3000))
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, body)
	}))
	defer up.Close()
	cfg := codeAssistTestConfig([]config.Model{{Name: "m", Provider: "up", Upstream: "m"}}, nil)
	cfg.Server.MaxBodyBytes = 2000
	cfg.Retry = config.Retry{MaxAttempts: 1, Deadline: 5}
	cfg.Providers["up"].BaseURL = up.URL
	rec := httptest.NewRecorder()
	New(cfg).Handler().ServeHTTP(rec, httptest.NewRequest("POST", "/v1/messages",
		strings.NewReader(`{"model":"m","max_tokens":5,"messages":[{"role":"user","content":"hi"}]}`)))
	if rec.Code != http.StatusTooManyRequests || rec.Body.String() != body {
		t.Fatalf("status=%d body=%.200s", rec.Code, rec.Body.String())
	}
}

func TestResponseWritersIgnoreInterimStatus(t *testing.T) {
	for name, tc := range map[string]struct {
		wrap    func(http.ResponseWriter) http.ResponseWriter
		forward bool
	}{
		"vision": {func(w http.ResponseWriter) http.ResponseWriter { return newVisionLossResponseWriter(w) }, true},
		"watcher": {func(w http.ResponseWriter) http.ResponseWriter {
			return &responseWatcher{ResponseWriter: w, limit: 1000}
		}, true},
		"attempt": {func(w http.ResponseWriter) http.ResponseWriter { return newAttemptResponseWriter(w, nil) }, false},
	} {
		t.Run(name, func(t *testing.T) {
			spy := &commitSpyWriter{hdr: make(http.Header)}
			w := tc.wrap(spy)
			w.WriteHeader(http.StatusEarlyHints)
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "body")
			want := []int{200}
			if tc.forward {
				want = []int{103, 200}
			}
			if fmt.Sprint(spy.statuses) != fmt.Sprint(want) || spy.body.String() != "body" {
				t.Fatalf("statuses=%v body=%q, want %v", spy.statuses, spy.body.String(), want)
			}
			if rw, ok := w.(*responseWatcher); ok && (rw.failed || rw.status != 200) {
				t.Fatalf("watcher failed=%v status=%d", rw.failed, rw.status)
			}
		})
	}
	rec := newInternalResponseRecorder(100)
	rec.WriteHeader(http.StatusEarlyHints)
	rec.WriteHeader(http.StatusBadGateway)
	if rec.status != http.StatusBadGateway {
		t.Fatalf("recorder status=%d", rec.status)
	}
}

func TestCodeAssistEmptyLists(t *testing.T) {
	open := codeAssistTestConfig(nil, nil)
	locked := codeAssistTestConfig(nil, nil)
	locked.Server.AuthMode, locked.Server.APIKeys = "required", []string{"rk"}
	for _, tc := range []struct {
		cfg    *config.Config
		method string
		path   string
		want   int
	}{
		{open, "GET", "/v1internal/cascadeNuxes?page_size=1000", 200},
		{open, "GET", "/v1internal/buildWithGooglePlugins", 200},
		{open, "POST", "/v1internal/cascadeNuxes", 405},
		{open, "GET", "/v1internal/other", 404},
		{open, "GET", "/v1internal:cascadeNuxes", 405},
		{locked, "GET", "/v1internal/cascadeNuxes", 401},
		{locked, "GET", "/ca/rk/v1internal/cascadeNuxes", 200},
		{locked, "GET", "/ca/bad/v1internal/cascadeNuxes", 401},
		{locked, "GET", "/ca/rk/v1internal/other", 404},
	} {
		rec := httptest.NewRecorder()
		New(tc.cfg).Handler().ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
		if rec.Code != tc.want || (tc.want == 200 && rec.Body.String() != "{}") {
			t.Errorf("%s %s = %d %s, want %d", tc.method, tc.path, rec.Code, rec.Body.String(), tc.want)
		}
	}
	r := httptest.NewRequest("GET", "/ca/rk/v1internal/cascadeNuxes", nil)
	if got := telemetryEndpointPath(r); got != "/v1internal/cascadeNuxes" {
		t.Errorf("endpoint path = %q", got)
	}
}
