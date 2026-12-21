package routerctl

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	routerenv "github.com/arhammahajan/router/internal/routercli/env"
)

func writeProviderTestConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "router.toml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestFetchProvidersShowsOnlyBuiltinsAndExcludesGeneric(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	livePort := ln.Addr().(*net.TCPAddr).Port

	closedLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedPort := closedLn.Addr().(*net.TCPAddr).Port
	closedLn.Close()

	cfgPath := writeProviderTestConfig(t, fmt.Sprintf(`
[server]
auth_mode = "none"

[providers.opencode-chat]
dialect = "openai-chat"
base_url = "https://api.example.com/v1"
api_key = "super-secret-remote-key"

[providers.llama_cpp]
ports = [%d]
probe_timeout = 0.5
timeout = 300
prefix = "local/"

[providers.strata]
base_url = "http://127.0.0.1:%d"
probe_timeout = 0.2

[providers.basalt]
ports = [%d]
probe_timeout = 0.3
`, livePort, closedPort, livePort))

	opts := Options{
		Router:       routerenv.RouterSettings{URL: "http://127.0.0.1:1"},
		RouterConfig: cfgPath,
	}
	items, err := FetchProviders(context.Background(), opts)
	if err != nil {
		t.Fatalf("FetchProviders: %v", err)
	}
	if len(items) != 6 {
		t.Fatalf("expected 6 built-in providers, got %d: %+v", len(items), items)
	}

	raw, err := json.Marshal(items)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "super-secret-remote-key") || strings.Contains(string(raw), "opencode-chat") {
		t.Fatalf("generic provider or secret leaked: %s", raw)
	}

	byName := map[string]ProviderInfo{}
	for _, it := range items {
		byName[it.Name] = it
	}

	cpa := byName["cliproxyapi"]
	if cpa.Enabled || cpa.Status != "disabled" {
		t.Fatalf("cliproxyapi should be disabled: %+v", cpa)
	}

	bf := byName["bifrost"]
	if bf.Enabled || bf.Status != "disabled" {
		t.Fatalf("bifrost should be disabled: %+v", bf)
	}

	llama := byName["llama_cpp"]
	if !llama.Enabled || llama.Port != livePort || llama.Host != "127.0.0.1" || llama.Status != "reachable" || llama.Prefix != "local/" || llama.ProbeTimeoutSeconds != 0.5 || llama.TimeoutSeconds != 300 {
		t.Fatalf("llama_cpp provider wrong: %+v", llama)
	}

	strata := byName["strata"]
	if !strata.Enabled || strata.Port != closedPort || strata.Host != "127.0.0.1" || strata.Status != "unreachable" || strata.ProbeTimeoutSeconds != 0.2 {
		t.Fatalf("strata provider wrong: %+v", strata)
	}

	basalt := byName["basalt"]
	if !basalt.Enabled || basalt.Port != livePort || basalt.Host != "127.0.0.1" || basalt.Status != "reachable" || basalt.ProbeTimeoutSeconds != 0.3 || len(basalt.SupportedDialects) != 3 {
		t.Fatalf("basalt provider wrong: %+v", basalt)
	}
}

