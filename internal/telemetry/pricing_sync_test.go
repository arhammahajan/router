package telemetry

import (
	"context"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/arhammahajan/router/internal/config"
)

func almostEqual(a, b float64) bool {
	return math.Abs(a-b) < 1e-6
}

func TestFetchOpenRouterPricing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"data": [
				{
					"id": "Anthropic/Claude-Sonnet-4",
					"pricing": {
						"prompt": "0.000003",
						"completion": "0.000015",
						"input_cache_read": "0.0000003",
						"input_cache_write": "0.00000375"
					}
				},
				{
					"id": "openai/gpt-float-test",
					"pricing": {
						"prompt": 0.000002,
						"completion": 0.000008,
						"input_cache_read": 0.0000005,
						"input_cache_write": -1
					}
				},
				{
					"id": "openrouter/auto",
					"pricing": {
						"prompt": "-1",
						"completion": "-1"
					}
				},
				{
					"id": "broken/no-pricing",
					"pricing": null
				},
				{
					"id": "broken/bad-number",
					"pricing": {
						"prompt": "not-a-num",
						"completion": "0.000001"
					}
				},
				{
					"id": "vendor-b/claude-sonnet-4",
					"pricing": {
						"prompt": "0.000009",
						"completion": "0.000045"
					}
				}
			]
		}`)
	}))
	defer srv.Close()

	rates, err := FetchOpenRouterPricing(context.Background(), srv.URL, srv.Client())
	if err != nil {
		t.Fatalf("FetchOpenRouterPricing error: %v", err)
	}

	// Full lowercase ID with string values
	r, ok := rates["anthropic/claude-sonnet-4"]
	if !ok {
		t.Fatal("missing anthropic/claude-sonnet-4")
	}
	if !almostEqual(r.InputPerM, 3.0) || !almostEqual(r.OutputPerM, 15.0) ||
		!almostEqual(r.CacheReadPerM, 0.3) || !almostEqual(r.CacheWritePerM, 3.75) {
		t.Fatalf("unexpected anthropic/claude-sonnet-4 rate: %+v", r)
	}

	// Stripped ID should be populated from first entry and not overwritten by vendor-b
	short, ok := rates["claude-sonnet-4"]
	if !ok {
		t.Fatal("missing stripped claude-sonnet-4")
	}
	if !almostEqual(short.InputPerM, 3.0) {
		t.Fatalf("stripped claude-sonnet-4 = %+v, want input 3.0", short)
	}

	// Full ID for vendor-b is still preserved
	vb, ok := rates["vendor-b/claude-sonnet-4"]
	if !ok || !almostEqual(vb.InputPerM, 9.0) {
		t.Fatalf("vendor-b/claude-sonnet-4 = %+v, ok=%v", vb, ok)
	}

	// Numeric float pricing + negative optional cache write ignored
	rf, ok := rates["openai/gpt-float-test"]
	if !ok {
		t.Fatal("missing openai/gpt-float-test")
	}
	if !almostEqual(rf.InputPerM, 2.0) || !almostEqual(rf.OutputPerM, 8.0) ||
		!almostEqual(rf.CacheReadPerM, 0.5) || rf.CacheWritePerM != 0 {
		t.Fatalf("unexpected gpt-float-test rate: %+v", rf)
	}
	if _, ok := rates["gpt-float-test"]; !ok {
		t.Fatal("missing stripped gpt-float-test")
	}

	// Sentinel / broken entries must be skipped
	for _, skipped := range []string{"openrouter/auto", "auto", "broken/no-pricing", "broken/bad-number"} {
		if _, exists := rates[skipped]; exists {
			t.Fatalf("expected %q to be skipped, but it was present", skipped)
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestFetchOpenRouterPricingShorthandAndErrors(t *testing.T) {
	var seenURL string
	client := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			seenURL = req.URL.String()
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"data":[{"id":"acme/model-1","pricing":{"prompt":"0.000001","completion":"0.000002"}}]}`)),
			}, nil
		}),
	}

	rates, err := FetchOpenRouterPricing(context.Background(), "openrouter", client)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if seenURL != DefaultOpenRouterModelsURL {
		t.Fatalf("seenURL = %q, want %q", seenURL, DefaultOpenRouterModelsURL)
	}
	if !almostEqual(rates["acme/model-1"].InputPerM, 1.0) {
		t.Fatalf("unexpected rate: %+v", rates["acme/model-1"])
	}

	// Invalid URL
	if _, err := FetchOpenRouterPricing(context.Background(), "ftp://example.com/models", client); err == nil {
		t.Fatal("expected error for ftp URL")
	}

	// Non-2xx status
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusBadGateway)
	}))
	defer errSrv.Close()
	if _, err := FetchOpenRouterPricing(context.Background(), errSrv.URL, errSrv.Client()); err == nil {
		t.Fatal("expected error for HTTP 502")
	}
}

