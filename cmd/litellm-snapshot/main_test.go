package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/arhammahajan/router/internal/litellm"
)

func TestRegenerateToolRoundTrip(t *testing.T) {
	dir := t.TempDir()
	inPath := filepath.Join(dir, "raw.json")
	outDir := filepath.Join(dir, "out")
	raw := `{
		"sample_spec": {"mode": "chat", "max_input_tokens": 100},
		"embed-x": {"mode": "embedding", "max_input_tokens": 8192},
		"test-chat": {
			"mode": "chat",
			"litellm_provider": "openai",
			"max_input_tokens": 128000,
			"max_output_tokens": 16384,
			"supports_reasoning": true,
			"deprecation_date": "2027-01-14",
			"input_cost_per_token": 1e-6,
			"output_cost_per_token": 2e-6
		}
	}`
	if err := os.WriteFile(inPath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	err := run([]string{
		"-in", inPath,
		"-out-dir", outDir,
		"-commit", "deadbeef",
		"-retrieved-date", "2026-12-21",
	})
	if err != nil {
		t.Fatalf("run failed: %v", err)
	}
	gz, err := os.ReadFile(filepath.Join(outDir, "snapshot.json.gz"))
	if err != nil {
		t.Fatal(err)
	}
	prov, err := os.ReadFile(filepath.Join(outDir, "provenance.json"))
	if err != nil {
		t.Fatal(err)
	}
	snap, err := litellm.LoadTrimmedGZ(gz, prov)
	if err != nil {
		t.Fatalf("LoadTrimmedGZ failed: %v", err)
	}
	if snap.Len() != 1 || snap.Provenance().LiteLLMCommit != "deadbeef" {
		t.Fatalf("unexpected regenerated snapshot: len=%d prov=%+v", snap.Len(), snap.Provenance())
	}
}
