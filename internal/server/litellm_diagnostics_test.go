package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/litellm"
	"github.com/arhammahajan/router/internal/router"
)

func TestDiagnosticsExposesDeprecationsAndLiteLLMProvenance(t *testing.T) {
	nowWall := router.Wall(time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC).Unix())
	clk := &router.FakeClock{Wall: nowWall, Mono: 100}

	cfg := diagnosticsCfg("http://127.0.0.1:9/x", "http://127.0.0.1:9/y", "router-key-1")
	cfg.Models = []config.Model{
		// Exact first-party match (deprecated in snapshot) -> warns.
		{Name: "legacy-sonnet", Provider: "up", Upstream: "claude-sonnet-4-5"},
		// Bare-name fallback from a different reseller -> must NOT warn.
		{Name: "reseller-sonnet", Provider: "up", Upstream: "opencode-go/claude-sonnet-4-5"},
		// Namespace match to opencode_go/gemini-4-argon (not deprecated) -> must NOT warn from gemini/gemini-4-argon.
		{Name: "opencode-gemini", Provider: "up", Upstream: "opencode-go/gemini-4-argon"},
	}
	reg := router.NewRegistryWithClock(cfg, clk)
	srv := NewWithRegistry(cfg, reg)

	req := httptest.NewRequest(http.MethodGet, "/diagnostics", nil)
	req.Header.Set("Authorization", "Bearer router-key-1")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("diagnostics status = %d: %s", rec.Code, rec.Body.String())
	}

	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	deps, ok := body["deprecations"].([]any)
	if !ok || len(deps) != 1 {
		t.Fatalf("expected 1 deprecation warning in diagnostics, got %v", body["deprecations"])
	}
	first := deps[0].(map[string]any)
	if first["route"] != "legacy-sonnet" || first["litellm_model"] != "claude-sonnet-4-5" || first["status"] != "deprecated" {
		t.Fatalf("unexpected deprecation entry: %v", first)
	}

	cat := body["catalog"].(map[string]any)
	ls, ok := cat["litellm_snapshot"].(map[string]any)
	if !ok || ls["litellm_commit"] == "" || ls["snapshot_sha256"] == "" {
		t.Fatalf("missing litellm_snapshot provenance in diagnostics catalog: %v", cat)
	}
}

func TestExtractAnthropicUsageCaptures1hCacheCreation(t *testing.T) {
	body := []byte(`{"id":"msg_1","usage":{"input_tokens":100,"cache_read_input_tokens":500,"cache_creation_input_tokens":1000,"cache_creation":{"ephemeral_5m_input_tokens":600,"ephemeral_1h_input_tokens":400},"output_tokens":50}}`)
	u := extractAnthropicUsage(nil, body)
	if u.Input != 600 || u.CacheRead != 500 || u.CacheWrite != 1000 || u.CacheWrite1h != 400 || u.Output != 50 {
		t.Fatalf("unexpected anthropic JSON usage: %+v", u)
	}

	sseHead := []byte("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":200,\"cache_read_input_tokens\":100,\"cache_creation_input_tokens\":500,\"cache_creation\":{\"ephemeral_1h_input_tokens\":350}}}}\n\n")
	sseTail := []byte("event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":75}}\n\n")
	su := extractAnthropicUsage(sseHead, sseTail)
	if su.Input != 300 || su.CacheRead != 100 || su.CacheWrite != 500 || su.CacheWrite1h != 350 || su.Output != 75 {
		t.Fatalf("unexpected anthropic SSE usage: %+v", su)
	}

	// Sanity check embedded LiteLLM provenance is non-empty on server listing.
	if litellm.Embedded() == nil {
		t.Fatal("expected embedded litellm snapshot")
	}
}
