package bifrost

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
)

// fakeService stands in for the SDK service without any I/O.
type fakeService struct {
	run       func(ctx context.Context) error
	shutdown  func(ctx context.Context) error
	shutCalls int
	mu        sync.Mutex
}

func (f *fakeService) Run(ctx context.Context) error {
	if f.run != nil {
		return f.run(ctx)
	}
	<-ctx.Done()
	return ctx.Err()
}

func (f *fakeService) Shutdown(ctx context.Context) error {
	f.mu.Lock()
	f.shutCalls++
	f.mu.Unlock()
	if f.shutdown != nil {
		return f.shutdown(ctx)
	}
	return nil
}

func (f *fakeService) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.shutCalls
}

func TestSettingsMode(t *testing.T) {
	cases := []struct {
		name string
		in   Settings
		want Mode
	}{
		{"empty disabled", Settings{}, Disabled},
		{"base_url external", FromFields("http://127.0.0.1:8080/v1", "", ""), External},
		{"base_url plus key external", FromFields("http://127.0.0.1:8080/v1", "secret", ""), External},
		{"config_path embedded", FromFields("", "", "bifrost.json"), Embedded},
		{"both embedded wins", FromFields("http://127.0.0.1:8080/v1", "secret", "bifrost.json"), Embedded},
	}
	for _, c := range cases {
		if got := c.in.Mode(); got != c.want {
			t.Errorf("%s: Mode() = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestSettingsValidate(t *testing.T) {
	const secret = "super-secret-token-value"
	cases := []struct {
		name    string
		in      Settings
		wantErr bool
	}{
		{"empty ok", Settings{}, false},
		{"key alone rejected", FromFields("", secret, ""), true},
		{"http ok", FromFields("http://127.0.0.1:8080/v1", "", ""), false},
		{"https ok", FromFields("https://bifrost.example.com/", secret, ""), false},
		{"missing scheme rejected", FromFields("127.0.0.1:8080", "", ""), true},
		{"userinfo rejected", FromFields("http://user@127.0.0.1:8080/", "", ""), true},
		{"query rejected", FromFields("http://127.0.0.1:8080/?x=1", "", ""), true},
		{"fragment rejected", FromFields("http://127.0.0.1:8080/#frag", "", ""), true},
		{"embedded missing base rejected", FromFields("", secret, "bifrost.json"), true},
		{"embedded with base ok", FromFields("http://127.0.0.1:8080/v1", secret, "bifrost.json"), false},
		{"embedded bad base rejected", FromFields("ftp://x/", secret, "bifrost.json"), true},
		{"embedded https loopback rejected", FromFields("https://127.0.0.1:8080/v1", secret, "bifrost.json"), true},
		{"embedded uppercase https rejected", FromFields("HTTPS://127.0.0.1:8080/v1", secret, "bifrost.json"), true},
		{"embedded https keyless rejected", FromFields("https://127.0.0.1:8080/v1", "", "bifrost.json"), true},
		{"embedded loopback ipv4 keyless ok", FromFields("http://127.0.0.1:8080/v1", "", "bifrost.json"), false},
		{"embedded loopback ipv4 alt keyless ok", FromFields("http://127.0.0.2:8080/v1", "", "bifrost.json"), false},
		{"embedded loopback ipv6 keyless ok", FromFields("http://[::1]:8080/v1", "", "bifrost.json"), false},
		{"embedded localhost keyless ok", FromFields("http://localhost:8080/v1", "", "bifrost.json"), false},
		{"embedded localhost fqdn keyless ok", FromFields("http://LOCALHOST.:8080/v1", "", "bifrost.json"), false},
		{"embedded wildcard ipv4 keyless rejected", FromFields("http://0.0.0.0:8080/v1", "", "bifrost.json"), true},
		{"embedded wildcard ipv6 keyless rejected", FromFields("http://[::]:8080/v1", "", "bifrost.json"), true},
		{"embedded lan ip keyless rejected", FromFields("http://192.168.1.10:8080/v1", "", "bifrost.json"), true},
		{"embedded hostname keyless rejected", FromFields("http://bifrost.internal:8080/v1", "", "bifrost.json"), true},
		{"embedded non-loopback whitespace key rejected", Settings{BaseURL: "http://0.0.0.0:8080/v1", APIKey: "   ", ConfigPath: "bifrost.json"}, true},
		{"embedded wildcard ipv4 with key ok", FromFields("http://0.0.0.0:8080/v1", secret, "bifrost.json"), false},
		{"embedded lan ip with key ok", FromFields("http://192.168.1.10:8080/v1", secret, "bifrost.json"), false},
		{"embedded hostname with key ok", FromFields("http://bifrost.internal:8080/v1", secret, "bifrost.json"), false},
		{"external non-loopback keyless ok", FromFields("http://192.168.1.10:8080/v1", "", ""), false},
		{"external hostname keyless ok", FromFields("https://bifrost.example.com/v1", "", ""), false},
	}
	for _, c := range cases {
		err := c.in.Validate()
		if (err != nil) != c.wantErr {
			t.Errorf("%s: Validate() err = %v, wantErr %v", c.name, err, c.wantErr)
			continue
		}
		if err != nil {
			if !strings.HasPrefix(err.Error(), "bifrost:") {
				t.Errorf("%s: error %q missing bifrost: prefix", c.name, err.Error())
			}
			if strings.Contains(err.Error(), secret) {
				t.Errorf("%s: error leaked api_key secret", c.name)
			}
		}
	}
}

func TestManagerDisabledNoop(t *testing.T) {
	m := newTestManager(Settings{})
	if m.Mode() != Disabled {
		t.Fatalf("Mode() = %v, want disabled", m.Mode())
	}
	if err := m.Start(context.Background()); err != nil {
		t.Fatalf("Start() = %v", err)
	}
	if m.Running() {
		t.Fatal("Running() = true, want false")
	}
	if err := m.Wait(); err != nil {
		t.Fatalf("Wait() = %v", err)
	}
	if err := m.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown() = %v", err)
	}
}

func TestManagerExternalNoop(t *testing.T) {
	built := 0
	m := newTestManager(
		FromFields("http://127.0.0.1:8080/v1", "k", ""),
		WithBuilder(func(Settings) (service, error) { built++; return &fakeService{}, nil }),
	)
	if m.Mode() != External {
		t.Fatalf("Mode() = %v, want external", m.Mode())
	}
	if err := m.Start(context.Background()); err != nil {
		t.Fatalf("Start() = %v", err)
	}
	if built != 0 {
		t.Fatalf("builder called %d times in external mode, want 0", built)
	}
	if m.Running() {
		t.Fatal("Running() = true, want false")
	}
	if err := m.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown() = %v", err)
	}
}

func TestManagerEmbeddedBuildError(t *testing.T) {
	sentinel := errors.New("no such config")
	var gotSettings Settings
	m := newTestManager(
		FromFields("http://127.0.0.1:8080/v1", "k", "missing.json"),
		WithBuilder(func(s Settings) (service, error) { gotSettings = s; return nil, sentinel }),
		WithStartupGrace(200*time.Millisecond),
	)
	if err := m.Start(context.Background()); !errors.Is(err, sentinel) {
		t.Fatalf("Start() = %v, want %v", err, sentinel)
	}
	if gotSettings.ConfigPath != "missing.json" || gotSettings.APIKey != "k" {
		t.Fatalf("builder received unexpected settings: %+v", gotSettings)
	}
	if err := m.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown() = %v", err)
	}
}

