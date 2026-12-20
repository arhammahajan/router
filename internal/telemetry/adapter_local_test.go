package telemetry

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/provider"
)

func TestLocalFleetQuotaAdapter_NilOrEmptyConfig(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	a := NewLocalFleetQuotaAdapter(nil, nil)
	if a.Name() != "local_fleet" {
		t.Fatalf("Name() = %q, want %q", a.Name(), "local_fleet")
	}
	snaps, err := a.Collect(context.Background(), now)
	if err != nil || snaps != nil {
		t.Fatalf("Collect(nil cfg) = (%v, %v), want (nil, nil)", snaps, err)
	}

	b := NewLocalFleetQuotaAdapter(&config.LlamaConfig{}, nil)
	snaps, err = b.Collect(context.Background(), now)
	if err != nil || snaps != nil {
		t.Fatalf("Collect(empty servers) = (%v, %v), want (nil, nil)", snaps, err)
	}
}

func TestLocalFleetQuotaAdapter_SlotsArrayMixedBusyAndIdle(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/slots" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[
			{"id":0,"is_processing":true,"state":0,"n_ctx":16384},
			{"id":1,"is_processing":false,"state":1,"n_ctx":32768},
			{"id":2,"is_processing":false,"state":0,"n_ctx":8192},
			{"id":3,"is_processing":false,"state":0,"n_ctx":32768}
		]`))
	}))
	defer srv.Close()

	cfg := &config.LlamaConfig{
		Servers: []config.LlamaServer{
			{Name: "local-gpu", URL: srv.URL, Kind: provider.KindLlamaCpp},
		},
	}
	adapter := NewLocalFleetQuotaAdapter(cfg, srv.Client())
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	snaps, err := adapter.Collect(context.Background(), now)
	if err != nil {
		t.Fatalf("Collect() error: %v", err)
	}
	if len(snaps) != 1 {
		t.Fatalf("len(snaps) = %d, want 1", len(snaps))
	}

	s := snaps[0]
	if s.TargetID != "local-gpu" || s.Provider != "local-gpu" || s.Label != "local-gpu" {
		t.Errorf("identity mismatch: target=%q provider=%q label=%q", s.TargetID, s.Provider, s.Label)
	}
	if s.ProviderKind != provider.KindLlamaCpp || s.Tier != "LLAMA.CPP" {
		t.Errorf("kind/tier = (%q, %q), want (%q, %q)", s.ProviderKind, s.Tier, provider.KindLlamaCpp, "LLAMA.CPP")
	}
	if s.WindowKind != "slots" {
		t.Errorf("WindowKind = %q, want %q", s.WindowKind, "slots")
	}
	if s.RemainingPct == nil || math.Abs(*s.RemainingPct-50.0) > 1e-9 {
		t.Fatalf("RemainingPct = %v, want 50.0", s.RemainingPct)
	}
	if s.Status != "healthy" {
		t.Errorf("Status = %q, want %q", s.Status, "healthy")
	}
	if s.StatusDetail != "2/4 slots free · ctx 32768" {
		t.Errorf("StatusDetail = %q, want %q", s.StatusDetail, "2/4 slots free · ctx 32768")
	}
	if s.TS != now.UnixMilli() {
		t.Errorf("TS = %d, want %d", s.TS, now.UnixMilli())
	}
}

func TestLocalFleetQuotaAdapter_SlotsSaturatedWarning(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/slots" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[
			{"id":0,"is_processing":true,"state":1,"n_ctx":0},
			{"id":1,"is_processing":false,"state":2,"n_ctx":0}
		]`))
	}))
	defer srv.Close()

	cfg := &config.LlamaConfig{
		Servers: []config.LlamaServer{
			{Name: "strata-node", URL: srv.URL, Kind: provider.KindStrata},
		},
	}
	adapter := NewLocalFleetQuotaAdapter(cfg, srv.Client())

	snaps, err := adapter.Collect(context.Background(), time.Now().UTC())
	if err != nil {
		t.Fatalf("Collect() error: %v", err)
	}
	if len(snaps) != 1 {
		t.Fatalf("len(snaps) = %d, want 1", len(snaps))
	}

	s := snaps[0]
	if s.Tier != "STRATA" {
		t.Errorf("Tier = %q, want %q", s.Tier, "STRATA")
	}
	if s.Status != "warning" {
		t.Errorf("Status = %q, want %q", s.Status, "warning")
	}
	if s.RemainingPct == nil || *s.RemainingPct != 0 {
		t.Fatalf("RemainingPct = %v, want 0", s.RemainingPct)
	}
	// n_ctx is 0, so ctx suffix must be omitted.
	if s.StatusDetail != "2/2 slots busy" {
		t.Errorf("StatusDetail = %q, want %q", s.StatusDetail, "2/2 slots busy")
	}
}

