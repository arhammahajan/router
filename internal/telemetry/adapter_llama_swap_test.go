package telemetry

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/provider"
)

func newFakeLlamaSwapTelemetryServer(t *testing.T, hits *[]string, mu *sync.Mutex) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		*hits = append(*hits, r.URL.Path)
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/models":
			_, _ = w.Write([]byte(`{
				"object": "list",
				"data": [
					{"id": "qwen-loaded", "status": {"value": "loaded"}, "meta": {"llamaswap": {"type": "model"}}},
					{"id": "llama-noslots", "status": {"value": "loaded"}, "meta": {"llamaswap": {"type": "model"}}},
					{"id": "deepseek-unloaded", "status": {"value": "unloaded"}, "meta": {"llamaswap": {"type": "model"}}},
					{"id": "mistral-starting", "status": {"value": "loaded"}, "meta": {"llamaswap": {"type": "model"}}},
					{"id": "phi-stopping", "status": {"value": "loaded"}, "meta": {"llamaswap": {"type": "model"}}},
					{"id": "qwen-alias", "status": {"value": "loaded"}, "meta": {"llamaswap": {"type": "alias", "modelID": "qwen-loaded"}}}
				]
			}`))
		case "/running":
			_, _ = w.Write([]byte(`{
				"running": [
					{"model": "qwen-loaded", "state": "ready"},
					{"model": "llama-noslots", "state": "ready"},
					{"model": "mistral-starting", "state": "starting"},
					{"model": "phi-stopping", "state": "stopping"}
				]
			}`))
		case "/upstream/qwen-loaded/slots":
			_, _ = w.Write([]byte(`[
				{"id": 0, "is_processing": true, "state": 1, "n_ctx": 32768},
				{"id": 1, "is_processing": false, "state": 0, "n_ctx": 32768},
				{"id": 2, "is_processing": false, "state": 0, "n_ctx": 32768},
				{"id": 3, "is_processing": false, "state": 0, "n_ctx": 32768}
			]`))
		case "/upstream/llama-noslots/slots":
			w.WriteHeader(http.StatusNotImplemented)
		default:
			http.NotFound(w, r)
		}
	}))
}

func TestLocalFleetQuotaAdapter_LlamaSwapDefaultZeroUpstreamHits(t *testing.T) {
	var mu sync.Mutex
	var hits []string
	srv := newFakeLlamaSwapTelemetryServer(t, &hits, &mu)
	defer srv.Close()

	// Default TelemetrySlots=false must NEVER hit /upstream/* so llama-swap's
	// TTL timer can unload idle models.
	cfg := &config.LlamaConfig{
		Servers: []config.LlamaServer{
			{Name: "swap-node", URL: srv.URL, Kind: provider.KindLlamaSwap},
		},
	}
	adapter := NewLocalFleetQuotaAdapter(cfg, srv.Client())
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)

	snaps, err := adapter.Collect(context.Background(), now)
	if err != nil {
		t.Fatalf("Collect() error: %v", err)
	}

	mu.Lock()
	recorded := append([]string(nil), hits...)
	mu.Unlock()
	for _, h := range recorded {
		if strings.HasPrefix(h, "/upstream/") {
			t.Fatalf("default telemetry_slots=false must make 0 /upstream hits; got %s (hits=%v)", h, recorded)
		}
	}

	if len(snaps) != 5 {
		t.Fatalf("len(snaps) = %d, want 5: %+v", len(snaps), snaps)
	}
	byID := map[string]TargetSnapshot{}
	for _, s := range snaps {
		byID[s.TargetID] = s
	}

	q := byID["swap-node/qwen-loaded"]
	if q.ProviderKind != provider.KindLlamaSwap || q.Tier != "LLAMA-SWAP" || q.Status != "healthy" || q.StatusDetail != "LOADED" || q.WindowKind != "" {
		t.Fatalf("default loaded snap wrong: %+v", q)
	}
	var qMeta map[string]any
	if err := json.Unmarshal([]byte(q.MetaJSON), &qMeta); err != nil {
		t.Fatalf("qwen-loaded MetaJSON invalid: %v", err)
	}
	if qMeta["source"] != "llama_swap" || qMeta["loaded"] != true || qMeta["state"] != "loaded" {
		t.Fatalf("qwen-loaded MetaJSON = %+v", qMeta)
	}

	u := byID["swap-node/deepseek-unloaded"]
	if u.Status != "idle" || u.StatusDetail != "UNLOADED" {
		t.Fatalf("deepseek-unloaded snap wrong: %+v", u)
	}
	st := byID["swap-node/mistral-starting"]
	if st.Status != "warning" || st.StatusDetail != "LOADING" {
		t.Fatalf("mistral-starting snap wrong: %+v", st)
	}
	sp := byID["swap-node/phi-stopping"]
	if sp.Status != "idle" || sp.StatusDetail != "STOPPING" {
		t.Fatalf("phi-stopping snap wrong: %+v", sp)
	}
}

