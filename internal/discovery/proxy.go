// Proxy discovery: map a CLIProxyAPI OpenAI-compatible /v1/models payload
// to trusted catalog routes.
//
// Reuse note: proxy discovery reuses the catalog route layer
// ([]router.CatalogEntry staged via Registry.CommitCatalog) instead of a
// separate router backend. The wire shape matches the catalog shape (a bare
// list or {"data": [...]} of strings or {"id","metadata"} objects), and the
// single trusted provider (config.CLIProxyAPIProviderName, OpenAI Chat
// dialect) supplies the dialect. Every valid ID maps to that provider as an
// opaque upstream ID: the mapper never guesses a dialect from the ID and
// never special-cases prefixes such as opencode-go/.... Capability bases are
// built at publication like any other catalog route.
package discovery

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/arhammahajan/model-router/internal/catalog"
	"github.com/arhammahajan/model-router/internal/config"
	"github.com/arhammahajan/model-router/internal/router"
)

// ProxyModelsURL joins a normalized CLIProxyAPI base URL (for example
// http://127.0.0.1:8317/v1) with the OpenAI list-models path. A base that
// already ends in /models is returned unchanged.
func ProxyModelsURL(baseURL string) string {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if strings.HasSuffix(base, "/models") {
		return base
	}
	return base + "/models"
}

// MapProxyRows maps decoded /v1/models rows to trusted routes for provider.
// Rows follow the catalog shape: strings or {"id","metadata"} objects. IDs
// strip exactly like catalog IDs (never TrimSpace); blank, non-string and
// duplicate IDs behave like the catalog mapper (duplicates last-wins at
// first position, metadata objects copied verbatim). Every valid ID maps to
// provider with Upstream == Name (opaque); there are no unmapped IDs.
func MapProxyRows(rows []any, provider string) []router.CatalogEntry {
	type slot struct {
		entry router.CatalogEntry
		order int
	}
	slots := map[string]*slot{}
	order := []string{}
	for _, row := range rows {
		var id any
		var meta any
		if m, ok := row.(map[string]any); ok {
			id, meta = m["id"], m["metadata"]
		} else {
			id = row
		}
		name, ok := id.(string)
		if !ok {
			continue
		}
		name = catalog.StripModelID(name)
		if name == "" {
			continue
		}
		entry := router.CatalogEntry{Name: name, Provider: provider, Upstream: name}
		if m, ok := meta.(map[string]any); ok {
			if raw, err := json.Marshal(m); err == nil {
				entry.Metadata = raw
			}
		}
		if prev, dup := slots[name]; dup {
			prev.entry = entry // last value wins, first position kept
			continue
		}
		slots[name] = &slot{entry: entry, order: len(order)}
		order = append(order, name)
	}
	entries := make([]router.CatalogEntry, 0, len(order))
	for _, name := range order {
		entries = append(entries, slots[name].entry)
	}
	return entries
}

// ProxyFetchClient builds the proxy discovery HTTP client: whole-attempt
// timeout, redirects disabled (any 3xx is an attempt failure, matching the
// catalog transport), and no automatic decompression so compressed and
// decoded sizes stay bounded by readBoundedBody.
func ProxyFetchClient(timeout time.Duration) *http.Client {
	return fetchClient(timeout)
}

// FetchProxyMapped performs one proxy discovery attempt: GET the
// baseURL/models endpoint, decode rows, and map every valid ID to provider
// as an opaque route. The trusted API key rides only this GET as
// Authorization: Bearer (absent when empty, for unauthenticated local
// proxies); provider AuthHeaders are untouched. Failures reuse the catalog
// value-free sentinels: ordinary logs carry static reasons and counts only.
func FetchProxyMapped(ctx context.Context, client *http.Client, baseURL, apiKey string, provider string) ([]router.CatalogEntry, []string, error) {
	if provider == "" {
		provider = config.CLIProxyAPIProviderName
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if ctx.Err() != nil {
		return nil, nil, ErrCatalogHTTP
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ProxyModelsURL(baseURL), nil)
	if err != nil {
		return nil, nil, ErrCatalogHTTP
	}
	req.Header.Set("User-Agent", "model-router-go/"+routerVersion)
	if strings.TrimSpace(apiKey) != "" {
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(apiKey))
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, ErrCatalogHTTP
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, nil, ErrCatalogStatus
	}
	raw, err := readBoundedBody(resp)
	if err != nil {
		return nil, nil, err
	}
	rows, err := decodeRows(raw)
	if err != nil {
		return nil, nil, err
	}
	if ctx.Err() != nil {
		return nil, nil, ErrCatalogHTTP
	}
	entries := MapProxyRows(rows, provider)
	// Proxy discovery has no unmapped set: every valid ID is trusted.
	return entries, []string{}, nil
}
