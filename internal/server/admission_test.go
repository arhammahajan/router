package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/arhammahajan/router/internal/config"
)

type admissionHarness struct {
	upstream *httptest.Server
	router   *httptest.Server
	server   *Server
	mu       sync.Mutex
	handler  func(w http.ResponseWriter, r *http.Request)
}

func newAdmissionHarness(t *testing.T, cfg *config.Config) *admissionHarness {
	t.Helper()
	h := &admissionHarness{
		handler: func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{}`))
		},
	}
	h.upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		h.mu.Lock()
		fn := h.handler
		h.mu.Unlock()
		fn(w, r)
	}))
	t.Cleanup(h.upstream.Close)
	for _, prov := range cfg.Providers {
		prov.BaseURL = h.upstream.URL
	}
	h.server = New(cfg)
	h.router = httptest.NewServer(h.server.Handler())
	t.Cleanup(h.router.Close)
	return h
}

func admissionResponseForPath(path string) string {
	switch {
	case strings.HasPrefix(path, "/v1/messages"):
		return `{"id":"m","type":"message","role":"assistant","model":"anth-up","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`
	case strings.HasPrefix(path, "/v1/responses"):
		return `{"id":"r","object":"response","model":"resp-up","output":[]}`
	case strings.Contains(path, ":generateContent"):
		return `{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}`
	default:
		return `{"id":"c","object":"chat.completion","created":1,"model":"chat-up","choices":[]}`
	}
}

type syncLogWriter struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (w *syncLogWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func (w *syncLogWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

func (w *syncLogWriter) Reset() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf.Reset()
}

func captureLogs(t *testing.T) *syncLogWriter {
	t.Helper()
	prev := log.Writer()
	lw := &syncLogWriter{}
	log.SetOutput(lw)
	t.Cleanup(func() { log.SetOutput(prev) })
	return lw
}

type trackingReadCloser struct {
	data []byte
	read atomic.Bool
	r    *strings.Reader
}

func newTrackingReadCloser(s string) *trackingReadCloser {
	return &trackingReadCloser{data: []byte(s), r: strings.NewReader(s)}
}

func (tr *trackingReadCloser) Read(p []byte) (int, error) {
	tr.read.Store(true)
	return tr.r.Read(p)
}

func (tr *trackingReadCloser) Close() error { return nil }

func TestAdmissionQueuedSucceedsAllIngresses(t *testing.T) {
	cases := []struct {
		name  string
		path  string
		route string
		body  string
	}{
		{
			name:  "chat",
			path:  "/v1/chat/completions",
			route: "route=chat ",
			body:  `{"model":"chat-model","messages":[{"role":"user","content":"Hi"}]}`,
		},
		{
			name:  "messages",
			path:  "/v1/messages",
			route: "route=anthropic ",
			body:  `{"model":"claude-haiku","max_tokens":16,"messages":[{"role":"user","content":"Hi"}]}`,
		},
		{
			name:  "responses",
			path:  "/v1/responses",
			route: "route=responses ",
			body:  `{"model":"resp-model","input":"Hi"}`,
		},
		{
			name:  "gemini",
			path:  "/v1beta/models/gem-flash:generateContent",
			route: "route=gemini ",
			body:  `{"contents":[{"role":"user","parts":[{"text":"Hi"}]}]}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lw := captureLogs(t)
			cfg := nativeCfg(t)
			cfg.Server.MaxGenerations = 1
			cfg.Server.MaxConnections = 8
			cfg.Server.GenerationQueueTimeout = 5
			cfg.Retry.Deadline = 10

			h := newAdmissionHarness(t, cfg)
			entered1 := make(chan struct{})
			release1 := make(chan struct{})
			var reqCount atomic.Int32
			h.handler = func(w http.ResponseWriter, r *http.Request) {
				n := reqCount.Add(1)
				if n == 1 {
					close(entered1)
					<-release1
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(admissionResponseForPath(r.URL.Path)))
			}

			queued := make(chan struct{}, 1)
			h.server.onQueueWait = func() {
				select {
				case queued <- struct{}{}:
				default:
				}
			}

			done1 := make(chan int, 1)
			go func() {
				status, _, _ := postNative(t, h.router.URL+tc.path, tc.body, nil)
				done1 <- status
			}()
			select {
			case <-entered1:
			case <-time.After(3 * time.Second):
				close(release1)
				t.Fatalf("first request did not reach upstream (status=%d)", <-done1)
			}

			done2 := make(chan int, 1)
			go func() {
				status, _, _ := postNative(t, h.router.URL+tc.path, tc.body, nil)
				done2 <- status
			}()

			select {
			case <-queued:
			case <-time.After(3 * time.Second):
				close(release1)
				t.Fatalf("second request did not enter queue wait")
			}

			close(release1)
			if s1 := <-done1; s1 != 200 {
				t.Fatalf("first request status=%d, want 200", s1)
			}
			if s2 := <-done2; s2 != 200 {
				t.Fatalf("queued request status=%d, want 200", s2)
			}
			if got := len(h.server.gens); got != 0 {
				t.Fatalf("slot leak: len(gens)=%d, want 0", got)
			}
			logs := lw.String()
			if !strings.Contains(logs, tc.route+"status=200") || !strings.Contains(logs, "queued_ms=") {
				t.Fatalf("expected %s with queued_ms= in logs, got:\n%s", tc.route, logs)
			}

			// Fast path (no wait) must NOT emit queued_ms=.
			lw.Reset()
			s3, _, _ := postNative(t, h.router.URL+tc.path, tc.body, nil)
			if s3 != 200 {
				t.Fatalf("fast-path request status=%d, want 200", s3)
			}
			if got := len(h.server.gens); got != 0 {
				t.Fatalf("slot leak after fast path: len(gens)=%d, want 0", got)
			}
			if fastLogs := lw.String(); strings.Contains(fastLogs, "queued_ms=") {
				t.Fatalf("fast-path request must not log queued_ms=, got:\n%s", fastLogs)
			}
		})
	}
}

func TestAdmissionQueueTimeout503AndRetryAfter(t *testing.T) {
	cases := []struct {
		name string
		path string
		body string
	}{
		{"chat", "/v1/chat/completions", `{"model":"chat-model","messages":[{"role":"user","content":"Hi"}]}`},
		{"messages", "/v1/messages", `{"model":"claude-haiku","max_tokens":16,"messages":[{"role":"user","content":"Hi"}]}`},
		{"responses", "/v1/responses", `{"model":"resp-model","input":"Hi"}`},
		{"gemini", "/v1beta/models/gem-flash:generateContent", `{"contents":[{"role":"user","parts":[{"text":"Hi"}]}]}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lw := captureLogs(t)
			cfg := nativeCfg(t)
			cfg.Server.MaxGenerations = 1
			cfg.Server.MaxConnections = 8
			cfg.Server.GenerationQueueTimeout = 0.08
			cfg.Retry.Deadline = 5

			h := newAdmissionHarness(t, cfg)
			entered1 := make(chan struct{})
			release1 := make(chan struct{})
			var calls atomic.Int32
			h.handler = func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 {
					close(entered1)
					<-release1
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(admissionResponseForPath(r.URL.Path)))
			}

			done1 := make(chan int, 1)
			go func() {
				status, _, _ := postNative(t, h.router.URL+tc.path, tc.body, nil)
				done1 <- status
			}()
			select {
			case <-entered1:
			case <-time.After(3 * time.Second):
				close(release1)
				t.Fatalf("first request did not reach upstream (status=%d)", <-done1)
			}

			status, hdr, data := postNative(t, h.router.URL+tc.path, tc.body, nil)
			if status != 503 {
				close(release1)
				t.Fatalf("timed-out queued request status=%d, want 503 body=%s", status, data)
			}
			if got := hdr.Get("Retry-After"); got != "1" {
				close(release1)
				t.Fatalf("Retry-After=%q, want %q", got, "1")
			}
			if got := calls.Load(); got != 1 {
				close(release1)
				t.Fatalf("upstream calls=%d, want 1 (queued request must not hit upstream)", got)
			}
			if !strings.Contains(lw.String(), "status=503") || !strings.Contains(lw.String(), "queued_ms=") {
				close(release1)
				t.Fatalf("expected status=503 with queued_ms= in logs, got:\n%s", lw.String())
			}

			close(release1)
			if s1 := <-done1; s1 != 200 {
				t.Fatalf("first request status=%d, want 200", s1)
			}
			if got := len(h.server.gens); got != 0 {
				t.Fatalf("slot leak: len(gens)=%d, want 0", got)
			}
		})
	}
}

