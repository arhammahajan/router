// End-to-end [aliases] coverage: ingress-scoped and global aliases that
// target discovered catalog routes on providers of every dialect, the
// upstream model rewrite, alias-aware 404s and the diagnostics report.
package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/router"
)

type aliasUpstream struct {
	mu    sync.Mutex
	calls []aliasCall
}

type aliasCall struct {
	path  string
	model string
}

func (u *aliasUpstream) handler(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var probe struct {
		Model string `json:"model"`
	}
	_ = json.Unmarshal(body, &probe)
	u.mu.Lock()
	u.calls = append(u.calls, aliasCall{path: r.URL.Path, model: probe.Model})
	u.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case strings.HasSuffix(r.URL.Path, "/count_tokens"):
		_, _ = w.Write([]byte(`{"input_tokens":3}`))
	case strings.HasSuffix(r.URL.Path, "/messages"):
		_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","model":"` + probe.Model +
			`","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`))
	case strings.Contains(r.URL.Path, ":generateContent"):
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}],` +
			`"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1,"totalTokenCount":2}}`))
	default:
		_, _ = w.Write([]byte(`{"id":"c1","object":"chat.completion","model":"` + probe.Model +
			`","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],` +
			`"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
	}
}

func (u *aliasUpstream) take() []aliasCall {
	u.mu.Lock()
	defer u.mu.Unlock()
	out := u.calls
	u.calls = nil
	return out
}

const aliasKey = "alias-test-key"

func aliasServer(t *testing.T, aliases string) (*httptest.Server, *aliasUpstream) {
	t.Helper()
	up := &aliasUpstream{}
	upSrv := httptest.NewServer(http.HandlerFunc(up.handler))
	t.Cleanup(upSrv.Close)
	p := writeStaticCfg(t, `
[server]
auth_mode = "required"
api_keys = ["`+aliasKey+`"]
allow_dynamic_routes = false
[retry]
max_attempts = 1
[providers.chat]
dialect = "openai-chat"
base_url = "`+upSrv.URL+`"
api_key = "k1"
[providers.ant]
dialect = "anthropic"
base_url = "`+upSrv.URL+`"
api_key = "k2"
count_tokens = true
[providers.gem]
dialect = "gemini"
base_url = "`+upSrv.URL+`"
api_key = "k3"
[catalog]
url = "http://127.0.0.1:9/models"
timeout = 5
refresh_seconds = 60
model_providers = { "opencode-go/gpt" = "chat", "opencode-go/sonnet" = "ant", "opencode-go/gem" = "gem" }
`+aliases)
	cfg, err := config.Load(p)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	s := New(cfg)
	if err := commitCatalogShim(s.Registry(), []router.CatalogEntry{
		{Name: "opencode-go/gpt", Provider: "chat", Upstream: "gpt-upstream"},
		{Name: "opencode-go/sonnet", Provider: "ant", Upstream: "sonnet-upstream"},
		{Name: "opencode-go/gem", Provider: "gem", Upstream: "gem-upstream"},
	}, nil, 1000); err != nil {
		t.Fatalf("publish: %v", err)
	}
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	return srv, up
}

const aliasTable = `
[aliases.global]
fast = "opencode-go/gpt"
ghost = "opencode-go/missing"

[aliases.anthropic]
"claude-sonnet-4-5" = "opencode-go/sonnet"

[aliases.gemini]
"gemini-pro" = "opencode-go/gem"
`

var aliasHeaders = map[string]string{
	"Authorization":     "Bearer " + aliasKey,
	"x-api-key":         aliasKey,
	"x-goog-api-key":    aliasKey,
	"anthropic-version": "2023-06-01",
}

const (
	chatBody      = `{"model":"%s","messages":[{"role":"user","content":"Hi"}],"max_tokens":4}`
	anthropicBody = `{"model":"%s","messages":[{"role":"user","content":"Hi"}],"max_tokens":4}`
	geminiBody    = `{"contents":[{"role":"user","parts":[{"text":"Hi"}]}]}`
)

func withModel(tmpl, model string) string { return strings.Replace(tmpl, "%s", model, 1) }

func TestAliasRoutesEveryIngress(t *testing.T) {
	srv, up := aliasServer(t, aliasTable)
	cases := []struct {
		name, path, body, wantPath, wantModel string
	}{
		{"global alias on chat", "/v1/chat/completions", withModel(chatBody, "fast"), "/chat/completions", "gpt-upstream"},
		{"anthropic alias on messages", "/v1/messages", withModel(anthropicBody, "claude-sonnet-4-5"), "/v1/messages", "sonnet-upstream"},
		{"anthropic alias on count_tokens", "/v1/messages/count_tokens", withModel(anthropicBody, "claude-sonnet-4-5"), "/v1/messages/count_tokens", "sonnet-upstream"},
		{"gemini alias in URL path", "/v1beta/models/gemini-pro:generateContent", geminiBody, "/v1beta/models/gem-upstream:generateContent", ""},
		{"direct target still routes", "/v1/chat/completions", withModel(chatBody, "opencode-go/gpt"), "/chat/completions", "gpt-upstream"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			status, _, data := post(t, srv.URL+c.path, c.body, aliasHeaders)
			if status != 200 {
				t.Fatalf("status %d: %s", status, data)
			}
			calls := up.take()
			if len(calls) != 1 || calls[0].path != c.wantPath || calls[0].model != c.wantModel {
				t.Fatalf("upstream calls %+v; want path %q model %q", calls, c.wantPath, c.wantModel)
			}
		})
	}
}

func TestAliasScopeAndDanglingRefusals(t *testing.T) {
	srv, up := aliasServer(t, aliasTable)
	cases := []struct {
		name, path, body, wantMsg string
	}{
		// Anthropic-scoped alias is invisible on the Chat ingress.
		{"scoped alias on wrong ingress", "/v1/chat/completions", withModel(chatBody, "claude-sonnet-4-5"),
			`Model \"claude-sonnet-4-5\" is not served by this router`},
		{"gemini-scoped alias on messages", "/v1/messages", withModel(anthropicBody, "gemini-pro"),
			`Model \"gemini-pro\" is not served by this router`},
		{"dangling alias names its target", "/v1/chat/completions", withModel(chatBody, "ghost"),
			`Model \"ghost\" is an alias for \"opencode-go/missing\", which is not served by this router`},
		{"dangling alias on anthropic", "/v1/messages", withModel(anthropicBody, "ghost"),
			`is an alias for \"opencode-go/missing\"`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			status, _, data := post(t, srv.URL+c.path, c.body, aliasHeaders)
			if status != 404 || !strings.Contains(string(data), c.wantMsg) {
				t.Fatalf("want 404 containing %s, got %d %s", c.wantMsg, status, data)
			}
		})
	}
	if calls := up.take(); len(calls) != 0 {
		t.Fatalf("refusals must not reach upstream: %+v", calls)
	}
}