func TestLocalFleetQuotaAdapter_LlamaSwapTelemetrySlotsOptIn(t *testing.T) {
	var mu sync.Mutex
	var hits []string
	srv := newFakeLlamaSwapTelemetryServer(t, &hits, &mu)
	defer srv.Close()

	cfg := &config.LlamaConfig{
		Servers: []config.LlamaServer{
			{Name: "swap-node", URL: srv.URL, Kind: provider.KindLlamaSwap, TelemetrySlots: true},
		},
	}
	adapter := NewLocalFleetQuotaAdapter(cfg, srv.Client())
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)

	snaps, err := adapter.Collect(context.Background(), now)
	if err != nil {
		t.Fatalf("Collect() error: %v", err)
	}

	// Even with telemetry_slots=true, never probe /upstream/* for unloaded,
	// starting, stopping, or alias rows.
	mu.Lock()
	recorded := append([]string(nil), hits...)
	mu.Unlock()
	sawLoadedSlots := false
	for _, h := range recorded {
		if h == "/upstream/qwen-loaded/slots" {
			sawLoadedSlots = true
		}
		if strings.Contains(h, "deepseek-unloaded") || strings.Contains(h, "mistral-starting") ||
			strings.Contains(h, "phi-stopping") || strings.Contains(h, "qwen-alias") {
			t.Fatalf("unexpected /upstream probe that could trigger load: %s (hits=%v)", h, recorded)
		}
	}
	if !sawLoadedSlots {
		t.Fatalf("telemetry_slots=true must poll /upstream/qwen-loaded/slots; hits=%v", recorded)
	}

	byID := map[string]TargetSnapshot{}
	for _, s := range snaps {
		byID[s.TargetID] = s
	}

	q := byID["swap-node/qwen-loaded"]
	if q.Status != "healthy" || q.WindowKind != "slots" {
		t.Fatalf("qwen-loaded snapshot wrong: %+v", q)
	}
	if q.RemainingPct == nil || math.Abs(*q.RemainingPct-75.0) > 1e-9 || q.UsedValue != 1 || q.LimitValue != 4 {
		t.Fatalf("qwen-loaded slots wrong: rem=%v used=%v limit=%v", q.RemainingPct, q.UsedValue, q.LimitValue)
	}
	if !strings.Contains(q.StatusDetail, "loaded") || !strings.Contains(q.StatusDetail, "3/4 slots free") {
		t.Fatalf("qwen-loaded StatusDetail = %q", q.StatusDetail)
	}

	ns := byID["swap-node/llama-noslots"]
	if ns.Status != "healthy" || ns.StatusDetail != "LOADED" || ns.WindowKind != "" {
		t.Fatalf("llama-noslots snapshot wrong: %+v", ns)
	}
}

func TestLocalFleetQuotaAdapter_LlamaSwapRunningFallbackAndAuth(t *testing.T) {
	// /running returns 403 -> fall back to status.value == "loaded".
	var mu sync.Mutex
	var hits []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits = append(hits, r.URL.Path)
		mu.Unlock()
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"a-loaded","status":{"value":"loaded"}},{"id":"b-unloaded","status":{"value":"unloaded"}}]}`))
		case "/running":
			w.WriteHeader(http.StatusForbidden)
		case "/upstream/a-loaded/slots":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"id":0,"is_processing":false,"state":0,"n_ctx":8192}]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// Default (TelemetrySlots: false) -> 0 /upstream hits.
	cfgDefault := &config.LlamaConfig{
		Servers: []config.LlamaServer{{Name: "swap-fb", URL: srv.URL, Kind: provider.KindLlamaSwap}},
	}
	snapsDef, err := NewLocalFleetQuotaAdapter(cfgDefault, srv.Client()).Collect(context.Background(), time.Now().UTC())
	if err != nil || len(snapsDef) != 2 {
		t.Fatalf("default fallback Collect = (%+v, %v)", snapsDef, err)
	}
	if snapsDef[0].StatusDetail != "LOADED" || snapsDef[1].StatusDetail != "UNLOADED" {
		t.Fatalf("default fallback snaps wrong: %+v", snapsDef)
	}
	mu.Lock()
	for _, h := range hits {
		if strings.HasPrefix(h, "/upstream/") {
			t.Fatalf("default fallback must not hit /upstream/*: %s", h)
		}
	}
	hits = nil
	mu.Unlock()

	// Opt-in (TelemetrySlots: true) -> polls slots for loaded only.
	cfgOptIn := &config.LlamaConfig{
		Servers: []config.LlamaServer{{Name: "swap-fb", URL: srv.URL, Kind: provider.KindLlamaSwap, TelemetrySlots: true}},
	}
	snaps, err := NewLocalFleetQuotaAdapter(cfgOptIn, srv.Client()).Collect(context.Background(), time.Now().UTC())
	if err != nil || len(snaps) != 2 {
		t.Fatalf("opt-in fallback Collect = (%+v, %v)", snaps, err)
	}
	if snaps[0].TargetID != "swap-fb/a-loaded" || snaps[0].WindowKind != "slots" {
		t.Fatalf("loaded fallback snap wrong: %+v", snaps[0])
	}
	if snaps[1].TargetID != "swap-fb/b-unloaded" || snaps[1].Status != "idle" || snaps[1].StatusDetail != "UNLOADED" {
		t.Fatalf("unloaded fallback snap wrong: %+v", snaps[1])
	}
	mu.Lock()
	for _, h := range hits {
		if strings.Contains(h, "b-unloaded") {
			t.Fatalf("unloaded model probed during /running fallback: %s", h)
		}
	}
	mu.Unlock()

	// Auth failure on /v1/models
	authSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer authSrv.Close()
	authCfg := &config.LlamaConfig{
		Servers: []config.LlamaServer{{Name: "swap-auth", URL: authSrv.URL, Kind: provider.KindLlamaSwap}},
	}
	authSnaps, err := NewLocalFleetQuotaAdapter(authCfg, authSrv.Client()).Collect(context.Background(), time.Now().UTC())
	if err != nil || len(authSnaps) != 1 || authSnaps[0].Status != "auth_required" {
		t.Fatalf("auth failure snap = (%+v, %v), want auth_required", authSnaps, err)
	}

	// Local pricing check
	if !isLocalKind(provider.KindLlamaSwap) {
		t.Fatalf("isLocalKind(llama_swap) must be true")
	}
}