func TestAdmissionZeroTimeoutImmediate503SkipsBodyRead(t *testing.T) {
	cfg := nativeCfg(t)
	cfg.Server.MaxGenerations = 1
	cfg.Server.GenerationQueueTimeout = 0
	srv := New(cfg)
	h := srv.Handler()

	// Hold the single slot directly.
	srv.gens <- struct{}{}
	defer func() {
		if got := len(srv.gens); got != 0 {
			t.Fatalf("slot leak: len(gens)=%d, want 0", got)
		}
	}()

	body := newTrackingReadCloser(`{"model":"chat-model","messages":[{"role":"user","content":"Hi"}]}`)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", body)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != 503 {
		t.Fatalf("status=%d, want 503 body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Retry-After"); got != "1" {
		t.Fatalf("Retry-After=%q, want %q", got, "1")
	}
	if body.read.Load() {
		t.Fatalf("timeout=0 immediate 503 must not read request body")
	}

	// Verify admissionResult contract directly for telemetry callers.
	body2 := newTrackingReadCloser(`{"model":"chat-model","messages":[{"role":"user","content":"Hi"}]}`)
	req2 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", body2)
	adm := srv.acquireGenerationAndReadBody(req2.Context(), httptest.NewRecorder(), req2)
	if adm.err == nil || adm.err.Status != 503 || !adm.rejected || adm.body != nil || adm.release != nil {
		t.Fatalf("unexpected immediate 503 admissionResult: %+v", adm)
	}
	if body2.read.Load() {
		t.Fatalf("acquireGenerationAndReadBody with timeout=0 must not read request body")
	}

	// Free slot and confirm clean state.
	<-srv.gens
}