func TestManagerEmbeddedRunCancel(t *testing.T) {
	fake := &fakeService{}
	m := newTestManager(
		FromFields("http://127.0.0.1:8080/v1", "", "bifrost.json"),
		WithBuilder(func(Settings) (service, error) { return fake, nil }),
		WithStartupGrace(200*time.Millisecond),
	)
	ctx, cancel := context.WithCancel(context.Background())
	if err := m.Start(ctx); err != nil {
		t.Fatalf("Start() = %v", err)
	}
	if !m.Running() {
		t.Fatal("Running() = false, want true")
	}
	cancel()
	if err := m.Wait(); !errors.Is(err, context.Canceled) {
		t.Fatalf("Wait() = %v, want context.Canceled", err)
	}
	if err := m.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown() = %v, want nil (canceled Run is absorbed)", err)
	}
	if got := fake.calls(); got != 1 {
		t.Fatalf("Shutdown calls = %d, want 1", got)
	}
}

func TestManagerEmbeddedAsyncRunError(t *testing.T) {
	sentinel := errors.New("listen bind failure")
	fake := &fakeService{run: func(context.Context) error { return sentinel }}
	m := newTestManager(
		FromFields("http://127.0.0.1:8080/v1", "", "bifrost.json"),
		WithBuilder(func(Settings) (service, error) { return fake, nil }),
		WithStartupGrace(200*time.Millisecond),
	)
	if err := m.Start(context.Background()); !errors.Is(err, sentinel) {
		t.Fatalf("Start() = %v, want %v", err, sentinel)
	}
	if m.Running() {
		t.Fatal("Running() = true after failed Start, want false")
	}
	if err := m.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown() after failed Start = %v, want nil", err)
	}
}