func TestPricerLayeredPrecedenceAndListDetailed(t *testing.T) {
	p := NewPricer(map[string]config.ModelPriceOverride{
		"claude-sonnet-4": {InputPerM: 4.0, OutputPerM: 20.0}, // config override over builtin
		"custom-cfg-only": {InputPerM: 1.5, OutputPerM: 6.0},
	})

	// Apply synced rates: should override builtin (gpt-4o), add new (brand-new-model),
	// and NOT override config (claude-sonnet-4).
	p.SetSyncedRates(map[string]PriceRate{
		"gpt-4o":          {InputPerM: 2.25, OutputPerM: 9.0},
		"claude-sonnet-4": {InputPerM: 3.1, OutputPerM: 15.5},
		"brand-new-model": {InputPerM: 0.5, OutputPerM: 1.5},
	})

	// Apply DB override on claude-sonnet-4 and brand-new-model
	p.LoadOverrides(map[string]PriceRate{
		"claude-sonnet-4": {InputPerM: 9.9, OutputPerM: 99.0},
	})
	p.SetOverride("brand-new-model", PriceRate{InputPerM: 7.7, OutputPerM: 17.7})

	// Re-syncing must NEVER overwrite config or DB overrides
	p.SetSyncedRates(map[string]PriceRate{
		"gpt-4o":          {InputPerM: 2.10, OutputPerM: 8.5},
		"claude-sonnet-4": {InputPerM: 3.2, OutputPerM: 16.0},
		"brand-new-model": {InputPerM: 0.6, OutputPerM: 1.6},
	})

	if r, ok := p.Resolve("claude-sonnet-4", "anthropic"); !ok || !almostEqual(r.InputPerM, 9.9) {
		t.Fatalf("db override should win for claude-sonnet-4, got %+v (ok=%v)", r, ok)
	}
	if r, ok := p.Resolve("gpt-4o", "openai"); !ok || !almostEqual(r.InputPerM, 2.10) {
		t.Fatalf("synced should win over builtin for gpt-4o, got %+v (ok=%v)", r, ok)
	}
	if r, ok := p.Resolve("custom-cfg-only", "openai"); !ok || !almostEqual(r.InputPerM, 1.5) {
		t.Fatalf("config should win for custom-cfg-only, got %+v (ok=%v)", r, ok)
	}

	// Verify ListDetailed sources and alphabetical ordering
	detailed := p.ListDetailed()
	if len(detailed) == 0 {
		t.Fatal("expected non-empty ListDetailed")
	}
	byPattern := make(map[string]PricingEntry, len(detailed))
	for i, e := range detailed {
		if i > 0 && detailed[i-1].ModelPattern >= e.ModelPattern {
			t.Fatalf("ListDetailed not strictly sorted: %q >= %q", detailed[i-1].ModelPattern, e.ModelPattern)
		}
		byPattern[e.ModelPattern] = e
	}
	if byPattern["claude-sonnet-4"].Source != "override" {
		t.Fatalf("claude-sonnet-4 source = %q, want override", byPattern["claude-sonnet-4"].Source)
	}
	if byPattern["custom-cfg-only"].Source != "config" {
		t.Fatalf("custom-cfg-only source = %q, want config", byPattern["custom-cfg-only"].Source)
	}
	if byPattern["gpt-4o"].Source != "synced" {
		t.Fatalf("gpt-4o source = %q, want synced", byPattern["gpt-4o"].Source)
	}
	if byPattern["claude-opus-4"].Source != "builtin" {
		t.Fatalf("claude-opus-4 source = %q, want builtin", byPattern["claude-opus-4"].Source)
	}

	// Deleting DB override on claude-sonnet-4 falls back to config (4.0)
	if !p.DeleteOverride("claude-sonnet-4") {
		t.Fatal("expected DeleteOverride to return true")
	}
	if p.DeleteOverride("claude-sonnet-4") {
		t.Fatal("expected second DeleteOverride to return false")
	}
	if r, ok := p.Resolve("claude-sonnet-4", "anthropic"); !ok || !almostEqual(r.InputPerM, 4.0) {
		t.Fatalf("after DeleteOverride, expected config fallback 4.0, got %+v", r)
	}

	// Deleting DB override on brand-new-model falls back to synced (0.6)
	if !p.DeleteOverride("brand-new-model") {
		t.Fatal("expected DeleteOverride(brand-new-model) true")
	}
	if r, ok := p.Resolve("brand-new-model", "openai"); !ok || !almostEqual(r.InputPerM, 0.6) {
		t.Fatalf("after DeleteOverride, expected synced fallback 0.6, got %+v", r)
	}
}

func TestPricingSyncerLifecycle(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"id":"acme/sync-test","pricing":{"prompt":"0.000005","completion":"0.00001"}}]}`)
	}))
	defer srv.Close()

	pricer := NewPricer(nil)
	syncer := NewPricingSyncer(srv.URL, 25*time.Millisecond, pricer, srv.Client())

	// Safe Stop before Start
	syncer.Stop()

	st, err := syncer.SyncOnce(context.Background())
	if err != nil {
		t.Fatalf("SyncOnce error: %v", err)
	}
	if st.SyncedCount != 2 || st.LastSyncTS == 0 || st.LastError != "" || st.SourceURL != srv.URL {
		t.Fatalf("unexpected status: %+v", st)
	}
	if r, ok := pricer.Lookup("acme/sync-test", "openai"); !ok || !almostEqual(r.InputPerM, 5.0) {
		t.Fatalf("pricer missing synced rate: %+v, ok=%v", r, ok)
	}

	// Background ticker
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	syncer.Start(ctx)
	deadline := time.Now().Add(2 * time.Second)
	for hits.Load() < 3 && time.Now().Before(deadline) {
		time.Sleep(15 * time.Millisecond)
	}
	syncer.Stop()
	syncer.Stop() // idempotent

	if hits.Load() < 3 {
		t.Fatalf("expected periodic syncs (>=3 hits), got %d", hits.Load())
	}
}