func TestAdmissionClientDisconnectWhileQueued(t *testing.T) {
	cfg := nativeCfg(t)
	cfg.Server.MaxGenerations = 1
	cfg.Server.MaxConnections = 8
	cfg.Server.GenerationQueueTimeout = 5
	cfg.Retry.Deadline = 10

	h := newAdmissionHarness(t, cfg)
	entered1 := make(chan struct{})
	release1 := make(chan struct{})
	var calls atomic.Int32
	h.handler = func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			close(entered1)
			<-release1
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(admissionResponseForPath(r.URL.Path)))
	}

	queued := make(chan struct{}, 1)
	h.server.onQueueWait = func() {
		select {
		case queued <- struct{}{}:
		default:
		}
	}

	done1 := make(chan int, 1)
	go func() {
		status, _, _ := postNative(t, h.router.URL+"/v1/chat/completions",
			`{"model":"chat-model","messages":[{"role":"user","content":"Hi"}]}`, nil)
		done1 <- status
	}()
	select {
	case <-entered1:
	case <-time.After(3 * time.Second):
		close(release1)
		t.Fatalf("first request did not reach upstream (status=%d)", <-done1)
	}

	reqCtx, cancelReq := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, h.router.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"chat-model","messages":[{"role":"user","content":"Abandoned"}]}`))
	if err != nil {
		close(release1)
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")

	done2 := make(chan error, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			done2 <- err
			return
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		done2 <- nil
	}()

	select {
	case <-queued:
	case <-time.After(3 * time.Second):
		cancelReq()
		close(release1)
		t.Fatalf("second request did not enter queue wait")
	}

	// Disconnect client while queued.
	cancelReq()
	select {
	case <-done2:
	case <-time.After(3 * time.Second):
		close(release1)
		t.Fatalf("cancelled request did not return promptly")
	}
	// The client returns before the server sees the disconnect. Free the slot
	// only once the abandoned handler has exited, or it may still win the slot.
	for deadline := time.Now().Add(3 * time.Second); len(h.server.conns) > 1; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			close(release1)
			t.Fatal("server did not drop the disconnected request")
		}
	}

	// Release slot holder; the abandoned request must never hit upstream.
	close(release1)
	if s1 := <-done1; s1 != 200 {
		t.Fatalf("first request status=%d, want 200", s1)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("upstream calls=%d, want 1 (disconnected queued request must not reach upstream)", got)
	}

	// Wait until handler goroutine for the disconnected request exits and frees any state.
	// Send a follow-up request to prove the slot is usable.
	s3, _, data := postNative(t, h.router.URL+"/v1/chat/completions",
		`{"model":"chat-model","messages":[{"role":"user","content":"FollowUp"}]}`, nil)
	if s3 != 200 {
		t.Fatalf("follow-up request status=%d body=%s", s3, data)
	}
	if got := len(h.server.gens); got != 0 {
		t.Fatalf("slot leak: len(gens)=%d, want 0", got)
	}
}

func TestAdmissionDeadlineShorterThanQueueTimeoutGives504(t *testing.T) {
	cfg := nativeCfg(t)
	cfg.Server.MaxGenerations = 1
	cfg.Server.MaxConnections = 8
	cfg.Server.GenerationQueueTimeout = 5
	cfg.Retry.Deadline = 0.1

	h := newAdmissionHarness(t, cfg)
	// Hold the single slot directly so the test request enters the queue immediately.
	h.server.gens <- struct{}{}
	defer func() {
		<-h.server.gens
		if got := len(h.server.gens); got != 0 {
			t.Fatalf("slot leak: len(gens)=%d, want 0", got)
		}
	}()

	var calls atomic.Int32
	h.handler = func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(admissionResponseForPath(r.URL.Path)))
	}

	status, _, data := postNative(t, h.router.URL+"/v1/chat/completions",
		`{"model":"chat-model","messages":[{"role":"user","content":"Hi"}]}`, nil)
	if status != 504 {
		t.Fatalf("status=%d, want 504 body=%s", status, data)
	}
	if strings.Contains(string(data), "may have been accepted and billed") {
		t.Fatalf("queue 504 must not claim generation may have been accepted and billed, got %s", data)
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("upstream calls=%d, want 0", got)
	}
}

func TestAdmissionDistinguishesBodyErrorFromRejectionAndExposesBody(t *testing.T) {
	cfg := nativeCfg(t)
	cfg.Server.MaxGenerations = 1
	cfg.Server.GenerationQueueTimeout = 0.05
	srv := New(cfg)

	// Occupy the single slot.
	srv.gens <- struct{}{}
	defer func() {
		<-srv.gens
		if got := len(srv.gens); got != 0 {
			t.Fatalf("slot leak: len(gens)=%d, want 0", got)
		}
	}()

	// 1. Body-read failure (invalid gzip) -> rejected == false, err.Status == 400.
	badReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("not-gzip"))
	badReq.Header.Set("Content-Encoding", "gzip")
	adm := srv.acquireGenerationAndReadBody(badReq.Context(), httptest.NewRecorder(), badReq)
	if adm.err == nil || adm.err.Status != 400 || adm.rejected || adm.body != nil || adm.release != nil {
		t.Fatalf("expected body-read error with rejected=false, got %+v", adm)
	}

	// 2. Queue timeout after valid body read -> rejected == true, body exposed.
	payload := `{"model":"chat-model","messages":[{"role":"user","content":"Hello"}]}`
	timeoutReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(payload))
	rec := httptest.NewRecorder()
	adm = srv.acquireGenerationAndReadBody(timeoutReq.Context(), rec, timeoutReq)
	if adm.err == nil || adm.err.Status != 503 || !adm.rejected || adm.release != nil {
		t.Fatalf("expected 503 rejection, got %+v", adm)
	}
	if string(adm.body) != payload {
		t.Fatalf("expected body to be exposed on queue timeout, got %q", string(adm.body))
	}
	if rec.Header().Get("Retry-After") != "1" {
		t.Fatalf("expected Retry-After: 1 on queue timeout")
	}

	// 3. Cancelled ctx while queued (after valid body read) -> rejected == true, 504, body exposed, no billing message.
	ctx, cancel := context.WithCancel(context.Background())
	srv.onQueueWait = cancel
	cancelReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(payload))
	adm = srv.acquireGenerationAndReadBody(ctx, httptest.NewRecorder(), cancelReq)
	srv.onQueueWait = nil
	if adm.err == nil || adm.err.Status != 504 || !adm.rejected || adm.release != nil {
		t.Fatalf("expected 504 rejection on cancel while queued, got %+v", adm)
	}
	if string(adm.body) != payload {
		t.Fatalf("expected body to be exposed on cancel while queued, got %q", string(adm.body))
	}
	if strings.Contains(adm.err.Msg, "may have been accepted and billed") {
		t.Fatalf("unexpected billing wording: %q", adm.err.Msg)
	}

	// 4. Already-cancelled ctx before admission -> rejected == true, 504, body not read.
	doneCtx, doneCancel := context.WithCancel(context.Background())
	doneCancel()
	tracked := newTrackingReadCloser(payload)
	alreadyCancelledReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", tracked)
	adm = srv.acquireGenerationAndReadBody(doneCtx, httptest.NewRecorder(), alreadyCancelledReq)
	if adm.err == nil || adm.err.Status != 504 || !adm.rejected || adm.release != nil || adm.body != nil {
		t.Fatalf("expected immediate 504 on already-cancelled ctx, got %+v", adm)
	}
	if tracked.read.Load() {
		t.Fatalf("already-cancelled ctx must not read request body")
	}

	// 5. Double-calling release() releases exactly once.
	<-srv.gens
	okReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(payload))
	adm = srv.acquireGenerationAndReadBody(okReq.Context(), httptest.NewRecorder(), okReq)
	if adm.err != nil || adm.release == nil {
		t.Fatalf("expected fast-path success, got %+v", adm)
	}
	adm.release()
	adm.release()
	if got := len(srv.gens); got != 0 {
		t.Fatalf("expected len(gens)=0 after double release, got %d", got)
	}
	// Re-occupy for defer cleanup.
	srv.gens <- struct{}{}
}

func TestAdmissionBurst30With4Slots(t *testing.T) {
	cfg := nativeCfg(t)
	cfg.Server.MaxGenerations = 4
	cfg.Server.MaxConnections = 64
	cfg.Server.GenerationQueueTimeout = 10
	cfg.Retry.Deadline = 15

	h := newAdmissionHarness(t, cfg)
	var inflight, maxInflight atomic.Int32
	var total atomic.Int32
	h.handler = func(w http.ResponseWriter, r *http.Request) {
		cur := inflight.Add(1)
		for {
			prev := maxInflight.Load()
			if cur <= prev || maxInflight.CompareAndSwap(prev, cur) {
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
		inflight.Add(-1)
		total.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(admissionResponseForPath(r.URL.Path)))
	}

	const n = 30
	var wg sync.WaitGroup
	errs := make(chan string, n)
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func(i int) {
			defer wg.Done()
			var path, body string
			switch i % 4 {
			case 0:
				path = "/v1/chat/completions"
				body = `{"model":"chat-model","messages":[{"role":"user","content":"Hi"}]}`
			case 1:
				path = "/v1/messages"
				body = `{"model":"claude-haiku","max_tokens":16,"messages":[{"role":"user","content":"Hi"}]}`
			case 2:
				path = "/v1/responses"
				body = `{"model":"resp-model","input":"Hi"}`
			default:
				path = "/v1beta/models/gem-flash:generateContent"
				body = `{"contents":[{"role":"user","parts":[{"text":"Hi"}]}]}`
			}
			status, _, data := postNative(t, h.router.URL+path, body, nil)
			if status != 200 {
				var obj map[string]any
				_ = json.Unmarshal(data, &obj)
				errs <- path + " status=" + http.StatusText(status) + " body=" + string(data)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Errorf("burst request failed: %s", e)
	}
	if got := maxInflight.Load(); got > 4 {
		t.Fatalf("upstream saw max %d concurrent requests, want <= 4", got)
	}
	if got := total.Load(); got != n {
		t.Fatalf("upstream handled %d requests, want %d", got, n)
	}
	if got := len(h.server.gens); got != 0 {
		t.Fatalf("slot leak after burst: len(gens)=%d, want 0", got)
	}
}

func TestAdmissionCountTokensBypassesQueue(t *testing.T) {
	cfg := nativeCfg(t)
	cfg.Server.MaxGenerations = 1
	cfg.Server.MaxConnections = 8
	cfg.Server.GenerationQueueTimeout = 5
	cfg.Retry.Deadline = 10

	h := newAdmissionHarness(t, cfg)
	entered1 := make(chan struct{})
	release1 := make(chan struct{})
	h.handler = func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/count_tokens") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"input_tokens":7}`))
			return
		}
		close(entered1)
		<-release1
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(admissionResponseForPath(r.URL.Path)))
	}

	done1 := make(chan int, 1)
	go func() {
		status, _, _ := postNative(t, h.router.URL+"/v1/chat/completions",
			`{"model":"chat-model","messages":[{"role":"user","content":"Hi"}]}`, nil)
		done1 <- status
	}()
	select {
	case <-entered1:
	case <-time.After(3 * time.Second):
		close(release1)
		t.Fatalf("first request did not reach upstream (status=%d)", <-done1)
	}

	status, _, data := postNative(t, h.router.URL+"/v1/messages/count_tokens",
		`{"model":"count-model","messages":[{"role":"user","content":"Hi"}]}`, nil)
	close(release1)
	if status != 200 {
		t.Fatalf("count_tokens must bypass held generation slot without queuing, got %d body=%s", status, data)
	}
	if got := <-done1; got != 200 {
		t.Fatalf("first request status=%d, want 200", got)
	}
	if got := len(h.server.gens); got != 0 {
		t.Fatalf("slot leak: len(gens)=%d, want 0", got)
	}
}
