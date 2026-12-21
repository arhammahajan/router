package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/litellm"
	"github.com/arhammahajan/router/internal/router"
)

func TestLogDeprecationWarnings(t *testing.T) {
	snap, err := litellm.NewSnapshot(map[string]litellm.Model{
		"old-model":              {Provider: "openai", DeprecationDate: "2026-11-01"},
		"opencode_go/soon-model": {Provider: "opencode_go", DeprecationDate: "2027-01-05"},
		"ok-model":               {Provider: "openai", DeprecationDate: "2028-01-01"},
	}, litellm.Provenance{
		SchemaVersion: 1,
		SourceURL:     litellm.DefaultSourceURL,
		LiteLLMCommit: "abc",
		RetrievedDate: "2026-12-21",
		TrimmedSHA256: "1234",
		EntryCount:    3,
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		Providers: map[string]*config.Provider{
			"up": {Name: "up", DefaultDialect: config.DialectOpenAIChat, BaseURL: "http://127.0.0.1:9", APIKey: "sk-never-log-this"},
		},
		Models: []config.Model{
			{Name: "r-old", Provider: "up", Upstream: "old-model"},
			{Name: "r-soon", Provider: "up", Upstream: "opencode-go/soon-model"},
			{Name: "r-stripped-no-warn", Provider: "up", Upstream: "opencode-go/old-model"},
			{Name: "r-ok", Provider: "up", Upstream: "ok-model"},
		},
	}
	reg := router.NewRegistry(cfg)
	reg.SetLiteLLMSnapshot(snap)

	var buf bytes.Buffer
	now := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	logDeprecationWarnings(&buf, reg.Current(), now)
	out := buf.String()

	if !strings.Contains(out, `route "r-old"`) || !strings.Contains(out, "is deprecated since 2026-11-01") {
		t.Fatalf("missing past deprecation warning: %q", out)
	}
	if !strings.Contains(out, `route "r-soon"`) || !strings.Contains(out, "scheduled for deprecation on 2027-01-05 (in 15 days)") {
		t.Fatalf("missing soon deprecation warning: %q", out)
	}
	if strings.Contains(out, "r-ok") || strings.Contains(out, "r-stripped-no-warn") {
		t.Fatalf("far-future or stripped-fallback model must not warn: %q", out)
	}
	if strings.Contains(out, "sk-never-log-this") {
		t.Fatalf("warning leaked secret: %q", out)
	}
}
