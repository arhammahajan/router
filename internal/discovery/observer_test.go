package discovery

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/arhammahajan/router/internal/capability"
	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/router"
)

// The observer decorates successful refreshes for its provider only, by
// exact upstream ID; other providers and unmatched IDs stay unobserved.
func TestWorkerAttachesObservations(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[{"id": "m1"}, {"id": "m2"}, {"id": "other"}]`))
	}))
	defer srv.Close()
	cfg, providers := workerCfg(t, srv.URL)
	providers["side"] = &config.Provider{Name: "side", DefaultDialect: config.DialectOpenAIChat, BaseURL: "http://127.0.0.1:9"}
	cfg.Catalog.ModelProviders["other"] = "side"
	reg := router.NewRegistry(cfg)
	w := NewCatalogWorker(cfg.Catalog, providers, reg)

	calls := 0
	w.SetObserver(CatalogObserver{
		Provider: "up",
		Observe: func() map[string]*capability.CLIProxyModelObs {
			calls++
			obs := capability.NewCLIProxyModelObs(capability.CLIProxyModelInfo{ContextLength: 4242})
			return map[string]*capability.CLIProxyModelObs{"m1": obs, "other": obs}
		},
	})
	w.RefreshOnce(context.Background())
	if calls != 1 {
		t.Fatalf("observer calls = %d, want 1", calls)
	}
	snap := reg.Current()
	ctx := func(name string) capability.Value {
		base, ok := snap.CatalogBase(name)
		if !ok {
			t.Fatalf("missing base for %q", name)
		}
		v, _ := base.Get("limits.context_window")
		return v
	}
	if v := ctx("m1"); !v.Equal(capability.IntValue(4242)) {
		t.Fatalf("m1 context_window = %v", v)
	}
	if v := ctx("m2"); !v.IsNull() {
		t.Fatalf("unobserved m2 must stay unknown, got %v", v)
	}
	if v := ctx("other"); !v.IsNull() {
		t.Fatalf("another provider's route must not be observed, got %v", v)
	}
}

// Failed fetches never consult the observer; a missing observer is inert.
func TestWorkerObserverSkippedOnFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
	}))
	defer srv.Close()
	cfg, providers := workerCfg(t, srv.URL)
	reg := router.NewRegistry(cfg)
	w := NewCatalogWorker(cfg.Catalog, providers, reg)
	w.RefreshOnce(context.Background()) // no observer set
	w.SetObserver(CatalogObserver{Provider: "up", Observe: func() map[string]*capability.CLIProxyModelObs {
		t.Fatal("observer must not run for a failed fetch")
		return nil
	}})
	w.RefreshOnce(context.Background())
	if w.Failures() == 0 {
		t.Fatal("refresh must have failed")
	}
}
