package discovery

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/arhammahajan/router/internal/capability"
	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/provider"
	"github.com/arhammahajan/router/internal/router"
)

type fakeLlamaSwap struct {
	mu           sync.Mutex
	modelsJSON   string
	runningJSON  string
	runningCode  int
	propsByModel map[string]string
	slotsByModel map[string]string
	hits         []string
}

func (f *fakeLlamaSwap) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.hits = append(f.hits, r.URL.Path)
		modelsJSON := f.modelsJSON
		runningJSON := f.runningJSON
		runningCode := f.runningCode
		propsByModel := f.propsByModel
		slotsByModel := f.slotsByModel
		f.mu.Unlock()

		switch r.URL.Path {
		case "/health":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("OK"))
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(modelsJSON))
		case "/running":
			if runningCode != 0 && runningCode != http.StatusOK {
				w.WriteHeader(runningCode)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(runningJSON))
		default:
			if strings.HasPrefix(r.URL.Path, "/upstream/") {
				rest := strings.TrimPrefix(r.URL.Path, "/upstream/")
				if strings.HasSuffix(rest, "/props") {
					model := strings.TrimSuffix(rest, "/props")
					if body, ok := propsByModel[model]; ok {
						w.Header().Set("Content-Type", "application/json")
						_, _ = w.Write([]byte(body))
						return
					}
				}
				if strings.HasSuffix(rest, "/slots") {
					model := strings.TrimSuffix(rest, "/slots")
					if body, ok := slotsByModel[model]; ok {
						w.Header().Set("Content-Type", "application/json")
						_, _ = w.Write([]byte(body))
						return
					}
				}
			}
			http.NotFound(w, r)
		}
	})
}

func (f *fakeLlamaSwap) recordedHits() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.hits...)
}

func renderContractMap(t *testing.T, c capability.Contract) map[string]any {
	t.Helper()
	raw, err := json.Marshal(capability.Render(c, nil, capability.StaticDiscovery(), 1000))
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func nestedValue(t *testing.T, root map[string]any, dotPath string) any {
	t.Helper()
	cur := any(root)
	for _, part := range strings.Split(dotPath, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			t.Fatalf("path %s stopped at non-map %T", dotPath, cur)
		}
		cur = m[part]
	}
	return cur
}