func TestFetchProviderAliasesAndDiagnostics(t *testing.T) {
	diagSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/diagnostics" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"providers":1,"provider_details":[{"name":"cliproxyapi","reachability":"available"}]}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer diagSrv.Close()

	cpaURL, err := url.Parse(diagSrv.URL)
	if err != nil {
		t.Fatal(err)
	}
	cpaPort, _ := strconv.Atoi(cpaURL.Port())

	cfgPath := writeProviderTestConfig(t, fmt.Sprintf(`
[server]
auth_mode = "none"

[providers.cliproxyapi]
base_url = "http://127.0.0.1:%d/v1"
api_key = "proxy-secret"
passthrough = true
`, cpaPort))

	opts := Options{
		Router:       routerenv.RouterSettings{URL: diagSrv.URL},
		RouterConfig: cfgPath,
	}
	info, err := FetchProvider(context.Background(), opts, "cpa")
	if err != nil {
		t.Fatalf("FetchProvider(cpa): %v", err)
	}
	if info.Name != "cliproxyapi" || !info.Enabled || info.Status != "available" || info.Port != cpaPort || info.Mode != "external" {
		t.Fatalf("cliproxyapi provider wrong: %+v", info)
	}
	if len(info.SupportedDialects) != 3 {
		t.Fatalf("expected 3 supported dialects, got %+v", info.SupportedDialects)
	}

	if _, err := FetchProvider(context.Background(), opts, "llama.cpp"); err != nil {
		t.Fatalf("FetchProvider(llama.cpp) alias failed: %v", err)
	}
	if _, err := FetchProvider(context.Background(), opts, "bf"); err != nil {
		t.Fatalf("FetchProvider(bf) alias failed: %v", err)
	}
	if _, err := FetchProvider(context.Background(), opts, "basalt"); err != nil {
		t.Fatalf("FetchProvider(basalt) failed: %v", err)
	}
	if _, err := FetchProvider(context.Background(), opts, "llama-swap"); err != nil {
		t.Fatalf("FetchProvider(llama-swap) alias failed: %v", err)
	}
	if _, err := FetchProvider(context.Background(), opts, "opencode"); err == nil {
		t.Fatal("expected error for non-builtin provider")
	}
}

func TestFetchProviderBifrostExternalAndEmbedded(t *testing.T) {
	diagSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/diagnostics" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"providers":1,"provider_details":[{"name":"bifrost","reachability":"available"}]}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer diagSrv.Close()

	bfURL, err := url.Parse(diagSrv.URL)
	if err != nil {
		t.Fatal(err)
	}
	bfPort, _ := strconv.Atoi(bfURL.Port())

	extCfg := writeProviderTestConfig(t, fmt.Sprintf(`
[server]
auth_mode = "none"

[providers.bifrost]
base_url = "http://127.0.0.1:%d/v1"
api_key = "bifrost-secret"
passthrough = true
`, bfPort))

	extOpts := Options{
		Router:       routerenv.RouterSettings{URL: diagSrv.URL},
		RouterConfig: extCfg,
	}
	extInfo, err := FetchProvider(context.Background(), extOpts, "bf")
	if err != nil {
		t.Fatalf("FetchProvider(bf): %v", err)
	}
	if extInfo.Name != "bifrost" || !extInfo.Enabled || extInfo.Status != "available" || extInfo.Port != bfPort || extInfo.Mode != "external" || !extInfo.APIKeyConfigured {
		t.Fatalf("bifrost external provider wrong: %+v", extInfo)
	}
	if len(extInfo.SupportedDialects) != 3 {
		t.Fatalf("expected 3 supported dialects, got %+v", extInfo.SupportedDialects)
	}
	raw, err := json.Marshal(extInfo)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "bifrost-secret") {
		t.Fatalf("bifrost api_key leaked in ProviderInfo: %s", raw)
	}

	embCfg := writeProviderTestConfig(t, fmt.Sprintf(`
[server]
auth_mode = "none"

[providers.bifrost]
base_url = "http://127.0.0.1:%d/v1"
config_path = "/tmp/bifrost.json"
`, bfPort))

	embOpts := Options{
		Router:       routerenv.RouterSettings{URL: "http://127.0.0.1:1"},
		RouterConfig: embCfg,
	}
	embInfo, err := FetchProvider(context.Background(), embOpts, "bifrost")
	if err != nil {
		t.Fatalf("FetchProvider(bifrost) embedded: %v", err)
	}
	if embInfo.Name != "bifrost" || !embInfo.Enabled || embInfo.Mode != "embedded" || embInfo.Status != "reachable" {
		t.Fatalf("bifrost embedded provider wrong: %+v", embInfo)
	}
	if len(embInfo.SupportedDialects) != 1 || embInfo.SupportedDialects[0] != "openai-chat" {
		t.Fatalf("expected default openai-chat dialect, got %+v", embInfo.SupportedDialects)
	}
}