func TestLocalFleetQuotaAdapter_SlotsWrappedObject(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/slots" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"slots": [
				{"id":0,"is_processing":true,"state":1,"n_ctx":8192},
				{"id":1,"is_processing":false,"state":0,"n_ctx":8192},
				{"id":2,"is_processing":false,"state":0,"n_ctx":8192},
				{"id":3,"is_processing":false,"state":0,"n_ctx":8192}
			]
		}`))
	}))
	defer srv.Close()

	cfg := &config.LlamaConfig{
		Servers: []config.LlamaServer{
			{Name: "basalt-box", URL: srv.URL, Kind: provider.KindBasalt},
		},
	}
	adapter := NewLocalFleetQuotaAdapter(cfg, srv.Client())

	snaps, err := adapter.Collect(context.Background(), time.Now().UTC())
	if err != nil {
		t.Fatalf("Collect() error: %v", err)
	}
	if len(snaps) != 1 {
		t.Fatalf("len(snaps) = %d, want 1", len(snaps))
	}
	s := snaps[0]
	if s.Tier != "BASALT" {
		t.Errorf("Tier = %q, want %q", s.Tier, "BASALT")
	}
	if s.RemainingPct == nil || math.Abs(*s.RemainingPct-75.0) > 1e-9 {
		t.Fatalf("RemainingPct = %v, want 75.0", s.RemainingPct)
	}
	if s.Status != "healthy" || s.StatusDetail != "3/4 slots free · ctx 8192" {
		t.Errorf("got status=%q detail=%q, want healthy / '3/4 slots free · ctx 8192'", s.Status, s.StatusDetail)
	}
}

func TestLocalFleetQuotaAdapter_Slots501FallbackToProps(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/slots":
			w.WriteHeader(http.StatusNotImplemented)
		case "/props":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"total_slots": 4,
				"model_path": "/secret/home/models/qwen2.5-32b.gguf",
				"default_generation_settings": {"n_ctx": 32768}
			}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := &config.LlamaConfig{
		Servers: []config.LlamaServer{
			{Name: "no-slots", URL: srv.URL},
		},
	}
	adapter := NewLocalFleetQuotaAdapter(cfg, srv.Client())

	snaps, err := adapter.Collect(context.Background(), time.Now().UTC())
	if err != nil {
		t.Fatalf("Collect() error: %v", err)
	}
	if len(snaps) != 1 {
		t.Fatalf("len(snaps) = %d, want 1", len(snaps))
	}
	s := snaps[0]
	if s.ProviderKind != provider.KindLlamaCpp || s.Tier != "LLAMA.CPP" {
		t.Errorf("default kind/tier = (%q, %q), want (%q, %q)", s.ProviderKind, s.Tier, provider.KindLlamaCpp, "LLAMA.CPP")
	}
	if s.WindowKind != "slots" {
		t.Errorf("WindowKind = %q, want %q", s.WindowKind, "slots")
	}
	if s.RemainingPct != nil {
		t.Errorf("RemainingPct = %v, want nil when /slots disabled", *s.RemainingPct)
	}
	if s.Status != "healthy" {
		t.Errorf("Status = %q, want %q", s.Status, "healthy")
	}
	if s.StatusDetail != "4 slots · /slots disabled · ctx 32768" {
		t.Errorf("StatusDetail = %q, want %q", s.StatusDetail, "4 slots · /slots disabled · ctx 32768")
	}
	// Verify full filesystem path is never leaked in MetaJSON (basename only).
	if strings.Contains(s.MetaJSON, "/secret/home") {
		t.Errorf("MetaJSON leaked model_path directory: %s", s.MetaJSON)
	}
	var meta map[string]any
	if err := json.Unmarshal([]byte(s.MetaJSON), &meta); err != nil {
		t.Fatalf("invalid MetaJSON %q: %v", s.MetaJSON, err)
	}
	if meta["model"] != "qwen2.5-32b.gguf" {
		t.Errorf("meta.model = %v, want qwen2.5-32b.gguf", meta["model"])
	}
}

func TestLocalFleetQuotaAdapter_FallbackToHealth200And503(t *testing.T) {
	var healthStatus atomic.Int32
	healthStatus.Store(http.StatusOK)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/slots", "/props":
			http.NotFound(w, r)
		case "/health":
			w.WriteHeader(int(healthStatus.Load()))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := &config.LlamaConfig{
		Servers: []config.LlamaServer{
			{Name: "health-only", URL: srv.URL, Kind: provider.KindLlamaCpp},
		},
	}
	adapter := NewLocalFleetQuotaAdapter(cfg, srv.Client())

	// Case 1: /health 200 -> healthy / READY
	snaps, err := adapter.Collect(context.Background(), time.Now().UTC())
	if err != nil || len(snaps) != 1 {
		t.Fatalf("Collect(200) = (%v, %v)", snaps, err)
	}
	if snaps[0].Status != "healthy" || snaps[0].StatusDetail != "READY" {
		t.Errorf("health 200 got status=%q detail=%q, want healthy / READY", snaps[0].Status, snaps[0].StatusDetail)
	}

	// Case 2: /health 503 -> warning / LOADING MODEL
	healthStatus.Store(http.StatusServiceUnavailable)
	snaps, err = adapter.Collect(context.Background(), time.Now().UTC())
	if err != nil || len(snaps) != 1 {
		t.Fatalf("Collect(503) = (%v, %v)", snaps, err)
	}
	if snaps[0].Status != "warning" || snaps[0].StatusDetail != "LOADING MODEL" {
		t.Errorf("health 503 got status=%q detail=%q, want warning / LOADING MODEL", snaps[0].Status, snaps[0].StatusDetail)
	}
}

func TestLocalFleetQuotaAdapter_UnreachableNoSecretLeak(t *testing.T) {
	// Start and immediately close a test server to guarantee a connection-refused address.
	dead := httptest.NewServer(http.NewServeMux())
	deadURL := dead.URL
	dead.Close()

	const secretKey = "sk-super-secret-local-token-999"
	cfg := &config.LlamaConfig{
		Servers: []config.LlamaServer{
			{
				Name:   "dead-node",
				URL:    deadURL,
				APIKey: secretKey,
				Kind:   provider.KindLlamaCpp,
			},
		},
	}
	adapter := NewLocalFleetQuotaAdapter(cfg, nil)

	snaps, err := adapter.Collect(context.Background(), time.Now().UTC())
	if err != nil {
		t.Fatalf("Collect() error: %v", err)
	}
	if len(snaps) != 1 {
		t.Fatalf("len(snaps) = %d, want 1", len(snaps))
	}
	s := snaps[0]
	if s.Status != "unavailable" {
		t.Errorf("Status = %q, want %q", s.Status, "unavailable")
	}
	if s.StatusDetail != "Local server unreachable" {
		t.Errorf("StatusDetail = %q, want %q", s.StatusDetail, "Local server unreachable")
	}
	if strings.Contains(s.StatusDetail, secretKey) || strings.Contains(s.StatusDetail, deadURL) ||
		strings.Contains(s.MetaJSON, secretKey) || strings.Contains(s.MetaJSON, deadURL) {
		t.Errorf("secret or raw URL leaked into snapshot: detail=%q meta=%q", s.StatusDetail, s.MetaJSON)
	}
}

func TestLocalFleetQuotaAdapter_V1StrippingAndAuthHeaders(t *testing.T) {
	var seenPath string
	var seenAuth string
	var seenAPIKey string
	var seenCustom string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenPath = r.URL.Path
		seenAuth = r.Header.Get("Authorization")
		seenAPIKey = r.Header.Get("X-Api-Key")
		seenCustom = r.Header.Get("X-Custom-Trace")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"id":0,"is_processing":false,"state":0,"n_ctx":4096}]`))
	}))
	defer srv.Close()

	// 1. Default Bearer auth + URL ending in /v1 + duplicate auth header scrubbed.
	cfg := &config.LlamaConfig{
		Servers: []config.LlamaServer{
			{
				Name:   "v1-bearer",
				URL:    srv.URL + "/v1",
				APIKey: "top-secret-bearer",
				Headers: map[string]string{
					"Authorization":  "Bearer stale-should-be-scrubbed",
					"X-Api-Key":      "stale-api-key-scrubbed",
					"X-Custom-Trace": "ok",
				},
			},
		},
	}
	adapter := NewLocalFleetQuotaAdapter(cfg, srv.Client())
	snaps, err := adapter.Collect(context.Background(), time.Now().UTC())
	if err != nil || len(snaps) != 1 {
		t.Fatalf("Collect() = (%v, %v)", snaps, err)
	}
	if seenPath != "/slots" {
		t.Errorf("request path = %q, want /slots (trailing /v1 should be stripped)", seenPath)
	}
	if seenAuth != "Bearer top-secret-bearer" {
		t.Errorf("Authorization = %q, want %q", seenAuth, "Bearer top-secret-bearer")
	}
	if seenAPIKey != "" {
		t.Errorf("X-Api-Key = %q, want empty (scrubbed)", seenAPIKey)
	}
	if seenCustom != "ok" {
		t.Errorf("X-Custom-Trace = %q, want %q", seenCustom, "ok")
	}
	if strings.Contains(snaps[0].StatusDetail, "top-secret-bearer") || strings.Contains(snaps[0].MetaJSON, "top-secret-bearer") {
		t.Errorf("Bearer token leaked into snapshot")
	}

	// 2. Custom AuthHeader = x-api-key + URL ending in /v1/.
	seenPath, seenAuth, seenAPIKey, seenCustom = "", "", "", ""
	cfg2 := &config.LlamaConfig{
		Servers: []config.LlamaServer{
			{
				Name:       "v1-xapikey",
				URL:        srv.URL + "/v1/",
				APIKey:     "my-x-api-key",
				AuthHeader: "x-api-key",
				Headers: map[string]string{
					"Authorization": "Bearer should-be-scrubbed",
				},
			},
		},
	}
	adapter2 := NewLocalFleetQuotaAdapter(cfg2, srv.Client())
	if _, err := adapter2.Collect(context.Background(), time.Now().UTC()); err != nil {
		t.Fatalf("Collect() error: %v", err)
	}
	if seenPath != "/slots" {
		t.Errorf("request path = %q, want /slots", seenPath)
	}
	if seenAuth != "" {
		t.Errorf("Authorization = %q, want empty (scrubbed)", seenAuth)
	}
	if seenAPIKey != "my-x-api-key" {
		t.Errorf("X-Api-Key = %q, want %q", seenAPIKey, "my-x-api-key")
	}
}

func TestLocalFleetQuotaAdapter_DeterministicSortAcrossServers(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"id":0,"is_processing":false,"state":0,"n_ctx":4096}]`))
	}))
	defer srv.Close()

	cfg := &config.LlamaConfig{
		Servers: []config.LlamaServer{
			{Name: "zebra", URL: srv.URL, Kind: provider.KindBasalt},
			{Name: "alpha", URL: srv.URL, Kind: provider.KindLlamaCpp},
			{Name: "middle", URL: srv.URL, Kind: provider.KindStrata},
		},
	}
	adapter := NewLocalFleetQuotaAdapter(cfg, srv.Client())
	snaps, err := adapter.Collect(context.Background(), time.Now().UTC())
	if err != nil {
		t.Fatalf("Collect() error: %v", err)
	}
	if len(snaps) != 3 {
		t.Fatalf("len(snaps) = %d, want 3", len(snaps))
	}
	wantOrder := []string{"alpha", "middle", "zebra"}
	for i, want := range wantOrder {
		if snaps[i].TargetID != want {
			t.Errorf("snaps[%d].TargetID = %q, want %q", i, snaps[i].TargetID, want)
		}
	}
}