func TestLlamaSwapDiscoveryLoadAwareAndNoProbeUnloaded(t *testing.T) {
	fake := &fakeLlamaSwap{
		modelsJSON: `{
			"object": "list",
			"data": [
				{
					"id": "loaded-qwen",
					"object": "model",
					"owned_by": "llama-swap",
					"context_length": 32768,
					"context_window": 32768,
					"architecture": {"input_modalities": ["text"], "output_modalities": ["text"]},
					"capabilities": {"function_calling": true},
					"status": {"value": "loaded"},
					"meta": {
						"n_ctx": 32768,
						"llamaswap": {
							"type": "model",
							"aliases": ["qwen-fast", "qwen-alias"]
						}
					}
				},
				{
					"id": "loaded-slots-only",
					"object": "model",
					"owned_by": "llama-swap",
					"status": {"value": "loaded"},
					"meta": {"llamaswap": {"type": "model"}}
				},
				{
					"id": "unloaded-deepseek",
					"object": "model",
					"owned_by": "llama-swap",
					"context_length": 65536,
					"context_window": 65536,
					"architecture": {"input_modalities": ["text", "image"], "output_modalities": ["text"]},
					"capabilities": {"vision": true, "function_calling": true},
					"supported_parameters": ["tools", "tool_choice", "reasoning", "reasoning_effort"],
					"reasoning": {"mandatory": false, "supported_efforts": ["low", "medium", "high"]},
					"reasoning_options": [{"type": "effort", "values": ["low", "medium", "high"]}],
					"status": {"value": "unloaded"},
					"meta": {
						"n_ctx": 65536,
						"llamaswap": {
							"type": "model",
							"aliases": ["ds-r1"],
							"max_output_tokens": 8192,
							"reasoning": {"supported": true, "efforts": ["low", "medium", "high"]}
						}
					}
				},
				{
					"id": "starting-llama",
					"object": "model",
					"owned_by": "llama-swap",
					"context_window": 16384,
					"status": {"value": "loaded"},
					"meta": {"llamaswap": {"type": "model"}}
				},
				{
					"id": "qwen-alias",
					"object": "model",
					"owned_by": "llama-swap",
					"status": {"value": "loaded"},
					"meta": {"llamaswap": {"type": "alias", "modelID": "loaded-qwen"}}
				},
				{
					"id": "ds-extra-alias",
					"object": "model",
					"owned_by": "llama-swap",
					"status": {"value": "unloaded"},
					"meta": {"llamaswap": {"type": "alias", "modelID": "unloaded-deepseek"}}
				}
			]
		}`,
		runningJSON: `{
			"running": [
				{"model": "loaded-qwen", "state": "ready"},
				{"model": "loaded-slots-only", "state": "ready"},
				{"model": "starting-llama", "state": "starting"}
			]
		}`,
		propsByModel: map[string]string{
			"loaded-qwen": `{
				"build_info": "b4500-abc llama.cpp",
				"modalities": {"vision": true},
				"chat_template_caps": {"supports_tools": true, "supports_parallel_tool_calls": true},
				"default_generation_settings": {
					"n_ctx": 32768,
					"params": {"temperature": 0.6, "stream": true}
				}
			}`,
			"loaded-slots-only": `{
				"build_info": "b4500-abc llama.cpp",
				"chat_template_caps": {"supports_tools": true}
			}`,
		},
		slotsByModel: map[string]string{
			"loaded-slots-only": `[{"id": 0, "n_ctx": 24576, "is_processing": false}]`,
		},
	}
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()

	cfg := &config.Config{
		Server:    config.Server{AllowDynamicRoutes: true},
		Providers: map[string]*config.Provider{},
		Llama: &config.LlamaConfig{
			Servers: []config.LlamaServer{
				{
					URL:              srv.URL,
					BaseURL:          srv.URL + "/v1",
					Name:             "swap-box",
					Kind:             provider.KindLlamaSwap,
					Prefix:           "swap/",
					ExposeAliases:    true,
					ProbeLoadedProps: true,
					ProbeTimeout:     5,
					Timeout:          600,
					FirstByteTimeout: 180,
					Headers:          map[string]string{},
				},
			},
			ProbeTimeout:  5,
			ExposeAliases: true,
			Compatibility: "strict",
		},
	}
	fc := &router.FakeClock{Mono: 1000, Wall: 2000}
	reg := router.NewRegistryWithClock(cfg, fc)
	w := NewLlamaWorker(cfg.Llama, reg)
	w.clock = fc

	w.RefreshOnce(context.Background())

	// 1. Verify NO global /props and NO /upstream probe for unloaded, starting, or alias rows.
	hits := fake.recordedHits()
	for _, h := range hits {
		if h == "/props" {
			t.Fatalf("llama_swap must never hit global /props; hits=%v", hits)
		}
		if strings.Contains(h, "unloaded-deepseek") {
			t.Fatalf("unloaded model was probed (would trigger load!): %s (hits=%v)", h, hits)
		}
		if strings.Contains(h, "starting-llama") {
			t.Fatalf("starting model must not be probed: %s (hits=%v)", h, hits)
		}
		if strings.Contains(h, "qwen-alias") || strings.Contains(h, "ds-extra-alias") {
			t.Fatalf("alias row must not be probed: %s (hits=%v)", h, hits)
		}
	}

	snap := reg.Current()

	// 2. Verify canonical models only (alias rows deduplicated into aliases, not separate models).
	listed := snap.Models()
	if len(listed) != 4 {
		t.Fatalf("expected 4 canonical models (no duplicate alias rows), got %d: %+v", len(listed), listed)
	}

	// 3. Verify aliases resolve to canonical upstream models.
	for alias, wantUpstream := range map[string]string{
		"swap/qwen-fast":      "loaded-qwen",
		"swap/qwen-alias":     "loaded-qwen",
		"swap/ds-r1":          "unloaded-deepseek",
		"swap/ds-extra-alias": "unloaded-deepseek",
	} {
		m, p, st := snap.Resolve(alias)
		if st != router.Found || m.Upstream != wantUpstream || p.Kind != provider.KindLlamaSwap {
			t.Fatalf("Resolve(%q) = (%+v, %+v, %v), want upstream=%q kind=%q", alias, m, p, st, wantUpstream, provider.KindLlamaSwap)
		}
	}

	// 4. Verify unloaded model is routable with full metadata capabilities (context, reasoning efforts, vision, tools, max_output_tokens).
	mDS, pDS, st := snap.Resolve("swap/unloaded-deepseek")
	if st != router.Found || mDS.Upstream != "unloaded-deepseek" {
		t.Fatalf("unloaded model must be routable: %+v %v", mDS, st)
	}
	dsContract := snap.RequestCapability(mDS, pDS)
	dsWire := renderContractMap(t, dsContract)
	if got := nestedValue(t, dsWire, "limits.context_window.value"); got != float64(65536) {
		t.Fatalf("unloaded context_window = %v, want 65536", got)
	}
	if got := nestedValue(t, dsWire, "limits.max_output_tokens.value"); got != float64(8192) {
		t.Fatalf("unloaded max_output_tokens = %v, want 8192", got)
	}
	if got := nestedValue(t, dsWire, "modalities.input.image.value"); got != true {
		t.Fatalf("unloaded vision = %v, want true", got)
	}
	if got := nestedValue(t, dsWire, "tools.supported.value"); got != true {
		t.Fatalf("unloaded tools.supported = %v, want true", got)
	}
	if got := nestedValue(t, dsWire, "reasoning.supported.value"); got != true {
		t.Fatalf("unloaded reasoning.supported = %v, want true", got)
	}
	// Reported llama-swap efforts must be preserved (not clobbered by generic llama.cpp mapper).
	if got := nestedValue(t, dsWire, "reasoning.effort.values.value"); !reflect.DeepEqual(got, []any{"low", "medium", "high"}) {
		t.Fatalf("unloaded reasoning.effort.values = %v, want [low medium high]", got)
	}
	dsProps := dsWire["sources"].(map[string]any)["llama.props"].(map[string]any)
	if got := dsProps["available"]; got != false {
		t.Fatalf("unloaded llama.props.available = %v, want false", got)
	}

	// 5. Verify loaded model enriched from /upstream/loaded-qwen/props and got default llama.cpp mapper efforts.
	mQ, pQ, st := snap.Resolve("swap/loaded-qwen")
	if st != router.Found {
		t.Fatalf("expected swap/loaded-qwen to resolve")
	}
	qContract := snap.RequestCapability(mQ, pQ)
	qWire := renderContractMap(t, qContract)
	if got := nestedValue(t, qWire, "modalities.input.image.value"); got != true {
		t.Fatalf("loaded-qwen vision from /props = %v, want true", got)
	}
	if got := nestedValue(t, qWire, "tools.parallel.value"); got != true {
		t.Fatalf("loaded-qwen tools.parallel from /props = %v, want true", got)
	}
	if got := nestedValue(t, qWire, "streaming.value"); got != true {
		t.Fatalf("loaded-qwen streaming from /props = %v, want true", got)
	}
	qProps := qWire["sources"].(map[string]any)["llama.props"].(map[string]any)
	if got := qProps["available"]; got != true {
		t.Fatalf("loaded-qwen llama.props.available = %v, want true", got)
	}
	if got := qProps["endpoint"]; got != "/upstream/loaded-qwen/props" {
		t.Fatalf("loaded-qwen llama.props.endpoint = %v, want /upstream/loaded-qwen/props", got)
	}
	// No reported efforts on loaded-qwen -> ApplyLlamaSwapMapper applies default llama.cpp enum.
	wantLlamaEfforts := []any{"none", "minimal", "low", "medium", "high", "xhigh"}
	if got := nestedValue(t, qWire, "reasoning.effort.values.value"); !reflect.DeepEqual(got, wantLlamaEfforts) {
		t.Fatalf("loaded-qwen reasoning.effort.values = %v, want %v", got, wantLlamaEfforts)
	}

	// 6. Verify loaded-slots-only enriched context_window from /upstream/loaded-slots-only/slots.
	mS, pS, st := snap.Resolve("swap/loaded-slots-only")
	if st != router.Found {
		t.Fatalf("expected swap/loaded-slots-only to resolve")
	}
	sContract := snap.RequestCapability(mS, pS)
	sWire := renderContractMap(t, sContract)
	if got := nestedValue(t, sWire, "limits.context_window.value"); got != float64(24576) {
		t.Fatalf("loaded-slots-only context_window from /slots = %v, want 24576", got)
	}
}