func TestManagerShutdownIdempotent(t *testing.T) {
	fake := &fakeService{}
	m := newTestManager(
		FromFields("http://127.0.0.1:8080/v1", "", "bifrost.json"),
		WithBuilder(func(Settings) (service, error) { return fake, nil }),
		WithStartupGrace(200*time.Millisecond),
	)
	if err := m.Start(context.Background()); err != nil {
		t.Fatalf("Start() = %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := m.Shutdown(ctx); err != nil {
		t.Fatalf("first Shutdown() = %v", err)
	}
	if err := m.Shutdown(ctx); err != nil {
		t.Fatalf("second Shutdown() = %v", err)
	}
	if got := fake.calls(); got != 1 {
		t.Fatalf("Shutdown calls = %d, want exactly 1 shared sequence", got)
	}
}

func TestManagerDoubleStartRejected(t *testing.T) {
	m := newTestManager(Settings{})
	if err := m.Start(context.Background()); err != nil {
		t.Fatalf("first Start() = %v", err)
	}
	if err := m.Start(context.Background()); err == nil {
		t.Fatal("second Start() = nil, want already-started error")
	}
	_ = m.Shutdown(context.Background())
}

func newTestManager(s Settings, opts ...Option) *Manager {
	m := New(s, opts...)
	m.ready = func(context.Context) error { return nil }
	return m
}

func TestStartWaitsForAuthenticatedModelEndpoint(t *testing.T) {
	var requests atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" || r.Header.Get("Authorization") != "Bearer bifrost-key" {
			t.Error("readiness probe used wrong endpoint or credentials")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if requests.Add(1) < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"object":"list","data":[]}`))
	}))
	defer proxy.Close()
	m := New(FromFields(proxy.URL+"/v1", "bifrost-key", "config.json"),
		WithBuilder(func(Settings) (service, error) { return &fakeService{}, nil }),
		WithStartupGrace(time.Second))
	if err := m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if requests.Load() < 3 {
		t.Fatal("Start returned before the gateway was ready")
	}
	if err := m.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestStartCancelledBeforeReadiness(t *testing.T) {
	m := newTestManager(FromFields("http://127.0.0.1:8080/v1", "", "config.json"),
		WithBuilder(func(Settings) (service, error) { return &fakeService{}, nil }))
	m.ready = func(context.Context) error { return errors.New("not ready") }
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := m.Start(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Start = %v", err)
	}
	_ = m.Shutdown(context.Background())
}

func TestStartReadinessTimeoutStopsRun(t *testing.T) {
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer proxy.Close()
	m := New(FromFields(proxy.URL+"/v1", "", "config.json"),
		WithBuilder(func(Settings) (service, error) { return &fakeService{}, nil }),
		WithStartupGrace(120*time.Millisecond))
	err := m.Start(context.Background())
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Start = %v, want context.DeadlineExceeded", err)
	}
	if !strings.Contains(err.Error(), "unexpected HTTP status 401") || !strings.Contains(err.Error(), proxy.URL+"/v1/models") {
		t.Fatalf("Start error missing probe diagnostic: %v", err)
	}
	if err := m.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestShutdownDuringBuildStopsService(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	fake := &fakeService{}
	m := newTestManager(FromFields("http://127.0.0.1:8080/v1", "", "config.json"),
		WithBuilder(func(Settings) (service, error) {
			close(entered)
			<-release
			return fake, nil
		}))
	result := make(chan error, 1)
	go func() { result <- m.Start(context.Background()) }()
	<-entered
	if err := m.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-result; err == nil {
		t.Fatal("Start succeeded after Shutdown")
	}
	if fake.calls() != 1 {
		t.Fatal("built service was not shut down")
	}
}

func TestBuildSDKServiceWrapsLoadError(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.json")
	_, err := buildSDKService(FromFields("http://127.0.0.1:8080/v1", "", missing))
	if err == nil {
		t.Fatal("buildSDKService(missing) = nil, want error")
	}
	if !strings.Contains(err.Error(), "could not load embedded configuration") {
		t.Fatalf("error = %v, want load configuration context", err)
	}
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("error = %v, want wrapped os.ErrNotExist", err)
	}

	malformed := filepath.Join(t.TempDir(), "bad.json")
	if writeErr := os.WriteFile(malformed, []byte(`{"providers": [broken`), 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}
	_, err = buildSDKService(FromFields("http://127.0.0.1:8080/v1", "", malformed))
	if err == nil {
		t.Fatal("buildSDKService(malformed) = nil, want error")
	}
	if !strings.Contains(err.Error(), "could not load embedded configuration") {
		t.Fatalf("error = %v, want load configuration context", err)
	}
	if errors.Unwrap(err) == nil {
		t.Fatalf("error = %v, want wrapped underlying JSON error", err)
	}
}

func TestBuildSDKServiceRejectsKeylessNonLoopback(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "empty.json")
	if err := os.WriteFile(cfgPath, []byte(`{"providers":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, baseURL := range []string{
		"http://0.0.0.0:8080/v1",
		"http://[::]:8080/v1",
		"http://192.168.1.10:8080/v1",
		"http://bifrost.internal:8080/v1",
	} {
		_, err := buildSDKService(Settings{BaseURL: baseURL, APIKey: "  ", ConfigPath: cfgPath})
		if err == nil {
			t.Fatalf("buildSDKService(%q) = nil, want error", baseURL)
		}
		if !strings.Contains(err.Error(), "api_key") || !strings.Contains(err.Error(), "non-loopback") {
			t.Fatalf("buildSDKService(%q) error = %v, want non-loopback api_key error", baseURL, err)
		}
	}
}

func TestBuildSDKServiceRejectsHTTPS(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "empty.json")
	if err := os.WriteFile(cfgPath, []byte(`{"providers":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, baseURL := range []string{
		"https://127.0.0.1:8080/v1",
		"HTTPS://127.0.0.1:8080/v1",
	} {
		_, err := buildSDKService(FromFields(baseURL, "secret", cfgPath))
		if err == nil {
			t.Fatalf("buildSDKService(%q) = nil, want error", baseURL)
		}
		if !strings.Contains(err.Error(), "http://") {
			t.Fatalf("buildSDKService(%q) error = %v, want http:// scheme error", baseURL, err)
		}
	}
}

func TestLoadAccountEnvAndDefaults(t *testing.T) {
	t.Setenv("BIFROST_TEST_KEY_ENV", "resolved-env-key")
	t.Setenv("BIFROST_TEST_KEY_BRACE", "resolved-brace-key")
	t.Setenv("BIFROST_TEST_BASE_URL", "http://127.0.0.1:9999")
	t.Setenv("BIFROST_TEST_HEADER", "hdr-val")

	cfgPath := filepath.Join(t.TempDir(), "bifrost.json")
	raw := `{
		"initial_pool_size": 32,
		"drop_excess_requests": true,
		"providers": {
			"openai": {
				"keys": [
					{"value": "env.BIFROST_TEST_KEY_ENV"},
					{"id": "k2", "value": "${BIFROST_TEST_KEY_BRACE}", "weight": 2.5, "models": []}
				],
				"network_config": {
					"base_url": "${BIFROST_TEST_BASE_URL}",
					"extra_headers": {"X-Custom": "${BIFROST_TEST_HEADER}"}
				}
			}
		}
	}`
	if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}

	acc, err := loadAccount(cfgPath)
	if err != nil {
		t.Fatalf("loadAccount() = %v", err)
	}
	if acc.initialPoolSize != 32 || !acc.dropExcessRequests {
		t.Fatalf("top-level options not loaded: pool=%d drop=%v", acc.initialPoolSize, acc.dropExcessRequests)
	}

	providers, err := acc.GetConfiguredProviders()
	if err != nil || len(providers) != 1 || providers[0] != schemas.OpenAI {
		t.Fatalf("GetConfiguredProviders() = %v, %v", providers, err)
	}

	keys, err := acc.GetKeysForProvider(context.Background(), schemas.OpenAI)
	if err != nil || len(keys) != 2 {
		t.Fatalf("GetKeysForProvider() = %v, %v", keys, err)
	}
	if keys[0].Value.GetValue() != "resolved-env-key" {
		t.Fatalf("keys[0].Value = %q, want resolved-env-key", keys[0].Value.GetValue())
	}
	if keys[0].Weight != 1.0 {
		t.Fatalf("keys[0].Weight = %v, want default 1.0", keys[0].Weight)
	}
	if !keys[0].Models.IsUnrestricted() {
		t.Fatalf("keys[0].Models = %v, want unrestricted [*]", keys[0].Models)
	}
	if keys[1].Value.GetValue() != "resolved-brace-key" || keys[1].Weight != 2.5 {
		t.Fatalf("keys[1] = %+v", keys[1])
	}
	if !keys[1].Models.IsEmpty() {
		t.Fatalf("keys[1].Models = %v, want explicit empty list", keys[1].Models)
	}

	pCfg, err := acc.GetConfigForProvider(schemas.OpenAI)
	if err != nil {
		t.Fatalf("GetConfigForProvider() = %v", err)
	}
	if pCfg.NetworkConfig.BaseURL != "http://127.0.0.1:9999" {
		t.Fatalf("BaseURL = %q", pCfg.NetworkConfig.BaseURL)
	}
	if h := pCfg.NetworkConfig.ExtraHeaders["X-Custom"]; h.GetValue() != "hdr-val" {
		t.Fatalf("ExtraHeaders = %v", pCfg.NetworkConfig.ExtraHeaders)
	}
	if pCfg.NetworkConfig.DefaultRequestTimeoutInSeconds != schemas.DefaultRequestTimeoutInSeconds {
		t.Fatalf("DefaultRequestTimeoutInSeconds = %d, want %d", pCfg.NetworkConfig.DefaultRequestTimeoutInSeconds, schemas.DefaultRequestTimeoutInSeconds)
	}
	if pCfg.ConcurrencyAndBufferSize != schemas.DefaultConcurrencyAndBufferSize {
		t.Fatalf("ConcurrencyAndBufferSize = %+v, want %+v", pCfg.ConcurrencyAndBufferSize, schemas.DefaultConcurrencyAndBufferSize)
	}
}

func TestLoadAccountMissingEnvFailsCleanly(t *testing.T) {
	t.Run("env prefix missing", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "missing-env.json")
		raw := `{"providers":{"openai":{"keys":[{"value":"env.BIFROST_UNSET_VAR_XYZ"}]}}}`
		if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := loadAccount(cfgPath)
		if err == nil || !strings.Contains(err.Error(), "BIFROST_UNSET_VAR_XYZ") {
			t.Fatalf("loadAccount() = %v, want missing env var error", err)
		}
	})

	t.Run("brace expansion missing", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "missing-brace.json")
		raw := `{"providers":{"openai":{"keys":[{"value":"${BIFROST_UNSET_BRACE_XYZ}"}]}}}`
		if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := loadAccount(cfgPath)
		if err == nil || !strings.Contains(err.Error(), "BIFROST_UNSET_BRACE_XYZ") {
			t.Fatalf("loadAccount() = %v, want missing env var error", err)
		}
	})
}

func freeLocalAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

func TestEmbeddedEndToEnd(t *testing.T) {
	const upstreamKey = "upstream-secret-token"
	const routerKey = "router-client-token"

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+upstreamKey {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":{"message":"bad upstream key","type":"authentication_error"}}`)
			return
		}

		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"gpt-4o","object":"model","created":1700000000,"owned_by":"openai"}]}`)

		case "/v1/chat/completions":
			body, _ := io.ReadAll(r.Body)
			var req map[string]any
			_ = json.Unmarshal(body, &req)
			if model, _ := req["model"].(string); model == "rate-limited" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, `{"error":{"message":"slow down","type":"rate_limit_error","code":"rate_limit_exceeded"}}`)
				return
			}
			if stream, _ := req["stream"].(bool); stream {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				flusher, _ := w.(http.Flusher)
				chunks := []string{
					`{"id":"chatcmpl-stream-1","object":"chat.completion.chunk","created":1700000001,"model":"gpt-4o","choices":[{"index":0,"delta":{"role":"assistant","content":"hello "},"finish_reason":null}]}`,
					`{"id":"chatcmpl-stream-1","object":"chat.completion.chunk","created":1700000001,"model":"gpt-4o","choices":[{"index":0,"delta":{"content":"stream"},"finish_reason":"stop"}]}`,
				}
				for _, c := range chunks {
					_, _ = fmt.Fprintf(w, "data: %s\n\n", c)
					if flusher != nil {
						flusher.Flush()
					}
				}
				_, _ = io.WriteString(w, "data: [DONE]\n\n")
				if flusher != nil {
					flusher.Flush()
				}
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"chatcmpl-1","object":"chat.completion","created":1700000000,"model":"gpt-4o","choices":[{"index":0,"message":{"role":"assistant","content":"hello from chat"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":3,"total_tokens":8}}`)

		case "/v1/responses":
			body, _ := io.ReadAll(r.Body)
			var req map[string]any
			_ = json.Unmarshal(body, &req)
			if stream, _ := req["stream"].(bool); stream {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				flusher, _ := w.(http.Flusher)
				events := []struct {
					name string
					data string
				}{
					{"response.created", `{"type":"response.created","sequence_number":0,"response":{"id":"resp-stream-1","object":"response","created_at":1700000000,"status":"in_progress","model":"gpt-4o","output":[]}}`},
					{"response.output_item.added", `{"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"id":"msg-1","type":"message","status":"in_progress","role":"assistant","content":[]}}`},
					{"response.content_part.added", `{"type":"response.content_part.added","sequence_number":2,"item_id":"msg-1","output_index":0,"content_index":0,"part":{"type":"output_text","text":""}}`},
					{"response.output_text.delta", `{"type":"response.output_text.delta","sequence_number":3,"item_id":"msg-1","output_index":0,"content_index":0,"delta":"hello "}`},
					{"response.output_text.delta", `{"type":"response.output_text.delta","sequence_number":4,"item_id":"msg-1","output_index":0,"content_index":0,"delta":"responses"}`},
					{"response.output_text.done", `{"type":"response.output_text.done","sequence_number":5,"item_id":"msg-1","output_index":0,"content_index":0,"text":"hello responses"}`},
					{"response.content_part.done", `{"type":"response.content_part.done","sequence_number":6,"item_id":"msg-1","output_index":0,"content_index":0,"part":{"type":"output_text","text":"hello responses"}}`},
					{"response.output_item.done", `{"type":"response.output_item.done","sequence_number":7,"output_index":0,"item":{"id":"msg-1","type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"hello responses"}]}}`},
					{"response.completed", `{"type":"response.completed","sequence_number":8,"response":{"id":"resp-stream-1","object":"response","created_at":1700000000,"status":"completed","model":"gpt-4o","output":[{"id":"msg-1","type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"hello responses"}]}],"usage":{"input_tokens":6,"output_tokens":2,"total_tokens":8}}}`},
				}
				for _, ev := range events {
					_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.name, ev.data)
					if flusher != nil {
						flusher.Flush()
					}
				}
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"resp-1","object":"response","created_at":1700000000,"status":"completed","model":"gpt-4o","output":[{"id":"msg-1","type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"hello from responses"}]}],"usage":{"input_tokens":6,"output_tokens":3,"total_tokens":9}}`)

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	t.Setenv("TEST_BIFROST_OPENAI_KEY", upstreamKey)
	t.Setenv("TEST_BIFROST_UPSTREAM_URL", upstream.URL)

	cfgPath := filepath.Join(t.TempDir(), "bifrost.json")
	cfgJSON := fmt.Sprintf(`{
		"initial_pool_size": 16,
		"providers": {
			"openai": {
				"keys": [{"id": "oa-1", "value": "env.TEST_BIFROST_OPENAI_KEY"}],
				"network_config": {"base_url": %q},
				"concurrency_and_buffer_size": {"concurrency": 4, "buffer_size": 16}
			},
			"custom-openai": {
				"keys": [{"id": "co-1", "value": "${TEST_BIFROST_OPENAI_KEY}"}],
				"network_config": {"base_url": "${TEST_BIFROST_UPSTREAM_URL}"},
				"concurrency_and_buffer_size": {"concurrency": 4, "buffer_size": 16},
				"custom_provider_config": {"base_provider_type": "openai"}
			}
		}
	}`, upstream.URL)
	if err := os.WriteFile(cfgPath, []byte(cfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	listenAddr := freeLocalAddr(t)
	baseURL := "http://" + listenAddr + "/v1"
	rootURL := "http://" + listenAddr

	mgr := New(
		FromFields(baseURL, routerKey, cfgPath),
		WithStartupGrace(5*time.Second),
	)
	if mgr.Mode() != Embedded {
		t.Fatalf("Mode() = %v, want Embedded", mgr.Mode())
	}
	if err := mgr.Start(context.Background()); err != nil {
		t.Fatalf("Start() = %v", err)
	}
	defer func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = mgr.Shutdown(shutCtx)
	}()
	if !mgr.Running() {
		t.Fatal("Running() = false after Start, want true")
	}

	httpClient := &http.Client{
		Timeout:   5 * time.Second,
		Transport: &http.Transport{},
	}
	defer httpClient.CloseIdleConnections()

	// 1. Auth enforcement: missing / wrong key rejected; Bearer, x-api-key, x-goog-api-key accepted.
	t.Run("auth", func(t *testing.T) {
		resp, err := httpClient.Get(baseURL + "/models")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("no-auth status = %d, want 401", resp.StatusCode)
		}

		req, _ := http.NewRequest(http.MethodGet, baseURL+"/models", nil)
		req.Header.Set("Authorization", "Bearer wrong-key")
		resp, err = httpClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("wrong-key status = %d, want 401", resp.StatusCode)
		}

		for header, value := range map[string]string{
			"Authorization":  "Bearer " + routerKey,
			"x-api-key":      routerKey,
			"x-goog-api-key": routerKey,
		} {
			req, _ := http.NewRequest(http.MethodGet, baseURL+"/models", nil)
			req.Header.Set(header, value)
			resp, err := httpClient.Do(req)
			if err != nil {
				t.Fatalf("header %s request failed: %v", header, err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("header %s status = %d, want 200", header, resp.StatusCode)
			}
		}

		// Anthropic path returns Anthropic error envelope on 401.
		req, _ = http.NewRequest(http.MethodPost, rootURL+"/anthropic/v1/messages", strings.NewReader(`{}`))
		resp, err = httpClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized || !strings.Contains(string(body), `"type":"error"`) {
			t.Fatalf("anthropic 401 = %d %s", resp.StatusCode, string(body))
		}
	})

	// 2. GET /v1/models
	t.Run("models", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodGet, baseURL+"/models", nil)
		req.Header.Set("Authorization", "Bearer "+routerKey)
		resp, err := httpClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /v1/models status = %d", resp.StatusCode)
		}
		var list struct {
			Object string `json:"object"`
			Data   []struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
			t.Fatal(err)
		}
		if list.Object != "list" {
			t.Fatalf("object = %q, want list", list.Object)
		}
		ids := map[string]bool{}
		for _, m := range list.Data {
			ids[m.ID] = true
		}
		if !ids["openai/gpt-4o"] || !ids["custom-openai/gpt-4o"] {
			t.Fatalf("models = %v, want openai/gpt-4o and custom-openai/gpt-4o", ids)
		}
	})

	// 3. POST /v1/chat/completions (non-streaming, both standard & custom provider)
	t.Run("chat_completions_non_stream", func(t *testing.T) {
		for _, model := range []string{"openai/gpt-4o", "custom-openai/gpt-4o"} {
			payload := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hi"}]}`, model)
			req, _ := http.NewRequest(http.MethodPost, baseURL+"/chat/completions", strings.NewReader(payload))
			req.Header.Set("Authorization", "Bearer "+routerKey)
			req.Header.Set("Content-Type", "application/json")
			resp, err := httpClient.Do(req)
			if err != nil {
				t.Fatalf("%s: %v", model, err)
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("%s: status = %d, body = %s", model, resp.StatusCode, string(body))
			}
			if !strings.Contains(string(body), "hello from chat") {
				t.Fatalf("%s: unexpected body = %s", model, string(body))
			}
		}
	})

	// 4. POST /v1/chat/completions (streaming SSE)
	t.Run("chat_completions_stream", func(t *testing.T) {
		payload := `{"model":"openai/gpt-4o","stream":true,"messages":[{"role":"user","content":"hi"}]}`
		req, _ := http.NewRequest(http.MethodPost, baseURL+"/chat/completions", strings.NewReader(payload))
		req.Header.Set("Authorization", "Bearer "+routerKey)
		req.Header.Set("Content-Type", "application/json")
		resp, err := httpClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(resp.Body)
			t.Fatalf("status = %d, body = %s", resp.StatusCode, string(body))
		}
		if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
			t.Fatalf("Content-Type = %q, want text/event-stream", ct)
		}
		var text strings.Builder
		sawDone := false
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			line := sc.Text()
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			data := strings.TrimPrefix(line, "data: ")
			if data == "[DONE]" {
				sawDone = true
				continue
			}
			var chunk struct {
				Choices []struct {
					Delta struct {
						Content string `json:"content"`
					} `json:"delta"`
				} `json:"choices"`
			}
			if err := json.Unmarshal([]byte(data), &chunk); err == nil && len(chunk.Choices) > 0 {
				text.WriteString(chunk.Choices[0].Delta.Content)
			}
		}
		if !sawDone {
			t.Fatal("chat stream missing data: [DONE]")
		}
		if got := text.String(); got != "hello stream" {
			t.Fatalf("chat stream text = %q, want %q", got, "hello stream")
		}
	})

	// 5. POST /v1/responses (non-streaming and streaming)
	t.Run("responses", func(t *testing.T) {
		payload := `{"model":"openai/gpt-4o","input":"hello"}`
		req, _ := http.NewRequest(http.MethodPost, baseURL+"/responses", strings.NewReader(payload))
		req.Header.Set("Authorization", "Bearer "+routerKey)
		req.Header.Set("Content-Type", "application/json")
		resp, err := httpClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "hello from responses") {
			t.Fatalf("responses non-stream = %d %s", resp.StatusCode, string(body))
		}

		streamPayload := `{"model":"openai/gpt-4o","stream":true,"input":"hello"}`
		req, _ = http.NewRequest(http.MethodPost, baseURL+"/responses", strings.NewReader(streamPayload))
		req.Header.Set("Authorization", "Bearer "+routerKey)
		req.Header.Set("Content-Type", "application/json")
		resp, err = httpClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		rawStream, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("responses stream status = %d, body = %s", resp.StatusCode, string(rawStream))
		}
		if !bytes.Contains(rawStream, []byte("event: response.output_text.delta")) || !bytes.Contains(rawStream, []byte("event: response.completed")) {
			t.Fatalf("responses stream missing expected SSE events: %s", string(rawStream))
		}
	})

	// 6. POST /anthropic/v1/messages & POST /v1/messages (non-streaming and streaming)
	t.Run("anthropic_messages", func(t *testing.T) {
		for _, endpoint := range []string{rootURL + "/anthropic/v1/messages", baseURL + "/messages"} {
			payload := `{"model":"openai/gpt-4o","max_tokens":64,"messages":[{"role":"user","content":"hello"}]}`
			req, _ := http.NewRequest(http.MethodPost, endpoint, strings.NewReader(payload))
			req.Header.Set("x-api-key", routerKey)
			req.Header.Set("Content-Type", "application/json")
			resp, err := httpClient.Do(req)
			if err != nil {
				t.Fatalf("%s: %v", endpoint, err)
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("%s status = %d, body = %s", endpoint, resp.StatusCode, string(body))
			}
			var msg struct {
				Type    string `json:"type"`
				Role    string `json:"role"`
				Content []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
			}
			if err := json.Unmarshal(body, &msg); err != nil {
				t.Fatalf("%s decode: %v (%s)", endpoint, err, string(body))
			}
			if msg.Type != "message" || msg.Role != "assistant" || len(msg.Content) == 0 || msg.Content[0].Text != "hello from responses" {
				t.Fatalf("%s unexpected response: %s", endpoint, string(body))
			}
		}

		// Streaming Anthropic messages
		streamPayload := `{"model":"openai/gpt-4o","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hello"}]}`
		req, _ := http.NewRequest(http.MethodPost, rootURL+"/anthropic/v1/messages", strings.NewReader(streamPayload))
		req.Header.Set("x-api-key", routerKey)
		req.Header.Set("Content-Type", "application/json")
		resp, err := httpClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		rawStream, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("anthropic stream status = %d, body = %s", resp.StatusCode, string(rawStream))
		}
		streamText := string(rawStream)
		if !strings.Contains(streamText, "event: message_start") ||
			!strings.Contains(streamText, "event: content_block_delta") ||
			!strings.Contains(streamText, "event: message_stop") {
			t.Fatalf("anthropic stream missing lifecycle events: %s", streamText)
		}
	})

	// 7. Error propagation & request validation (429 upstream, 400 invalid JSON, 405 method)
	t.Run("errors_and_validation", func(t *testing.T) {
		// Upstream 429 propagated cleanly.
		req, _ := http.NewRequest(http.MethodPost, baseURL+"/chat/completions", strings.NewReader(`{"model":"openai/rate-limited","messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Authorization", "Bearer "+routerKey)
		req.Header.Set("Content-Type", "application/json")
		resp, err := httpClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusTooManyRequests || !strings.Contains(string(body), "slow down") {
			t.Fatalf("rate-limit response = %d %s, want 429 with message", resp.StatusCode, string(body))
		}

		// Invalid JSON -> 400.
		req, _ = http.NewRequest(http.MethodPost, baseURL+"/chat/completions", strings.NewReader(`{not-json`))
		req.Header.Set("Authorization", "Bearer "+routerKey)
		resp, err = httpClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("invalid JSON status = %d, want 400", resp.StatusCode)
		}

		// Wrong HTTP method -> 405.
		req, _ = http.NewRequest(http.MethodPost, baseURL+"/models", nil)
		req.Header.Set("Authorization", "Bearer "+routerKey)
		resp, err = httpClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("POST /v1/models status = %d, want 405", resp.StatusCode)
		}
	})

	// 8. Clean shutdown. Close idle/spare-dialed keep-alive connections first so
	// http.Server.Shutdown does not wait for Go's 5s StateNew grace window.
	httpClient.CloseIdleConnections()
	shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := mgr.Shutdown(shutCtx); err != nil {
		t.Fatalf("Shutdown() = %v", err)
	}
	if mgr.Running() {
		t.Fatal("Running() = true after Shutdown, want false")
	}
}

func TestEmbeddedBindFailureReportsPromptly(t *testing.T) {
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()

	cfgPath := filepath.Join(t.TempDir(), "empty.json")
	if err := os.WriteFile(cfgPath, []byte(`{"providers":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	mgr := New(
		FromFields("http://"+occupied.Addr().String()+"/v1", "", cfgPath),
		WithStartupGrace(2*time.Second),
	)
	err = mgr.Start(context.Background())
	if err == nil {
		_ = mgr.Shutdown(context.Background())
		t.Fatal("Start() on occupied address = nil, want bind error")
	}
	if !strings.Contains(err.Error(), "listen") {
		t.Fatalf("Start() error = %v, want listen error", err)
	}
	if mgr.Running() {
		t.Fatal("Running() = true after bind failure, want false")
	}
	if shutErr := mgr.Shutdown(context.Background()); shutErr != nil {
		t.Fatalf("Shutdown() after failed Start = %v, want nil", shutErr)
	}
}

func TestExampleJSONConfigLoads(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "dummy-openai-key")
	t.Setenv("ANTHROPIC_API_KEY", "dummy-anthropic-key")
	t.Setenv("GEMINI_API_KEY", "dummy-gemini-key")
	t.Setenv("OPENCODE_GO_API_KEY", "dummy-opencode-key")

	acc, err := loadAccount(filepath.Join("..", "..", "bifrost.example.json"))
	if err != nil {
		t.Fatalf("loadAccount(bifrost.example.json) = %v", err)
	}
	provs, err := acc.GetConfiguredProviders()
	if err != nil {
		t.Fatalf("GetConfiguredProviders = %v", err)
	}
	if len(provs) != 4 {
		t.Fatalf("example providers = %v, want 4", provs)
	}
}
