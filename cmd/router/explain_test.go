package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/arhammahajan/router/internal/routercli/routerctl"
)

func TestModelsExplainCLI(t *testing.T) {
	isolateEnv(t)

	origExplain := routerExplainModel
	t.Cleanup(func() { routerExplainModel = origExplain })

	var gotReq routerctl.ExplainRequest
	routerExplainModel = func(_ context.Context, _ routerctl.Options, req routerctl.ExplainRequest) (json.RawMessage, error) {
		gotReq = req
		return json.RawMessage(`{
			"requested_model": "claude-sonnet-4-5",
			"ingress": "openai-responses",
			"resolved": true,
			"canonical_model": "big-chat",
			"upstream_model": "gpt-big",
			"route_source": "static",
			"provider": "chat",
			"provider_dialect": "openai-chat",
			"upstream_dialect": "openai-chat",
			"mode": "translated",
			"alias": {"matched": false},
			"routing": {
				"rules_configured": 1,
				"matched": true,
				"rule_name": "long-context",
				"target": "big-chat",
				"matched_conditions": ["model_scope", "min_estimated_tokens"]
			},
			"fallbacks": {
				"strategy": "quota",
				"sticky_session": true,
				"sticky_session_ttl": 600,
				"fallback_on_first_byte_timeout": true,
				"targets": [
					{"route": "backup-gem", "resolved": true, "provider": "gem", "upstream_model": "gemini-2.5-pro", "upstream_dialect": "gemini", "mode": "translated", "healthy": true, "quota_score": "0.450"},
					{"route": "backup-missing", "resolved": false, "error_code": "model_not_found", "healthy": false}
				],
				"context_window_targets": [
					{"route": "long-anth", "resolved": true, "provider": "anth", "upstream_model": "claude-opus-4", "upstream_dialect": "anthropic", "mode": "translated", "healthy": false, "quota_score": "unknown", "quota_skipped": "over_budget"}
				]
			},
			"capability_overrides": [
				{"path": "limits.context_window", "source": "override.limits.context_window", "kind": "override"}
			],
			"capabilities": {
				"schema_version": 1,
				"limits": {
					"context_window": {"value": 256000, "source": "override.limits.context_window", "kind": "override"}
				}
			}
		}`), nil
	}

	bodyFile := filepath.Join(t.TempDir(), "req.json")
	if err := os.WriteFile(bodyFile, []byte(`{"input":"hello"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// Positional model BEFORE flags (matches docs/features.md: router models explain <model> --ingress responses)
	code, stdout, stderr := captureBoth(t, func() int {
		return run([]string{
			"models", "explain", "claude-sonnet-4-5",
			"--ingress", "responses",
			"--body", bodyFile,
			"--header", "X-Tier=pro",
			"--user-agent", "codex-cli/1.0",
			"--stream",
		})
	})
	if code != 0 {
		t.Fatalf("explain exited %d, stderr=%q", code, stderr)
	}
	if gotReq.Model != "claude-sonnet-4-5" || gotReq.Ingress != "responses" ||
		gotReq.Headers["X-Tier"] != "pro" || gotReq.UserAgent != "codex-cli/1.0" ||
		gotReq.Stream == nil || !*gotReq.Stream {
		t.Fatalf("unexpected explain request sent: %+v", gotReq)
	}
	for _, want := range []string{
		"requested:  claude-sonnet-4-5",
		"rule:       long-context -> big-chat",
		"canonical:  big-chat",
		"dialect:    openai-chat (translated)",
		"fallbacks:  strategy=quota, sticky_session=true (ttl=600s), fallback_on_first_byte_timeout=true",
		"target: backup-gem -> gem/gemini-2.5-pro (gemini, translated, healthy, score=0.450)",
		"target: backup-missing (unresolved: model_not_found)",
		"context_window: long-anth -> anth/claude-opus-4 (anthropic, translated, unhealthy, score=unknown, skipped=over_budget)",
		"limits.context_window = 256000 [override: override.limits.context_window]",
	} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("stdout missing %q:\n%s", want, stdout)
		}
	}

	// --json emits raw JSON
	code, stdout, _ = captureBoth(t, func() int {
		return run([]string{"models", "explain", "claude-sonnet-4-5", "--json"})
	})
	if code != 0 || !json.Valid([]byte(stdout)) {
		t.Fatalf("--json failed: code=%d stdout=%q", code, stdout)
	}

	// Missing model and no body -> exit 2
	code, _, _ = captureBoth(t, func() int {
		return run([]string{"models", "explain"})
	})
	if code != 2 {
		t.Fatalf("missing model should exit 2, got %d", code)
	}
}
