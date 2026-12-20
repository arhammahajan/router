package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/routercli/usage"
	"github.com/arhammahajan/router/internal/server"
	"github.com/arhammahajan/router/internal/telemetry"
	telemetryui "github.com/arhammahajan/router/internal/telemetry/ui"
)

func TestTelemetrySeparateListenerAndEmbeddedUI(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"cmpl-1","object":"chat.completion","model":"gpt-4o",
			"choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],
			"usage":{"prompt_tokens":400,"completion_tokens":80,"prompt_tokens_details":{"cached_tokens":200}}
		}`))
	}))
	defer up.Close()

	dbPath := filepath.Join(t.TempDir(), "telemetry.db")
	cfg := &config.Config{
		Server: config.Server{
			Host: "127.0.0.1", Port: 4000, AuthMode: "none",
			MaxBodyBytes: 1 << 20, MaxConnections: 16, MaxGenerations: 16,
			HeaderReadTimeout: 5, BodyReadTimeout: 5, WriteTimeout: 5,
		},
		Retry: config.Retry{MaxAttempts: 1, Statuses: []int{429, 503}, BackoffBase: 0.01, BackoffMax: 0.05, Deadline: 10},
		Providers: map[string]*config.Provider{
			"up": {Name: "up", Kind: "generic", DefaultDialect: config.DialectOpenAIChat, BaseURL: up.URL + "/v1", APIKey: "k", Timeout: 10},
		},
		Models: []config.Model{{Name: "gpt-4o", Provider: "up", Upstream: "gpt-4o", Dialect: config.DialectOpenAIChat}},
		Telemetry: &config.TelemetryConfig{
			DBPath:                  dbPath,
			Listen:                  "127.0.0.1:0",
			RetentionDays:           90,
			SnapshotIntervalSeconds: 0,
			Currency:                "USD",
		},
	}

	srv := server.New(cfg)
	defer srv.CloseTelemetry(context.Background())

	// Start separate inference and telemetry HTTP servers
	infSrv := httptest.NewServer(srv.Handler())
	defer infSrv.Close()

	assets, err := telemetryui.Assets()
	if err != nil {
		t.Fatalf("embedded UI assets: %v", err)
	}
	tm := telemetry.NewTargetManager(srv.Telemetry().Store(), srv.Telemetry(), cfg.Telemetry, providerLister(cfg, srv))
	telHTTP := telemetry.NewHTTPServer(cfg.Telemetry, srv.Telemetry(), tm, assets, server.BuildVersion)
	telSrv := httptest.NewServer(telHTTP.Handler())
	defer telSrv.Close()

	// 1. Inference server does NOT expose /api/overview
	resp, err := http.Get(infSrv.URL + "/api/overview")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("inference port should not serve telemetry API, got %d", resp.StatusCode)
	}

	// 2. Send an inference request through router
	infReq, _ := http.NewRequest(http.MethodPost, infSrv.URL+"/v1/chat/completions",
		bytes.NewBufferString(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`))
	infReq.Header.Set("Content-Type", "application/json")
	infResp, err := http.DefaultClient.Do(infReq)
	if err != nil {
		t.Fatal(err)
	}
	infResp.Body.Close()
	if infResp.StatusCode != 200 {
		t.Fatalf("inference status = %d", infResp.StatusCode)
	}
	if err := srv.Telemetry().Flush(context.Background()); err != nil {
		t.Fatal(err)
	}

	// 3. Separate telemetry server serves embedded dot-matrix SPA HTML at /
	uiResp, err := http.Get(telSrv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	uiBody, _ := io.ReadAll(uiResp.Body)
	uiResp.Body.Close()
	if uiResp.StatusCode != 200 || !strings.Contains(string(uiBody), "Router Telemetry") {
		t.Fatalf("embedded UI index failed: status=%d body=%s", uiResp.StatusCode, string(uiBody))
	}

	// 4. Separate telemetry API reflects the recorded request and configured provider
	ovResp, err := http.Get(telSrv.URL + "/api/overview?range=24h")
	if err != nil {
		t.Fatal(err)
	}
	var ov telemetry.OverviewResponse
	if err := json.NewDecoder(ovResp.Body).Decode(&ov); err != nil {
		t.Fatal(err)
	}
	ovResp.Body.Close()
	if ov.Summary.Requests != 1 || ov.Summary.Tokens != 480 {
		t.Fatalf("overview wrong: %+v", ov.Summary)
	}

	// 5. `router usage` CLI loader reads the exact same SQLite DB transparently
	entries, err := usage.Load(dbPath)
	if err != nil {
		t.Fatalf("usage.Load sqlite: %v", err)
	}
	if len(entries) != 1 || entries[0].InputTokens != 400 || entries[0].CachedTokens != 200 {
		t.Fatalf("usage.Load entries wrong: %+v", entries)
	}
	sum := usage.Aggregate(entries, time.Now(), 7)
	if sum.Total.Requests != 1 || len(sum.Providers) != 1 || sum.Providers[0].Provider != "up" {
		t.Fatalf("usage.Aggregate wrong: %+v", sum)
	}
}