func TestLlamaSwapDiscoveryProbeLoadedPropsDisabledAndRunningFallback(t *testing.T) {
	// Case A: probe_loaded_props = false skips all /upstream/* probes even for loaded models.
	fake := &fakeLlamaSwap{
		modelsJSON: `{
			"object": "list",
			"data": [
				{"id": "m-loaded", "context_window": 8192, "status": {"value": "loaded"}, "meta": {"llamaswap": {"type": "model"}}},
				{"id": "m-unloaded", "context_window": 4096, "status": {"value": "unloaded"}, "meta": {"llamaswap": {"type": "model"}}}
			]
		}`,
		runningCode: http.StatusForbidden,
		propsByModel: map[string]string{
			"m-loaded": `{"build_info": "llama.cpp", "modalities": {"vision": true}}`,
		},
	}
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()

	cfgNoProbe := &config.Config{
		Server:    config.Server{AllowDynamicRoutes: true},
		Providers: map[string]*config.Provider{},
		Llama: &config.LlamaConfig{
			Servers: []config.LlamaServer{{
				URL: srv.URL, BaseURL: srv.URL + "/v1", Name: "swap-noprobe",
				Kind: provider.KindLlamaSwap, ProbeLoadedProps: false, ProbeTimeout: 5,
			}},
			ProbeTimeout: 5,
		},
	}
	reg := router.NewRegistry(cfgNoProbe)
	NewLlamaWorker(cfgNoProbe.Llama, reg).RefreshOnce(context.Background())
	for _, h := range fake.recordedHits() {
		if strings.HasPrefix(h, "/upstream/") {
			t.Fatalf("probe_loaded_props=false must never hit /upstream/*: %s", h)
		}
	}

	// Case B: probe_loaded_props = true with /running returning 403 falls back to status.value == "loaded"
	// and STILL never probes status.value == "unloaded".
	fake.mu.Lock()
	fake.hits = nil
	fake.mu.Unlock()
	cfgFallback := &config.Config{
		Server:    config.Server{AllowDynamicRoutes: true},
		Providers: map[string]*config.Provider{},
		Llama: &config.LlamaConfig{
			Servers: []config.LlamaServer{{
				URL: srv.URL, BaseURL: srv.URL + "/v1", Name: "swap-fb",
				Kind: provider.KindLlamaSwap, ProbeLoadedProps: true, ProbeTimeout: 5,
			}},
			ProbeTimeout: 5,
		},
	}
	reg2 := router.NewRegistry(cfgFallback)
	NewLlamaWorker(cfgFallback.Llama, reg2).RefreshOnce(context.Background())

	probedLoaded := false
	for _, h := range fake.recordedHits() {
		if h == "/upstream/m-loaded/props" {
			probedLoaded = true
		}
		if strings.Contains(h, "m-unloaded") {
			t.Fatalf("unloaded model must never be probed on /running fallback: %s", h)
		}
	}
	if !probedLoaded {
		t.Fatalf("expected /upstream/m-loaded/props to be probed via status.value fallback; hits=%v", fake.recordedHits())
	}
}

