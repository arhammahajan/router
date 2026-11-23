package discovery

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/arhammahajan/model-router/internal/config"
)

func TestProxyModelsURL(t *testing.T) {
	if got := ProxyModelsURL("http://127.0.0.1:8317/v1"); got != "http://127.0.0.1:8317/v1/models" {
		t.Fatalf("url = %q", got)
	}
	if got := ProxyModelsURL("http://127.0.0.1:8317/v1/"); got != "http://127.0.0.1:8317/v1/models" {
		t.Fatalf("trailing slash url = %q", got)
	}
	if got := ProxyModelsURL("http://127.0.0.1:8317/v1/models"); got != "http://127.0.0.1:8317/v1/models" {
		t.Fatalf("idempotent url = %q", got)
	}
}

func TestMapProxyRowsOpaqueSlashIDs(t *testing.T) {
	rows := []any{
		"opencode-go/glm-5.3",
		map[string]any{"id": "gpt-4o", "metadata": map[string]any{"a": 1}},
		map[string]any{"id": "opencode-go/glm-5.3", "metadata": map[string]any{"b": 2}},
		"  ",
		7,
		map[string]any{"noid": true},
	}
	entries := MapProxyRows(rows, config.CLIProxyAPIProviderName)
	if len(entries) != 2 || entries[0].Name != "opencode-go/glm-5.3" || entries[1].Name != "gpt-4o" {
		t.Fatalf("opaque mapping wrong: %+v", entries)
	}
	for _, e := range entries {
		if e.Provider != config.CLIProxyAPIProviderName || e.Upstream != e.Name {
			t.Fatalf("provider/upstream must be opaque: %+v", e)
		}
	}
	// Last-wins metadata at first position.
	if !strings.Contains(string(entries[0].Metadata), "2") {
		t.Fatalf("duplicate metadata not last-wins: %s", entries[0].Metadata)
	}
}

func TestFetchProxyMappedAuthAndShape(t *testing.T) {
	var gotAuth, gotUA string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotUA = r.Header.Get("Authorization"), r.Header.Get("User-Agent")
		if r.URL.Path != "/v1/models" {
			t.Errorf("path = %q, want /v1/models", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"data": [{"id": "opencode-go/glm-5.3"}, "plain-model"]}`))
	}))
	defer srv.Close()
	entries, unmapped, err := FetchProxyMapped(context.Background(), ProxyFetchClient(5*time.Second), srv.URL+"/v1", "proxy-secret", config.CLIProxyAPIProviderName)
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if len(entries) != 2 || entries[0].Name != "opencode-go/glm-5.3" {
		t.Fatalf("entries: %+v", entries)
	}
	if len(unmapped) != 0 {
		t.Fatalf("proxy has no unmapped: %+v", unmapped)
	}
	if gotAuth != "Bearer proxy-secret" {
		t.Fatalf("auth header = %q", gotAuth)
	}
	if !strings.HasPrefix(gotUA, "model-router-go/") {
		t.Fatalf("user-agent = %q", gotUA)
	}
	// Empty key sends no auth (unauthenticated local proxy).
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv2.Close()
	if _, _, err := FetchProxyMapped(context.Background(), ProxyFetchClient(5*time.Second), srv2.URL+"/v1", "", config.CLIProxyAPIProviderName); err != nil {
		t.Fatal(err)
	}
	if gotAuth != "" {
		t.Fatalf("empty key must send no auth, got %q", gotAuth)
	}
}
