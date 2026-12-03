package router

import (
	"testing"

	"github.com/arhammahajan/router/internal/config"
)

func bifrostTestConfig() *config.Config {
	return &config.Config{
		Server: config.Server{AllowDynamicRoutes: true},
		Providers: map[string]*config.Provider{
			"up": {Name: "up", DefaultDialect: config.DialectOpenAIChat, BaseURL: "http://127.0.0.1:9", Timeout: 600},
		},
		Bifrost: &config.BifrostConfig{BaseURL: "http://127.0.0.1:8080/v1"},
	}
}

func TestSnapshotIncludesGeneratedBifrostProvider(t *testing.T) {
	s := New(bifrostTestConfig())
	if names := s.ProviderNames(); len(names) != 2 {
		t.Fatalf("providers = %v, want up + bifrost", names)
	}
	m, p, fault := s.Resolve("bifrost/anything-here")
	if fault != Found || p.Name != "bifrost" || m.Upstream != "anything-here" {
		t.Fatalf("dynamic bifrost route broken: %+v %+v %v", m, p, fault)
	}
	if p.DefaultDialect != config.DialectOpenAIChat {
		t.Fatalf("bifrost dialect must be openai-chat, got %q", p.DefaultDialect)
	}
}

func TestBifrostDynamicSlashSuffixSurvives(t *testing.T) {
	s := New(bifrostTestConfig())
	m, p, fault := s.Resolve("bifrost/openai/gpt-4o")
	if fault != Found || p.Name != "bifrost" {
		t.Fatalf("slash dynamic miss: %+v %+v %v", m, p, fault)
	}
	// Only the first segment is the provider; the opaque remainder,
	// including its own provider/model slash, is the upstream ID.
	if m.Upstream != "openai/gpt-4o" {
		t.Fatalf("slash suffix lost: %+v", m)
	}
	if m.Name != "bifrost/openai/gpt-4o" {
		t.Fatalf("public name not preserved: %+v", m)
	}
}

func TestBifrostOpaqueCatalogIDsResolveBeforeDynamic(t *testing.T) {
	cfg := bifrostTestConfig()
	// Publish bifrost rows through the reused catalog layer: opaque IDs,
	// including slash-prefixed provider/model IDs, with no dialect guessing.
	attempt := CatalogAttempt{
		Success: &CatalogSuccess{
			Entries: []CatalogEntry{
				{Name: "openai/gpt-4o", Provider: "bifrost", Upstream: "openai/gpt-4o"},
				{Name: "anthropic/claude-sonnet-4-20250514", Provider: "bifrost", Upstream: "anthropic/claude-sonnet-4-20250514"},
				{Name: "plain-model", Provider: "bifrost", Upstream: "plain-model"},
			},
		},
	}
	r := NewRegistry(cfg)
	if err := r.CommitCatalog(attempt); err != nil {
		t.Fatalf("commit: %v", err)
	}
	pinned := r.Current()
	for _, id := range []string{"openai/gpt-4o", "anthropic/claude-sonnet-4-20250514", "plain-model"} {
		m, p, fault := pinned.Resolve(id)
		if fault != Found || p.Name != "bifrost" || m.Upstream != id {
			t.Fatalf("%q: %+v %+v %v", id, m, p, fault)
		}
		if p.DefaultDialect != config.DialectOpenAIChat {
			t.Fatalf("%q dialect guessed: %q", id, p.DefaultDialect)
		}
	}
	for _, name := range pinned.ProviderNames() {
		if name == "openai" || name == "anthropic" {
			t.Fatalf("bifrost mode must not hardcode %q provider", name)
		}
	}
}