func TestLlamaSwapDiscoveryCacheRestoreBindsKind(t *testing.T) {
	fake := &fakeLlamaSwap{
		modelsJSON:  `{"object":"list","data":[{"id":"qwen-7b","context_window":32768,"status":{"value":"unloaded"},"meta":{"llamaswap":{"type":"model","aliases":["qwen"]}}}]}`,
		runningJSON: `{"running":[]}`,
	}
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()

	cachePath := filepath.Join(t.TempDir(), "cache.json")
	cfgPath := filepath.Join(t.TempDir(), "router.toml")
	tomlBody := `
[server]
auth_mode = "none"

[providers.llama_swap]
base_url = "` + srv.URL + `"
prefix = "swap/"

[discovery_cache]
path = "` + cachePath + `"
`
	if err := os.WriteFile(cfgPath, []byte(tomlBody), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	reg1 := router.NewRegistry(cfg)
	w1 := NewLlamaWorker(cfg.Llama, reg1)
	cs1 := NewCacheStore(cfg, reg1)
	w1.CacheAttach(cs1)
	w1.RefreshOnce(context.Background())
	cs1.saveOnce()
	if _, err := os.Stat(cachePath); err != nil {
		t.Fatalf("cache file not written: %v", err)
	}

	// Restore into a fresh registry without any network probe.
	reg2 := router.NewRegistry(cfg)
	w2 := NewLlamaWorker(cfg.Llama, reg2)
	cs2 := NewCacheStore(cfg, reg2)
	if st := cs2.Restore(context.Background(), w2); st.Load != CacheLoaded {
		t.Fatalf("cache restore status = %+v, want loaded", st)
	}

	m, p, st := reg2.Current().Resolve("swap/qwen")
	if st != router.Found || m.Upstream != "qwen-7b" || p.Kind != provider.KindLlamaSwap {
		t.Fatalf("restored llama_swap route = (%+v, %+v, %v), want upstream=qwen-7b kind=%q", m, p, st, provider.KindLlamaSwap)
	}
	if !p.SupportsDialect(config.DialectOpenAIChat) || !p.SupportsDialect(config.DialectAnthropic) {
		t.Fatalf("restored SupportedDialects = %v", p.SupportedDialects)
	}
}

func TestLlamaSwapDiscoveryProbesOncePerLoadForTTLSafety(t *testing.T) {
	fake := &fakeLlamaSwap{
		modelsJSON: `{
			"object": "list",
			"data": [
				{"id": "qwen-ttl", "context_window": 32768, "status": {"value": "loaded"}, "meta": {"llamaswap": {"type": "model"}}},
				{"id": "no-props-model", "context_window": 16384, "status": {"value": "loaded"}, "meta": {"llamaswap": {"type": "model"}}}
			]
		}`,
		runningJSON: `{
			"running": [
				{"model": "qwen-ttl", "state": "ready"},
				{"model": "no-props-model", "state": "ready"}
			]
		}`,
		propsByModel: map[string]string{
			"qwen-ttl": `{
				"build_info": "b4500 llama.cpp",
				"modalities": {"vision": true},
				"default_generation_settings": {"n_ctx": 32768}
			}`,
		},
	}
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()

	countUpstreamHits := func(model string) int {
		n := 0
		prefix := "/upstream/" + model + "/"
		for _, h := range fake.recordedHits() {
			if strings.HasPrefix(h, prefix) {
				n++
			}
		}
		return n
	}

	cfg := &config.Config{
		Server:    config.Server{AllowDynamicRoutes: true},
		Providers: map[string]*config.Provider{},
		Llama: &config.LlamaConfig{
			Servers: []config.LlamaServer{{
				URL: srv.URL, BaseURL: srv.URL + "/v1", Name: "swap-ttl",
				Kind: provider.KindLlamaSwap, ProbeLoadedProps: true, ProbeTimeout: 5,
			}},
			ProbeTimeout: 5,
		},
	}
	fc := &router.FakeClock{Mono: 1000, Wall: 2000}
	reg := router.NewRegistryWithClock(cfg, fc)
	w := NewLlamaWorker(cfg.Llama, reg)
	w.clock = fc

	// 1. N=5 refresh cycles while models remain continuously loaded ->
	// exactly 1 /upstream/<model>/props probe for qwen-ttl (and 1 /props + 1 /slots
	// attempt for no-props-model, never repeated on cycles 2..5).
	for i := 0; i < 5; i++ {
		fc.Advance(5)
		w.RefreshOnce(context.Background())
	}
	if got := countUpstreamHits("qwen-ttl"); got != 1 {
		t.Fatalf("expected exactly 1 /upstream hit across 5 refreshes for continuously loaded qwen-ttl, got %d (hits=%v)", got, fake.recordedHits())
	}
	// no-props-model had no /props and no /slots (both 404) on refresh 1 -> 2 hits on cycle 1, 0 hits on cycles 2..5.
	if got := countUpstreamHits("no-props-model"); got != 2 {
		t.Fatalf("expected 2 initial /upstream hits (props+slots) and 0 repeats for no-props-model, got %d (hits=%v)", got, fake.recordedHits())
	}
	// Cached enrichment must still be present on snapshot after refresh 5.
	m, p, st := reg.Current().Resolve("qwen-ttl")
	if st != router.Found {
		t.Fatalf("qwen-ttl missing after cached refresh")
	}
	wire := renderContractMap(t, reg.Current().RequestCapability(m, p))
	if got := nestedValue(t, wire, "modalities.input.image.value"); got != true {
		t.Fatalf("cached vision capability lost on subsequent refresh: %v", got)
	}

	// 2. Model unloads (leaves ready) -> cache dropped, 0 new /upstream hits.
	fake.mu.Lock()
	fake.runningJSON = `{"running": [{"model": "no-props-model", "state": "ready"}]}`
	fake.modelsJSON = `{
		"object": "list",
		"data": [
			{"id": "qwen-ttl", "context_window": 32768, "status": {"value": "unloaded"}, "meta": {"llamaswap": {"type": "model"}}},
			{"id": "no-props-model", "context_window": 16384, "status": {"value": "loaded"}, "meta": {"llamaswap": {"type": "model"}}}
		]
	}`
	fake.mu.Unlock()
	fc.Advance(5)
	w.RefreshOnce(context.Background())
	if got := countUpstreamHits("qwen-ttl"); got != 1 {
		t.Fatalf("unloaded qwen-ttl must not be probed; hits=%d", got)
	}
	m, p, _ = reg.Current().Resolve("qwen-ttl")
	wire = renderContractMap(t, reg.Current().RequestCapability(m, p))
	if got := wire["sources"].(map[string]any)["llama.props"].(map[string]any)["available"]; got != false {
		t.Fatalf("unloaded qwen-ttl must drop cached props; got available=%v", got)
	}

	// 3. Model reloads (transitions back to ready) with updated /props ->
	// probed exactly once more across multiple subsequent refreshes.
	fake.mu.Lock()
	fake.runningJSON = `{
		"running": [
			{"model": "qwen-ttl", "state": "ready"},
			{"model": "no-props-model", "state": "ready"}
		]
	}`
	fake.modelsJSON = `{
		"object": "list",
		"data": [
			{"id": "qwen-ttl", "context_window": 32768, "status": {"value": "loaded"}, "meta": {"llamaswap": {"type": "model"}}},
			{"id": "no-props-model", "context_window": 16384, "status": {"value": "loaded"}, "meta": {"llamaswap": {"type": "model"}}}
		]
	}`
	fake.propsByModel["qwen-ttl"] = `{
		"build_info": "b4501 llama.cpp",
		"modalities": {"vision": true, "audio": true},
		"default_generation_settings": {"n_ctx": 32768}
	}`
	fake.mu.Unlock()
	for i := 0; i < 3; i++ {
		fc.Advance(5)
		w.RefreshOnce(context.Background())
	}
	if got := countUpstreamHits("qwen-ttl"); got != 2 {
		t.Fatalf("expected exactly 1 additional /upstream hit after reload (total 2), got %d (hits=%v)", got, fake.recordedHits())
	}
	m, p, _ = reg.Current().Resolve("qwen-ttl")
	wire = renderContractMap(t, reg.Current().RequestCapability(m, p))
	if got := nestedValue(t, wire, "modalities.input.audio.value"); got != true {
		t.Fatalf("reloaded qwen-ttl must pick up updated /props audio=true, got %v", got)
	}

	// 4. Router restart while model is already loaded -> probes at most once.
	fake.mu.Lock()
	fake.hits = nil
	fake.mu.Unlock()
	regRestart := router.NewRegistryWithClock(cfg, fc)
	wRestart := NewLlamaWorker(cfg.Llama, regRestart)
	wRestart.clock = fc
	for i := 0; i < 3; i++ {
		fc.Advance(5)
		wRestart.RefreshOnce(context.Background())
	}
	if got := countUpstreamHits("qwen-ttl"); got != 1 {
		t.Fatalf("after router restart with loaded model, expected 1 /upstream hit across 3 refreshes, got %d", got)
	}
}