func TestAliasDiagnostics(t *testing.T) {
	get := func(srv *httptest.Server) map[string]any {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, srv.URL+"/diagnostics", nil)
		req.Header.Set("Authorization", "Bearer "+aliasKey)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var body map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil || resp.StatusCode != 200 {
			t.Fatalf("diagnostics %d: %v", resp.StatusCode, err)
		}
		return body
	}
	without, _ := aliasServer(t, "")
	if _, has := get(without)["aliases"]; has {
		t.Fatal("diagnostics must omit aliases when none are configured")
	}
	with, _ := aliasServer(t, aliasTable)
	rows, ok := get(with)["aliases"].([]any)
	if !ok || len(rows) != 4 {
		t.Fatalf("want 4 alias rows, got %v", rows)
	}
	status := map[string]string{}
	for _, r := range rows {
		row := r.(map[string]any)
		status[row["scope"].(string)+":"+row["name"].(string)] = row["status"].(string)
	}
	want := map[string]string{
		"global:fast": "resolved", "global:ghost": "dangling",
		"anthropic:claude-sonnet-4-5": "resolved", "gemini:gemini-pro": "resolved",
	}
	for k, v := range want {
		if status[k] != v {
			t.Errorf("%s: status %q, want %q (all: %v)", k, status[k], v, status)
		}
	}
}

// Aliases never appear as listing rows.
func TestAliasesNotListed(t *testing.T) {
	srv, _ := aliasServer(t, aliasTable)
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/v1/models", nil)
	req.Header.Set("Authorization", "Bearer "+aliasKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	for _, alias := range []string{`"fast"`, `"ghost"`, `"claude-sonnet-4-5"`, `"gemini-pro"`} {
		if strings.Contains(string(data), alias) {
			t.Fatalf("listing must not include alias %s: %s", alias, data)
		}
	}
	if !strings.Contains(string(data), `"opencode-go/gpt"`) {
		t.Fatalf("listing must still include canonical routes: %s", data)
	}
}
